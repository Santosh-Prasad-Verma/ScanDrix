package controllers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/api/dtos"
	scandrixMiddleware "github.com/scandrix/backend/internal/api/middleware"
	authsvc "github.com/scandrix/backend/internal/api/services/auth"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/notifications/templates"
	"github.com/scandrix/backend/pkg/models"
)

func (c *AuthController) handleLogin(w http.ResponseWriter, r *http.Request) {
	var req dtos.LoginRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Email == "" || req.Password == "" {
		writeJSONError(w, r, http.StatusBadRequest, "email and password are required", nil)
		return
	}

	clientIP := scandrixMiddleware.ExtractClientIP(r)
	res := c.AuthenticateCredentials(r.Context(), req.Email, req.Password, clientIP)
	if res.Status != CredentialAuthOK {
		writeCredentialAuthFailure(w, res)
		return
	}
	user := res.User

	if user.Status != "active" {
		if user.Status == "pending_email" || user.Status == "pending_verification" || user.Status == "pending" {
			writeJSONError(w, r, http.StatusForbidden, "Please verify your email address to activate your account.", nil)
			return
		}
		writeJSONError(w, r, http.StatusForbidden, "account is not active", nil)
		return
	}

	if user.OrganizationID == nil || *user.OrganizationID == uuid.Nil {
		writeJSONError(w, r, http.StatusForbidden, "user is not assigned to an active workspace", nil)
		return
	}
	userID := user.UUID
	wsID := *user.OrganizationID
	userRole := models.UserRole(user.Role)
	displayName := req.Email

	if c.isSAMLRequired(r.Context(), user.Email, wsID) {
		writeSAMLRequiredError(w)
		return
	}

	if mfaEnabled, mfaErr := c.userHasMFAEnabled(r.Context(), userID); mfaErr != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed checking account security policy", nil)
		return
	} else if mfaEnabled {
		challengeTok, chErr := c.authService.GenerateMFAChallengeToken(userID, wsID, userRole, user.Email)
		if chErr != nil {
			writeJSONError(w, r, http.StatusInternalServerError, "failed generating MFA challenge", nil)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"statusCode":          http.StatusOK,
			"mfaRequired":         true,
			"mfa_required":        true,
			"mfaChallengeToken":   challengeTok,
			"mfa_challenge_token": challengeTok,
			"user": models.AccountProfile{
				ID:          userID,
				WorkspaceID: wsID,
				Email:       user.Email,
				DisplayName: displayName,
				Role:        userRole,
			},
		})
		return
	} else if c.workspaceEnforcesMFA(r.Context(), wsID) {
		writeMFAEnrollmentRequiredError(w)
		return
	}

	if err := c.repo.TouchAccountActivity(r.Context(), wsID, user.Email); err != nil {
		slog.Warn("Failed touching user last_active_at on login", "workspace_id", wsID, "email_hash", hashEmailKey(user.Email), "error", err)
	}

	accessToken, refreshToken, err := c.authService.GenerateTokenPairWithEmail(userID, wsID, userRole, user.Email)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed generating authentication tokens", nil)
		return
	}

	slog.Info("auth.login.success",
		"event", "auth.login.success",
		"client_ip", clientIP,
		"email_hash", hashEmailKey(req.Email),
		"user_id", userID,
		"workspace_id", wsID,
	)

	if c.repo != nil {
		if err := c.persistRefreshToken(r.Context(), userID, refreshToken); err != nil {
			slog.Error("auth.login.refresh_token_persist_failed", "user_id", userID, "error", err)
			writeJSONError(w, r, http.StatusInternalServerError, "failed persisting authentication session", nil)
			return
		}
	}

	setAuthCookie(w, r, "scandrix_token", accessToken, int(auth.DefaultAccessTokenTTL.Seconds()))

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(authsvc.BuildSessionResponse(
		http.StatusOK,
		accessToken,
		refreshToken,
		c.accessTokenExpiresInSeconds(),
		userID,
		wsID,
		req.Email,
		displayName,
		userRole,
	))
}

