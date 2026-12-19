package controllers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	apiservices "github.com/scandrix/backend/internal/api/services"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/enterprise/rbac"
	"github.com/scandrix/backend/internal/netguard"
	"github.com/scandrix/backend/internal/sandbox/contracts"
	"github.com/scandrix/backend/internal/sandbox/previewdast"
	"github.com/scandrix/backend/internal/scan"
	"github.com/scandrix/backend/internal/security/archreview"
	"github.com/scandrix/backend/internal/security/sbom"
	"github.com/scandrix/backend/internal/security/surface"
	"github.com/scandrix/backend/pkg/models"
)

type effectOracleStore interface {
	SaveVerification(ctx context.Context, v previewdast.OracleVerificationResult) (*previewdast.OracleVerificationResult, error)
	ListVerifications(ctx context.Context, wsID, repoID uuid.UUID, limit int) ([]previewdast.OracleVerificationResult, error)
	IsRepositoryAuthorized(ctx context.Context, wsID, repoID uuid.UUID) (bool, error)
	SetRepositoryAuthorization(ctx context.Context, wsID, repoID, ownerUserID uuid.UUID, authorized bool) error
}

type effectOracleRepoLookup interface {
	GetTrackedRepositoryByID(ctx context.Context, wsID, repositoryID uuid.UUID) (*models.TrackedRepository, error)
}

// SecurityV2Controller exposes ScanDrix Secure v2 endpoints across PR security architecture,
// blast radius, checkpoint scan resumption, Focus Mode, 5-lane attack surface map, isolated
// security learnings, CycloneDX/SPDX/VEX SBOMs, and Dual-VM Effect Oracle proofs under /security and /v1/security.
type SecurityV2Controller struct {
	repo             *database.Repository
	scmResolver      *apiservices.SCMContextResolver
	scanDispatcher   *apiservices.DeepScanDispatcher
	archStore        *archreview.Store
	surfaceStore     *surface.Store
	sbomStore        *sbom.Store
	oracleStore      effectOracleStore
	oracleRepos      effectOracleRepoLookup
	oobBroker        *previewdast.PublicOOBBroker
	publicOOBBaseURL string
	sandboxProv      contracts.ISandboxProvider
}

// WithScanDispatcher attaches the shared bounded DeepScanDispatcher for REST scan triggers.
func (c *SecurityV2Controller) WithScanDispatcher(d *apiservices.DeepScanDispatcher) *SecurityV2Controller {
	if c != nil {
		c.scanDispatcher = d
	}
	return c
}

// WithPublicOOBBaseURL configures the external HTTPS base URL for remote sandbox HTTP OOB verification callbacks.
func (c *SecurityV2Controller) WithPublicOOBBaseURL(raw string) *SecurityV2Controller {
	if c != nil {
		c.publicOOBBaseURL = strings.TrimRight(strings.TrimSpace(raw), "/")
	}
	return c
}

// WithOracleTestOverrides overrides oracle consent/repo lookup stores for unit tests.
func (c *SecurityV2Controller) WithOracleTestOverrides(store effectOracleStore, repos effectOracleRepoLookup, prov contracts.ISandboxProvider) *SecurityV2Controller {
	if c != nil {
		if store != nil {
			c.oracleStore = store
		}
		if repos != nil {
			c.oracleRepos = repos
		}
		if prov != nil {
			c.sandboxProv = prov
		}
	}
	return c
}

// NewSecurityV2Controller initializes the ScanDrix Secure v2 REST controller.
func NewSecurityV2Controller(
	repo *database.Repository,
	scmResolver *apiservices.SCMContextResolver,
	sandboxProv contracts.ISandboxProvider,
) *SecurityV2Controller {
	c := &SecurityV2Controller{
		repo:        repo,
		scmResolver: scmResolver,
		sandboxProv: sandboxProv,
	}
	var tokenStore previewdast.OOBTokenStore
	if repo != nil {
		c.oracleRepos = repo
		if repo.Client() != nil {
			dbc := repo.Client()
			c.archStore = archreview.NewStore(dbc)
			c.surfaceStore = surface.NewStore(dbc)
			c.sbomStore = sbom.NewStore(dbc)
			pgOracle := previewdast.NewEffectOracleStore(dbc)
			if pgOracle != nil {
				c.oracleStore = pgOracle
				tokenStore = pgOracle
			}
		}
	}
	c.oobBroker = previewdast.NewPublicOOBBroker(tokenStore)
	return c
}

