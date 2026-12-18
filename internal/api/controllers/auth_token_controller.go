package controllers

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/api/dtos"
	authsvc "github.com/scandrix/backend/internal/api/services/auth"
	"github.com/scandrix/backend/pkg/models"
)

func (c *AuthController) handleRefreshToken(w http.ResponseWriter, r *http.Request) {
	var req dtos.RefreshTokenRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.RefreshToken == "" {
		writeJSONError(w, r, http.StatusBadRequest, "refresh_token is required", nil)
		return
	}
	if c.repo == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "database service unavailable", nil)
		return
	}

	user, newRefresh, err := c.tokenService.RotateRefreshSession(r.Context(), c.repo, req.RefreshToken, 30*24*time.Hour)
	if err != nil {
		switch {
		case errors.Is(err, authsvc.ErrRepositoryUnavailable):
			writeJSONError(w, r, http.StatusServiceUnavailable, "database service unavailable", nil)
		case errors.Is(err, authsvc.ErrRefreshTokenReuse):
			slog.Warn("Security alert: refresh token reuse detected; all active sessions revoked for user")
			writeJSONError(w, r, http.StatusUnauthorized, "security violation: token reuse detected; all active sessions revoked", nil)
		default:
			writeJSONError(w, r, http.StatusUnauthorized, "invalid or expired refresh token", nil)
		}
		return
	}

	userID := user.UUID
	wsID := *user.OrganizationID
	if c.isSAMLRequired(r.Context(), user.Email, wsID) {
		writeSAMLRequiredError(w)
		return
	}
	userRole := models.UserRole(user.Role)

	if err := c.repo.TouchAccountActivity(r.Context(), wsID, user.Email); err != nil {
		slog.Warn("Failed touching user last_active_at on refresh", "workspace_id", wsID, "email_hash", hashEmailKey(user.Email), "error", err)
	}

	newAccess, err := c.authService.GenerateTokenWithEmail(userID, wsID, userRole, user.Email)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed generating rotated tokens", nil)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(authsvc.BuildSessionResponse(
		http.StatusOK,
		newAccess,
		newRefresh,
		c.accessTokenExpiresInSeconds(),
		userID,
		wsID,
		"",
		"",
		userRole,
	))
}

func (c *AuthController) persistRefreshToken(ctx context.Context, userID uuid.UUID, refreshToken string) error {
	if c.repo == nil || strings.TrimSpace(refreshToken) == "" {
		return nil
	}
	return c.repo.CreateRefreshToken(ctx, userID, refreshToken, time.Now().Add(30*24*time.Hour))
}

func (c *AuthController) handleLogout(w http.ResponseWriter, r *http.Request) {
	var req dtos.LogoutRequest
	_ = json.NewDecoder(r.Body).Decode(&req)

	// Cookies are cleared first on every path so the browser drops stale session state immediately.
	setAuthCookie(w, r, "scandrix_token", "", -1)
	setAuthCookie(w, r, "scandrix_cli_code", "", -1)

	if c.repo == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "logout incomplete: the session could not be ended, please retry", nil)
		return
	}

	var accessClaimsUserID uuid.UUID
	if c.authService != nil {
		rawAccess := ""
		if ah := strings.TrimSpace(r.Header.Get("Authorization")); strings.HasPrefix(strings.ToLower(ah), "bearer ") {
			rawAccess = strings.TrimSpace(ah[7:])
		}
		if rawAccess == "" {
			rawAccess = getAuthCookie(r, "scandrix_token")
		}
		if rawAccess != "" {
			if claims, err := c.authService.VerifyToken(rawAccess); err == nil && claims != nil {
				accessClaimsUserID = claims.UserID
			}
		}
	}

	if req.RefreshToken == "" && accessClaimsUserID == uuid.Nil {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"logged out successfully"}`))
		return
	}

	var revokedUserID uuid.UUID
	if req.RefreshToken != "" {
		uid, err := c.tokenService.RevokeSession(r.Context(), c.repo, req.RefreshToken)
		if err != nil {
			if errors.Is(err, authsvc.ErrRevokeRefreshToken) {
				slog.Error("failed to mark refresh token used on logout", "error", err)
				writeJSONError(w, r, http.StatusServiceUnavailable, "logout incomplete: the session could not be ended, please retry", nil)
				return
			}
			if errors.Is(err, authsvc.ErrRevokeAccessTokens) {
				slog.Error("failed to revoke access tokens on logout", "user_id", uid, "error", err)
				writeJSONError(w, r, http.StatusServiceUnavailable, "logout incomplete: the session could not be fully ended, please retry", nil)
				return
			}
			if uid == uuid.Nil {
				slog.Warn("refresh token lookup on logout returned nothing", "error", err)
			}
		}
		revokedUserID = uid
	}

	// Revoke access tokens immediately even when logout was called with only a Bearer/cookie access token (SEC-010).
	if accessClaimsUserID != uuid.Nil && revokedUserID != accessClaimsUserID {
		if err := c.repo.RevokeAccessTokensUpTo(r.Context(), accessClaimsUserID, time.Now().UTC().Unix()); err != nil {
			slog.Error("failed to revoke caller access tokens on logout", "user_id", accessClaimsUserID, "error", err)
			writeJSONError(w, r, http.StatusServiceUnavailable, "logout incomplete: the session could not be fully ended, please retry", nil)
			return
		}
	}

	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"status":"logged out successfully"}`))
}
