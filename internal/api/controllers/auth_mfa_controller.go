package controllers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	scandrixMiddleware "github.com/scandrix/backend/internal/api/middleware"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/pkg/models"
)

// mfaRepository captures per-user TOTP enrollment & recovery persistence.
// Defined as a narrow optional interface so existing AuthRepository test mocks
// continue compiling untouched while database.AuthRepository persists to PG.
type atomicBackupCodeVerifier interface {
	VerifyAndConsumeMFABackupCode(ctx context.Context, userID uuid.UUID, rawCode string) (bool, error)
}

func (c *AuthController) isMFAChallengeConsumed(ctx context.Context, jti string) (bool, error) {
	trimmedJTI := strings.TrimSpace(jti)
	if trimmedJTI == "" {
		return true, errors.New("MFA challenge missing JTI")
	}
	if c == nil || c.cacheClient == nil || c.cacheClient.RawClient() == nil {
		slog.Error("shared MFA replay store not configured; failing closed")
		return true, errors.New("shared MFA replay store unavailable")
	}
	exists, err := c.cacheClient.RawClient().Exists(ctx, "auth:mfa_jti:"+trimmedJTI).Result()
	if err != nil {
		return true, err
	}
	return exists > 0, nil
}

func (c *AuthController) consumeMFAChallengeJTI(ctx context.Context, jti string, expiresAt int64) (bool, error) {
	trimmedJTI := strings.TrimSpace(jti)
	if trimmedJTI == "" {
		return false, errors.New("MFA challenge missing JTI")
	}
	if c == nil || c.cacheClient == nil || c.cacheClient.RawClient() == nil {
		slog.Error("shared MFA replay store not configured; failing closed")
		return false, errors.New("shared MFA replay store unavailable")
	}
	ttl := time.Until(time.Unix(expiresAt, 0))
	if ttl <= 0 {
		ttl = 5 * time.Minute
	}
	return c.cacheClient.RawClient().SetNX(ctx, "auth:mfa_jti:"+trimmedJTI, "1", ttl).Result()
}

// consumeTOTPCodeStep marks an RFC 6238 time step as spent in Redis across [-1, 0, +1]
// skew windows (90s TTL) so an intercepted 6-digit TOTP code can never be replayed.
func (c *AuthController) consumeTOTPCodeStep(ctx context.Context, userID uuid.UUID, step int64) (bool, error) {
	if userID == uuid.Nil {
		return false, errors.New("invalid user id for TOTP replay tracking")
	}
	if c == nil || c.cacheClient == nil || c.cacheClient.RawClient() == nil {
		slog.Error("shared TOTP replay store not configured; failing closed")
		return false, errors.New("shared MFA replay store unavailable")
	}
	key := fmt.Sprintf("auth:totp_step:%s:%d", userID.String(), step)
	return c.cacheClient.RawClient().SetNX(ctx, key, "1", 90*time.Second).Result()
}

type mfaRepository interface {
	GetUserMFAState(ctx context.Context, userID uuid.UUID) (*database.UserMFAState, error)
	SetPendingMFASetup(ctx context.Context, userID uuid.UUID, plainSecret string, backupHashes []string) error
	EnableUserMFA(ctx context.Context, userID uuid.UUID) error
	UpdateMFABackupCodes(ctx context.Context, userID uuid.UUID, hashes []string) error
	DisableUserMFA(ctx context.Context, userID uuid.UUID) error
}

func (c *AuthController) mfaRepo() mfaRepository {
	if c == nil || c.repo == nil {
		return nil
	}
	r, ok := c.repo.(mfaRepository)
	if !ok {
		return nil
	}
	return r
}

func (c *AuthController) userHasMFAEnabled(ctx context.Context, userID uuid.UUID) (bool, error) {
	mr := c.mfaRepo()
	if mr == nil || userID == uuid.Nil {
		return false, nil
	}
	state, err := mr.GetUserMFAState(ctx, userID)
	if err != nil {
		return false, err
	}
	return state != nil && state.Enabled && strings.TrimSpace(state.Secret) != "", nil
}