// Routes mounts all ScanDrix Secure v2 endpoints guarded by 3-tier Security Read/Write/Admin RBAC.
func (c *SecurityV2Controller) Routes(pe *rbac.PolicyEngine) chi.Router {
	r := chi.NewRouter()
	wrap := func(action rbac.Action, fn http.HandlerFunc) http.Handler {
		if pe == nil {
			return fn
		}
		return rbac.RequirePolicy(pe, action, rbac.ResourceSecurity)(fn)
	}

	// Tier 1: Security Read (Viewer, Member, Admin, Owner)
	r.Method(http.MethodGet, "/arch-review", wrap(rbac.ActionRead, c.handleGetArchReview))
	r.Method(http.MethodGet, "/blast-radius", wrap(rbac.ActionRead, c.handleGetBlastRadius))
	r.Method(http.MethodGet, "/scans", wrap(rbac.ActionRead, c.handleListScans))
	r.Method(http.MethodGet, "/scans/{scanId}", wrap(rbac.ActionRead, c.handleGetScan))
	r.Method(http.MethodGet, "/findings", wrap(rbac.ActionRead, c.handleListFindings))
	r.Method(http.MethodGet, "/attack-surface", wrap(rbac.ActionRead, c.handleGetAttackSurface))
	r.Method(http.MethodGet, "/learnings", wrap(rbac.ActionRead, c.handleListLearnings))
	r.Method(http.MethodGet, "/sbom", wrap(rbac.ActionRead, c.handleGetSBOM))
	r.Method(http.MethodGet, "/advisories", wrap(rbac.ActionRead, c.handleListAdvisories))
	r.Method(http.MethodGet, "/effect-oracle", wrap(rbac.ActionRead, c.handleListEffectOracle))
	r.Method(http.MethodGet, "/effect-oracle/authorization", wrap(rbac.ActionRead, c.handleGetEffectOracleAuthorization))

	// Tier 2: Security Write (Member, Admin, Owner; Viewer 403 Forbidden)
	r.Method(http.MethodPost, "/scans", wrap(rbac.ActionUpdate, c.handleStartScan))
	r.Method(http.MethodPost, "/scans/{scanId}/continue", wrap(rbac.ActionUpdate, c.handleContinueScan))
	r.Method(http.MethodPatch, "/findings/{findingId}", wrap(rbac.ActionUpdate, c.handleUpdateFinding))
	r.Method(http.MethodPost, "/learnings", wrap(rbac.ActionUpdate, c.handleSaveLearning))
	r.Method(http.MethodPost, "/attack-surface/reconcile-push", wrap(rbac.ActionUpdate, c.handleReconcilePushDrift))
	r.Method(http.MethodPost, "/sbom/generate", wrap(rbac.ActionUpdate, c.handleGenerateSBOM))
	r.Method(http.MethodPatch, "/advisories/{advisoryId}/vex", wrap(rbac.ActionUpdate, c.handleUpdateVEX))

	// Tier 3: Security Admin (Admin, Owner; Viewer & Member 403 Forbidden)
	r.Method(http.MethodPost, "/scans/{scanId}/cancel", wrap(rbac.ActionManage, c.handleCancelScan))
	r.Method(http.MethodPost, "/effect-oracle/verify", wrap(rbac.ActionManage, c.handleRunEffectOracle))
	// Workspace Owner-only consent persistence for active exploit verification
	if pe == nil {
		r.Put("/effect-oracle/authorization", c.handleSetEffectOracleAuthorization)
	} else {
		r.Method(http.MethodPut, "/effect-oracle/authorization", rbac.RequirePolicy(pe, rbac.ActionManage, rbac.ResourceWorkspace)(http.HandlerFunc(c.handleSetEffectOracleAuthorization)))
	}

	return r
}

func (c *SecurityV2Controller) handleGetArchReview(w http.ResponseWriter, r *http.Request) {
	wsID, ok := requireWSContext(w, r)
	if !ok {
		return
	}
	repoNS := strings.TrimSpace(r.URL.Query().Get("repoNamespace"))
	prNum, _ := strconv.Atoi(strings.TrimSpace(r.URL.Query().Get("pullNumber")))
	headSHA := strings.TrimSpace(r.URL.Query().Get("headSha"))
	snapshotHash := strings.TrimSpace(r.URL.Query().Get("snapshotHash"))
	if repoNS == "" || prNum <= 0 {
		writeJSONError(w, r, http.StatusBadRequest, "repoNamespace and positive pullNumber are required", nil)
		return
	}
	if c.archStore == nil {
		writeSecJSON(w, http.StatusOK, map[string]any{"status": "unavailable", "reason": "archreview_store_unavailable"})
		return
	}
	rec, err := c.archStore.GetArchReview(r.Context(), wsID, repoNS, prNum, headSHA, snapshotHash)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed loading security arch review", err)
		return
	}
	if rec == nil {
		writeSecJSON(w, http.StatusOK, map[string]any{"status": "not_evaluated", "repoNamespace": repoNS, "pullNumber": prNum})
		return
	}
	writeSecJSON(w, http.StatusOK, rec)
}

func (c *SecurityV2Controller) handleGetBlastRadius(w http.ResponseWriter, r *http.Request) {
	wsID, ok := requireWSContext(w, r)
	if !ok {
		return
	}
	repoNS := strings.TrimSpace(r.URL.Query().Get("repoNamespace"))
	prNum, _ := strconv.Atoi(strings.TrimSpace(r.URL.Query().Get("pullNumber")))
	headSHA := strings.TrimSpace(r.URL.Query().Get("headSha"))
	snapshotHash := strings.TrimSpace(r.URL.Query().Get("snapshotHash"))
	if repoNS == "" || prNum <= 0 {
		writeJSONError(w, r, http.StatusBadRequest, "repoNamespace and positive pullNumber are required", nil)
		return
	}
	if c.archStore == nil {
		writeSecJSON(w, http.StatusOK, map[string]any{"status": "unavailable", "reason": "blast_radius_store_unavailable"})
		return
	}
	graph, err := c.archStore.GetBlastRadius(r.Context(), wsID, repoNS, prNum, headSHA, snapshotHash)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed loading blast radius graph", err)
		return
	}
	if graph == nil {
		writeSecJSON(w, http.StatusOK, map[string]any{"status": "not_evaluated", "repoNamespace": repoNS, "pullNumber": prNum, "nodes": []any{}, "edges": []any{}})
		return
	}
	writeSecJSON(w, http.StatusOK, graph)
}

func (c *SecurityV2Controller) handleListScans(w http.ResponseWriter, r *http.Request) {
	wsID, ok := requireWSContext(w, r)
	if !ok {
		return
	}
	if c.repo == nil {
		writeSecJSON(w, http.StatusOK, map[string]any{"scans": []any{}})
		return
	}
	limit := 20
	if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			limit = n
		}
	}
	items, err := c.repo.ListSecurityScans(r.Context(), wsID, limit)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed listing security scans", err)
		return
	}
	writeSecJSON(w, http.StatusOK, map[string]any{"scans": items})
}

func (c *SecurityV2Controller) handleGetScan(w http.ResponseWriter, r *http.Request) {
	wsID, ok := requireWSContext(w, r)
	if !ok {
		return
	}
	scanUUID, err := uuid.Parse(strings.TrimSpace(chi.URLParam(r, "scanId")))
	if err != nil || scanUUID == uuid.Nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid scanId UUID", err)
		return
	}
	if c.repo == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "database unavailable", nil)
		return
	}
	rec, gErr := c.repo.GetSecurityScan(r.Context(), wsID, scanUUID)
	if gErr != nil {
		writeJSONError(w, r, http.StatusNotFound, "security scan not found", gErr)
		return
	}
	writeSecJSON(w, http.StatusOK, rec)
}

