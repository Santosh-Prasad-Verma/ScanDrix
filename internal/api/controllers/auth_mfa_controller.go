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

func (c *AuthController) handleMFAStatus(w http.ResponseWriter, r *http.Request) {
	profile, ok := auth.AccountProfileFromContext(r.Context())
	if !ok || profile == nil || profile.ID == uuid.Nil {
		http.Error(w, `{"error":"authentication required"}`, http.StatusUnauthorized)
		return
	}
	mr := c.mfaRepo()
	if mr == nil {
		http.Error(w, `{"error":"MFA store is unavailable"}`, http.StatusServiceUnavailable)
		return
	}
	state, err := mr.GetUserMFAState(r.Context(), profile.ID)
	if err != nil {
		http.Error(w, `{"error":"failed loading MFA status"}`, http.StatusInternalServerError)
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
		http.Error(w, `{"error":"authentication required"}`, http.StatusUnauthorized)
		return
	}
	mr := c.mfaRepo()
	if mr == nil {
		http.Error(w, `{"error":"MFA store is unavailable"}`, http.StatusServiceUnavailable)
		return
	}

	existing, err := mr.GetUserMFAState(r.Context(), profile.ID)
	if err != nil {
		http.Error(w, `{"error":"failed inspecting MFA state"}`, http.StatusInternalServerError)
		return
	}
	if existing != nil && existing.Enabled {
		http.Error(w, `{"error":"two-factor authentication is already active; disable it first before re-enrolling"}`, http.StatusConflict)
		return
	}

	secret, err := auth.GenerateTOTPSecret()
	if err != nil {
		http.Error(w, `{"error":"failed generating authenticator secret"}`, http.StatusInternalServerError)
		return
	}
	plainCodes, hashes, err := auth.GenerateBackupCodes(8)
	if err != nil {
		http.Error(w, `{"error":"failed generating backup recovery codes"}`, http.StatusInternalServerError)
		return
	}

	if err := mr.SetPendingMFASetup(r.Context(), profile.ID, secret, hashes); err != nil {
		slog.Error("auth.mfa.enroll_persist_failed", "user_id", profile.ID, "error", err)
		http.Error(w, `{"error":"failed storing MFA enrollment secret"}`, http.StatusInternalServerError)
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
		http.Error(w, `{"error":"authentication required"}`, http.StatusUnauthorized)
		return
	}
	mr := c.mfaRepo()
	if mr == nil {
		http.Error(w, `{"error":"MFA store is unavailable"}`, http.StatusServiceUnavailable)
		return
	}

	var req struct {
		Code string `json:"code"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.Code) == "" {
		http.Error(w, `{"error":"verification code is required"}`, http.StatusBadRequest)
		return
	}

	state, err := mr.GetUserMFAState(r.Context(), profile.ID)
	if err != nil || state == nil || strings.TrimSpace(state.Secret) == "" {
		http.Error(w, `{"error":"no pending MFA enrollment found"}`, http.StatusBadRequest)
		return
	}

	valid, step, verifyErr := auth.VerifyTOTPCodeWithStep(state.Secret, req.Code, time.Now().UTC())
	if verifyErr != nil || !valid {
		http.Error(w, `{"error":"invalid authenticator verification code"}`, http.StatusUnauthorized)
		return
	}
	if claimed, stepErr := c.consumeTOTPCodeStep(r.Context(), profile.ID, step); stepErr != nil {
		http.Error(w, `{"error":"MFA verification service temporarily unavailable"}`, http.StatusServiceUnavailable)
		return
	} else if !claimed {
		http.Error(w, `{"error":"authenticator code has already been used; wait for the next code"}`, http.StatusUnauthorized)
		return
	}

	if err := mr.EnableUserMFA(r.Context(), profile.ID); err != nil {
		http.Error(w, `{"error":"failed activating two-factor authentication"}`, http.StatusInternalServerError)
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
		http.Error(w, `{"error":"authentication required"}`, http.StatusUnauthorized)
		return
	}
	mr := c.mfaRepo()
	if mr == nil {
		http.Error(w, `{"error":"MFA store is unavailable"}`, http.StatusServiceUnavailable)
		return
	}

	var req struct {
		Password string `json:"password"`
		Code     string `json:"code"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.Code) == "" {
		http.Error(w, `{"error":"current authenticator or backup code is required"}`, http.StatusBadRequest)
		return
	}

	if c.repo != nil {
		u, err := c.repo.GetUserByID(r.Context(), profile.ID)
		if err != nil || u == nil {
			http.Error(w, `{"error":"account lookup failed"}`, http.StatusUnauthorized)
			return
		}
		if strings.TrimSpace(u.Password) != "" {
			if req.Password == "" || !auth.VerifyPassword(req.Password, u.Password) {
				http.Error(w, `{"error":"current password is incorrect"}`, http.StatusUnauthorized)
				return
			}
		}
	}

	state, err := mr.GetUserMFAState(r.Context(), profile.ID)
	if err != nil || state == nil || !state.Enabled {
		http.Error(w, `{"error":"two-factor authentication is not enabled"}`, http.StatusBadRequest)
		return
	}

	totpOK, totpStep, _ := auth.VerifyTOTPCodeWithStep(state.Secret, req.Code, time.Now().UTC())
	if totpOK {
		if claimed, stepErr := c.consumeTOTPCodeStep(r.Context(), profile.ID, totpStep); stepErr != nil {
			http.Error(w, `{"error":"MFA verification service temporarily unavailable"}`, http.StatusServiceUnavailable)
			return
		} else if !claimed {
			http.Error(w, `{"error":"authenticator code has already been used; wait for the next code"}`, http.StatusUnauthorized)
			return
		}
	} else {
		if _, backupOK := auth.VerifyAndConsumeBackupCode(req.Code, state.BackupCodeHashes); !backupOK {
			http.Error(w, `{"error":"invalid authenticator or backup recovery code"}`, http.StatusUnauthorized)
			return
		}
	}

	if err := mr.DisableUserMFA(r.Context(), profile.ID); err != nil {
		http.Error(w, `{"error":"failed disabling two-factor authentication"}`, http.StatusInternalServerError)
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
		http.Error(w, `{"error":"MFA verification service is unavailable"}`, http.StatusServiceUnavailable)
		return
	}

	var req struct {
		ChallengeToken      string `json:"mfaChallengeToken"`
		SnakeChallengeToken string `json:"mfa_challenge_token"`
		Code                string `json:"code"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, `{"error":"invalid request body"}`, http.StatusBadRequest)
		return
	}
	tok := strings.TrimSpace(req.ChallengeToken)
	if tok == "" {
		tok = strings.TrimSpace(req.SnakeChallengeToken)
	}
	if tok == "" || strings.TrimSpace(req.Code) == "" {
		http.Error(w, `{"error":"mfaChallengeToken and verification code are required"}`, http.StatusBadRequest)
		return
	}

	claims, err := c.authService.VerifyMFAChallengeToken(tok)
	if err != nil || claims == nil {
		status := http.StatusUnauthorized
		if errors.Is(err, auth.ErrInvalidMFAChallenge) {
			http.Error(w, `{"error":"invalid or expired MFA challenge"}`, status)
			return
		}
		http.Error(w, `{"error":"invalid MFA challenge"}`, status)
		return
	}
	if consumed, jtiErr := c.isMFAChallengeConsumed(r.Context(), claims.JTI); jtiErr != nil {
		http.Error(w, `{"error":"MFA verification service temporarily unavailable"}`, http.StatusServiceUnavailable)
		return
	} else if consumed {
		http.Error(w, `{"error":"MFA challenge has already been used; please log in again"}`, http.StatusUnauthorized)
		return
	}

	user, err := c.repo.GetUserByID(r.Context(), claims.UserID)
	if err != nil || user == nil || user.Status != "active" {
		http.Error(w, `{"error":"account is inactive or unavailable"}`, http.StatusUnauthorized)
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
		http.Error(w, `{"error":"MFA is not configured on this account"}`, http.StatusUnauthorized)
		return
	}

	totpOK, totpStep, _ := auth.VerifyTOTPCodeWithStep(state.Secret, req.Code, time.Now().UTC())
	usedBackup := false
	if totpOK {
		if claimed, stepErr := c.consumeTOTPCodeStep(r.Context(), user.UUID, totpStep); stepErr != nil {
			http.Error(w, `{"error":"MFA verification service temporarily unavailable"}`, http.StatusServiceUnavailable)
			return
		} else if !claimed {
			http.Error(w, `{"error":"authenticator code has already been used; wait for the next code"}`, http.StatusUnauthorized)
			return
		}
	} else {
		if atomicMR, hasAtomic := mr.(atomicBackupCodeVerifier); hasAtomic {
			backupOK, bErr := atomicMR.VerifyAndConsumeMFABackupCode(r.Context(), user.UUID, req.Code)
			if bErr != nil {
				http.Error(w, `{"error":"failed verifying backup code"}`, http.StatusInternalServerError)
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
				http.Error(w, `{"error":"invalid authenticator or backup code"}`, http.StatusUnauthorized)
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
				http.Error(w, `{"error":"invalid authenticator or backup code"}`, http.StatusUnauthorized)
				return
			}
			usedBackup = true
			if err := mr.UpdateMFABackupCodes(r.Context(), user.UUID, remaining); err != nil {
				http.Error(w, `{"error":"failed recording backup code usage"}`, http.StatusInternalServerError)
				return
			}
		}
	}

	// Atomically burn the MFA challenge JTI so step-2 cannot be replayed across concurrent requests.
	if claimed, cErr := c.consumeMFAChallengeJTI(r.Context(), claims.JTI, claims.ExpiresAt); cErr != nil {
		http.Error(w, `{"error":"MFA verification service temporarily unavailable"}`, http.StatusServiceUnavailable)
		return
	} else if !claimed {
		http.Error(w, `{"error":"MFA challenge has already been used; please log in again"}`, http.StatusUnauthorized)
		return
	}

	c.ClearFailedLogins(r.Context(), user.Email)
	userRole := models.UserRole(user.Role)
	accessToken, refreshToken, err := c.authService.GenerateTokenPairWithEmail(user.UUID, wsID, userRole, user.Email)
	if err != nil {
		http.Error(w, `{"error":"failed generating authentication tokens"}`, http.StatusInternalServerError)
		return
	}
	if c.repo != nil {
		_ = c.repo.CreateRefreshToken(r.Context(), user.UUID, refreshToken, time.Now().Add(30*24*time.Hour))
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
		http.Error(w, `{"error":"authentication required"}`, http.StatusUnauthorized)
		return
	}
	mr := c.mfaRepo()
	if mr == nil {
		http.Error(w, `{"error":"MFA store is unavailable"}`, http.StatusServiceUnavailable)
		return
	}

	var req struct {
		Password string `json:"password"`
		Code     string `json:"code"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.Code) == "" {
		http.Error(w, `{"error":"current 6-digit authenticator code is required"}`, http.StatusBadRequest)
		return
	}

	if c.repo != nil {
		u, err := c.repo.GetUserByID(r.Context(), profile.ID)
		if err != nil || u == nil {
			http.Error(w, `{"error":"account lookup failed"}`, http.StatusUnauthorized)
			return
		}
		if strings.TrimSpace(u.Password) != "" {
			if req.Password == "" || !auth.VerifyPassword(req.Password, u.Password) {
				http.Error(w, `{"error":"current password is incorrect"}`, http.StatusUnauthorized)
				return
			}
		}
	}

	state, err := mr.GetUserMFAState(r.Context(), profile.ID)
	if err != nil || state == nil || !state.Enabled || strings.TrimSpace(state.Secret) == "" {
		http.Error(w, `{"error":"two-factor authentication is not enabled"}`, http.StatusBadRequest)
		return
	}
	valid, totpStep, _ := auth.VerifyTOTPCodeWithStep(state.Secret, req.Code, time.Now().UTC())
	if !valid {
		http.Error(w, `{"error":"invalid authenticator code"}`, http.StatusUnauthorized)
		return
	}
	if claimed, stepErr := c.consumeTOTPCodeStep(r.Context(), profile.ID, totpStep); stepErr != nil {
		http.Error(w, `{"error":"MFA verification service temporarily unavailable"}`, http.StatusServiceUnavailable)
		return
	} else if !claimed {
		http.Error(w, `{"error":"authenticator code has already been used; wait for the next code"}`, http.StatusUnauthorized)
		return
	}

	plainCodes, hashes, err := auth.GenerateBackupCodes(8)
	if err != nil {
		http.Error(w, `{"error":"failed generating backup recovery codes"}`, http.StatusInternalServerError)
		return
	}
	if err := mr.UpdateMFABackupCodes(r.Context(), profile.ID, hashes); err != nil {
		http.Error(w, `{"error":"failed updating backup recovery codes"}`, http.StatusInternalServerError)
		return
	}

	slog.Info("auth.mfa.backup_codes_regenerated", "user_id", profile.ID, "workspace_id", profile.WorkspaceID)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"backupCodes":          plainCodes,
		"backupCodesRemaining": len(hashes),
	})
}
