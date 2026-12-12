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
		http.Error(w, `{"error":"email, password, and workspace name are required"}`, http.StatusBadRequest)
		return
	}
	if strings.TrimSpace(req.WebsiteURL) != "" {
		http.Error(w, `{"error":"registration request could not be processed"}`, http.StatusBadRequest)
		return
	}

	if err := auth.ValidatePassword(req.Password, req.Email, req.DisplayName, req.WorkspaceName); err != nil {
		msg := err.Error()
		if errors.Is(err, auth.ErrPasswordTooShort) {
			msg = fmt.Sprintf("password must be at least %d characters long", auth.MinPasswordLength)
		}
		http.Error(w, fmt.Sprintf(`{"error":%q}`, msg), http.StatusBadRequest)
		return
	}
	if auth.GetHashAlgo() == auth.AlgoBcrypt && len(req.Password) > auth.MaxBcryptPasswordLength {
		http.Error(w, `{"error":"password exceeds maximum allowed length of 72 bytes"}`, http.StatusBadRequest)
		return
	}

	canonicalEmail, err := auth.ValidateRegistrationEmail(req.Email, c.blockedEmailDomains)
	if err != nil {
		http.Error(w, fmt.Sprintf(`{"error":"%s"}`, err.Error()), http.StatusBadRequest)
		return
	}
	req.Email = canonicalEmail

	if allowed, retryAfter, unavail := c.allowAccountAction(r.Context(), "register_email", hashEmailKey(req.Email)); unavail {
		w.Header().Set("Retry-After", "5")
		http.Error(w, `{"error":"rate limiter unavailable, please retry shortly"}`, http.StatusServiceUnavailable)
		return
	} else if !allowed {
		sec := max(int(retryAfter.Seconds()), 1)
		w.Header().Set("Retry-After", strconv.Itoa(sec))
		http.Error(w, `{"error":"too many registration attempts for this email, please retry later"}`, http.StatusTooManyRequests)
		return
	}

	if c.turnstileSecretKey != "" {
		if strings.TrimSpace(req.TurnstileToken) == "" {
			http.Error(w, `{"error":"bot verification challenge is required"}`, http.StatusBadRequest)
			return
		}
		if err := verifyTurnstileToken(r.Context(), c.turnstileSecretKey, req.TurnstileToken, scandrixMiddleware.ExtractClientIP(r)); err != nil {
			http.Error(w, `{"error":"bot verification challenge failed"}`, http.StatusBadRequest)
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
				http.Error(w, `{"error":"Registration from this network is not permitted. Please disable anonymizers or contact support."}`, http.StatusForbidden)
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
		http.Error(w, `{"error":"database service unavailable"}`, http.StatusServiceUnavailable)
		return
	}

	wsName, displayName, err := c.verificationService.NormalizeWorkspaceAndDisplayName(req.Email, req.DisplayName, req.WorkspaceName)
	if err != nil {
		http.Error(w, fmt.Sprintf(`{"error":%q}`, err.Error()), http.StatusBadRequest)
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

	pwHash, err := auth.HashPassword(req.Password)
	if err != nil {
		if errors.Is(err, auth.ErrPasswordTooLong) {
			http.Error(w, `{"error":"password exceeds maximum allowed length of 72 bytes"}`, http.StatusBadRequest)
			return
		}
		http.Error(w, `{"error":"failed processing credentials"}`, http.StatusInternalServerError)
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
		http.Error(w, `{"error":"Unable to complete registration. Please check your details or sign in."}`, http.StatusBadRequest)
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
		http.Error(w, `{"error":"failed generating tokens"}`, http.StatusInternalServerError)
		return
	}
	if c.repo != nil {
		_ = c.repo.CreateRefreshToken(r.Context(), userID, refreshToken, time.Now().Add(30*24*time.Hour))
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
		http.Error(w, `{"error":"verification token is required"}`, http.StatusBadRequest)
		return
	}
	if c.jwtSecret == "" {
		http.Error(w, `{"error":"email verification service unavailable: security key not configured"}`, http.StatusServiceUnavailable)
		return
	}

	claims, err := auth.VerifyEmailConfirmationToken(req.Token, c.jwtSecret)
	if err != nil {
		http.Error(w, `{"error":"invalid or expired verification token"}`, http.StatusUnauthorized)
		return
	}

	if c.repo != nil {
		var user *database.UserRecord
		if vRepo, ok := c.repo.(verificationTokenRepo); ok {
			verifiedUser, consumeErr := vRepo.ConsumeEmailVerificationTokenAndConfirm(r.Context(), req.Token)
			if consumeErr != nil || verifiedUser == nil {
				http.Error(w, `{"error":"invalid or expired verification token"}`, http.StatusUnauthorized)
				return
			}
			user = verifiedUser
		} else {
			u, getErr := c.repo.GetUserByEmail(r.Context(), claims.Email)
			if getErr != nil || u == nil {
				http.Error(w, `{"error":"invalid or expired verification token"}`, http.StatusUnauthorized)
				return
			}
			if u.Status == "active" {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]string{"message": "Email already confirmed"})
				return
			}
			if u.Status != "pending_email" {
				http.Error(w, `{"error":"invalid or expired verification token"}`, http.StatusUnauthorized)
				return
			}
			if confirmErr := c.repo.ConfirmUserEmail(r.Context(), u.UUID, u.Email); confirmErr != nil {
				http.Error(w, `{"error":"invalid or expired verification token"}`, http.StatusUnauthorized)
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
		http.Error(w, `{"error":"email is required"}`, http.StatusBadRequest)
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
		http.Error(w, `{"error":"rate limiter unavailable, please retry shortly"}`, http.StatusServiceUnavailable)
		return
	} else if !allowed {
		sec := max(int(retryAfter.Seconds()), 1)
		w.Header().Set("Retry-After", strconv.Itoa(sec))
		http.Error(w, `{"error":"too many verification email requests, please retry later"}`, http.StatusTooManyRequests)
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
