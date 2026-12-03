package controllers

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/pkg/models"
)

// PullRequestMessagesRepository defines the data contract for custom PR review messages.
type PullRequestMessagesRepository interface {
	GetPullRequestMessages(ctx context.Context, wsID uuid.UUID, repoID *uuid.UUID, directoryID string) (*models.PullRequestMessageSettings, error)
	SavePullRequestMessages(ctx context.Context, wsID uuid.UUID, settings *models.PullRequestMessageSettings) error
}

// PullRequestMessagesController manages custom automated review comment messaging.
type PullRequestMessagesController struct {
	repo PullRequestMessagesRepository
}

// NewPullRequestMessagesController creates the controller.
func NewPullRequestMessagesController(repo PullRequestMessagesRepository) *PullRequestMessagesController {
	if isNilInterface(repo) {
		repo = nil
	}
	return &PullRequestMessagesController{repo: repo}
}

// Routes mounts the pull-request-messages endpoints.
func (c *PullRequestMessagesController) Routes() chi.Router {
	r := chi.NewRouter()

	r.Get("/", c.handleGetMessages)
	r.Get("/find-by-repository-or-directory", c.handleGetMessages)
	r.Get("/override-counts", c.handleOverrideCounts)
	r.Post("/", c.handleSaveMessages)

	return r
}