func (c *SecurityV2Controller) handleStartScan(w http.ResponseWriter, r *http.Request) {
	wsID, ok := requireWSContext(w, r)
	if !ok {
		return
	}
	if c.repo == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "database unavailable", nil)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 32*1024)
	var req struct {
		RepositoryID string   `json:"repositoryId"`
		TeamID       string   `json:"teamId"`
		Mode         string   `json:"mode"`
		ModelID      *string  `json:"modelId"`
		MaxUsd       *float64 `json:"maxUsd"`
		MaxTokens    *int64   `json:"maxTokens"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid JSON body", err)
		return
	}
	repoUUID, err := uuid.Parse(strings.TrimSpace(req.RepositoryID))
	if err != nil || repoUUID == uuid.Nil {
		writeJSONError(w, r, http.StatusBadRequest, "valid repositoryId UUID is required", err)
		return
	}
	var teamUUID *uuid.UUID
	if strings.TrimSpace(req.TeamID) != "" {
		if tid, tErr := uuid.Parse(strings.TrimSpace(req.TeamID)); tErr == nil {
			teamUUID = &tid
		}
	}
	rec, cErr := c.repo.CreateSecurityScan(r.Context(), wsID, teamUUID, repoUUID, req.Mode, req.ModelID, req.MaxUsd, req.MaxTokens)
	if cErr != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed creating security scan", cErr)
		return
	}
	if c.scmResolver != nil {
		scanUUID, _ := uuid.Parse(rec.UUID)
		if c.scanDispatcher != nil {
			if sErr := c.scanDispatcher.Submit(wsID, repoUUID, scanUUID, rec.Mode, rec.ModelID, rec.Budget.MaxUsd, rec.Budget.MaxTokens); sErr != nil {
				msg := sErr.Error()
				_ = c.repo.UpdateSecurityScanResult(r.Context(), wsID, scanUUID, "failed", nil, nil, nil, 0, 0, 0, 0, &msg)
				writeJSONError(w, r, http.StatusServiceUnavailable, "deep scan execution queue busy", sErr)
				return
			}
		} else {
			_ = apiservices.EnqueueDeepSecurityScan(r.Context(), c.repo, c.scmResolver, nil, wsID, repoUUID, scanUUID, rec.Mode, rec.ModelID, rec.Budget.MaxUsd, rec.Budget.MaxTokens)
		}
	}
	writeSecJSON(w, http.StatusCreated, rec)
}

func (c *SecurityV2Controller) handleContinueScan(w http.ResponseWriter, r *http.Request) {
	wsID, ok := requireWSContext(w, r)
	if !ok {
		return
	}
	if c.repo == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "database unavailable", nil)
		return
	}
	parentUUID, err := uuid.Parse(strings.TrimSpace(chi.URLParam(r, "scanId")))
	if err != nil || parentUUID == uuid.Nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid scanId UUID", err)
		return
	}
	resumed, rErr := c.repo.CreateResumedSecurityScan(r.Context(), wsID, parentUUID)
	if rErr != nil {
		writeJSONError(w, r, http.StatusBadRequest, "unable to resume security scan", rErr)
		return
	}
	if c.scmResolver != nil {
		newScanUUID, _ := uuid.Parse(resumed.UUID)
		repoUUID, _ := uuid.Parse(resumed.Repository.ID)
		if c.scanDispatcher != nil {
			if sErr := c.scanDispatcher.Submit(wsID, repoUUID, newScanUUID, resumed.Mode, resumed.ModelID, resumed.Budget.MaxUsd, resumed.Budget.MaxTokens); sErr != nil {
				msg := sErr.Error()
				_ = c.repo.UpdateSecurityScanResult(r.Context(), wsID, newScanUUID, "failed", nil, nil, nil, 0, 0, 0, 0, &msg)
				writeJSONError(w, r, http.StatusServiceUnavailable, "deep scan execution queue busy", sErr)
				return
			}
		} else {
			_ = apiservices.EnqueueDeepSecurityScan(r.Context(), c.repo, c.scmResolver, nil, wsID, repoUUID, newScanUUID, resumed.Mode, resumed.ModelID, resumed.Budget.MaxUsd, resumed.Budget.MaxTokens)
		}
	}
	writeSecJSON(w, http.StatusCreated, resumed)
}

func (c *SecurityV2Controller) handleCancelScan(w http.ResponseWriter, r *http.Request) {
	wsID, ok := requireWSContext(w, r)
	if !ok {
		return
	}
	if c.repo == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "database unavailable", nil)
		return
	}
	scanUUID, err := uuid.Parse(strings.TrimSpace(chi.URLParam(r, "scanId")))
	if err != nil || scanUUID == uuid.Nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid scanId UUID", err)
		return
	}
	rec, cErr := c.repo.CancelSecurityScan(r.Context(), wsID, scanUUID)
	if cErr != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed cancelling scan", cErr)
		return
	}
	writeSecJSON(w, http.StatusOK, rec)
}

func (c *SecurityV2Controller) handleListFindings(w http.ResponseWriter, r *http.Request) {
	wsID, ok := requireWSContext(w, r)
	if !ok {
		return
	}
	if c.repo == nil {
		writeSecJSON(w, http.StatusOK, map[string]any{"findings": []any{}, "focusMode": false})
		return
	}
	var repoID *uuid.UUID
	if raw := strings.TrimSpace(r.URL.Query().Get("repositoryId")); raw != "" {
		parsed, err := uuid.Parse(raw)
		if err != nil {
			writeJSONError(w, r, http.StatusBadRequest, "invalid repositoryId UUID", err)
			return
		}
		repoID = &parsed
	}
	status := strings.TrimSpace(r.URL.Query().Get("status"))
	focusMode := strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("focus")), "true")
	limit := 200
	if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			limit = n
		}
	}
	findings, err := c.repo.ListSecurityFindings(r.Context(), wsID, repoID, status, focusMode, limit)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed listing security findings", err)
		return
	}
	writeSecJSON(w, http.StatusOK, map[string]any{
		"focusMode":          focusMode,
		"maxMediumSpillover": scan.MaxFocusModeMediumSpillover,
		"count":              len(findings),
		"findings":           findings,
	})
}

func (c *SecurityV2Controller) handleUpdateFinding(w http.ResponseWriter, r *http.Request) {
	wsID, ok := requireWSContext(w, r)
	if !ok {
		return
	}
	if c.repo == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "database unavailable", nil)
		return
	}
	findingUUID, err := uuid.Parse(strings.TrimSpace(chi.URLParam(r, "findingId")))
	if err != nil || findingUUID == uuid.Nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid findingId UUID", err)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 16*1024)
	var req struct {
		Status    string `json:"status"`
		VEXStatus string `json:"vexStatus"`
		Note      string `json:"note"`
	}
	if decErr := json.NewDecoder(r.Body).Decode(&req); decErr != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid JSON payload", decErr)
		return
	}
	updated, uErr := c.repo.UpdateSecurityFindingStatus(r.Context(), wsID, findingUUID, req.Status, req.VEXStatus, req.Note)
	if uErr != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed updating finding", uErr)
		return
	}
	writeSecJSON(w, http.StatusOK, updated)
}

func (c *SecurityV2Controller) handleGetAttackSurface(w http.ResponseWriter, r *http.Request) {
	wsID, ok := requireWSContext(w, r)
	if !ok {
		return
	}
	repoUUID, err := uuid.Parse(strings.TrimSpace(r.URL.Query().Get("repositoryId")))
	if err != nil || repoUUID == uuid.Nil {
		writeJSONError(w, r, http.StatusBadRequest, "valid repositoryId UUID required", err)
		return
	}
	if c.surfaceStore == nil {
		writeSecJSON(w, http.StatusOK, map[string]any{"nodes": []any{}, "edges": []any{}})
		return
	}
	nodes, edges, gErr := c.surfaceStore.GetGraph(r.Context(), wsID, repoUUID)
	if gErr != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed loading attack surface map", gErr)
		return
	}
	writeSecJSON(w, http.StatusOK, map[string]any{"repositoryId": repoUUID.String(), "nodes": nodes, "edges": edges})
}

func (c *SecurityV2Controller) handleReconcilePushDrift(w http.ResponseWriter, r *http.Request) {
	wsID, ok := requireWSContext(w, r)
	if !ok {
		return
	}
	if c.surfaceStore == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "surface store unavailable", nil)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 256*1024)
	var req struct {
		RepositoryID string            `json:"repositoryId"`
		Files        map[string]string `json:"files"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid JSON body", err)
		return
	}
	repoUUID, err := uuid.Parse(strings.TrimSpace(req.RepositoryID))
	if err != nil || repoUUID == uuid.Nil {
		writeJSONError(w, r, http.StatusBadRequest, "valid repositoryId UUID required", err)
		return
	}
	hashes := make(map[string]string, len(req.Files))
	for path, content := range req.Files {
		hashes[path] = scan.NormalizedASTHash(path, content)
	}
	triggers, reopened, rErr := c.surfaceStore.ReconcilePushDrift(r.Context(), wsID, repoUUID, hashes)
	if rErr != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed reconciling AST drift", rErr)
		return
	}
	writeSecJSON(w, http.StatusOK, map[string]any{
		"deltaTriggers":     triggers,
		"reopenedLearnings": reopened,
	})
}

