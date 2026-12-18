package controllers

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"sync"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	apiservices "github.com/scandrix/backend/internal/api/services"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/config"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/llm"
	"github.com/scandrix/backend/internal/sandbox/previewdast"
	"github.com/scandrix/backend/pkg/models"
)

const (
	defaultMaxConcurrentScans = 4
	defaultMaxQueuedScans     = 32
)

type securityLedgerStore interface {
	GetRepositorySecurityLedger(ctx context.Context, wsID, repoID uuid.UUID) (*database.RepositorySecurityLedgerRecord, error)
}

type orgParamStore interface {
	GetOrganizationParameter(ctx context.Context, wsID uuid.UUID, key string) (*models.OrganizationParameter, error)
	SetOrganizationParameter(ctx context.Context, wsID uuid.UUID, key string, val []byte, desc string) error
}

// SecurityScanController exposes Deep Scan execution and schedule endpoints (/security-scans).
type SecurityScanController struct {
	repo        *database.Repository
	ledgerStore securityLedgerStore
	paramStore  orgParamStore
	scmResolver *apiservices.SCMContextResolver
	llmGateway  *llm.Gateway

	initOnce sync.Once
	mu       sync.Mutex
	draining bool
	baseCtx  context.Context
	cancel   context.CancelFunc
	queueSem chan struct{}
	execSem  chan struct{}
	wg       sync.WaitGroup
}

// NewSecurityScanController constructs the Deep Scan controller with bounded background scan capacity.
func NewSecurityScanController(repo *database.Repository, scmResolver *apiservices.SCMContextResolver) *SecurityScanController {
	c := &SecurityScanController{
		repo:        repo,
		scmResolver: scmResolver,
	}
	if repo != nil {
		c.ledgerStore = repo
		c.paramStore = repo
	}
	c.ensureQueue()
	return c
}

// WithSecurityLedgerStore injects a store for repository threat-model & coverage ledger queries.
func (c *SecurityScanController) WithSecurityLedgerStore(s securityLedgerStore) *SecurityScanController {
	if c != nil && s != nil {
		c.ledgerStore = s
	}
	return c
}

// WithOrgParamStore injects an organization parameter store for workspace DAST configuration.
func (c *SecurityScanController) WithOrgParamStore(s orgParamStore) *SecurityScanController {
	if c != nil && s != nil {
		c.paramStore = s
	}
	return c
}

func (c *SecurityScanController) ensureQueue() {
	c.initOnce.Do(func() {
		c.baseCtx, c.cancel = context.WithCancel(context.Background())
		c.queueSem = make(chan struct{}, defaultMaxConcurrentScans+defaultMaxQueuedScans)
		c.execSem = make(chan struct{}, defaultMaxConcurrentScans)
	})
}

// Drain stops accepting new security scans and waits for active/queued scans until ctx expires.
func (c *SecurityScanController) Drain(ctx context.Context) error {
	if c == nil {
		return nil
	}
	c.ensureQueue()
	c.mu.Lock()
	c.draining = true
	c.mu.Unlock()

	done := make(chan struct{})
	go func() {
		c.wg.Wait()
		close(done)
	}()

	select {
	case <-done:
		c.cancel()
		return nil
	case <-ctx.Done():
		c.cancel()
		<-done
		return ctx.Err()
	}
}

// WithLLMGateway attaches the AI gateway for structured security vulnerability audits.
func (c *SecurityScanController) WithLLMGateway(gw *llm.Gateway) *SecurityScanController {
	if c != nil {
		c.llmGateway = gw
	}
	return c
}

// Routes mounts /security-scans endpoints.
func (c *SecurityScanController) Routes() chi.Router {
	r := chi.NewRouter()

	r.Get("/", c.handleListScans)
	r.Post("/", c.handleStartScan)
	r.Post("/{scanId}/cancel", c.handleCancelScan)

	r.Get("/ledger/{repositoryId}", c.handleGetSecurityLedger)
	r.Get("/dast-config", c.handleGetDASTConfig)
	r.Put("/dast-config", c.handleSaveDASTConfig)
	r.Get("/review-flags", c.handleGetReviewFeatureFlags)
	r.Put("/review-flags", c.handleSaveReviewFeatureFlags)

	r.Get("/schedules", c.handleListSchedules)
	r.Put("/schedules", c.handleSaveSchedule)
	r.Patch("/schedules/{repositoryId}", c.handleToggleSchedule)
	r.Delete("/schedules/{repositoryId}", c.handleDeleteSchedule)

	return r
}

