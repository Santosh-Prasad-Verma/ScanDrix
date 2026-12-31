package controllers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/api/dtos"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/pkg/models"
)

// TeamCLIKeyStore persists and revokes workspace-scoped CLI/team API keys.
type TeamCLIKeyStore interface {
	CreateTeamCLIKey(ctx context.Context, wsID uuid.UUID, teamID *uuid.UUID, name, keyHash, keyPrefix string, configJSON []byte, expiresAt *time.Time) (*models.TeamCLIKey, error)
	ListTeamCLIKeys(ctx context.Context, wsID uuid.UUID) ([]*models.TeamCLIKey, error)
	RevokeTeamCLIKey(ctx context.Context, wsID, keyID uuid.UUID) error
}

// APIKeysController exposes self-serve workspace TeamCLIKey management endpoints (PROD-005).
type APIKeysController struct {
	store TeamCLIKeyStore
}

// NewAPIKeysController constructs an APIKeysController backed by TeamCLIKeyStore.
func NewAPIKeysController(store TeamCLIKeyStore) *APIKeysController {
	if isNilInterface(store) {
		store = nil
	}
	return &APIKeysController{store: store}
}

// Routes registers self-serve CLI API key CRUD routes.
func (c *APIKeysController) Routes() chi.Router {
	r := chi.NewRouter()
	r.Get("/", c.handleListKeys)
	r.Post("/", auth.RoleGuard(models.RoleAdmin, c.handleCreateKey))
	r.Delete("/{id}", auth.RoleGuard(models.RoleAdmin, c.handleRevokeKey))
	return r
}

func (c *APIKeysController) handleListKeys(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil || wsID == uuid.Nil {
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", err)
		return
	}
	if c.store == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "API key store unavailable", nil)
		return
	}
	rows, err := c.store.ListTeamCLIKeys(r.Context(), wsID)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed listing API keys", err)
		return
	}
	resp := make([]dtos.APIKeyResponse, 0, len(rows))
	for _, k := range rows {
		if k == nil {
			continue
		}
		resp = append(resp, dtos.APIKeyResponse{
			ID:         k.ID,
			Name:       k.Name,
			KeyPrefix:  k.KeyPrefix,
			CreatedAt:  k.CreatedAt,
			ExpiresAt:  k.ExpiresAt,
			Config:     json.RawMessage(k.Config),
			Active:     k.Active,
			LastUsedAt: k.LastUsedAt,
		})
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"keys":  resp,
		"count": len(resp),
	})
}

// maxAPIKeyLifetime caps workspace CLI/API key expiry to one year.
const maxAPIKeyLifetime = 365 * 24 * time.Hour

var apiKeyScopePattern = regexp.MustCompile(`^[a-z][a-z0-9:_-]{0,63}$`)

var allowedAPIKeyScopes = map[string]bool{
	"review:read":    true,
	"review:write":   true,
	"reviews:read":   true,
	"reviews:write":  true,
	"ide:read":       true,
	"ide:write":      true,
	"triage:read":    true,
	"triage:write":   true,
	"verify:read":    true,
	"verify:write":   true,
	"security:read":  true,
	"security:write": true,
	"rules:read":     true,
	"rules:write":    true,
	"mcp:read":       true,
	"mcp:write":      true,
}

func validateAPIKeyConfig(raw json.RawMessage) ([]byte, error) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return nil, nil
	}
	dec := json.NewDecoder(bytes.NewReader([]byte(trimmed)))
	dec.DisallowUnknownFields()
	var cfg struct {
		Scopes []string `json:"scopes,omitempty"`
	}
	if err := dec.Decode(&cfg); err != nil {
		return nil, errors.New("config must be a JSON object with optional scopes array")
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return nil, errors.New("config must contain a single JSON object")
	}
	if len(cfg.Scopes) > 32 {
		return nil, errors.New("config.scopes exceeds maximum 32 entries")
	}
	if len(cfg.Scopes) == 0 {
		return []byte("{}"), nil
	}
	cleaned := make([]string, 0, len(cfg.Scopes))
	seen := make(map[string]bool, len(cfg.Scopes))
	for _, s := range cfg.Scopes {
		norm := strings.ToLower(strings.TrimSpace(s))
		if !apiKeyScopePattern.MatchString(norm) || !allowedAPIKeyScopes[norm] {
			return nil, errors.New("config.scopes contains an invalid or unsupported scope name")
		}
		if !seen[norm] {
			seen[norm] = true
			cleaned = append(cleaned, norm)
		}
	}
	cfg.Scopes = cleaned
	return json.Marshal(cfg)
}

