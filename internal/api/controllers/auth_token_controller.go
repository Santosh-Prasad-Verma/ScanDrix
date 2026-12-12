package controllers

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/api/dtos"
	authsvc "github.com/scandrix/backend/internal/api/services/auth"
	"github.com/scandrix/backend/pkg/models"
)

func (c *AuthController) handleRefreshToken(w http.ResponseWriter, r *http.Request) {
	var req dtos.RefreshTokenRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.RefreshToken == "" {
		http.Error(w, `{"error":"refresh_token is required"}`, http.StatusBadRequest)
		return
	}
	if c.repo == nil {
		http.Error(w, `{"error":"database service unavailable"}`, http.StatusServiceUnavailable)
		return
	}

	user, newRefresh, err := c.tokenService.RotateRefreshSession(r.Context(), c.repo, req.RefreshToken, 30*24*time.Hour)
	if err != nil {
		switch {
		case errors.Is(err, authsvc.ErrRepositoryUnavailable):
			http.Error(w, `{"error":"database service unavailable"}`, http.StatusServiceUnavailable)
		case errors.Is(err, authsvc.ErrRefreshTokenReuse):
			slog.Warn("Security alert: refresh token reuse detected; all active sessions revoked for user")
			http.Error(w, `{"error":"security violation: token reuse detected; all active sessions revoked"}`, http.StatusUnauthorized)
		default:
			http.Error(w, `{"error":"invalid or expired refresh token"}`, http.StatusUnauthorized)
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
		http.Error(w, `{"error":"failed generating rotated tokens"}`, http.StatusInternalServerError)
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

func (c *AuthController) handleLogout(w http.ResponseWriter, r *http.Request) {
	var req dtos.LogoutRequest
	_ = json.NewDecoder(r.Body).Decode(&req)

	// Cookies are cleared first on every path so the browser drops stale session state immediately.
	setAuthCookie(w, r, "scandrix_token", "", -1)
	setAuthCookie(w, r, "scandrix_cli_code", "", -1)

	if c.repo == nil {
		http.Error(w, `{"error":"logout incomplete: the session could not be ended, please retry"}`, http.StatusServiceUnavailable)
		return
	}
	if req.RefreshToken == "" {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"logged out successfully"}`))
		return
	}

	userID, err := c.tokenService.RevokeSession(r.Context(), c.repo, req.RefreshToken)
	if err != nil {
		if errors.Is(err, authsvc.ErrRevokeRefreshToken) {
			slog.Error("failed to mark refresh token used on logout", "error", err)
			http.Error(w, `{"error":"logout incomplete: the session could not be ended, please retry"}`, http.StatusServiceUnavailable)
			return
		}
		if errors.Is(err, authsvc.ErrRevokeAccessTokens) {
			slog.Error("failed to revoke access tokens on logout", "user_id", userID, "error", err)
			http.Error(w, `{"error":"logout incomplete: the session could not be fully ended, please retry"}`, http.StatusServiceUnavailable)
			return
		}
		if userID == uuid.Nil {
			slog.Warn("refresh token lookup on logout returned nothing", "error", err)
		}
	}

	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"status":"logged out successfully"}`))
}
