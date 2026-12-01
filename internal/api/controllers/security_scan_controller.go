package controllers

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	apiservices "github.com/scandrix/backend/internal/api/services"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/llm"
)

// SecurityScanController exposes Deep Scan execution and schedule endpoints (/security-scans).
type SecurityScanController struct {
	repo        *database.Repository
	scmResolver *apiservices.SCMContextResolver
	llmGateway  *llm.Gateway
}

// NewSecurityScanController constructs the Deep Scan controller.
func NewSecurityScanController(repo *database.Repository, scmResolver *apiservices.SCMContextResolver) *SecurityScanController {
	return &SecurityScanController{
		repo:        repo,
		scmResolver: scmResolver,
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

	created, err := c.repo.CreateSecurityScan(r.Context(), wsID, teamUUID, repoID, req.Mode, req.ModelID, req.MaxUsd, req.MaxTokens)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed starting security scan", err)
		return
	}

	scanID, _ := uuid.Parse(created.UUID)
	go apiservices.ExecuteDeepSecurityScan(
		context.WithoutCancel(r.Context()),
		c.repo, c.scmResolver, c.llmGateway,
		wsID, repoID, scanID, req.Mode, req.ModelID, req.MaxUsd, req.MaxTokens,
	)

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