func (c *PullRequestMessagesController) handleOverrideCounts(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		http.Error(w, `{"error":"missing workspace context"}`, http.StatusUnauthorized)
		return
	}
	if summaryProvider, ok := c.repo.(interface {
		GetAllCodeReviewOverrideSummary(ctx context.Context, wsID uuid.UUID) ([]map[string]any, error)
	}); ok {
		res, qErr := summaryProvider.GetAllCodeReviewOverrideSummary(r.Context(), wsID)
		if qErr == nil {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(res)
			return
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode([]any{})
}

func normalizePRMessageStatus(raw models.PullRequestMessageStatus, fallback string) string {
	s := strings.ToLower(strings.TrimSpace(string(raw)))
	switch s {
	case "every_push", "only_when_opened", "off", "active", "inactive":
		return s
	case "":
		return fallback
	default:
		return s
	}
}

func formatCustomMessagesEntityResponse(
	layers []configLayer,
	entityUUID *uuid.UUID,
	repoID *uuid.UUID,
	directoryID string,
) map[string]any {
	formatted := formatConfigObjectCascade(layers)
	repoVal := "global"
	if repoID != nil && *repoID != uuid.Nil {
		repoVal = repoID.String()
	}
	res := map[string]any{
		"repositoryId":       repoVal,
		"startReviewMessage": formatted["startReviewMessage"],
		"endReviewMessage":   formatted["endReviewMessage"],
		"errorReviewMessage": formatted["errorReviewMessage"],
		"globalSettings":     formatted["globalSettings"],
	}
	if entityUUID != nil && *entityUUID != uuid.Nil {
		res["uuid"] = entityUUID.String()
	}
	if strings.TrimSpace(directoryID) != "" {
		res["directoryId"] = directoryID
	}
	return res
}

func pullRequestMessageSettingsToMap(s *models.PullRequestMessageSettings) map[string]any {
	if s == nil {
		return nil
	}
	endContent := ""
	endStatus := "every_push"
	if s.EndReviewMessage != nil {
		endContent = s.EndReviewMessage.Content
		endStatus = normalizePRMessageStatus(s.EndReviewMessage.Status, "every_push")
	}
	errContent := ""
	errStatus := "off"
	if s.ErrorReviewMessage != nil {
		errContent = s.ErrorReviewMessage.Content
		errStatus = normalizePRMessageStatus(s.ErrorReviewMessage.Status, "off")
	}
	return map[string]any{
		"startReviewMessage": map[string]any{
			"content": s.StartReviewMessage.Content,
			"status":  normalizePRMessageStatus(s.StartReviewMessage.Status, "every_push"),
		},
		"endReviewMessage": map[string]any{
			"content": endContent,
			"status":  endStatus,
		},
		"errorReviewMessage": map[string]any{
			"content": errContent,
			"status":  errStatus,
		},
		"globalSettings": map[string]any{
			"hideComments":         s.HideComments,
			"suggestionCopyPrompt": s.SuggestionCopyPrompt,
		},
	}
}

func defaultPullRequestMessagesCascadeMap() map[string]any {
	return map[string]any{
		"startReviewMessage": map[string]any{
			"content": "",
			"status":  "every_push",
		},
		"endReviewMessage": map[string]any{
			"content": "",
			"status":  "every_push",
		},
		"errorReviewMessage": map[string]any{
			"content": "",
			"status":  "off",
		},
		"globalSettings": map[string]any{
			"hideComments":         false,
			"suggestionCopyPrompt": true,
		},
	}
}

func (c *PullRequestMessagesController) handleGetMessages(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		http.Error(w, `{"error":"missing workspace context"}`, http.StatusUnauthorized)
		return
	}

	var repoID *uuid.UUID
	repoIDStr := r.URL.Query().Get("repositoryId")
	if repoIDStr != "" && strings.ToLower(repoIDStr) != "global" {
		if rid, err := uuid.Parse(repoIDStr); err == nil {
			repoID = &rid
		}
	}
	directoryID := strings.TrimSpace(r.URL.Query().Get("directoryId"))

	layers := []configLayer{
		{level: "default", data: defaultPullRequestMessagesCascadeMap()},
	}

	if c.repo == nil {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(formatCustomMessagesEntityResponse(layers, nil, repoID, directoryID))
		return
	}

	settings, err := c.repo.GetPullRequestMessages(r.Context(), wsID, repoID, directoryID)
	if err != nil {
		slog.Error("Failed fetching messages", "workspace_id", wsID, "error", err)
		http.Error(w, `{"error":"failed fetching messages"}`, http.StatusInternalServerError)
		return
	}

	if globalSettings, gErr := c.repo.GetPullRequestMessages(r.Context(), wsID, nil, ""); gErr == nil && globalSettings != nil && globalSettings.UUID != nil {
		layers = append(layers, configLayer{level: "global", data: pullRequestMessageSettingsToMap(globalSettings)})
	}
	if repoID != nil {
		if directoryID != "" {
			if repoSettings, rErr := c.repo.GetPullRequestMessages(r.Context(), wsID, repoID, ""); rErr == nil && repoSettings != nil && repoSettings.UUID != nil && repoSettings.ConfigLevel == "repository" {
				layers = append(layers, configLayer{level: "repository", data: pullRequestMessageSettingsToMap(repoSettings)})
			}
			if settings != nil && (settings.UUID != nil || settings.ConfigLevel == "directory") {
				layers = append(layers, configLayer{level: "directory", data: pullRequestMessageSettingsToMap(settings)})
			}
		} else if settings != nil && (settings.UUID != nil || settings.ConfigLevel == "repository") {
			layers = append(layers, configLayer{level: "repository", data: pullRequestMessageSettingsToMap(settings)})
		}
	} else if settings != nil && len(layers) == 1 && (settings.UUID != nil || settings.StartReviewMessage.Content != "" || settings.EndReviewMessage != nil || settings.ErrorReviewMessage != nil) {
		layers = append(layers, configLayer{level: "global", data: pullRequestMessageSettingsToMap(settings)})
	}

	var entityUUID *uuid.UUID
	if settings != nil {
		entityUUID = settings.UUID
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(formatCustomMessagesEntityResponse(layers, entityUUID, repoID, directoryID))
}

func (c *PullRequestMessagesController) handleSaveMessages(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		http.Error(w, `{"error":"missing workspace context"}`, http.StatusUnauthorized)
		return
	}

	var req struct {
		UUID               *uuid.UUID                       `json:"uuid,omitempty"`
		TeamID             *uuid.UUID                       `json:"teamId,omitempty"`
		RepositoryID       any                              `json:"repositoryId"` // can be string UUID, "global", or nil
		DirectoryID        string                           `json:"directoryId,omitempty"`
		ConfigLevel        string                           `json:"configLevel"`
		StartReviewMessage models.MessageContentWithStatus  `json:"startReviewMessage"`
		EndReviewMessage   *models.MessageContentWithStatus `json:"endReviewMessage,omitempty"`
		ErrorReviewMessage *models.MessageContentWithStatus `json:"errorReviewMessage,omitempty"`
		GlobalSettings     *struct {
			HideComments         bool `json:"hideComments"`
			SuggestionCopyPrompt bool `json:"suggestionCopyPrompt"`
		} `json:"globalSettings,omitempty"`
	}

	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, `{"error":"invalid request json"}`, http.StatusBadRequest)
		return
	}

	var repoUUID *uuid.UUID
	if req.RepositoryID != nil {
		if s, ok := req.RepositoryID.(string); ok && s != "" && strings.ToLower(s) != "global" {
			if parsed, err := uuid.Parse(s); err == nil {
				repoUUID = &parsed
			}
		}
	}

	settings := models.PullRequestMessageSettings{
		UUID:               req.UUID,
		WorkspaceID:        wsID,
		TeamID:             req.TeamID,
		RepositoryID:       repoUUID,
		DirectoryID:        req.DirectoryID,
		ConfigLevel:        req.ConfigLevel,
		StartReviewMessage: req.StartReviewMessage,
		EndReviewMessage:   req.EndReviewMessage,
		ErrorReviewMessage: req.ErrorReviewMessage,
	}

	if req.GlobalSettings != nil {
		settings.HideComments = req.GlobalSettings.HideComments
		settings.SuggestionCopyPrompt = req.GlobalSettings.SuggestionCopyPrompt
	}

	if c.repo != nil {
		if err := c.repo.SavePullRequestMessages(r.Context(), wsID, &settings); err != nil {
			slog.Error("Failed saving message settings", "workspace_id", wsID, "error", err)
			http.Error(w, `{"error":"failed saving message settings"}`, http.StatusInternalServerError)
			return
		}
	}

	level := "global"
	if repoUUID != nil {
		if strings.TrimSpace(req.DirectoryID) != "" {
			level = "directory"
		} else {
			level = "repository"
		}
	}
	layers := []configLayer{
		{level: "default", data: defaultPullRequestMessagesCascadeMap()},
		{level: level, data: pullRequestMessageSettingsToMap(&settings)},
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(formatCustomMessagesEntityResponse(layers, settings.UUID, repoUUID, req.DirectoryID))
}