func (c *AuthController) resolveFrontendURL(r *http.Request) string {
	if origin := r.Header.Get("Origin"); origin != "" {
		if allowed := c.resolveAllowedFrontendOrigin(origin); allowed != "" {
			return allowed
		}
	}
	if referer := r.Header.Get("Referer"); referer != "" {
		if u, err := url.Parse(referer); err == nil && u.Scheme != "" && u.Host != "" {
			if allowed := c.resolveAllowedFrontendOrigin(fmt.Sprintf("%s://%s", u.Scheme, u.Host)); allowed != "" {
				return allowed
			}
		}
	}
	if fe := r.Header.Get("X-Frontend-URL"); fe != "" {
		if allowed := c.resolveAllowedFrontendOrigin(fe); allowed != "" {
			return allowed
		}
	}
	if fe := strings.TrimSpace(os.Getenv("FRONTEND_URL")); fe != "" {
		return strings.TrimRight(fe, "/")
	}
	if fe := strings.TrimSpace(os.Getenv("NEXT_PUBLIC_APP_URL")); fe != "" {
		return strings.TrimRight(fe, "/")
	}
	if c.appBaseURL != "" {
		if strings.Contains(c.appBaseURL, ":8080") {
			return strings.Replace(c.appBaseURL, ":8080", ":3000", 1)
		}
		return strings.TrimRight(c.appBaseURL, "/")
	}
	env := strings.ToLower(strings.TrimSpace(firstNonEmptyOAuthEnv("APP_ENV", "API_NODE_ENV", "ENV")))
	if env == "production" {
		return "https://app.scandrix.dev"
	}
	return "http://localhost:3000"
}

func (c *AuthController) handleForgotPassword(w http.ResponseWriter, r *http.Request) {
	var req dtos.ForgotPasswordRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.Email) == "" {
		writeJSONError(w, r, http.StatusBadRequest, "email is required", nil)
		return
	}
	email := strings.TrimSpace(req.Email)

	w.Header().Set("Content-Type", "application/json")
	const successMsg = `{"status":"if that email exists, a password reset link has been sent"}`

	_, cleanEmail, syntaxErr := auth.ValidateEmailSyntax(email)
	if syntaxErr != nil {
		_, _ = w.Write([]byte(successMsg))
		return
	}

	if allowed, retryAfter, unavail := c.allowAccountAction(r.Context(), "forgot_email", hashEmailKey(cleanEmail)); unavail {
		w.Header().Set("Retry-After", "5")
		writeJSONError(w, r, http.StatusServiceUnavailable, "rate limiter unavailable, please retry shortly", nil)
		return
	} else if !allowed {
		sec := max(int(retryAfter.Seconds()), 1)
		w.Header().Set("Retry-After", strconv.Itoa(sec))
		writeJSONError(w, r, http.StatusTooManyRequests, "too many password reset requests for this email, please retry later", nil)
		return
	}

	if c.repo == nil || c.jwtSecret == "" {
		slog.Warn("auth.password_reset_unconfigured", "has_repo", c.repo != nil, "has_secret", c.jwtSecret != "")
		_, _ = w.Write([]byte(successMsg))
		return
	}

	user, err := c.repo.GetUserByEmail(r.Context(), cleanEmail)
	if err != nil {
		slog.Warn("auth.password_reset_user_not_found", "email_hash", hashEmailKey(cleanEmail), "error", err)
		_, _ = w.Write([]byte(successMsg))
		return
	}
	if strings.EqualFold(user.Status, "inactive") || strings.EqualFold(user.Status, "suspended") || strings.EqualFold(user.Status, "deleted") {
		slog.Warn("auth.password_reset_user_inactive", "user_id", user.UUID, "status", user.Status)
		_, _ = w.Write([]byte(successMsg))
		return
	}

	token, err := auth.CreatePasswordResetToken(user.UUID, user.Email, user.Password, c.jwtSecret, 15*time.Minute)
	if err != nil {
		slog.Error("auth.password_reset_token_create_failed", "email_hash", hashEmailKey(user.Email), "user_id", user.UUID, "error", err)
		_, _ = w.Write([]byte(successMsg))
		return
	}

	resetURL := fmt.Sprintf("%s/reset-password?token=%s", c.resolveFrontendURL(r), token)
	emailDomain := ""
	if at := strings.LastIndex(user.Email, "@"); at != -1 && at+1 < len(user.Email) {
		emailDomain = user.Email[at+1:]
	}
	slog.Info("auth.password_reset_link_generated",
		"user_id", user.UUID,
		"email_domain", emailDomain,
		"request_id", r.Header.Get("X-Request-Id"),
	)

	if c.mailer != nil {
		userAgent := strings.TrimSpace(strings.Map(func(r rune) rune {
			if r < 32 || r == 127 {
				return ' '
			}
			return r
		}, r.UserAgent()))
		if len(userAgent) > 120 {
			userAgent = userAgent[:120]
		}
		details := templates.PasswordResetDetails{
			ResetURL:    resetURL,
			Device:      userAgent,
			IPAddress:   scandrixMiddleware.ExtractClientIP(r),
			RequestedAt: time.Now().UTC(),
		}
		// Dispatch asynchronously so SMTP/API latency never leaks whether an email is registered.
		baseCtx := context.WithoutCancel(r.Context())
		uid := user.UUID
		toEmail := user.Email
		mailerSvc := c.mailer
		go func() {
			sendCtx, cancel := context.WithTimeout(baseCtx, 15*time.Second)
			defer cancel()
			if mailErr := mailerSvc.SendPasswordResetWithDetailsEmail(sendCtx, toEmail, details); mailErr != nil {
				slog.Error("auth.email.password_reset_send_failed", "event", "auth.email.password_reset_send_failed", "user_id", uid, "error", mailErr)
			} else {
				slog.Info("auth.email.password_reset_sent", "user_id", uid)
			}
		}()
	} else {
		slog.Warn("auth.email.mailer_not_configured", "user_id", user.UUID)
	}

	_, _ = w.Write([]byte(successMsg))
}

