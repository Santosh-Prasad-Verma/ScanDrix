// ═══════════════════════════════════════════════════════════════
// ScanDrix AI - Enterprise Multi-Agent Code Review Platform
// Copyright (c) 2026 ScanDrix Authors. All rights reserved.
// Licensed under the GNU Affero General Public License v3.0 (AGPL-3.0).
// Domain: scandrix.dev
// ═══════════════════════════════════════════════════════════════

package controllers

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/pkg/models"
)

// PMWebhookStore abstracts PostgreSQL operations for PM webhooks.
type PMWebhookStore interface {
	ResolveFindingByTicketKey(ctx context.Context, wsID uuid.UUID, platform, ticketKey, targetStatus, dismissalReason string) (int, error)
	GetWorkspacePMWebhookConfig(ctx context.Context, wsID uuid.UUID, platform string) (configured bool, webhookSecret string, err error)
	InsertOutboxEvent(ctx context.Context, event *models.OutboxRecord) error
}

// PMWebhooksController processes inbound lifecycle events from Jira and Linear,
// automatically synchronizing vulnerability finding resolution states.
type PMWebhooksController struct {
	repo         *database.Repository
	store        PMWebhookStore
	jiraSecret   string
	linearSecret string
}

// NewPMWebhooksController creates a new project management webhook controller.
func NewPMWebhooksController(
	repo *database.Repository,
	jiraSecret, linearSecret string,
) *PMWebhooksController {
	var store PMWebhookStore
	if repo != nil && repo.Client() != nil {
		store = repo
	}
	return &PMWebhooksController{
		repo:         repo,
		store:        store,
		jiraSecret:   jiraSecret,
		linearSecret: linearSecret,
	}
}

// WithStore overrides the backing store for unit tests.
func (c *PMWebhooksController) WithStore(s PMWebhookStore) *PMWebhooksController {
	c.store = s
	return c
}

// RegisterRoutes binds Jira and Linear webhook endpoints onto a Chi router.
func (c *PMWebhooksController) RegisterRoutes(r chi.Router) {
	r.Post("/jira", c.HandleJiraWebhook)
	r.Post("/jira/webhook", c.HandleJiraWebhook)
	r.Post("/{workspaceId}/jira", c.HandleJiraWebhook)
	r.Post("/{workspaceId}/jira/webhook", c.HandleJiraWebhook)
	r.Post("/linear", c.HandleLinearWebhook)
	r.Post("/linear/webhook", c.HandleLinearWebhook)
	r.Post("/{workspaceId}/linear", c.HandleLinearWebhook)
	r.Post("/{workspaceId}/linear/webhook", c.HandleLinearWebhook)
}

// resolvePMWebhookWorkspaceID reads only the explicit path param {workspaceId}.
// Security (SEC-005): Header-based X-ScanDrix-Workspace-Id overrides are rejected fail-closed.
func resolvePMWebhookWorkspaceID(r *http.Request) (wsID uuid.UUID, rejectReason string) {
	if strings.TrimSpace(r.Header.Get("X-ScanDrix-Workspace-Id")) != "" {
		return uuid.Nil, "X-ScanDrix-Workspace-Id header is not trusted; use a bound /{workspaceId} webhook URL"
	}
	raw := strings.TrimSpace(chi.URLParam(r, "workspaceId"))
	if raw == "" {
		return uuid.Nil, ""
	}
	parsed, err := uuid.Parse(raw)
	if err != nil || parsed == uuid.Nil {
		return uuid.Nil, "invalid workspaceId path parameter"
	}
	return parsed, ""
}

func verifyJiraToken(r *http.Request, expected string) bool {
	if expected == "" {
		return false
	}
	expectedHash := sha256.Sum256([]byte(expected))
	if headerSec := r.Header.Get("X-Atlassian-Webhook-Identifier"); headerSec != "" {
		gotHash := sha256.Sum256([]byte(headerSec))
		if subtle.ConstantTimeCompare(gotHash[:], expectedHash[:]) == 1 {
			return true
		}
	}
	if authHeader := r.Header.Get("Authorization"); strings.HasPrefix(authHeader, "Bearer ") {
		token := strings.TrimPrefix(authHeader, "Bearer ")
		gotHash := sha256.Sum256([]byte(token))
		if subtle.ConstantTimeCompare(gotHash[:], expectedHash[:]) == 1 {
			return true
		}
	}
	return false
}