func (c *SecurityV2Controller) handleListLearnings(w http.ResponseWriter, r *http.Request) {
	wsID, ok := requireWSContext(w, r)
	if !ok {
		return
	}
	repoUUID, err := uuid.Parse(strings.TrimSpace(r.URL.Query().Get("repositoryId")))
	if err != nil || repoUUID == uuid.Nil {
		writeJSONError(w, r, http.StatusBadRequest, "valid repositoryId UUID required", err)
		return
	}
	if c.surfaceStore == nil {
		writeSecJSON(w, http.StatusOK, map[string]any{"learnings": []any{}})
		return
	}
	items, lErr := c.surfaceStore.ListLearnings(r.Context(), wsID, repoUUID)
	if lErr != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed listing security learnings", lErr)
		return
	}
	writeSecJSON(w, http.StatusOK, map[string]any{"learnings": items})
}

func (c *SecurityV2Controller) handleSaveLearning(w http.ResponseWriter, r *http.Request) {
	wsID, ok := requireWSContext(w, r)
	if !ok {
		return
	}
	if c.surfaceStore == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "surface store unavailable", nil)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 32*1024)
	var req struct {
		RepositoryID       string `json:"repositoryId"`
		FindingFingerprint string `json:"findingFingerprint"`
		RuleID             string `json:"ruleId"`
		FilePath           string `json:"filePath"`
		ASTHash            string `json:"astHash"`
		SourceCode         string `json:"sourceCode"`
		Verdict            string `json:"verdict"`
		Rationale          string `json:"rationale"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid JSON payload", err)
		return
	}
	repoUUID, err := uuid.Parse(strings.TrimSpace(req.RepositoryID))
	if err != nil || repoUUID == uuid.Nil {
		writeJSONError(w, r, http.StatusBadRequest, "valid repositoryId UUID required", err)
		return
	}
	astHash := strings.TrimSpace(req.ASTHash)
	if astHash == "" && strings.TrimSpace(req.SourceCode) != "" {
		astHash = scan.NormalizedASTHash(req.FilePath, req.SourceCode)
	}
	actor := "workspace_member"
	if prof, ok := auth.AccountProfileFromContext(r.Context()); ok && prof != nil && prof.Email != "" {
		actor = prof.Email
	}
	saved, sErr := c.surfaceStore.SaveLearning(r.Context(), wsID, repoUUID, scan.SecurityLearning{
		FindingFingerprint: req.FindingFingerprint,
		RuleID:             req.RuleID,
		FilePath:           req.FilePath,
		ASTHash:            astHash,
		Verdict:            req.Verdict,
		Status:             "active",
		Rationale:          req.Rationale,
		Actor:              actor,
	})
	if sErr != nil {
		writeJSONError(w, r, http.StatusBadRequest, "failed saving security learning", sErr)
		return
	}
	writeSecJSON(w, http.StatusOK, saved)
}

func (c *SecurityV2Controller) handleGetSBOM(w http.ResponseWriter, r *http.Request) {
	wsID, ok := requireWSContext(w, r)
	if !ok {
		return
	}
	repoUUID, err := uuid.Parse(strings.TrimSpace(r.URL.Query().Get("repositoryId")))
	if err != nil || repoUUID == uuid.Nil {
		writeJSONError(w, r, http.StatusBadRequest, "valid repositoryId UUID required", err)
		return
	}
	if c.sbomStore == nil {
		writeSecJSON(w, http.StatusOK, map[string]any{"status": "unavailable", "reason": "sbom_store_unavailable"})
		return
	}
	format := sbom.SBOMFormat(strings.TrimSpace(r.URL.Query().Get("format")))
	snap, gErr := c.sbomStore.GetLatestSnapshot(r.Context(), wsID, repoUUID, format)
	if gErr != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed fetching SBOM snapshot", gErr)
		return
	}
	if snap == nil {
		writeSecJSON(w, http.StatusOK, map[string]any{"status": "not_generated", "repositoryId": repoUUID.String()})
		return
	}
	writeSecJSON(w, http.StatusOK, snap)
}

func (c *SecurityV2Controller) handleGenerateSBOM(w http.ResponseWriter, r *http.Request) {
	wsID, ok := requireWSContext(w, r)
	if !ok {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 512*1024)
	var req struct {
		RepositoryID   string            `json:"repositoryId"`
		RepoNamespace  string            `json:"repoNamespace"`
		CommitSHA      string            `json:"commitSha"`
		PullNumber     int               `json:"pullNumber"`
		Format         sbom.SBOMFormat   `json:"format"`
		HeadFiles      map[string]string `json:"headFiles"`
		BaseComponents []sbom.Component  `json:"baseComponents"`
		QueryOSV       bool              `json:"queryOsv"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid JSON payload", err)
		return
	}
	repoUUID, err := uuid.Parse(strings.TrimSpace(req.RepositoryID))
	if err != nil || repoUUID == uuid.Nil {
		writeJSONError(w, r, http.StatusBadRequest, "valid repositoryId UUID required", err)
		return
	}
	analysisFiles := make(map[string]string, len(req.HeadFiles))
	for p, content := range req.HeadFiles {
		analysisFiles[p] = content
	}
	if len(req.HeadFiles) == 0 && c.scmResolver != nil {
		if scmCtx, rErr := c.scmResolver.Resolve(r.Context(), wsID, repoUUID); rErr == nil && scmCtx != nil && scmCtx.Adapter != nil {
			if strings.TrimSpace(req.RepoNamespace) == "" {
				req.RepoNamespace = scmCtx.Descriptor.FullName
			}
			ref := strings.TrimSpace(req.CommitSHA)
			if ref == "" && scmCtx.Tracked != nil && strings.TrimSpace(scmCtx.Tracked.DefaultBranch) != "" {
				ref = strings.TrimSpace(scmCtx.Tracked.DefaultBranch)
			}
			if ref == "" {
				ref = "main"
			}
			if strings.TrimSpace(req.CommitSHA) == "" {
				req.CommitSHA = ref
			}
			if treeItems, tErr := scmCtx.Adapter.GetRepositoryTree(r.Context(), scmCtx.OrgData, scmCtx.Descriptor.FullName); tErr == nil && len(treeItems) > 0 {
				req.HeadFiles = apiservices.CollectManifestFilesForSBOM(r.Context(), scmCtx, ref, treeItems, nil)
				for p, content := range req.HeadFiles {
					analysisFiles[p] = content
				}
				if req.QueryOSV {
					var codePaths []string
					for _, it := range treeItems {
						if it == nil || it.Type == "tree" || it.Type == "dir" {
							continue
						}
						if apiservices.IsDeepScanCodeFile(it.Path) {
							codePaths = append(codePaths, it.Path)
							if len(codePaths) >= 40 {
								break
							}
						}
					}
					if len(codePaths) > 0 {
						if batch, fErr := scmCtx.Adapter.GetRepositoryContentBatch(r.Context(), scmCtx.OrgData, scmCtx.Descriptor, codePaths, ref); fErr == nil {
							for p, rf := range batch {
								if rf != nil && rf.Content != "" {
									analysisFiles[p] = rf.Content
								}
							}
						}
					}
				}
			}
		}
	}
	snap, gErr := sbom.GenerateSnapshot(r.Context(), sbom.GenerateInput{
		WorkspaceID:    wsID,
		RepositoryID:   repoUUID,
		RepoNamespace:  req.RepoNamespace,
		PullNumber:     req.PullNumber,
		CommitSHA:      req.CommitSHA,
		Format:         req.Format,
		HeadFiles:      req.HeadFiles,
		BaseComponents: req.BaseComponents,
	})
	if gErr != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed generating signed SBOM", gErr)
		return
	}
	var advisories []sbom.DependencyAdvisory
	var advWarn string
	if req.QueryOSV && len(snap.Components) > 0 {
		advisories, advWarn, _ = sbom.AnalyzeDependencies(r.Context(), wsID, repoUUID, snap, analysisFiles, nil)
		// Re-build signed document embedding resolved advisories/VEX
		snap.AdvisoriesEmbedUpdate(advisories)
	}
	if c.sbomStore != nil {
		if saved, sErr := c.sbomStore.SaveSnapshot(r.Context(), *snap); sErr == nil && saved != nil {
			snap = saved
		}
		if len(advisories) > 0 {
			_ = c.sbomStore.UpsertAdvisories(r.Context(), advisories)
		}
	}
	writeSecJSON(w, http.StatusCreated, map[string]any{
		"snapshot":        snap,
		"advisories":      advisories,
		"advisoryWarning": advWarn,
		"bumpPrProposals": sbom.BuildBumpPRPlans(advisories),
	})
}

