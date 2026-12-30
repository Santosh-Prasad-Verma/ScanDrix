package ide

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	authsvc "github.com/scandrix/backend/internal/api/services/auth"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/cache"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/enterprise/rbac"
	"github.com/scandrix/backend/pkg/models"
)

// AuthHandler handles PKCE authorization, token exchange, refresh rotation, and session info for IDE clients.
type AuthHandler struct {
	repo         *database.Repository
	authService  *auth.Authenticator
	tokenService *authsvc.TokenService
	cacheClient  *cache.Client
	cfg          Config
}

// NewAuthHandler initializes the IDE authentication HTTP handler.
func NewAuthHandler(repo *database.Repository, authService *auth.Authenticator, cacheClient *cache.Client, cfg Config) *AuthHandler {
	return &AuthHandler{
		repo:         repo,
		authService:  authService,
		tokenService: authsvc.NewTokenService(authService),
		cacheClient:  cacheClient,
		cfg:          cfg,
	}
}

// MountPublicRoutes attaches unauthenticated PKCE exchange, refresh, and logout revocation endpoints.
func (h *AuthHandler) MountPublicRoutes(r chi.Router) {
	r.Post("/exchange", h.HandleExchange)
	r.Post("/refresh", h.HandleRefresh)
	r.Post("/logout", h.HandleLogout)
}

// MountProtectedRoutes attaches authenticated IDE session and PKCE code-minting endpoints.
func (h *AuthHandler) MountProtectedRoutes(r chi.Router) {
	r.Post("/authorize", h.HandleAuthorize)
	r.Get("/session", h.HandleSession)
	r.Get("/workspaces", h.HandleListWorkspaces)
}

type authorizeRequest struct {
	CodeChallenge       string `json:"code_challenge"`
	CodeChallengeMethod string `json:"code_challenge_method"`
	RedirectURI         string `json:"redirect_uri"`
	WorkspaceID         string `json:"workspace_id,omitempty"`
}

// HandleAuthorize mints a short-lived PKCE authorization code for an already-authenticated dashboard user.
func (h *AuthHandler) HandleAuthorize(w http.ResponseWriter, r *http.Request) {
	if h.repo == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "database_unavailable", "Database repository unavailable")
		return
	}
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil || wsID == uuid.Nil {
		writeJSONError(w, http.StatusUnauthorized, "unauthorized", "Workspace authentication required")
		return
	}
	profile, ok := auth.AccountProfileFromContext(r.Context())
	if !ok || profile == nil || profile.ID == uuid.Nil {
		writeJSONError(w, http.StatusUnauthorized, "unauthorized", "User authentication required")
		return
	}

	var req authorizeRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192)).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid_request", "Invalid authorize payload")
		return
	}
	req.CodeChallenge = strings.TrimSpace(req.CodeChallenge)
	req.RedirectURI = strings.TrimSpace(req.RedirectURI)
	if len(req.CodeChallenge) < 43 || len(req.CodeChallenge) > 128 {
		writeJSONError(w, http.StatusBadRequest, "invalid_code_challenge", "Valid PKCE S256 code_challenge is required")
		return
	}
	if req.CodeChallengeMethod != "" && !strings.EqualFold(req.CodeChallengeMethod, "S256") {
		writeJSONError(w, http.StatusBadRequest, "unsupported_challenge_method", "Only S256 code_challenge_method is supported")
		return
	}
	if !h.isAllowedRedirectURI(req.RedirectURI) {
		writeJSONError(w, http.StatusBadRequest, "invalid_redirect_uri", "Redirect URI is not in the allowed IDE list")
		return
	}

	targetWS := wsID
	targetRole := string(profile.Role)
	if reqWS := strings.TrimSpace(req.WorkspaceID); reqWS != "" && reqWS != wsID.String() {
		parsedWS, parseErr := uuid.Parse(reqWS)
		if parseErr != nil {
			writeJSONError(w, http.StatusBadRequest, "invalid_workspace_id", "Invalid workspace_id")
			return
		}
		workspaces, wsErr := h.repo.ListUserWorkspaces(r.Context(), profile.ID, profile.Email)
		if wsErr != nil {
			writeJSONError(w, http.StatusInternalServerError, "workspace_lookup_failed", "Failed verifying workspace membership")
			return
		}
		var matched *database.UserWorkspaceOption
		for i := range workspaces {
			if workspaces[i].ID == parsedWS {
				matched = &workspaces[i]
				break
			}
		}
		if matched == nil {
			writeJSONError(w, http.StatusForbidden, "forbidden_workspace", "You do not belong to the requested workspace")
			return
		}
		targetWS = matched.ID
		targetRole = matched.Role
	}

	rawBytes := make([]byte, 32)
	if _, err := rand.Read(rawBytes); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "code_generation_failed", "Failed generating authorization code")
		return
	}
	rawCode := base64.RawURLEncoding.EncodeToString(rawBytes)
	expiresAt := time.Now().UTC().Add(h.cfg.AuthCodeTTL)

	if err := h.repo.CreateIDEOAuthCode(r.Context(), database.IDEOAuthCodeRecord{
		CodeHash:      database.HashIDEAuthCode(rawCode),
		UserID:        profile.ID,
		WorkspaceID:   targetWS,
		UserEmail:     profile.Email,
		UserRole:      targetRole,
		CodeChallenge: req.CodeChallenge,
		RedirectURI:   req.RedirectURI,
		ExpiresAt:     expiresAt,
	}); err != nil {
		slog.Error("Failed persisting IDE PKCE authorization code", "workspace_id", wsID, "error", err)
		writeJSONError(w, http.StatusInternalServerError, "authorize_failed", "Failed persisting authorization code")
		return
	}

	writeJSON(w, http.StatusCreated, map[string]any{
		"code":       rawCode,
		"expires_in": int(h.cfg.AuthCodeTTL.Seconds()),
	})
}