func verifyLinearHMAC(r *http.Request, rawBody []byte, expected string) bool {
	if expected == "" {
		return false
	}
	sigHeader := r.Header.Get("Linear-Signature")
	if sigHeader == "" {
		return false
	}
	mac := hmac.New(sha256.New, []byte(expected))
	mac.Write(rawBody)
	expectedMAC := hex.EncodeToString(mac.Sum(nil))
	return subtle.ConstantTimeCompare([]byte(sigHeader), []byte(expectedMAC)) == 1
}

// authorizePMWebhook validates workspace scope + per-workspace/global secret and returns the scoped wsID and effective store.
func (c *PMWebhooksController) authorizePMWebhook(
	w http.ResponseWriter,
	r *http.Request,
	platform string,
	globalSecret string,
	rawBody []byte,
	verifyFn func(secret string) bool,
) (uuid.UUID, bool) {
	wsID, rejectMsg := resolvePMWebhookWorkspaceID(r)
	if rejectMsg != "" {
		http.Error(w, rejectMsg, http.StatusBadRequest)
		return uuid.Nil, false
	}

	// Enforce per-workspace secret and active PM integration on /{workspaceId}/* routes (SEC-005).
	// Never fall back to the shared globalSecret when a workspace is addressed explicitly.
	if wsID != uuid.Nil {
		if c.store == nil {
			http.Error(w, "per-workspace webhook verification store unavailable", http.StatusServiceUnavailable)
			return uuid.Nil, false
		}
		configured, wsSecret, err := c.store.GetWorkspacePMWebhookConfig(r.Context(), wsID, platform)
		if err != nil {
			slog.Error("PM webhook config lookup failed", "workspace_id", wsID, "platform", platform, "error", err)
			http.Error(w, "webhook authorization check failed", http.StatusInternalServerError)
			return uuid.Nil, false
		}
		if !configured {
			http.Error(w, "PM integration is not active for this workspace", http.StatusForbidden)
			return uuid.Nil, false
		}
		if strings.TrimSpace(wsSecret) == "" {
			http.Error(w, "per-workspace webhook secret is not configured for this workspace", http.StatusForbidden)
			return uuid.Nil, false
		}
		if !verifyFn(wsSecret) {
			http.Error(w, "unauthorized webhook secret", http.StatusUnauthorized)
			return uuid.Nil, false
		}
		return wsID, true
	}

	if !verifyFn(globalSecret) {
		http.Error(w, "unauthorized webhook secret", http.StatusUnauthorized)
		return uuid.Nil, false
	}
	return wsID, true
}

// JiraWebhookPayload models Jira's issue_updated webhook payload.
type JiraWebhookPayload struct {
	WebhookEvent string `json:"webhookEvent"`
	Issue        struct {
		ID     string `json:"id"`
		Key    string `json:"key"`
		Fields struct {
			Summary string `json:"summary"`
			Status  struct {
				Name           string `json:"name"`
				StatusCategory struct {
					ID   int    `json:"id"`
					Key  string `json:"key"` // "done", "new", "indeterminate"
					Name string `json:"name"`
				} `json:"statusCategory"`
			} `json:"status"`
			Resolution *struct {
				ID          string `json:"id"`
				Name        string `json:"name"`
				Description string `json:"description"`
			} `json:"resolution"`
		} `json:"fields"`
	} `json:"issue"`
}

// LinearWebhookPayload models Linear's issue status change webhook payload.
type LinearWebhookPayload struct {
	Action string `json:"action"` // "create", "update", "remove"
	Type   string `json:"type"`   // "Issue"
	Data   struct {
		ID         string  `json:"id"`
		Identifier string  `json:"identifier"` // e.g. "ENG-42"
		Number     float64 `json:"number"`
		Title      string  `json:"title"`
		State      struct {
			ID   string `json:"id"`
			Name string `json:"name"` // "Done", "Canceled", "In Progress"
			Type string `json:"type"` // "completed", "canceled", "started", "unstarted", "backlog"
		} `json:"state"`
	} `json:"data"`
}