func (c *SecurityV2Controller) handleListAdvisories(w http.ResponseWriter, r *http.Request) {
	wsID, ok := requireWSContext(w, r)
	if !ok {
		return
	}
	repoUUID, err := uuid.Parse(strings.TrimSpace(r.URL.Query().Get("repositoryId")))
	if err != nil || repoUUID == uuid.Nil {
		writeJSONError(w, r, http.StatusBadRequest, "valid repositoryId UUID required", err)
		return
	}
	if c.sbomStore == nil {
		writeSecJSON(w, http.StatusOK, map[string]any{"advisories": []any{}, "bumpPrProposals": []any{}})
		return
	}
	items, aErr := c.sbomStore.ListAdvisories(r.Context(), wsID, repoUUID)
	if aErr != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed listing dependency advisories", aErr)
		return
	}
	writeSecJSON(w, http.StatusOK, map[string]any{
		"advisories":      items,
		"bumpPrProposals": sbom.BuildBumpPRPlans(items),
	})
}

func (c *SecurityV2Controller) handleUpdateVEX(w http.ResponseWriter, r *http.Request) {
	wsID, ok := requireWSContext(w, r)
	if !ok {
		return
	}
	if c.sbomStore == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "sbom store unavailable", nil)
		return
	}
	advUUID, err := uuid.Parse(strings.TrimSpace(chi.URLParam(r, "advisoryId")))
	if err != nil || advUUID == uuid.Nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid advisoryId UUID", err)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 16*1024)
	var req struct {
		VEXStatus     string `json:"vexStatus"`
		Justification string `json:"justification"`
	}
	if decErr := json.NewDecoder(r.Body).Decode(&req); decErr != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid JSON payload", decErr)
		return
	}
	updated, uErr := c.sbomStore.UpdateVEX(r.Context(), wsID, advUUID, req.VEXStatus, req.Justification)
	if uErr != nil {
		writeJSONError(w, r, http.StatusBadRequest, "failed updating VEX assessment", uErr)
		return
	}
	writeSecJSON(w, http.StatusOK, updated)
}

