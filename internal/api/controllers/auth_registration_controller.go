package controllers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/api/dtos"
	scandrixMiddleware "github.com/scandrix/backend/internal/api/middleware"
	authsvc "github.com/scandrix/backend/internal/api/services/auth"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/pkg/models"
)

func (c *AuthController) handleRegister(w http.ResponseWriter, r *http.Request) {
	var req dtos.RegisterRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Email == "" || req.Password == "" {
		writeJSONError(w, r, http.StatusBadRequest, "email, password, and workspace name are required", nil)
		return
	}
	if strings.TrimSpace(req.WebsiteURL) != "" {
		writeJSONError(w, r, http.StatusBadRequest, "registration request could not be processed", nil)
		return
	}

	if err := auth.ValidatePassword(req.Password, req.Email, req.DisplayName, req.WorkspaceName); err != nil {
		msg := err.Error()
		if errors.Is(err, auth.ErrPasswordTooShort) {
			msg = fmt.Sprintf("password must be at least %d characters long", auth.MinPasswordLength)
		}
		writeJSONError(w, r, http.StatusBadRequest, msg, nil)
		return
	}
	if auth.GetHashAlgo() == auth.AlgoBcrypt && len(req.Password) > auth.MaxBcryptPasswordLength {
		writeJSONError(w, r, http.StatusBadRequest, "password exceeds maximum allowed length of 72 bytes", nil)
		return
	}

	canonicalEmail, err := auth.ValidateRegistrationEmail(req.Email, c.blockedEmailDomains)
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, err.Error(), nil)
		return
	}
	req.Email = canonicalEmail

	if allowed, retryAfter, unavail := c.allowAccountAction(r.Context(), "register_email", hashEmailKey(req.Email)); unavail {
		w.Header().Set("Retry-After", "5")
		writeJSONError(w, r, http.StatusServiceUnavailable, "rate limiter unavailable, please retry shortly", nil)
		return
	} else if !allowed {
		sec := max(int(retryAfter.Seconds()), 1)
		w.Header().Set("Retry-After", strconv.Itoa(sec))
		writeJSONError(w, r, http.StatusTooManyRequests, "too many registration attempts for this email, please retry later", nil)
		return
	}

	if c.turnstileSecretKey == "" {
		if isProductionEnv() {
			slog.Error("auth.register.turnstile_not_configured_in_production")
			writeJSONError(w, r, http.StatusServiceUnavailable, "bot verification service unavailable", nil)
			return
		}
	} else {
		if strings.TrimSpace(req.TurnstileToken) == "" {
			writeJSONError(w, r, http.StatusBadRequest, "bot verification challenge is required", nil)
			return
		}
		verifyFn := verifyTurnstileToken
		if c.turnstileVerifyFn != nil {
			verifyFn = c.turnstileVerifyFn
		}
		if err := verifyFn(r.Context(), c.turnstileSecretKey, req.TurnstileToken, scandrixMiddleware.ExtractClientIP(r)); err != nil {
			writeJSONError(w, r, http.StatusBadRequest, "bot verification challenge failed", nil)
			return
		}
	}

	if c.ipInspector != nil && c.ipInspector.IsEnabled() {
		clientIP := scandrixMiddleware.ExtractClientIP(r)
		if assessment, ipErr := c.ipInspector.AssessIP(r.Context(), clientIP); ipErr != nil {
			slog.Warn("auth.register.ip_intelligence_failed_open", "error", ipErr)
		} else if assessment != nil {
			if assessment.Blocked {
				slog.Warn("auth.register.blocked_by_ip_intelligence",
					"country", assessment.CountryCode,
					"eu", assessment.IsEuropeanUnion,
					"asn", assessment.ASN,
					"reasons", assessment.RiskReasons,
				)
				writeJSONError(w, r, http.StatusForbidden, "Registration from this network is not permitted. Please disable anonymizers or contact support.", nil)
				return
			}
			slog.Debug("auth.register.ip_intelligence_ok",
				"country", assessment.CountryCode,
				"eu", assessment.IsEuropeanUnion,
				"asn", assessment.ASN,
				"hosting", assessment.IsHosting,
			)
		}
	}

	if c.repo == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "database service unavailable", nil)
		return
	}

	wsName, displayName, err := c.verificationService.NormalizeWorkspaceAndDisplayName(req.Email, req.DisplayName, req.WorkspaceName)
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, err.Error(), nil)
		return
	}

	wsID := uuid.New()
	userRole := models.RoleOwner
	ws := &models.Workspace{
		ID:        wsID,
		Slug:      auth.SlugifyWorkspaceName(wsName) + "-" + wsID.String()[:8],
		Name:      wsName,
		Status:    models.TenantStatusActive,
		CreatedAt: time.Now().UTC(),
		UpdatedAt: time.Now().UTC(),
	}

	pwHash, err := auth.HashPasswordWithContext(r.Context(), req.Password)
	if err != nil {
		if errors.Is(err, auth.ErrHashConcurrencySaturated) {
			w.Header().Set("Retry-After", "2")
			writeJSONError(w, r, http.StatusServiceUnavailable, "authentication service busy, please retry shortly", nil)
			return
		}
		if errors.Is(err, auth.ErrPasswordTooLong) {
			writeJSONError(w, r, http.StatusBadRequest, "password exceeds maximum allowed length of 72 bytes", nil)
			return
		}
		writeJSONError(w, r, http.StatusInternalServerError, "failed processing credentials", nil)
		return
	}

	if c.isSAMLRequired(r.Context(), req.Email, uuid.Nil) {
		writeSAMLRequiredError(w)
		return
	}

	initialStatus := "active"
	if c.requireEmailVerification {
		initialStatus = "pending_email"
	}

	var user *database.UserRecord
	if atomicRepo, ok := c.repo.(atomicWorkspaceRegisterRepo); ok {
		user, err = atomicRepo.CreateWorkspaceWithUserAndStatus(r.Context(), ws, req.Email, pwHash, "owner", displayName, initialStatus)
	} else {
		user, err = c.repo.CreateWorkspaceWithUser(r.Context(), ws, req.Email, pwHash, "owner", displayName)
		if err == nil && c.requireEmailVerification {
			if statusErr := c.repo.UpdateUserStatus(r.Context(), user.UUID, "pending_email"); statusErr != nil {
				slog.Error("Failed setting user status to pending_email", "user_id", user.UUID, "error", statusErr)
			}
		}
	}
	if err != nil {
		slog.Warn("User registration failed", "email_hash", hashEmailKey(req.Email), "error", err)
		if c.requireEmailVerification {
			writePendingEmailVerificationResponse(w)
			return
		}
		writeJSONError(w, r, http.StatusBadRequest, "Unable to complete registration. Please check your details or sign in.", nil)
		return
	}
	userID := user.UUID

	if mktRepo, ok := c.repo.(interface {
		SetUserMarketingPreference(ctx context.Context, userID uuid.UUID, optedIn bool) error
	}); ok && mktRepo != nil {
		if mktErr := mktRepo.SetUserMarketingPreference(r.Context(), userID, req.MarketingOptIn); mktErr != nil {
			slog.Warn("Failed recording marketing opt-in preference at registration", "user_id", userID, "error", mktErr)
		}
	}

	if c.requireEmailVerification {
		if c.jwtSecret != "" {
			if confirmURL, tokErr := c.verificationService.IssueEmailConfirmation(r.Context(), userID, req.Email, c.jwtSecret, c.appBaseURL, c.repo); tokErr == nil && c.mailer != nil {
				c.dispatchEmailConfirmationAsync(req.Email, confirmURL, "auth.email.confirmation_send_failed")
			}
		}
		writePendingEmailVerificationResponse(w)
		return
	}

	accessToken, refreshToken, err := c.authService.GenerateTokenPairWithEmail(userID, wsID, userRole, req.Email)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed generating tokens", nil)
		return
	}
	if c.repo != nil {
		if err := c.persistRefreshToken(r.Context(), userID, refreshToken); err != nil {
			slog.Error("auth.register.refresh_token_persist_failed", "user_id", userID, "error", err)
			writeJSONError(w, r, http.StatusInternalServerError, "failed persisting authentication session", nil)
			return
		}
	}
	if c.mailer != nil {
		dashURL := fmt.Sprintf("%s/dashboard", c.appBaseURL)
		if mailErr := c.mailer.SendNewUserWelcomeEmail(r.Context(), req.Email, displayName, dashURL); mailErr != nil {
			slog.Error("auth.email.welcome_send_failed", "event", "auth.email.welcome_send_failed", "email_hash", hashEmailKey(req.Email), "error", mailErr)
		}
	}
	c.initializeWorkspaceTrialOnActivation(r.Context(), wsID, req.Email, displayName, wsName)

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(authsvc.BuildSessionResponse(
		http.StatusCreated,
		accessToken,
		refreshToken,
		c.accessTokenExpiresInSeconds(),
		userID,
		wsID,
		req.Email,
		req.DisplayName,
		userRole,
	))
}

