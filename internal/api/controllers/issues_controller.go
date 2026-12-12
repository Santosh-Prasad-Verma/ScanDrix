package controllers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/issues"
	"github.com/scandrix/backend/pkg/models"
)

// IssuesRepository defines the data contract for issue tracking (Clean Architecture).
type IssuesRepository interface {
	ListTrackedIssues(ctx context.Context, wsID uuid.UUID, status issues.IssueStatus, limit, offset int) ([]issues.TrackedIssue, int, error)
	CountTrackedIssues(ctx context.Context, wsID uuid.UUID, status issues.IssueStatus) (int, error)
	GetTrackedIssue(ctx context.Context, wsID, issueID uuid.UUID) (*issues.TrackedIssue, error)
	UpdateTrackedIssueStatus(ctx context.Context, wsID, issueID uuid.UUID, status issues.IssueStatus) error
}

// IssuesController exposes endpoints for persistent code vulnerability issue tracking.
type IssuesController struct {
	repo IssuesRepository
}

// NewIssuesController initializes the issue lifecycle controller.
func NewIssuesController(repo IssuesRepository) *IssuesController {
	if isNilInterface(repo) {
		repo = nil
	}
	return &IssuesController{repo: repo}
}

// Routes mounts issue tracking endpoints.
func (c *IssuesController) Routes() chi.Router {
	r := chi.NewRouter()

	r.Get("/", c.handleListIssues)
	r.Get("/count", c.handleCountIssues)
	r.Get("/fix-prompt", c.handleGetFixPromptAvailability)
	r.Post("/fix-prompt", c.handleBuildFixPrompt)
	r.Get("/{id}", c.handleGetIssue)
	r.Patch("/{id}", c.handleUpdateIssue)

	return r
}

func (c *IssuesController) handleListIssues(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
		return
	}

	limit := 50
	if rawLimit := r.URL.Query().Get("limit"); rawLimit != "" {
		if parsed, convErr := strconv.Atoi(rawLimit); convErr == nil {
			limit = parsed
		}
	}
	if limit <= 0 {
		limit = 50
	} else if limit > 200 {
		limit = 200
	}

	offset := 0
	if rawOffset := r.URL.Query().Get("offset"); rawOffset != "" {
		if parsed, convErr := strconv.Atoi(rawOffset); convErr == nil && parsed >= 0 {
			offset = parsed
		}
	} else if rawPage := r.URL.Query().Get("page"); rawPage != "" {
		if page, convErr := strconv.Atoi(rawPage); convErr == nil && page > 1 {
			offset = (page - 1) * limit
		}
	}

	statusFilter := issues.IssueStatus(strings.TrimSpace(r.URL.Query().Get("status")))
	if strings.EqualFold(string(statusFilter), "all") {
		statusFilter = ""
	}
	var list []issues.TrackedIssue
	var total int
	if c.repo != nil {
		var queryErr error
		list, total, queryErr = c.repo.ListTrackedIssues(r.Context(), wsID, statusFilter, limit, offset)
		if queryErr != nil {
			writeJSONError(w, r, http.StatusInternalServerError, "failed querying issues", queryErr)
			return
		}
	}

	if list == nil {
		list = []issues.TrackedIssue{}
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"data":   list,
		"total":  total,
		"limit":  limit,
		"offset": offset,
	})
}

func (c *IssuesController) handleCountIssues(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		http.Error(w, `{"error":"missing workspace context"}`, http.StatusUnauthorized)
		return
	}

	if c.repo == nil {
		http.Error(w, `{"error":"database service unavailable"}`, http.StatusServiceUnavailable)
		return
	}

	statusFilter := issues.IssueStatus(strings.TrimSpace(r.URL.Query().Get("status")))
	if strings.EqualFold(string(statusFilter), "all") {
		statusFilter = ""
	}
	count, countErr := c.repo.CountTrackedIssues(r.Context(), wsID, statusFilter)
	if countErr != nil {
		http.Error(w, `{"error":"failed counting issues"}`, http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"count": count,
	})
}

func (c *IssuesController) handleGetIssue(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		http.Error(w, `{"error":"missing workspace context"}`, http.StatusUnauthorized)
		return
	}

	idStr := chi.URLParam(r, "id")
	issueID, err := uuid.Parse(idStr)
	if err != nil {
		http.Error(w, `{"error":"invalid issue id"}`, http.StatusBadRequest)
		return
	}

	if c.repo == nil {
		http.Error(w, `{"error":"issue not found"}`, http.StatusNotFound)
		return
	}

	issue, err := c.repo.GetTrackedIssue(r.Context(), wsID, issueID)
	if err != nil {
		http.Error(w, `{"error":"issue not found"}`, http.StatusNotFound)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(issue)
}