func (c *AuthController) workspaceEnforcesMFA(ctx context.Context, wsID uuid.UUID) bool {
	if c == nil || c.repo == nil || wsID == uuid.Nil {
		return false
	}
	ws, err := c.repo.GetWorkspaceByID(ctx, wsID)
	return err == nil && ws != nil && ws.EnforceMFA
}

func writeMFAEnrollmentRequiredError(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusForbidden)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"statusCode":            http.StatusForbidden,
		"error":                 "Workspace security policy requires multi-factor authentication (TOTP) enrollment before signing in.",
		"code":                  "MFA_ENROLLMENT_REQUIRED",
		"mfaRequired":           true,
		"mfa_required":          true,
		"mfaEnrollmentRequired": true,
	})
}

func (c *AuthController) handleMFAStatus(w http.ResponseWriter, r *http.Request) {
	profile, ok := auth.AccountProfileFromContext(r.Context())
	if !ok || profile == nil || profile.ID == uuid.Nil {
		writeJSONError(w, r, http.StatusUnauthorized, "authentication required", nil)
		return
	}
	mr := c.mfaRepo()
	if mr == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "MFA store is unavailable", nil)
		return
	}
	state, err := mr.GetUserMFAState(r.Context(), profile.ID)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed loading MFA status", nil)
		return
	}
	if state == nil {
		state = &database.UserMFAState{}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"enabled":              state.Enabled,
		"backupCodesRemaining": len(state.BackupCodeHashes),
		"enrolledAt":           state.EnrolledAt,
	})
}

func (c *AuthController) handleMFAEnroll(w http.ResponseWriter, r *http.Request) {
	profile, ok := auth.AccountProfileFromContext(r.Context())
	if !ok || profile == nil || profile.ID == uuid.Nil {
		writeJSONError(w, r, http.StatusUnauthorized, "authentication required", nil)
		return
	}
	mr := c.mfaRepo()
	if mr == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "MFA store is unavailable", nil)
		return
	}

	existing, err := mr.GetUserMFAState(r.Context(), profile.ID)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed inspecting MFA state", nil)
		return
	}
	if existing != nil && existing.Enabled {
		writeJSONError(w, r, http.StatusConflict, "two-factor authentication is already active; disable it first before re-enrolling", nil)
		return
	}

	secret, err := auth.GenerateTOTPSecret()
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed generating authenticator secret", nil)
		return
	}
	plainCodes, hashes, err := auth.GenerateBackupCodes(8)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed generating backup recovery codes", nil)
		return
	}

	if err := mr.SetPendingMFASetup(r.Context(), profile.ID, secret, hashes); err != nil {
		slog.Error("auth.mfa.enroll_persist_failed", "user_id", profile.ID, "error", err)
		writeJSONError(w, r, http.StatusInternalServerError, "failed storing MFA enrollment secret", nil)
		return
	}

	email := profile.Email
	if email == "" && c.repo != nil {
		if u, uErr := c.repo.GetUserByID(r.Context(), profile.ID); uErr == nil && u != nil {
			email = u.Email
		}
	}
	otpauthURL := auth.BuildTOTPURI("ScanDrix", email, secret)

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"secret":      secret,
		"otpauthUrl":  otpauthURL,
		"backupCodes": plainCodes,
		"enabled":     false,
	})
}