// HandleJiraWebhook processes Jira status change webhooks and marks corresponding findings resolved.
func (c *PMWebhooksController) HandleJiraWebhook(w http.ResponseWriter, r *http.Request) {
	rawBody, err := ReadPayload(w, r)
	if err != nil {
		http.Error(w, "failed to read payload", http.StatusBadRequest)
		return
	}

	// Fail-closed secret verification (query-string secrets rejected; per-workspace secret cannot be bypassed)
	wsID, ok := c.authorizePMWebhook(w, r, "jira", c.jiraSecret, rawBody, func(secret string) bool {
		return verifyJiraToken(r, secret)
	})
	if !ok {
		return
	}

	var payload JiraWebhookPayload
	if err := json.Unmarshal(rawBody, &payload); err != nil {
		http.Error(w, "invalid jira webhook json", http.StatusBadRequest)
		return
	}

	issueKey := strings.TrimSpace(payload.Issue.Key)
	if issueKey == "" {
		// Not an issue event or missing issue key, acknowledge OK
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(map[string]any{"status": "ignored", "reason": "no issue key found"})
		return
	}

	statusCategory := strings.ToLower(strings.TrimSpace(payload.Issue.Fields.Status.StatusCategory.Key))
	statusName := strings.ToLower(strings.TrimSpace(payload.Issue.Fields.Status.Name))
	var resolutionName string
	if payload.Issue.Fields.Resolution != nil {
		resolutionName = strings.ToLower(strings.TrimSpace(payload.Issue.Fields.Resolution.Name))
	}

	var targetStatus string
	var reason string

	// Determine resolution status
	if strings.Contains(resolutionName, "won't fix") || strings.Contains(resolutionName, "wont fix") ||
		strings.Contains(resolutionName, "declined") || strings.Contains(resolutionName, "cannot reproduce") {
		targetStatus = "DISMISSED"
		reason = fmt.Sprintf("Dismissed in Jira (%s)", payload.Issue.Fields.Resolution.Name)
	} else if statusCategory == "done" || strings.Contains(statusName, "done") ||
		strings.Contains(statusName, "closed") || strings.Contains(statusName, "resolved") ||
		strings.Contains(resolutionName, "done") || strings.Contains(resolutionName, "fixed") {
		targetStatus = "RESOLVED"
		reason = fmt.Sprintf("Resolved via Jira issue %s", issueKey)
	} else if statusCategory == "new" || statusCategory == "indeterminate" ||
		strings.Contains(statusName, "open") || strings.Contains(statusName, "progress") || strings.Contains(statusName, "reopened") {
		targetStatus = "OPEN"
		reason = ""
	}

	updatedCount := 0
	if targetStatus != "" && (c.store != nil || c.repo != nil) {
		if wsID == uuid.Nil {
			http.Error(w, "workspace scope required for PM ticket resolution (use /{workspaceId}/jira)", http.StatusBadRequest)
			return
		}
		var (
			count int
			rErr  error
		)
		if c.store != nil {
			count, rErr = c.store.ResolveFindingByTicketKey(r.Context(), wsID, "jira", issueKey, targetStatus, reason)
		} else {
			count, rErr = c.repo.ResolveFindingByTicketKey(r.Context(), wsID, "jira", issueKey, targetStatus, reason)
		}
		if rErr != nil {
			slog.Error("Failed resolving findings for Jira ticket", "workspace_id", wsID, "ticket_key", issueKey, "error", rErr)
			http.Error(w, "database update error", http.StatusInternalServerError)
			return
		}
		updatedCount = count
		slog.Info("Processed Jira issue status sync", "workspace_id", wsID, "ticket_key", issueKey, "target_status", targetStatus, "findings_updated", count)

		if err := c.recordOutbox(r.Context(), wsID, "pm.jira_issue_resolved", map[string]any{
			"workspace_id":     wsID.String(),
			"platform":         "jira",
			"ticket_key":       issueKey,
			"status":           targetStatus,
			"reason":           reason,
			"findings_updated": updatedCount,
		}); err != nil {
			slog.Error("Failed persisting Jira outbox event", "workspace_id", wsID, "ticket_key", issueKey, "error", err)
			http.Error(w, "database update error", http.StatusInternalServerError)
			return
		}
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"status":           "processed",
		"platform":         "jira",
		"ticket_key":       issueKey,
		"target_status":    targetStatus,
		"findings_updated": updatedCount,
	})
}