func (c *AuthController) handleResetPassword(w http.ResponseWriter, r *http.Request) {
	var req dtos.ResetPasswordRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Token == "" || req.NewPassword == "" {
		writeJSONError(w, r, http.StatusBadRequest, "token and new_password are required", nil)
		return
	}
	if len([]rune(req.NewPassword)) < auth.MinPasswordLength {
		writeJSONError(w, r, http.StatusBadRequest, fmt.Sprintf("password must be at least %d characters", auth.MinPasswordLength), nil)
		return
	}
	if c.jwtSecret == "" {
		writeJSONError(w, r, http.StatusServiceUnavailable, "password reset not configured", nil)
		return
	}

	userEmail, err := c.verificationService.ExtractPasswordResetEmail(req.Token)
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, err.Error(), nil)
		return
	}
	if c.repo == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "database service unavailable", nil)
		return
	}

	user, err := c.repo.GetUserByEmail(r.Context(), userEmail)
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid reset token", nil)
		return
	}

	claims, err := auth.VerifyPasswordResetToken(req.Token, user.Password, c.jwtSecret)
	if err != nil {
		switch err {
		case auth.ErrResetTokenExpired:
			writeJSONError(w, r, http.StatusGone, "reset token has expired", nil)
		case auth.ErrResetTokenStale:
			writeJSONError(w, r, http.StatusConflict, "password was already changed; request a new reset link", nil)
		default:
			writeJSONError(w, r, http.StatusBadRequest, "invalid reset token", nil)
		}
		return
	}

	if err := auth.ValidatePassword(req.NewPassword, userEmail); err != nil {
		msg := err.Error()
		if errors.Is(err, auth.ErrPasswordTooShort) {
			msg = fmt.Sprintf("password must be at least %d characters long", auth.MinPasswordLength)
		}
		writeJSONError(w, r, http.StatusBadRequest, msg, nil)
		return
	}
	if auth.GetHashAlgo() == auth.AlgoBcrypt && len(req.NewPassword) > auth.MaxBcryptPasswordLength {
		writeJSONError(w, r, http.StatusBadRequest, "password exceeds maximum allowed length of 72 bytes", nil)
		return
	}

	newHash, err := auth.HashPassword(req.NewPassword)
	if err != nil {
		if errors.Is(err, auth.ErrPasswordTooLong) {
			writeJSONError(w, r, http.StatusBadRequest, "password exceeds maximum allowed length of 72 bytes", nil)
			return
		}
		writeJSONError(w, r, http.StatusInternalServerError, "failed processing new password", nil)
		return
	}

	if prRepo, ok := c.repo.(atomicPasswordResetRepo); ok {
		if resetErr := prRepo.ResetUserPassword(r.Context(), claims.UserID, user.Password, newHash); resetErr != nil {
			if errors.Is(resetErr, database.ErrInvalidRefreshToken) {
				writeJSONError(w, r, http.StatusConflict, "password was already changed; request a new reset link", nil)
				return
			}
			writeJSONError(w, r, http.StatusInternalServerError, "failed updating password", nil)
			return
		}
	} else {
		if err := c.repo.UpdateUserPassword(r.Context(), claims.Email, newHash); err != nil {
			writeJSONError(w, r, http.StatusInternalServerError, "failed updating password", nil)
			return
		}
		_ = c.repo.InvalidateAllUserRefreshTokens(r.Context(), claims.UserID)
		_ = c.repo.RevokeAccessTokensUpTo(r.Context(), claims.UserID, time.Now().UTC().Unix())
	}

	if c.mailer != nil && strings.TrimSpace(claims.Email) != "" {
		lockURL := normalizeMailBaseURL(c.resolveFrontendURL(r)) + "/settings/profile"
		if mailErr := c.mailer.SendPasswordChangedEmail(r.Context(), claims.Email, templates.PasswordChangedDetails{
			RecipientName:  emailLocalPart(claims.Email),
			IPAddress:      scandrixMiddleware.ExtractClientIP(r),
			Device:         sanitizeUserAgentHeader(r),
			ChangedAt:      time.Now().UTC(),
			LockAccountURL: lockURL,
		}); mailErr != nil {
			slog.Warn("auth.email.password_changed_failed", "user_id", claims.UserID, "error", mailErr)
		}
	}

	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"status":"password reset successful"}`))
}
