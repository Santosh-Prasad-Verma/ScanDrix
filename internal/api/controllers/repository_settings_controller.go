package controllers

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/pkg/models"
)

type repositorySettingsStore interface {
	GetRepositoryReviewSettings(context.Context, uuid.UUID, uuid.UUID) (models.RepositoryReviewSettings, error)
	PatchRepositoryReviewSettings(context.Context, uuid.UUID, uuid.UUID, models.RepositoryReviewSettingsPatch) (models.RepositoryReviewSettings, error)
}

type repositoryUntracker interface {
	UntrackRepository(context.Context, uuid.UUID, uuid.UUID) error
}

func (c *ParametersController) handleRepositorySettings(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil || wsID == uuid.Nil {
		writeJSONError(w, r, 401, "missing workspace context", nil)
		return
	}
	repoID, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil || repoID == uuid.Nil {
		writeJSONError(w, r, 400, "internal repository UUID required", nil)
		return
	}
	if r.Method != http.MethodGet {
		profile, ok := auth.AccountProfileFromContext(r.Context())
		if !ok || profile == nil || (strings.ToUpper(string(profile.Role)) != "OWNER" && strings.ToUpper(string(profile.Role)) != "ADMIN") {
			writeJSONError(w, r, 403, "repository administration required", nil)
			return
		}
	}
	store, ok := c.repo.(repositorySettingsStore)
	if !ok || isNilInterface(store) {
		writeJSONError(w, r, 503, "repository settings unavailable", nil)
		return
	}
	if r.Method == http.MethodDelete {
		untracker, ok := c.repo.(repositoryUntracker)
		if !ok || isNilInterface(untracker) {
			writeJSONError(w, r, 503, "repository tracking unavailable", nil)
			return
		}
		err = untracker.UntrackRepository(r.Context(), wsID, repoID)
		if errors.Is(err, pgx.ErrNoRows) {
			writeJSONError(w, r, 404, "repository not found", nil)
			return
		}
		if err != nil {
			writeJSONError(w, r, 500, "repository could not be untracked", nil)
			return
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	var settings models.RepositoryReviewSettings
	if r.Method == http.MethodPatch {
		var body struct {
			ConfigValue *models.RepositoryReviewSettingsPatch `json:"configValue"`
		}
		decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 65536))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&body); err != nil || body.ConfigValue == nil {
			writeJSONError(w, r, 400, "invalid repository settings", nil)
			return
		}
		if err := decoder.Decode(&struct{}{}); err != io.EOF {
			writeJSONError(w, r, 400, "invalid repository settings", nil)
			return
		}
		if err := body.ConfigValue.Validate(); err != nil {
			writeJSONError(w, r, 400, "invalid repository settings", nil)
			return
		}
		settings, err = store.PatchRepositoryReviewSettings(r.Context(), wsID, repoID, *body.ConfigValue)
	} else {
		settings, err = store.GetRepositoryReviewSettings(r.Context(), wsID, repoID)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		writeJSONError(w, r, 404, "repository not found", nil)
		return
	}
	if err != nil {
		writeJSONError(w, r, 500, "repository settings could not be loaded or saved", nil)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"repositoryId": repoID, "configValue": settings, "success": true}})
}