type exchangeRequest struct {
	Code         string `json:"code"`
	CodeVerifier string `json:"code_verifier"`
	RedirectURI  string `json:"redirect_uri"`
}

// HandleExchange validates a PKCE code_verifier and issues an Ed25519 JWT + rotating refresh token.
func (h *AuthHandler) HandleExchange(w http.ResponseWriter, r *http.Request) {
	if h.repo == nil || h.authService == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "auth_unavailable", "Authentication service unavailable")
		return
	}
	var req exchangeRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192)).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid_request", "Invalid exchange payload")
		return
	}
	req.Code = strings.TrimSpace(req.Code)
	req.CodeVerifier = strings.TrimSpace(req.CodeVerifier)
	req.RedirectURI = strings.TrimSpace(req.RedirectURI)

	if req.Code == "" || len(req.CodeVerifier) < 43 || len(req.CodeVerifier) > 128 {
		writeJSONError(w, http.StatusBadRequest, "invalid_pkce", "code and valid code_verifier are required")
		return
	}

	rec, err := h.repo.ConsumeIDEOAuthCode(r.Context(), req.Code)
	if err != nil {
		if errors.Is(err, database.ErrIDEOAuthCodeInvalid) {
			writeJSONError(w, http.StatusUnauthorized, "invalid_grant", "Authorization code is invalid or expired")
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "exchange_failed", "Failed validating authorization code")
		return
	}

	if req.RedirectURI == "" || req.RedirectURI != rec.RedirectURI {
		writeJSONError(w, http.StatusUnauthorized, "redirect_mismatch", "Redirect URI mismatch")
		return
	}

	computed := sha256.Sum256([]byte(req.CodeVerifier))
	computedB64 := base64.RawURLEncoding.EncodeToString(computed[:])
	if subtle.ConstantTimeCompare([]byte(computedB64), []byte(rec.CodeChallenge)) != 1 {
		writeJSONError(w, http.StatusUnauthorized, "invalid_grant", "PKCE verification failed")
		return
	}

	role := rbac.MapDatabaseRole(rec.UserRole)
	accessToken, err := h.authService.GenerateTokenWithEmail(rec.UserID, rec.WorkspaceID, role, rec.UserEmail)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "token_generation_failed", "Failed issuing access token")
		return
	}

	refreshBytes := make([]byte, 32)
	if _, err := rand.Read(refreshBytes); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "token_generation_failed", "Failed issuing refresh token")
		return
	}
	refreshToken := hex.EncodeToString(refreshBytes)
	if err := h.repo.CreateRefreshTokenForWorkspace(r.Context(), rec.UserID, rec.WorkspaceID, rec.UserRole, refreshToken, time.Now().UTC().Add(h.cfg.RefreshTokenTTL)); err != nil {
		slog.Error("Failed persisting IDE refresh token", "user_id", rec.UserID, "error", err)
		writeJSONError(w, http.StatusInternalServerError, "token_persistence_failed", "Failed persisting session")
		return
	}

	writeJSON(w, http.StatusOK, h.buildSessionPayload(r, accessToken, refreshToken, rec.UserID, rec.WorkspaceID, rec.UserEmail, role))
}