func (c *APIKeysController) handleCreateKey(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil || wsID == uuid.Nil {
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", err)
		return
	}
	if c.store == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "API key store unavailable", nil)
		return
	}
	var req struct {
		Name      string          `json:"name"`
		TeamID    string          `json:"team_id,omitempty"`
		ExpiresAt *time.Time      `json:"expires_at,omitempty"`
		Config    json.RawMessage `json:"config,omitempty"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<10)).Decode(&req); err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid JSON payload", err)
		return
	}
	cleanName, nameErr := auth.SanitizeHumanName(req.Name, 80)
	if nameErr != nil {
		writeJSONError(w, r, http.StatusBadRequest, "key name must be 1-80 safe characters", nameErr)
		return
	}
	now := time.Now().UTC()
	if req.ExpiresAt != nil {
		if !req.ExpiresAt.After(now) {
			writeJSONError(w, r, http.StatusBadRequest, "expires_at must be in the future", nil)
			return
		}
		if req.ExpiresAt.After(now.Add(maxAPIKeyLifetime)) {
			writeJSONError(w, r, http.StatusBadRequest, "expires_at must be within 365 days", nil)
			return
		}
	}
	var teamID *uuid.UUID
	if trimmedTeam := strings.TrimSpace(req.TeamID); trimmedTeam != "" {
		tid, parseErr := uuid.Parse(trimmedTeam)
		if parseErr != nil || tid == uuid.Nil {
			writeJSONError(w, r, http.StatusBadRequest, "invalid team_id", parseErr)
			return
		}
		teamID = &tid
	}
	cleanConfig, cfgErr := validateAPIKeyConfig(req.Config)
	if cfgErr != nil {
		writeJSONError(w, r, http.StatusBadRequest, cfgErr.Error(), nil)
		return
	}

	plainKey, hashedKey, genErr := auth.GenerateAPIKey()
	if genErr != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed generating API key", genErr)
		return
	}
	prefix := plainKey
	if len(prefix) > 16 {
		prefix = prefix[:16]
	}

	created, err := c.store.CreateTeamCLIKey(r.Context(), wsID, teamID, cleanName, hashedKey, prefix, cleanConfig, req.ExpiresAt)
	if err != nil {
		if errors.Is(err, database.ErrTeamNotFoundInWorkspace) {
			writeJSONError(w, r, http.StatusBadRequest, "team_id does not belong to this workspace", nil)
			return
		}
		writeJSONError(w, r, http.StatusInternalServerError, "failed persisting API key", err)
		return
	}
	c.recordKeyAuditLog(r, wsID, "api_key.created", created.ID.String(), map[string]any{
		"name":      cleanName,
		"keyPrefix": prefix,
	})

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(dtos.APIKeyResponse{
		ID:         created.ID,
		Name:       created.Name,
		KeyPrefix:  created.KeyPrefix,
		PlainKey:   plainKey,
		CreatedAt:  created.CreatedAt,
		ExpiresAt:  created.ExpiresAt,
		Config:     json.RawMessage(created.Config),
		Active:     created.Active,
		LastUsedAt: created.LastUsedAt,
	})
}

func (c *APIKeysController) handleRevokeKey(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil || wsID == uuid.Nil {
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", err)
		return
	}
	if c.store == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "API key store unavailable", nil)
		return
	}
	keyID, parseErr := uuid.Parse(strings.TrimSpace(chi.URLParam(r, "id")))
	if parseErr != nil || keyID == uuid.Nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid api key id", parseErr)
		return
	}
	if err := c.store.RevokeTeamCLIKey(r.Context(), wsID, keyID); err != nil {
		if errors.Is(err, database.ErrTeamCLIKeyNotFound) {
			writeJSONError(w, r, http.StatusNotFound, "API key not found", err)
			return
		}
		writeJSONError(w, r, http.StatusInternalServerError, "failed revoking API key", err)
		return
	}
	c.recordKeyAuditLog(r, wsID, "api_key.revoked", keyID.String(), map[string]any{
		"keyId": keyID.String(),
	})

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"revoked": true,
		"id":      keyID,
	})
}

func (c *APIKeysController) recordKeyAuditLog(r *http.Request, wsID uuid.UUID, action, targetID string, meta map[string]any) {
	auditLogger, ok := c.store.(interface {
		InsertAuditLog(ctx context.Context, wsID uuid.UUID, actorID, actorEmail, ipAddress, action, targetType, targetID string, metadata []byte) error
	})
	if !ok || auditLogger == nil {
		return
	}
	var actorID, actorEmail string
	if profile, ok := auth.AccountProfileFromContext(r.Context()); ok && profile != nil {
		actorID = profile.ID.String()
		actorEmail = profile.Email
	}
	metaBytes, _ := json.Marshal(meta)
	_ = auditLogger.InsertAuditLog(r.Context(), wsID, actorID, actorEmail, r.RemoteAddr, action, "team_cli_key", targetID, metaBytes)
}