func writePendingEmailVerificationResponse(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"statusCode":                http.StatusCreated,
		"message":                   "If this email is eligible, please check your inbox for verification instructions to continue.",
		"requiresEmailVerification": true,
	})
}

// HandleCheckEmail returns a constant non-enumerating response so unauthenticated callers
// cannot harvest registered email addresses.
func (c *AuthController) HandleCheckEmail(w http.ResponseWriter, r *http.Request) {
	_ = r
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"available": true,
		"message":   "If this email is eligible, you can proceed to sign up or sign in.",
	})
}

func (c *AuthController) handleConfirmEmail(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Token string `json:"token"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Token == "" {
		writeJSONError(w, r, http.StatusBadRequest, "verification token is required", nil)
		return
	}
	if c.jwtSecret == "" {
		writeJSONError(w, r, http.StatusServiceUnavailable, "email verification service unavailable: security key not configured", nil)
		return
	}

	claims, err := auth.VerifyEmailConfirmationToken(req.Token, c.jwtSecret)
	if err != nil {
		writeJSONError(w, r, http.StatusUnauthorized, "invalid or expired verification token", nil)
		return
	}

	if c.repo != nil {
		var user *database.UserRecord
		if vRepo, ok := c.repo.(verificationTokenRepo); ok {
			verifiedUser, consumeErr := vRepo.ConsumeEmailVerificationTokenAndConfirm(r.Context(), req.Token)
			if consumeErr != nil || verifiedUser == nil {
				writeJSONError(w, r, http.StatusUnauthorized, "invalid or expired verification token", nil)
				return
			}
			user = verifiedUser
		} else {
			u, getErr := c.repo.GetUserByEmail(r.Context(), claims.Email)
			if getErr != nil || u == nil {
				writeJSONError(w, r, http.StatusUnauthorized, "invalid or expired verification token", nil)
				return
			}
			if u.Status == "active" {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]string{"message": "Email already confirmed"})
				return
			}
			if u.Status != "pending_email" {
				writeJSONError(w, r, http.StatusUnauthorized, "invalid or expired verification token", nil)
				return
			}
			if confirmErr := c.repo.ConfirmUserEmail(r.Context(), u.UUID, u.Email); confirmErr != nil {
				writeJSONError(w, r, http.StatusUnauthorized, "invalid or expired verification token", nil)
				return
			}
			user = u
		}
		if c.mailer != nil {
			dashURL := fmt.Sprintf("%s/dashboard", c.appBaseURL)
			recipientName := emailLocalPart(user.Email)
			if mailErr := c.mailer.SendNewUserWelcomeEmail(r.Context(), user.Email, recipientName, dashURL); mailErr != nil {
				slog.Error("auth.email.welcome_send_failed", "event", "auth.email.welcome_send_failed", "email_hash", hashEmailKey(user.Email), "user_id", user.UUID, "error", mailErr)
			}
		}
		if user.OrganizationID != nil && *user.OrganizationID != uuid.Nil {
			orgName := "Your Workspace"
			if wsRec, wsErr := c.repo.GetWorkspaceByID(r.Context(), *user.OrganizationID); wsErr == nil && wsRec != nil && strings.TrimSpace(wsRec.Name) != "" {
				orgName = wsRec.Name
			}
			c.initializeWorkspaceTrialOnActivation(r.Context(), *user.OrganizationID, user.Email, emailLocalPart(user.Email), orgName)
		}
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{"message": "Email confirmed successfully"})
}

func (c *AuthController) handleResendEmail(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Email string `json:"email"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.Email) == "" {
		writeJSONError(w, r, http.StatusBadRequest, "email is required", nil)
		return
	}

	_, cleanEmail, syntaxErr := auth.ValidateEmailSyntax(req.Email)
	if syntaxErr != nil {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"message": "Verification email sent"})
		return
	}

	if allowed, retryAfter, unavail := c.allowAccountAction(r.Context(), "resend_email", hashEmailKey(cleanEmail)); unavail {
		w.Header().Set("Retry-After", "5")
		writeJSONError(w, r, http.StatusServiceUnavailable, "rate limiter unavailable, please retry shortly", nil)
		return
	} else if !allowed {
		sec := max(int(retryAfter.Seconds()), 1)
		w.Header().Set("Retry-After", strconv.Itoa(sec))
		writeJSONError(w, r, http.StatusTooManyRequests, "too many verification email requests, please retry later", nil)
		return
	}

	if c.repo != nil && c.jwtSecret != "" {
		if user, err := c.repo.GetUserByEmail(r.Context(), cleanEmail); err == nil && user != nil && user.Status == "pending_email" {
			if confirmURL, tokErr := c.verificationService.IssueEmailConfirmation(r.Context(), user.UUID, user.Email, c.jwtSecret, c.appBaseURL, c.repo); tokErr == nil && c.mailer != nil {
				c.dispatchEmailConfirmationAsync(user.Email, confirmURL, "auth.email.confirmation_resend_failed")
			}
		}
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{"message": "Verification email sent"})
}