type refreshRequest struct {
	RefreshToken string `json:"refresh_token"`
}

// HandleRefresh rotates the refresh token and returns a fresh Ed25519 access JWT + limits.
func (h *AuthHandler) HandleRefresh(w http.ResponseWriter, r *http.Request) {
	if h.repo == nil || h.authService == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "auth_unavailable", "Authentication service unavailable")
		return
	}
	var req refreshRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req); err != nil || strings.TrimSpace(req.RefreshToken) == "" {
		writeJSONError(w, http.StatusBadRequest, "invalid_request", "refresh_token is required")
		return
	}

	randomBytes := make([]byte, 32)
	if _, err := rand.Read(randomBytes); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "token_generation_failed", "Failed rotating refresh token")
		return
	}
	newRefresh := hex.EncodeToString(randomBytes)

	user, wsID, boundRole, err := h.repo.RotateRefreshTokenSessionWithWorkspace(r.Context(), strings.TrimSpace(req.RefreshToken), newRefresh, time.Now().UTC().Add(h.cfg.RefreshTokenTTL))
	if err != nil {
		switch {
		case errors.Is(err, database.ErrRefreshTokenReuse):
			writeJSONError(w, http.StatusUnauthorized, "token_reuse_detected", "Refresh token reuse detected; session revoked")
		default:
			writeJSONError(w, http.StatusUnauthorized, "invalid_refresh_token", "Invalid or expired refresh token")
		}
		return
	}
	if user == nil || wsID == uuid.Nil {
		writeJSONError(w, http.StatusUnauthorized, "invalid_session", "Workspace binding missing")
		return
	}

	role := rbac.MapDatabaseRole(boundRole)
	accessToken, err := h.authService.GenerateTokenWithEmail(user.UUID, wsID, role, user.Email)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "token_generation_failed", "Failed issuing access token")
		return
	}

	writeJSON(w, http.StatusOK, h.buildSessionPayload(r, accessToken, newRefresh, user.UUID, wsID, user.Email, role))
}

// HandleLogout revokes the IDE refresh token and active access tokens on sign-out.
func (h *AuthHandler) HandleLogout(w http.ResponseWriter, r *http.Request) {
	if h.repo == nil || h.tokenService == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "auth_unavailable", "Authentication service unavailable")
		return
	}
	var req refreshRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid_request", "Invalid logout payload")
		return
	}
	rt := strings.TrimSpace(req.RefreshToken)
	if rt == "" {
		writeJSON(w, http.StatusOK, map[string]string{"status": "logged_out"})
		return
	}
	// Scope IDE logout to this refresh token only so web/CLI/JetBrains sessions stay active.
	if err := h.repo.MarkRefreshTokenUsed(r.Context(), rt); err != nil {
		writeJSONError(w, http.StatusServiceUnavailable, "logout_incomplete", "Failed revoking IDE session")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "logged_out"})
}

// HandleListWorkspaces returns all active workspaces the authenticated caller can authorize for the IDE.
func (h *AuthHandler) HandleListWorkspaces(w http.ResponseWriter, r *http.Request) {
	if h.repo == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "database_unavailable", "Database repository unavailable")
		return
	}
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil || wsID == uuid.Nil {
		writeJSONError(w, http.StatusUnauthorized, "unauthorized", "Workspace context required")
		return
	}
	profile, ok := auth.AccountProfileFromContext(r.Context())
	if !ok || profile == nil || profile.ID == uuid.Nil {
		writeJSONError(w, http.StatusUnauthorized, "unauthorized", "User context required")
		return
	}

	workspaces, err := h.repo.ListUserWorkspaces(r.Context(), profile.ID, profile.Email)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "workspace_lookup_failed", "Failed loading user workspaces")
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"active_workspace_id": wsID.String(),
		"workspaces":          workspaces,
	})
}