func (c *SecurityScanController) handleListScans(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
		return
	}
	if c.repo == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "database unavailable", nil)
		return
	}

	limit := 20
	if raw := r.URL.Query().Get("limit"); raw != "" {
		if n, convErr := strconv.Atoi(raw); convErr == nil && n > 0 && n <= 100 {
			limit = n
		}
	}

	scans, err := c.repo.ListSecurityScans(r.Context(), wsID, limit)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed listing security scans", err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(scans)
}

func (c *SecurityScanController) handleStartScan(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
		return
	}
	if c.repo == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "database unavailable", nil)
		return
	}

	var req struct {
		TeamID       string   `json:"teamId"`
		RepositoryID string   `json:"repositoryId"`
		Mode         string   `json:"mode"`
		ModelID      *string  `json:"modelId"`
		MaxUsd       *float64 `json:"maxUsd"`
		MaxTokens    *int64   `json:"maxTokens"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid request payload", err)
		return
	}

	repoID, err := uuid.Parse(strings.TrimSpace(req.RepositoryID))
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid repositoryId", err)
		return
	}
	var teamUUID *uuid.UUID
	if tid, parseErr := uuid.Parse(strings.TrimSpace(req.TeamID)); parseErr == nil && tid != uuid.Nil {
		teamUUID = &tid
	}

	c.ensureQueue()
	c.mu.Lock()
	isDraining := c.draining
	c.mu.Unlock()
	if isDraining {
		writeJSONError(w, r, http.StatusServiceUnavailable, "server shutting down; not accepting new security scans", nil)
		return
	}

	select {
	case c.queueSem <- struct{}{}:
	default:
		writeJSONError(w, r, http.StatusTooManyRequests, "security scan queue at capacity; retry shortly", nil)
		return
	}

	created, err := c.repo.CreateSecurityScan(r.Context(), wsID, teamUUID, repoID, req.Mode, req.ModelID, req.MaxUsd, req.MaxTokens)
	if err != nil {
		<-c.queueSem
		writeJSONError(w, r, http.StatusInternalServerError, "failed starting security scan", err)
		return
	}

	scanID, _ := uuid.Parse(created.UUID)
	if c.repo != nil && c.repo.Client() != nil {
		<-c.queueSem
		if eErr := apiservices.EnqueueDeepSecurityScan(r.Context(), c.repo, c.scmResolver, c.llmGateway, wsID, repoID, scanID, req.Mode, req.ModelID, req.MaxUsd, req.MaxTokens); eErr != nil {
			msg := eErr.Error()
			_ = c.repo.UpdateSecurityScanResult(context.Background(), wsID, scanID, "failed", nil, nil, nil, 0, 0, 0, 0, &msg)
			writeJSONError(w, r, http.StatusServiceUnavailable, "failed enqueueing security scan", eErr)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(created)
		return
	}

	c.mu.Lock()
	if c.draining {
		c.mu.Unlock()
		<-c.queueSem
		msg := "security scan aborted during server shutdown"
		_ = c.repo.UpdateSecurityScanResult(context.Background(), wsID, scanID, "cancelled", nil, nil, nil, 0, 0, 0, 0, &msg)
		writeJSONError(w, r, http.StatusServiceUnavailable, "server shutting down; not accepting new security scans", nil)
		return
	}
	c.wg.Add(1)
	c.mu.Unlock()

	go func() {
		defer func() {
			<-c.queueSem
			c.wg.Done()
		}()

		select {
		case c.execSem <- struct{}{}:
			defer func() { <-c.execSem }()
		case <-c.baseCtx.Done():
			msg := "security scan aborted during server shutdown"
			_ = c.repo.UpdateSecurityScanResult(context.Background(), wsID, scanID, "cancelled", nil, nil, nil, 0, 0, 0, 0, &msg)
			return
		}

		apiservices.ExecuteDeepSecurityScan(
			c.baseCtx,
			c.repo, c.scmResolver, c.llmGateway,
			wsID, repoID, scanID, req.Mode, req.ModelID, req.MaxUsd, req.MaxTokens,
		)
	}()

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(created)
}

func (c *SecurityScanController) handleCancelScan(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
		return
	}
	scanID, err := uuid.Parse(chi.URLParam(r, "scanId"))
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid scanId", err)
		return
	}
	rec, err := c.repo.CancelSecurityScan(r.Context(), wsID, scanID)
	if err != nil {
		writeJSONError(w, r, http.StatusNotFound, "security scan not found", err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(rec)
}

func (c *SecurityScanController) handleListSchedules(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
		return
	}
	schedules, err := c.repo.ListSecurityScanSchedules(r.Context(), wsID)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed listing schedules", err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(schedules)
}

func (c *SecurityScanController) handleSaveSchedule(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
		return
	}
	var req struct {
		TeamID       string   `json:"teamId"`
		RepositoryID string   `json:"repositoryId"`
		Cadence      string   `json:"cadence"`
		Mode         string   `json:"mode"`
		ModelID      *string  `json:"modelId"`
		MaxUsd       *float64 `json:"maxUsd"`
		MaxTokens    *int64   `json:"maxTokens"`
		Enabled      *bool    `json:"enabled"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid request payload", err)
		return
	}
	repoID, err := uuid.Parse(strings.TrimSpace(req.RepositoryID))
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid repositoryId", err)
		return
	}
	var teamUUID *uuid.UUID
	if tid, parseErr := uuid.Parse(strings.TrimSpace(req.TeamID)); parseErr == nil && tid != uuid.Nil {
		teamUUID = &tid
	}
	enabled := true
	if req.Enabled != nil {
		enabled = *req.Enabled
	}
	rec, err := c.repo.UpsertSecurityScanSchedule(r.Context(), wsID, teamUUID, repoID, req.Cadence, req.Mode, req.ModelID, req.MaxUsd, req.MaxTokens, enabled)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed saving schedule", err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(rec)
}