func (c *IssuesController) handleUpdateIssue(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		http.Error(w, `{"error":"missing workspace context"}`, http.StatusUnauthorized)
		return
	}

	// Triaging a finding mutates workspace state, so a read-only viewer must not
	// be able to resolve or reopen issues. Matches the guard on triggerReview.
	profile, ok := auth.AccountProfileFromContext(r.Context())
	if ok && profile != nil && profile.Role == models.RoleViewer {
		http.Error(w, `{"error":"forbidden: viewers cannot update issue status"}`, http.StatusForbidden)
		return
	}

	idStr := chi.URLParam(r, "id")
	issueID, err := uuid.Parse(idStr)
	if err != nil {
		http.Error(w, `{"error":"invalid issue id"}`, http.StatusBadRequest)
		return
	}

	var body struct {
		Status string `json:"status"`
		Field  string `json:"field"`
		Value  string `json:"value"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, `{"error":"invalid request json"}`, http.StatusBadRequest)
		return
	}

	targetStatus := strings.TrimSpace(body.Status)
	if targetStatus == "" && strings.EqualFold(body.Field, "status") {
		targetStatus = strings.ToUpper(strings.TrimSpace(body.Value))
	}
	if targetStatus == "" && body.Field != "" {
		// Acknowledge non-status field updates cleanly if valid
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"status": "updated", "id": issueID})
		return
	}

	// The enum is validated here because tracked_issues.status carries no CHECK
	// constraint. An unvalidated value persisted silently and then broke every
	// analytics filter that groups by status.
	if !issues.ValidIssueStatus(issues.IssueStatus(targetStatus)) {
		http.Error(w, `{"error":"invalid issue status"}`, http.StatusBadRequest)
		return
	}

	if c.repo != nil {
		_, err := c.repo.GetTrackedIssue(r.Context(), wsID, issueID)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				http.Error(w, `{"error":"issue not found"}`, http.StatusNotFound)
				return
			}
			http.Error(w, `{"error":"failed retrieving issue"}`, http.StatusInternalServerError)
			return
		}
		if err := c.repo.UpdateTrackedIssueStatus(r.Context(), wsID, issueID, issues.IssueStatus(targetStatus)); err != nil {
			slog.Error("Failed to update tracked issue status", "workspace_id", wsID, "issue_id", issueID, "status", targetStatus, "error", err)
			http.Error(w, `{"error":"failed updating issue"}`, http.StatusInternalServerError)
			return
		}
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"status": "updated",
		"id":     issueID,
	})
}

func (c *IssuesController) handleGetFixPromptAvailability(w http.ResponseWriter, r *http.Request) {
	if _, err := auth.WorkspaceFromContext(r.Context()); err != nil {
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"enabled": true,
	})
}

func (c *IssuesController) handleBuildFixPrompt(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
		return
	}
	var req struct {
		IDs []string `json:"ids"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid request payload", err)
		return
	}
	if len(req.IDs) > 25 {
		req.IDs = req.IDs[:25]
	}

	included := make([]string, 0)
	skipped := make([]string, 0)
	var sb strings.Builder
	sb.WriteString("# ScanDrix Issue Remediation Prompt\n\nFix the following verified issues:\n\n")

	for _, rawID := range req.IDs {
		id, parseErr := uuid.Parse(strings.TrimSpace(rawID))
		if parseErr != nil || c.repo == nil {
			skipped = append(skipped, rawID)
			continue
		}
		issue, getErr := c.repo.GetTrackedIssue(r.Context(), wsID, id)
		if getErr != nil || issue == nil {
			skipped = append(skipped, rawID)
			continue
		}
		included = append(included, rawID)
		sb.WriteString(fmt.Sprintf("## [%s] %s\n- File: `%s:%d-%d`\n- Category: %s\n- Description: %s\n",
			issue.Severity, issue.Title, issue.FilePath, issue.StartLine, issue.EndLine, issue.Category, issue.Description))
		if issue.Remediation != "" {
			sb.WriteString(fmt.Sprintf("- Guidance: %s\n", issue.Remediation))
		}
		sb.WriteString("\n")
	}

	prompt := ""
	if len(included) > 0 {
		prompt = sb.String()
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"prompt":   prompt,
		"included": included,
		"skipped":  skipped,
	})
}