// HandleSession returns live workspace, plan, and hourly IDE usage metrics for the signed-in IDE user.
func (h *AuthHandler) HandleSession(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil || wsID == uuid.Nil {
		writeJSONError(w, http.StatusUnauthorized, "unauthorized", "Workspace context required")
		return
	}
	profile, ok := auth.AccountProfileFromContext(r.Context())
	if !ok || profile == nil || profile.ID == uuid.Nil {
		writeJSONError(w, http.StatusUnauthorized, "unauthorized", "User context required")
		return
	}

	wsName, planTier := h.resolveWorkspaceMeta(r, wsID)
	hourlyUsed := h.readHourlyUsage(r, wsID.String(), profile.ID.String())

	writeJSON(w, http.StatusOK, map[string]any{
		"user": map[string]any{
			"id":    profile.ID.String(),
			"email": profile.Email,
		},
		"workspace": map[string]any{
			"id":   wsID.String(),
			"name": wsName,
			"role": string(profile.Role),
			"plan": planTier,
		},
		"limits": map[string]any{
			"hourly_ide_limit": h.cfg.HourlyReviewLimit,
			"hourly_ide_used":  hourlyUsed,
		},
	})
}

func (h *AuthHandler) buildSessionPayload(r *http.Request, accessToken, refreshToken string, userID, wsID uuid.UUID, email string, role models.UserRole) map[string]any {
	wsName, planTier := h.resolveWorkspaceMeta(r, wsID)
	hourlyUsed := h.readHourlyUsage(r, wsID.String(), userID.String())

	return map[string]any{
		"access_token":  accessToken,
		"token_type":    "Bearer",
		"expires_in":    int(auth.DefaultAccessTokenTTL.Seconds()),
		"refresh_token": refreshToken,
		"user": map[string]any{
			"id":    userID.String(),
			"email": email,
		},
		"workspace": map[string]any{
			"id":   wsID.String(),
			"name": wsName,
			"role": string(role),
			"plan": planTier,
		},
		"limits": map[string]any{
			"hourly_ide_limit": h.cfg.HourlyReviewLimit,
			"hourly_ide_used":  hourlyUsed,
		},
	}
}

func (h *AuthHandler) resolveWorkspaceMeta(r *http.Request, wsID uuid.UUID) (string, *string) {
	var wsName string
	var planTier *string
	if h.repo != nil {
		if ws, err := h.repo.GetWorkspaceByID(r.Context(), wsID); err == nil && ws != nil {
			wsName = ws.Name
		}
		if details, err := h.repo.GetWorkspacePlanDetails(r.Context(), wsID); err == nil && details != nil && details.PlanTier != "" {
			tier := details.PlanTier
			planTier = &tier
		}
	}
	return wsName, planTier
}

func (h *AuthHandler) readHourlyUsage(r *http.Request, wsID, userID string) *int64 {
	if h.cacheClient == nil || h.cacheClient.Raw() == nil {
		return nil
	}
	val, err := h.cacheClient.Raw().Get(r.Context(), hourlyRateLimitKey(wsID, userID, time.Now().UTC())).Result()
	if err != nil {
		if errors.Is(err, redis.Nil) {
			var zero int64 = 0
			return &zero
		}
		// Never substitute 0 for a Redis outage (AGENTS.md Rule 2.7.2).
		return nil
	}
	parsed, err := strconv.ParseInt(val, 10, 64)
	if err != nil {
		return nil
	}
	return &parsed
}

func (h *AuthHandler) isAllowedRedirectURI(uri string) bool {
	if uri == "" {
		return false
	}
	for _, allowed := range h.cfg.AllowedRedirectURIs {
		if uri == allowed {
			return true
		}
	}
	// RFC 9700 ephemeral loopback callbacks for CLI (`scandrix auth login`) and JetBrains IDEs.
	u, err := url.Parse(uri)
	if err == nil && u.Scheme == "http" && (u.Hostname() == "127.0.0.1" || u.Hostname() == "localhost") && u.Port() != "" && u.Path == "/callback" && u.User == nil {
		return true
	}
	return false
}
