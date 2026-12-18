package controllers

import (
	"context"
	"encoding/json"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/automation"
)

// AutomationRepository defines the data contract for workflow rules (Clean Architecture).
type AutomationRepository interface {
	ListAutomationRules(ctx context.Context, wsID uuid.UUID) ([]automation.AutomationRule, error)
	CreateAutomationRule(ctx context.Context, rule *automation.AutomationRule) error
	DeleteAutomationRule(ctx context.Context, wsID, ruleID uuid.UUID) error
	ToggleAutomationRule(ctx context.Context, wsID, ruleID uuid.UUID, enabled bool) error
}

// AutomationController manages team workflow rules.
type AutomationController struct {
	repo AutomationRepository
}

// NewAutomationController initializes the workflow automation controller.
func NewAutomationController(repo AutomationRepository) *AutomationController {
	if isNilInterface(repo) {
		repo = nil
	}
	return &AutomationController{repo: repo}
}

// Routes mounts workflow automation endpoints.
func (c *AutomationController) Routes() chi.Router {
	r := chi.NewRouter()

	r.Get("/", c.handleListRules)
	r.Post("/", c.handleCreateRule)
	r.Delete("/{id}", c.handleDeleteRule)
	r.Patch("/{id}/toggle", c.handleToggleRule)

	return r
}

func (c *AutomationController) handleListRules(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
		return
	}

	var rules []automation.AutomationRule
	if c.repo != nil {
		var err error
		rules, err = c.repo.ListAutomationRules(r.Context(), wsID)
		if err != nil {
			writeJSONError(w, r, http.StatusInternalServerError, "failed querying automations", nil)
			return
		}
	}

	if rules == nil {
		rules = []automation.AutomationRule{}
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"data":  rules,
		"total": len(rules),
	})
}

func (c *AutomationController) handleCreateRule(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
		return
	}

	var rule automation.AutomationRule
	if err := json.NewDecoder(r.Body).Decode(&rule); err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid request payload", nil)
		return
	}

	rule.WorkspaceID = wsID
	if c.repo != nil {
		if err := c.repo.CreateAutomationRule(r.Context(), &rule); err != nil {
			writeJSONError(w, r, http.StatusInternalServerError, "failed creating automation rule", nil)
			return
		}
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(rule)
}

func (c *AutomationController) handleDeleteRule(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
		return
	}

	idStr := chi.URLParam(r, "id")
	ruleID, err := uuid.Parse(idStr)
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid rule id", nil)
		return
	}

	if c.repo != nil {
		if err := c.repo.DeleteAutomationRule(r.Context(), wsID, ruleID); err != nil {
			writeJSONError(w, r, http.StatusInternalServerError, "failed deleting automation rule", nil)
			return
		}
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"status": "deleted",
		"id":     ruleID,
	})
}

type ToggleRulePayload struct {
	Enabled bool `json:"enabled"`
}

func (c *AutomationController) handleToggleRule(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
		return
	}

	idStr := chi.URLParam(r, "id")
	ruleID, err := uuid.Parse(idStr)
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid rule id", nil)
		return
	}

	var payload ToggleRulePayload
	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid request payload", nil)
		return
	}

	if c.repo != nil {
		if err := c.repo.ToggleAutomationRule(r.Context(), wsID, ruleID, payload.Enabled); err != nil {
			writeJSONError(w, r, http.StatusInternalServerError, "failed toggling automation rule", nil)
			return
		}
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"status":  "updated",
		"id":      ruleID,
		"enabled": payload.Enabled,
	})
}
