package controllers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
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

	p := ParsePagination(r, PaginationOptions{DefaultLimit: 50, MaxLimit: 200})
	limit := p.Limit
	offset := p.Offset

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
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
		return
	}

	if c.repo == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "database service unavailable", nil)
		return
	}

	statusFilter := issues.IssueStatus(strings.TrimSpace(r.URL.Query().Get("status")))
	if strings.EqualFold(string(statusFilter), "all") {
		statusFilter = ""
	}
	count, countErr := c.repo.CountTrackedIssues(r.Context(), wsID, statusFilter)
	if countErr != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed counting issues", nil)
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
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
		return
	}

	idStr := chi.URLParam(r, "id")
	issueID, err := uuid.Parse(idStr)
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid issue id", nil)
		return
	}

	if c.repo == nil {
		writeJSONError(w, r, http.StatusNotFound, "issue not found", nil)
		return
	}

	issue, err := c.repo.GetTrackedIssue(r.Context(), wsID, issueID)
	if err != nil {
		writeJSONError(w, r, http.StatusNotFound, "issue not found", nil)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(issue)
}

func (c *IssuesController) handleUpdateIssue(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
		return
	}

	// Triaging a finding mutates workspace state, so a read-only viewer must not
	// be able to resolve or reopen issues. Matches the guard on triggerReview.
	profile, ok := auth.AccountProfileFromContext(r.Context())
	if ok && profile != nil && profile.Role == models.RoleViewer {
		writeJSONError(w, r, http.StatusForbidden, "forbidden: viewers cannot update issue status", nil)
		return
	}

	idStr := chi.URLParam(r, "id")
	issueID, err := uuid.Parse(idStr)
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid issue id", nil)
		return
	}

	var body struct {
		Status string `json:"status"`
		Field  string `json:"field"`
		Value  string `json:"value"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid request json", nil)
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
		writeJSONError(w, r, http.StatusBadRequest, "invalid issue status", nil)
		return
	}

	if c.repo != nil {
		_, err := c.repo.GetTrackedIssue(r.Context(), wsID, issueID)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				writeJSONError(w, r, http.StatusNotFound, "issue not found", nil)
				return
			}
			writeJSONError(w, r, http.StatusInternalServerError, "failed retrieving issue", nil)
			return
		}
		if err := c.repo.UpdateTrackedIssueStatus(r.Context(), wsID, issueID, issues.IssueStatus(targetStatus)); err != nil {
			slog.Error("Failed to update tracked issue status", "workspace_id", wsID, "issue_id", issueID, "status", targetStatus, "error", err)
			writeJSONError(w, r, http.StatusInternalServerError, "failed updating issue", nil)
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