func (c *SecurityScanController) handleToggleSchedule(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
		return
	}
	repoID, err := uuid.Parse(chi.URLParam(r, "repositoryId"))
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid repositoryId", err)
		return
	}
	var req struct {
		Enabled bool `json:"enabled"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid request payload", err)
		return
	}
	rec, err := c.repo.SetSecurityScanScheduleEnabled(r.Context(), wsID, repoID, req.Enabled)
	if err != nil {
		writeJSONError(w, r, http.StatusNotFound, "schedule not found", err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(rec)
}

func (c *SecurityScanController) handleDeleteSchedule(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
		return
	}
	repoID, err := uuid.Parse(chi.URLParam(r, "repositoryId"))
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid repositoryId", err)
		return
	}
	if err := c.repo.DeleteSecurityScanSchedule(r.Context(), wsID, repoID); err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed deleting schedule", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (c *SecurityScanController) handleGetSecurityLedger(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
		return
	}
	if c.ledgerStore == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "database unavailable", nil)
		return
	}
	repoID, err := uuid.Parse(chi.URLParam(r, "repositoryId"))
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid repositoryId", err)
		return
	}
	rec, err := c.ledgerStore.GetRepositorySecurityLedger(r.Context(), wsID, repoID)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed reading security ledger", err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if rec == nil {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"repositoryId":      repoID,
			"status":            "unavailable",
			"unavailableReason": "no_ledger_recorded",
		})
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"repositoryId":   rec.RepositoryID,
		"targetKey":      rec.TargetKey,
		"lastScanId":     rec.LastScanID,
		"status":         "ready",
		"threatModel":    rec.ThreatModel,
		"coverageLedger": rec.CoverageLedger,
		"updatedAt":      rec.UpdatedAt,
	})
}

type dastPreviewConfigPayload struct {
	Enabled         bool     `json:"enabled"`
	Authorized      bool     `json:"authorized"`
	TargetURL       string   `json:"targetUrl"`
	AllowedTargets  []string `json:"allowedTargets"`
	OpenAPISpecPath string   `json:"openApiSpecPath,omitempty"`
	ScanMode        string   `json:"scanMode,omitempty"`
}

func (c *SecurityScanController) handleGetDASTConfig(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
		return
	}
	if c.paramStore == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "database unavailable", nil)
		return
	}
	param, err := c.paramStore.GetOrganizationParameter(r.Context(), wsID, "dast_preview_config")
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed reading DAST configuration", err)
		return
	}
	cfg := dastPreviewConfigPayload{
		AllowedTargets: []string{},
		ScanMode:       "quick",
	}
	if param != nil && len(param.ConfigValue) > 0 {
		_ = json.Unmarshal(param.ConfigValue, &cfg)
		if cfg.AllowedTargets == nil {
			cfg.AllowedTargets = []string{}
		}
		if cfg.ScanMode == "" {
			cfg.ScanMode = "quick"
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(cfg)
}

func (c *SecurityScanController) handleSaveDASTConfig(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
		return
	}
	if c.paramStore == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "database unavailable", nil)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 64*1024)
	var req dastPreviewConfigPayload
	if decErr := json.NewDecoder(r.Body).Decode(&req); decErr != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid DAST configuration payload", decErr)
		return
	}

	allowLocal := false
	if envRunner := previewdast.NewRunnerFromEnv(); envRunner != nil {
		// Honor SCANDRIX_DAST_ALLOW_LOCAL_PREVIEW via ValidateAllowlistEntries / ValidateTarget.
		allowLocal = envAllowLocalPreview()
	}

	cleanAllowed, aErr := previewdast.ValidateAllowlistEntries(req.AllowedTargets, allowLocal)
	if aErr != nil {
		writeJSONError(w, r, http.StatusBadRequest, aErr.Error(), aErr)
		return
	}
	req.AllowedTargets = cleanAllowed
	req.TargetURL = strings.TrimSpace(req.TargetURL)
	req.OpenAPISpecPath = strings.TrimSpace(req.OpenAPISpecPath)

	if spec := req.OpenAPISpecPath; spec != "" {
		if strings.HasPrefix(spec, "/") || strings.Contains(spec, "..") || strings.Contains(spec, "\\") || strings.ContainsRune(spec, 0) {
			writeJSONError(w, r, http.StatusBadRequest, "openApiSpecPath must be a clean repository-relative path", nil)
			return
		}
	}

	scanMode := strings.ToLower(strings.TrimSpace(req.ScanMode))
	if scanMode != "quick" && scanMode != "standard" {
		scanMode = "quick"
	}
	req.ScanMode = scanMode

	if req.Enabled {
		validator := previewdast.NewRunner(previewdast.Config{
			Enabled:           true,
			AllowLocalPreview: allowLocal,
		})
		if _, vErr := validator.ValidateTarget(previewdast.Request{
			TargetURL:           req.TargetURL,
			AllowedTargets:      req.AllowedTargets,
			WorkspaceAuthorized: req.Authorized,
		}); vErr != nil {
			writeJSONError(w, r, http.StatusBadRequest, vErr.Error(), vErr)
			return
		}
	}

	encoded, mErr := json.Marshal(req)
	if mErr != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed serializing DAST configuration", mErr)
		return
	}
	if sErr := c.paramStore.SetOrganizationParameter(
		r.Context(), wsID, "dast_preview_config", encoded,
		"ScanDrix authorized preview DAST target and origin allowlist",
	); sErr != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed persisting DAST configuration", sErr)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(req)
}

func envAllowLocalPreview() bool {
	return previewdast.AllowLocalPreviewFromEnv()
}

type reviewFeatureFlagsPayload struct {
	AgenticReview       bool `json:"agenticReview"`
	AgentcoreVerifier   bool `json:"agentcoreVerifier"`
	BehaviorLLM         bool `json:"behaviorLlm"`
	SupplyChainCooldown bool `json:"supplyChainCooldown"`
}

func (c *SecurityScanController) handleGetReviewFeatureFlags(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
		return
	}
	if c.paramStore == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "database unavailable", nil)
		return
	}
	envFlags := config.LoadExperimentalFlags()
	out := reviewFeatureFlagsPayload{
		AgenticReview:       envFlags.AgenticReview,
		AgentcoreVerifier:   envFlags.AgentcoreVerifier,
		BehaviorLLM:         envFlags.BehaviorLLM,
		SupplyChainCooldown: true,
	}
	param, gErr := c.paramStore.GetOrganizationParameter(r.Context(), wsID, "review_feature_flags")
	if gErr != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed reading review feature flags", gErr)
		return
	}
	if param != nil && len(param.ConfigValue) > 0 {
		var saved struct {
			AgenticReview       *bool `json:"agenticReview"`
			AgentcoreVerifier   *bool `json:"agentcoreVerifier"`
			BehaviorLLM         *bool `json:"behaviorLlm"`
			SupplyChainCooldown *bool `json:"supplyChainCooldown"`
		}
		if json.Unmarshal(param.ConfigValue, &saved) == nil {
			if saved.AgenticReview != nil {
				out.AgenticReview = *saved.AgenticReview
			}
			if saved.AgentcoreVerifier != nil {
				out.AgentcoreVerifier = *saved.AgentcoreVerifier
			}
			if saved.BehaviorLLM != nil {
				out.BehaviorLLM = *saved.BehaviorLLM
			}
			if saved.SupplyChainCooldown != nil {
				out.SupplyChainCooldown = *saved.SupplyChainCooldown
			}
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out)
}

func (c *SecurityScanController) handleSaveReviewFeatureFlags(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
		return
	}
	if c.paramStore == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "database unavailable", nil)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 16*1024)
	var req reviewFeatureFlagsPayload
	if decErr := json.NewDecoder(r.Body).Decode(&req); decErr != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid review feature flags payload", decErr)
		return
	}
	encoded, mErr := json.Marshal(req)
	if mErr != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed serializing review feature flags", mErr)
		return
	}
	if sErr := c.paramStore.SetOrganizationParameter(
		r.Context(), wsID, "review_feature_flags", encoded,
		"ScanDrix per-workspace PR review engine feature toggles",
	); sErr != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed persisting review feature flags", sErr)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(req)
}