func (c *AuthController) handleMFAVerifySetup(w http.ResponseWriter, r *http.Request) {
	profile, ok := auth.AccountProfileFromContext(r.Context())
	if !ok || profile == nil || profile.ID == uuid.Nil {
		writeJSONError(w, r, http.StatusUnauthorized, "authentication required", nil)
		return
	}
	mr := c.mfaRepo()
	if mr == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "MFA store is unavailable", nil)
		return
	}

	var req struct {
		Code string `json:"code"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.Code) == "" {
		writeJSONError(w, r, http.StatusBadRequest, "verification code is required", nil)
		return
	}

	state, err := mr.GetUserMFAState(r.Context(), profile.ID)
	if err != nil || state == nil || strings.TrimSpace(state.Secret) == "" {
		writeJSONError(w, r, http.StatusBadRequest, "no pending MFA enrollment found", nil)
		return
	}

	valid, step, verifyErr := auth.VerifyTOTPCodeWithStep(state.Secret, req.Code, time.Now().UTC())
	if verifyErr != nil || !valid {
		writeJSONError(w, r, http.StatusUnauthorized, "invalid authenticator verification code", nil)
		return
	}
	if claimed, stepErr := c.consumeTOTPCodeStep(r.Context(), profile.ID, step); stepErr != nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "MFA verification service temporarily unavailable", nil)
		return
	} else if !claimed {
		writeJSONError(w, r, http.StatusUnauthorized, "authenticator code has already been used; wait for the next code", nil)
		return
	}

	if err := mr.EnableUserMFA(r.Context(), profile.ID); err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed activating two-factor authentication", nil)
		return
	}

	slog.Info("auth.mfa.enabled", "user_id", profile.ID, "workspace_id", profile.WorkspaceID)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"enabled":              true,
		"backupCodesRemaining": len(state.BackupCodeHashes),
	})
}

func (c *AuthController) handleMFADisable(w http.ResponseWriter, r *http.Request) {
	profile, ok := auth.AccountProfileFromContext(r.Context())
	if !ok || profile == nil || profile.ID == uuid.Nil {
		writeJSONError(w, r, http.StatusUnauthorized, "authentication required", nil)
		return
	}
	mr := c.mfaRepo()
	if mr == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "MFA store is unavailable", nil)
		return
	}
	if c.workspaceEnforcesMFA(r.Context(), profile.WorkspaceID) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"statusCode": http.StatusForbidden,
			"error":      "Workspace security policy enforces mandatory multi-factor authentication; disabling MFA is prohibited.",
			"code":       "MFA_ENFORCED_BY_WORKSPACE",
		})
		return
	}

	var req struct {
		Password string `json:"password"`
		Code     string `json:"code"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.Code) == "" {
		writeJSONError(w, r, http.StatusBadRequest, "current authenticator or backup code is required", nil)
		return
	}

	acctEmail := strings.TrimSpace(profile.Email)
	if c.repo != nil {
		u, err := c.repo.GetUserByID(r.Context(), profile.ID)
		if err != nil || u == nil {
			writeJSONError(w, r, http.StatusUnauthorized, "account lookup failed", nil)
			return
		}
		if strings.TrimSpace(u.Email) != "" {
			acctEmail = strings.TrimSpace(u.Email)
		}
		if acctEmail != "" {
			if locked, retryAfter := c.IsAccountLocked(r.Context(), acctEmail); locked {
				writeCredentialAuthFailure(w, CredentialAuthResult{
					Status:     CredentialAuthLocked,
					RetryAfter: retryAfter,
				})
				return
			}
		}
		if strings.TrimSpace(u.Password) != "" {
			if req.Password == "" || !auth.VerifyPassword(req.Password, u.Password) {
				if locked, retryAfter := c.RecordFailedLogin(r.Context(), acctEmail); locked {
					writeCredentialAuthFailure(w, CredentialAuthResult{
						Status:     CredentialAuthLocked,
						RetryAfter: retryAfter,
					})
					return
				}
				writeJSONError(w, r, http.StatusUnauthorized, "current password is incorrect", nil)
				return
			}
		}
	} else if acctEmail != "" {
		if locked, retryAfter := c.IsAccountLocked(r.Context(), acctEmail); locked {
			writeCredentialAuthFailure(w, CredentialAuthResult{
				Status:     CredentialAuthLocked,
				RetryAfter: retryAfter,
			})
			return
		}
	}

	state, err := mr.GetUserMFAState(r.Context(), profile.ID)
	if err != nil || state == nil || !state.Enabled {
		writeJSONError(w, r, http.StatusBadRequest, "two-factor authentication is not enabled", nil)
		return
	}

	totpOK, totpStep, _ := auth.VerifyTOTPCodeWithStep(state.Secret, req.Code, time.Now().UTC())
	if totpOK {
		if claimed, stepErr := c.consumeTOTPCodeStep(r.Context(), profile.ID, totpStep); stepErr != nil {
			writeJSONError(w, r, http.StatusServiceUnavailable, "MFA verification service temporarily unavailable", nil)
			return
		} else if !claimed {
			writeJSONError(w, r, http.StatusUnauthorized, "authenticator code has already been used; wait for the next code", nil)
			return
		}
	} else {
		if _, backupOK := auth.VerifyAndConsumeBackupCode(req.Code, state.BackupCodeHashes); !backupOK {
			if locked, retryAfter := c.RecordFailedLogin(r.Context(), acctEmail); locked {
				writeCredentialAuthFailure(w, CredentialAuthResult{
					Status:     CredentialAuthLocked,
					RetryAfter: retryAfter,
				})
				return
			}
			writeJSONError(w, r, http.StatusUnauthorized, "invalid authenticator or backup recovery code", nil)
			return
		}
	}
	c.ClearFailedLogins(r.Context(), acctEmail)

	if err := mr.DisableUserMFA(r.Context(), profile.ID); err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed disabling two-factor authentication", nil)
		return
	}

	slog.Info("auth.mfa.disabled", "user_id", profile.ID, "workspace_id", profile.WorkspaceID)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"enabled": false,
	})
}