func (c *SecurityV2Controller) handleListEffectOracle(w http.ResponseWriter, r *http.Request) {
	wsID, ok := requireWSContext(w, r)
	if !ok {
		return
	}
	repoUUID, err := uuid.Parse(strings.TrimSpace(r.URL.Query().Get("repositoryId")))
	if err != nil || repoUUID == uuid.Nil {
		writeJSONError(w, r, http.StatusBadRequest, "valid repositoryId UUID required", err)
		return
	}
	if c.oracleStore == nil {
		writeSecJSON(w, http.StatusOK, map[string]any{"verifications": []any{}})
		return
	}
	items, oErr := c.oracleStore.ListVerifications(r.Context(), wsID, repoUUID, 25)
	if oErr != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed listing effect oracle verifications", oErr)
		return
	}
	writeSecJSON(w, http.StatusOK, map[string]any{"verifications": items})
}

func (c *SecurityV2Controller) handleGetEffectOracleAuthorization(w http.ResponseWriter, r *http.Request) {
	wsID, ok := requireWSContext(w, r)
	if !ok {
		return
	}
	repoUUID, err := uuid.Parse(strings.TrimSpace(r.URL.Query().Get("repositoryId")))
	if err != nil || repoUUID == uuid.Nil {
		writeJSONError(w, r, http.StatusBadRequest, "valid repositoryId UUID required", err)
		return
	}
	if c.oracleStore == nil {
		writeSecJSON(w, http.StatusOK, map[string]any{"repositoryId": repoUUID, "authorized": false})
		return
	}
	authorized, aErr := c.oracleStore.IsRepositoryAuthorized(r.Context(), wsID, repoUUID)
	if aErr != nil {
		if errors.Is(aErr, pgx.ErrNoRows) {
			writeJSONError(w, r, http.StatusNotFound, "tracked repository not found in workspace", aErr)
			return
		}
		writeJSONError(w, r, http.StatusInternalServerError, "failed reading effect oracle authorization", aErr)
		return
	}
	writeSecJSON(w, http.StatusOK, map[string]any{"repositoryId": repoUUID, "authorized": authorized})
}

func (c *SecurityV2Controller) handleSetEffectOracleAuthorization(w http.ResponseWriter, r *http.Request) {
	wsID, ok := requireWSContext(w, r)
	if !ok {
		return
	}
	acc, okAcc := auth.AccountProfileFromContext(r.Context())
	if !okAcc || acc == nil || acc.ID == uuid.Nil {
		writeJSONError(w, r, http.StatusUnauthorized, "authenticated user required", nil)
		return
	}
	if acc.Role != models.RoleOwner {
		writeJSONError(w, r, http.StatusForbidden, "only workspace Owners may authorize or revoke Effect Oracle exploitation", nil)
		return
	}
	if c.oracleStore == nil || c.oracleRepos == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "effect oracle authorization store unavailable", nil)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 8*1024)
	var req struct {
		RepositoryID string `json:"repositoryId"`
		Authorized   bool   `json:"authorized"`
	}
	if decErr := json.NewDecoder(r.Body).Decode(&req); decErr != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid JSON payload", decErr)
		return
	}
	repoUUID, pErr := uuid.Parse(strings.TrimSpace(req.RepositoryID))
	if pErr != nil || repoUUID == uuid.Nil {
		writeJSONError(w, r, http.StatusBadRequest, "valid repositoryId UUID required", pErr)
		return
	}
	if _, rErr := c.oracleRepos.GetTrackedRepositoryByID(r.Context(), wsID, repoUUID); rErr != nil {
		if errors.Is(rErr, pgx.ErrNoRows) {
			writeJSONError(w, r, http.StatusNotFound, "tracked repository not found in workspace", rErr)
			return
		}
		writeJSONError(w, r, http.StatusInternalServerError, "failed verifying tracked repository", rErr)
		return
	}
	if uErr := c.oracleStore.SetRepositoryAuthorization(r.Context(), wsID, repoUUID, acc.ID, req.Authorized); uErr != nil {
		if errors.Is(uErr, pgx.ErrNoRows) {
			writeJSONError(w, r, http.StatusNotFound, "tracked repository not found in workspace", uErr)
			return
		}
		writeJSONError(w, r, http.StatusInternalServerError, "failed persisting effect oracle authorization", uErr)
		return
	}
	writeSecJSON(w, http.StatusOK, map[string]any{
		"repositoryId": repoUUID,
		"authorized":   req.Authorized,
	})
}