// HandleLinearWebhook processes Linear status update webhooks and marks corresponding findings resolved.
func (c *PMWebhooksController) HandleLinearWebhook(w http.ResponseWriter, r *http.Request) {
	rawBody, err := ReadPayload(w, r)
	if err != nil {
		http.Error(w, "failed to read payload", http.StatusBadRequest)
		return
	}

	// Fail-closed HMAC-SHA256 verification (per-workspace secret cannot be bypassed)
	wsID, ok := c.authorizePMWebhook(w, r, "linear", c.linearSecret, rawBody, func(secret string) bool {
		return verifyLinearHMAC(r, rawBody, secret)
	})
	if !ok {
		return
	}

	var payload LinearWebhookPayload
	if err := json.Unmarshal(rawBody, &payload); err != nil {
		http.Error(w, "invalid linear webhook json", http.StatusBadRequest)
		return
	}

	identifier := strings.TrimSpace(payload.Data.Identifier)
	if identifier == "" {
		identifier = strings.TrimSpace(payload.Data.ID)
	}

	if identifier == "" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(map[string]any{"status": "ignored", "reason": "no linear identifier found"})
		return
	}

	stateType := strings.ToLower(strings.TrimSpace(payload.Data.State.Type))
	stateName := strings.ToLower(strings.TrimSpace(payload.Data.State.Name))

	var targetStatus string
	var reason string

	if stateType == "completed" || strings.Contains(stateName, "done") || strings.Contains(stateName, "completed") {
		targetStatus = "RESOLVED"
		reason = fmt.Sprintf("Resolved via Linear issue %s", identifier)
	} else if stateType == "canceled" || strings.Contains(stateName, "canceled") || strings.Contains(stateName, "cancelled") || strings.Contains(stateName, "duplicate") {
		targetStatus = "DISMISSED"
		reason = fmt.Sprintf("Canceled in Linear (%s)", payload.Data.State.Name)
	} else if stateType == "started" || stateType == "unstarted" || stateType == "backlog" {
		targetStatus = "OPEN"
		reason = ""
	}

	updatedCount := 0
	if targetStatus != "" && (c.store != nil || c.repo != nil) {
		if wsID == uuid.Nil {
			http.Error(w, "workspace scope required for PM ticket resolution (use /{workspaceId}/linear)", http.StatusBadRequest)
			return
		}
		var (
			count int
			rErr  error
		)
		if c.store != nil {
			count, rErr = c.store.ResolveFindingByTicketKey(r.Context(), wsID, "linear", identifier, targetStatus, reason)
		} else {
			count, rErr = c.repo.ResolveFindingByTicketKey(r.Context(), wsID, "linear", identifier, targetStatus, reason)
		}
		if rErr != nil {
			slog.Error("Failed resolving findings for Linear issue", "workspace_id", wsID, "identifier", identifier, "error", rErr)
			http.Error(w, "database update error", http.StatusInternalServerError)
			return
		}
		updatedCount = count
		slog.Info("Processed Linear issue status sync", "workspace_id", wsID, "identifier", identifier, "target_status", targetStatus, "findings_updated", count)

		if err := c.recordOutbox(r.Context(), wsID, "pm.linear_issue_resolved", map[string]any{
			"workspace_id":     wsID.String(),
			"platform":         "linear",
			"ticket_key":       identifier,
			"status":           targetStatus,
			"reason":           reason,
			"findings_updated": updatedCount,
		}); err != nil {
			slog.Error("Failed persisting Linear outbox event", "workspace_id", wsID, "identifier", identifier, "error", err)
			http.Error(w, "database update error", http.StatusInternalServerError)
			return
		}
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"status":           "processed",
		"platform":         "linear",
		"ticket_key":       identifier,
		"target_status":    targetStatus,
		"findings_updated": updatedCount,
	})
}

func (c *PMWebhooksController) recordOutbox(ctx context.Context, wsID uuid.UUID, eventType string, payload any) error {
	if (c.store == nil && c.repo == nil) || wsID == uuid.Nil {
		return nil
	}
	bytes, err := json.Marshal(payload)
	if err != nil {
		return err
	}

	outboxRec := &models.OutboxRecord{
		ID:          uuid.New(),
		WorkspaceID: wsID,
		EventType:   eventType,
		Payload:     bytes,
		Status:      models.OutboxPending,
		CreatedAt:   time.Now().UTC(),
	}
	if c.store != nil {
		return c.store.InsertOutboxEvent(ctx, outboxRec)
	}
	return c.repo.InsertOutboxEvent(ctx, outboxRec)
}