func (c *AuthController) handleMFAChallenge(w http.ResponseWriter, r *http.Request) {
	if c.authService == nil || c.repo == nil || c.mfaRepo() == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "MFA verification service is unavailable", nil)
		return
	}

	var req struct {
		ChallengeToken      string `json:"mfaChallengeToken"`
		SnakeChallengeToken string `json:"mfa_challenge_token"`
		Code                string `json:"code"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid request body", nil)
		return
	}
	tok := strings.TrimSpace(req.ChallengeToken)
	if tok == "" {
		tok = strings.TrimSpace(req.SnakeChallengeToken)
	}
	if tok == "" || strings.TrimSpace(req.Code) == "" {
		writeJSONError(w, r, http.StatusBadRequest, "mfaChallengeToken and verification code are required", nil)
		return
	}

	claims, err := c.authService.VerifyMFAChallengeToken(tok)
	if err != nil || claims == nil {
		status := http.StatusUnauthorized
		if errors.Is(err, auth.ErrInvalidMFAChallenge) {
			writeJSONError(w, r, status, "invalid or expired MFA challenge", nil)
			return
		}
		writeJSONError(w, r, status, "invalid MFA challenge", nil)
		return
	}
	if consumed, jtiErr := c.isMFAChallengeConsumed(r.Context(), claims.JTI); jtiErr != nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "MFA verification service temporarily unavailable", nil)
		return
	} else if consumed {
		writeJSONError(w, r, http.StatusUnauthorized, "MFA challenge has already been used; please log in again", nil)
		return
	}

	user, err := c.repo.GetUserByID(r.Context(), claims.UserID)
	if err != nil || user == nil || user.Status != "active" {
		writeJSONError(w, r, http.StatusUnauthorized, "account is inactive or unavailable", nil)
		return
	}

	clientIP := scandrixMiddleware.ExtractClientIP(r)
	if locked, retryAfter := c.IsAccountLocked(r.Context(), user.Email); locked {
		writeCredentialAuthFailure(w, CredentialAuthResult{
			Status:     CredentialAuthLocked,
			RetryAfter: retryAfter,
		})
		return
	}

	wsID := claims.WorkspaceID
	if user.OrganizationID != nil && *user.OrganizationID != uuid.Nil {
		wsID = *user.OrganizationID
	}
	if c.isSAMLRequired(r.Context(), user.Email, wsID) {
		writeSAMLRequiredError(w)
		return
	}

	mr := c.mfaRepo()
	state, err := mr.GetUserMFAState(r.Context(), user.UUID)
	if err != nil || state == nil || !state.Enabled || strings.TrimSpace(state.Secret) == "" {
		writeJSONError(w, r, http.StatusUnauthorized, "MFA is not configured on this account", nil)
		return
	}

	totpOK, totpStep, _ := auth.VerifyTOTPCodeWithStep(state.Secret, req.Code, time.Now().UTC())
	usedBackup := false
	if totpOK {
		if claimed, stepErr := c.consumeTOTPCodeStep(r.Context(), user.UUID, totpStep); stepErr != nil {
			writeJSONError(w, r, http.StatusServiceUnavailable, "MFA verification service temporarily unavailable", nil)
			return
		} else if !claimed {
			writeJSONError(w, r, http.StatusUnauthorized, "authenticator code has already been used; wait for the next code", nil)
			return
		}
	} else {
		if atomicMR, hasAtomic := mr.(atomicBackupCodeVerifier); hasAtomic {
			backupOK, bErr := atomicMR.VerifyAndConsumeMFABackupCode(r.Context(), user.UUID, req.Code)
			if bErr != nil {
				writeJSONError(w, r, http.StatusInternalServerError, "failed verifying backup code", nil)
				return
			}
			if !backupOK {
				locked, retryAfter := c.RecordFailedLogin(r.Context(), user.Email)
				slog.Warn("auth.mfa.challenge_failed",
					"client_ip", clientIP,
					"email_hash", hashEmailKey(user.Email),
					"user_id", user.UUID,
					"locked", locked,
				)
				if locked {
					writeCredentialAuthFailure(w, CredentialAuthResult{
						Status:     CredentialAuthLocked,
						RetryAfter: retryAfter,
					})
					return
				}
				writeJSONError(w, r, http.StatusUnauthorized, "invalid authenticator or backup code", nil)
				return
			}
			usedBackup = true
		} else {
			remaining, backupOK := auth.VerifyAndConsumeBackupCode(req.Code, state.BackupCodeHashes)
			if !backupOK {
				locked, retryAfter := c.RecordFailedLogin(r.Context(), user.Email)
				slog.Warn("auth.mfa.challenge_failed",
					"client_ip", clientIP,
					"email_hash", hashEmailKey(user.Email),
					"user_id", user.UUID,
					"locked", locked,
				)
				if locked {
					writeCredentialAuthFailure(w, CredentialAuthResult{
						Status:     CredentialAuthLocked,
						RetryAfter: retryAfter,
					})
					return
				}
				writeJSONError(w, r, http.StatusUnauthorized, "invalid authenticator or backup code", nil)
				return
			}
			usedBackup = true
			if err := mr.UpdateMFABackupCodes(r.Context(), user.UUID, remaining); err != nil {
				writeJSONError(w, r, http.StatusInternalServerError, "failed recording backup code usage", nil)
				return
			}
		}
	}

	// Atomically burn the MFA challenge JTI so step-2 cannot be replayed across concurrent requests.
	if claimed, cErr := c.consumeMFAChallengeJTI(r.Context(), claims.JTI, claims.ExpiresAt); cErr != nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "MFA verification service temporarily unavailable", nil)
		return
	} else if !claimed {
		writeJSONError(w, r, http.StatusUnauthorized, "MFA challenge has already been used; please log in again", nil)
		return
	}

	c.ClearFailedLogins(r.Context(), user.Email)
	userRole := models.UserRole(user.Role)
	accessToken, refreshToken, err := c.authService.GenerateTokenPairWithEmail(user.UUID, wsID, userRole, user.Email)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed generating authentication tokens", nil)
		return
	}
	if c.repo != nil {
		if err := c.persistRefreshToken(r.Context(), user.UUID, refreshToken); err != nil {
			slog.Error("auth.mfa.refresh_token_persist_failed", "user_id", user.UUID, "error", err)
			writeJSONError(w, r, http.StatusInternalServerError, "failed persisting authentication session", nil)
			return
		}
		_ = c.repo.TouchAccountActivity(r.Context(), wsID, user.Email)
	}

	slog.Info("auth.mfa.challenge_success",
		"client_ip", clientIP,
		"email_hash", hashEmailKey(user.Email),
		"user_id", user.UUID,
		"used_backup_code", usedBackup,
	)

	setAuthCookie(w, r, "scandrix_token", accessToken, int(auth.DefaultAccessTokenTTL.Seconds()))
	expiresIn := c.authService.AccessTokenExpiresIn()

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"statusCode":   http.StatusOK,
		"accessToken":  accessToken,
		"refreshToken": refreshToken,
		"tokenType":    "Bearer",
		"expiresIn":    expiresIn,
		"user": models.AccountProfile{
			ID:          user.UUID,
			WorkspaceID: wsID,
			Email:       user.Email,
			DisplayName: user.Email,
			Role:        userRole,
		},
	})
}

func (c *AuthController) handleMFARegenerateBackupCodes(w http.ResponseWriter, r *http.Request) {
	profile, ok := auth.AccountProfileFromContext(r.Context())
	if !ok || profile == nil || profile.ID == uuid.Nil {
		writeJSONError(w, r, http.StatusUnauthorized, "authentication required", nil)
		return
	}
	mr := c.mfaRepo()
	if mr == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "MFA store is unavailable", nil)
		return
	}

	var req struct {
		Password string `json:"password"`
		Code     string `json:"code"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.Code) == "" {
		writeJSONError(w, r, http.StatusBadRequest, "current 6-digit authenticator code is required", nil)
		return
	}

	acctEmail := strings.TrimSpace(profile.Email)
	if c.repo != nil {
		u, err := c.repo.GetUserByID(r.Context(), profile.ID)
		if err != nil || u == nil {
			writeJSONError(w, r, http.StatusUnauthorized, "account lookup failed", nil)
			return
		}
		if strings.TrimSpace(u.Email) != "" {
			acctEmail = strings.TrimSpace(u.Email)
		}
		if acctEmail != "" {
			if locked, retryAfter := c.IsAccountLocked(r.Context(), acctEmail); locked {
				writeCredentialAuthFailure(w, CredentialAuthResult{
					Status:     CredentialAuthLocked,
					RetryAfter: retryAfter,
				})
				return
			}
		}
		if strings.TrimSpace(u.Password) != "" {
			if req.Password == "" || !auth.VerifyPassword(req.Password, u.Password) {
				if locked, retryAfter := c.RecordFailedLogin(r.Context(), acctEmail); locked {
					writeCredentialAuthFailure(w, CredentialAuthResult{
						Status:     CredentialAuthLocked,
						RetryAfter: retryAfter,
					})
					return
				}
				writeJSONError(w, r, http.StatusUnauthorized, "current password is incorrect", nil)
				return
			}
		}
	} else if acctEmail != "" {
		if locked, retryAfter := c.IsAccountLocked(r.Context(), acctEmail); locked {
			writeCredentialAuthFailure(w, CredentialAuthResult{
				Status:     CredentialAuthLocked,
				RetryAfter: retryAfter,
			})
			return
		}
	}

	state, err := mr.GetUserMFAState(r.Context(), profile.ID)
	if err != nil || state == nil || !state.Enabled || strings.TrimSpace(state.Secret) == "" {
		writeJSONError(w, r, http.StatusBadRequest, "two-factor authentication is not enabled", nil)
		return
	}
	valid, totpStep, _ := auth.VerifyTOTPCodeWithStep(state.Secret, req.Code, time.Now().UTC())
	if !valid {
		if locked, retryAfter := c.RecordFailedLogin(r.Context(), acctEmail); locked {
			writeCredentialAuthFailure(w, CredentialAuthResult{
				Status:     CredentialAuthLocked,
				RetryAfter: retryAfter,
			})
			return
		}
		writeJSONError(w, r, http.StatusUnauthorized, "invalid authenticator code", nil)
		return
	}
	if claimed, stepErr := c.consumeTOTPCodeStep(r.Context(), profile.ID, totpStep); stepErr != nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "MFA verification service temporarily unavailable", nil)
		return
	} else if !claimed {
		writeJSONError(w, r, http.StatusUnauthorized, "authenticator code has already been used; wait for the next code", nil)
		return
	}
	c.ClearFailedLogins(r.Context(), acctEmail)

	plainCodes, hashes, err := auth.GenerateBackupCodes(8)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed generating backup recovery codes", nil)
		return
	}
	if err := mr.UpdateMFABackupCodes(r.Context(), profile.ID, hashes); err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed updating backup recovery codes", nil)
		return
	}

	slog.Info("auth.mfa.backup_codes_regenerated", "user_id", profile.ID, "workspace_id", profile.WorkspaceID)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"backupCodes":          plainCodes,
		"backupCodesRemaining": len(hashes),
	})
}