// HandlePublicOOBCallback receives remote HTTP OOB callbacks on `/public/oob/{token}` scoped strictly to active tokens.
func (c *SecurityV2Controller) HandlePublicOOBCallback(w http.ResponseWriter, r *http.Request) {
	if c == nil || c.oobBroker == nil {
		http.NotFound(w, r)
		return
	}
	token := strings.TrimSpace(chi.URLParam(r, "token"))
	if !c.oobBroker.RecordHit(r.Context(), token) {
		http.NotFound(w, r)
		return
	}
	w.WriteHeader(http.StatusOK)
}

func (c *SecurityV2Controller) handleRunEffectOracle(w http.ResponseWriter, r *http.Request) {
	wsID, ok := requireWSContext(w, r)
	if !ok {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 32*1024)
	var req struct {
		RepositoryID       string                 `json:"repositoryId"`
		ScanID             *uuid.UUID             `json:"scanId"`
		FindingFingerprint string                 `json:"findingFingerprint"`
		OracleKind         previewdast.OracleKind `json:"oracleKind"`
		CloneURL           string                 `json:"cloneUrl"`
		Branch             string                 `json:"branch"`
		TargetStartCmd     string                 `json:"targetStartCmd"`
		ExploitCmd         string                 `json:"exploitCmd"`
		AssertionKey       string                 `json:"assertionKey"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid JSON payload", err)
		return
	}
	repoUUID, err := uuid.Parse(strings.TrimSpace(req.RepositoryID))
	if err != nil || repoUUID == uuid.Nil {
		writeJSONError(w, r, http.StatusBadRequest, "valid repositoryId UUID required", err)
		return
	}
	if strings.TrimSpace(req.FindingFingerprint) == "" {
		writeJSONError(w, r, http.StatusBadRequest, "findingFingerprint is required", nil)
		return
	}
	// Security (SEC-006): NEVER accept arbitrary cloneUrl from caller; derive strictly from tracked repository.
	if strings.TrimSpace(req.CloneURL) != "" {
		writeJSONError(w, r, http.StatusBadRequest, "cloneUrl cannot be specified by client; repository is resolved from workspace configuration", nil)
		return
	}
	if err := contracts.ValidateGitRef(req.Branch); err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid git branch reference", err)
		return
	}
	if err := validateOracleCommandInput(req.TargetStartCmd); err != nil {
		writeJSONError(w, r, http.StatusBadRequest, err.Error(), err)
		return
	}
	if err := validateOracleCommandInput(req.ExploitCmd); err != nil {
		writeJSONError(w, r, http.StatusBadRequest, err.Error(), err)
		return
	}

	// Security (SEC-006): Fail closed unless a Workspace Owner persisted consent for this repository in PostgreSQL.
	if c.oracleStore == nil || c.oracleRepos == nil {
		writeJSONError(w, r, http.StatusForbidden, "workspace explicit Owner authorization in database is required for Dual-VM Effect Oracle", nil)
		return
	}
	authorized, authErr := c.oracleStore.IsRepositoryAuthorized(r.Context(), wsID, repoUUID)
	if authErr != nil {
		if errors.Is(authErr, pgx.ErrNoRows) {
			writeJSONError(w, r, http.StatusNotFound, "tracked repository not found in workspace", authErr)
			return
		}
		writeJSONError(w, r, http.StatusForbidden, "workspace explicit Owner authorization required for Dual-VM Effect Oracle", authErr)
		return
	}
	if !authorized {
		writeJSONError(w, r, http.StatusForbidden, "workspace explicit Owner authorization required for Dual-VM Effect Oracle", previewdast.ErrAuthorizationMissing)
		return
	}

	tracked, tErr := c.oracleRepos.GetTrackedRepositoryByID(r.Context(), wsID, repoUUID)
	if tErr != nil || tracked == nil {
		if errors.Is(tErr, pgx.ErrNoRows) {
			writeJSONError(w, r, http.StatusNotFound, "tracked repository not found in workspace", tErr)
			return
		}
		writeJSONError(w, r, http.StatusBadRequest, "failed resolving workspace repository", tErr)
		return
	}
	if !tracked.IsActive {
		writeJSONError(w, r, http.StatusForbidden, "repository is not active in workspace", nil)
		return
	}
	trustedCloneURL, urlErr := buildTrustedRepoCloneURL(tracked)
	if urlErr != nil {
		writeJSONError(w, r, http.StatusBadRequest, urlErr.Error(), urlErr)
		return
	}
	if err := contracts.ValidateCloneURL(trustedCloneURL, false); err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "derived clone URL failed safety check", err)
		return
	}
	if _, err := netguard.Validate(trustedCloneURL, netguard.StrictExternalOptions); err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "derived clone URL rejected by SSRF policy", err)
		return
	}

	branch := strings.TrimSpace(req.Branch)
	if branch == "" {
		branch = strings.TrimSpace(tracked.DefaultBranch)
	}
	if err := contracts.ValidateGitRef(branch); err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "tracked default branch failed validation", err)
		return
	}

	kind := req.OracleKind
	if kind == "" {
		kind = previewdast.OracleHTTPOOB
	}
	oracleEnv := map[string]string{}
	var verifier previewdast.EffectVerifier
	if kind == previewdast.OracleHTTPOOB {
		switch {
		case c.publicOOBBaseURL != "" && c.oobBroker != nil:
			pubV, iErr := c.oobBroker.Issue(r.Context(), c.publicOOBBaseURL, wsID, repoUUID, req.AssertionKey, 5*time.Minute)
			if iErr != nil {
				writeJSONError(w, r, http.StatusInternalServerError, "failed initializing public HTTP OOB collector", iErr)
				return
			}
			verifier = previewdast.SelectVerifier(kind, pubV)
			oracleEnv["SCANDRIX_OOB_CALLBACK_URL"] = pubV.CallbackURL
		case previewdast.ProviderSupportsLoopback(c.sandboxProv):
			rec, oobErr := previewdast.StartHTTPOOBReceiver()
			if oobErr != nil {
				writeJSONError(w, r, http.StatusInternalServerError, "failed starting loopback HTTP OOB collector", oobErr)
				return
			}
			defer rec.Close()
			verifier = previewdast.SelectVerifier(kind, rec)
			oracleEnv["SCANDRIX_OOB_CALLBACK_URL"] = strings.TrimRight(rec.BaseURL, "/") + "/oob/" + strings.TrimSpace(req.AssertionKey)
		default:
			reason := "remote_sandbox_oob_collector_unconfigured"
			if c.sandboxProv == nil || !c.sandboxProv.IsAvailable() {
				reason = "dual_vm_sandbox_provider_unavailable"
			}
			unavail := &previewdast.OracleVerificationResult{
				ID:                 uuid.New(),
				WorkspaceID:        wsID,
				RepositoryID:       repoUUID,
				ScanID:             req.ScanID,
				FindingFingerprint: strings.TrimSpace(req.FindingFingerprint),
				OracleKind:         kind,
				Status:             "unavailable",
				Reason:             reason,
				EffectEvidence:     map[string]any{},
				VerifiedAt:         time.Now().UTC(),
			}
			if saved, sErr := c.oracleStore.SaveVerification(r.Context(), *unavail); sErr == nil && saved != nil {
				unavail = saved
			}
			writeSecJSON(w, http.StatusOK, unavail)
			return
		}
	} else {
		verifier = previewdast.SelectVerifier(kind, nil)
	}

	oracleRunner := previewdast.NewDualVMOracleRunner(c.sandboxProv, c.sandboxProv, verifier)
	res, vErr := oracleRunner.Verify(r.Context(), previewdast.OracleRequest{
		WorkspaceID:         wsID,
		RepositoryID:        repoUUID,
		ScanID:              req.ScanID,
		FindingFingerprint:  req.FindingFingerprint,
		OracleKind:          kind,
		CloneURL:            trustedCloneURL,
		Branch:              branch,
		TargetStartCmd:      req.TargetStartCmd,
		ExploitCmd:          req.ExploitCmd,
		AssertionKey:        req.AssertionKey,
		WorkspaceAuthorized: true, // Strictly backed by DB owner consent verified above.
		Env:                 oracleEnv,
	})
	if errors.Is(vErr, previewdast.ErrAuthorizationMissing) {
		writeJSONError(w, r, http.StatusForbidden, "workspace explicit Owner authorization required for Dual-VM Effect Oracle", vErr)
		return
	}
	if res != nil {
		if saved, sErr := c.oracleStore.SaveVerification(r.Context(), *res); sErr == nil && saved != nil {
			res = saved
		}
	}
	writeSecJSON(w, http.StatusOK, res)
}

func validateOracleCommandInput(cmd string) error {
	if len(cmd) > 4096 {
		return errors.New("command exceeds maximum 4096 byte length")
	}
	if strings.ContainsRune(cmd, '\x00') {
		return errors.New("command contains prohibited null byte")
	}
	return nil
}

func buildTrustedRepoCloneURL(tracked *models.TrackedRepository) (string, error) {
	if tracked == nil {
		return "", errors.New("tracked repository is nil")
	}
	ns := strings.Trim(strings.TrimSpace(tracked.NamespacePath), "/")
	if ns == "" || strings.Contains(ns, "..") || strings.ContainsAny(ns, " \t\r\n\x00?#@") || strings.HasPrefix(ns, "-") {
		return "", fmt.Errorf("tracked repository namespace %q is invalid", tracked.NamespacePath)
	}
	switch models.SCMProvider(strings.ToLower(strings.TrimSpace(string(tracked.Provider)))) {
	case models.ProviderGitHub, "":
		return fmt.Sprintf("https://github.com/%s.git", ns), nil
	case models.ProviderGitLab:
		return fmt.Sprintf("https://gitlab.com/%s.git", ns), nil
	case models.ProviderBitbucket:
		return fmt.Sprintf("https://bitbucket.org/%s.git", ns), nil
	case models.ProviderForgejo:
		base := strings.TrimRight(strings.TrimSpace(os.Getenv("FORGEJO_BASE_URL")), "/")
		if base == "" {
			base = "https://codeberg.org"
		}
		return fmt.Sprintf("%s/%s.git", base, ns), nil
	case models.ProviderAzure:
		parts := strings.Split(ns, "/")
		if len(parts) == 3 {
			return fmt.Sprintf("https://dev.azure.com/%s/%s/_git/%s", parts[0], parts[1], parts[2]), nil
		}
		if len(parts) == 2 {
			return fmt.Sprintf("https://dev.azure.com/%s/%s/_git/%s", parts[0], parts[0], parts[1]), nil
		}
		return "", fmt.Errorf("unsupported azure devops namespace %q", tracked.NamespacePath)
	default:
		return "", fmt.Errorf("unsupported repository provider %q for effect oracle", tracked.Provider)
	}
}

func requireWSContext(w http.ResponseWriter, r *http.Request) (uuid.UUID, bool) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil || wsID == uuid.Nil {
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
		return uuid.Nil, false
	}
	return wsID, true
}

func writeSecJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}
