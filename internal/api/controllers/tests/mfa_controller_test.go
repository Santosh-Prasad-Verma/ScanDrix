package controllers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/api/controllers"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/auth/oauth"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/pkg/models"
	"github.com/stretchr/testify/require"
)

type spyMFAAuthRepo struct {
	*enumTestAuthRepo
	mu            sync.Mutex
	mfa           map[uuid.UUID]*database.UserMFAState
	refreshTokens []string
}

func (s *spyMFAAuthRepo) CreateRefreshToken(_ context.Context, _ uuid.UUID, token string, _ time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.refreshTokens = append(s.refreshTokens, token)
	return nil
}

func newSpyMFAAuthRepo() *spyMFAAuthRepo {
	return &spyMFAAuthRepo{
		enumTestAuthRepo: newEnumTestAuthRepo(),
		mfa:              make(map[uuid.UUID]*database.UserMFAState),
	}
}

func (s *spyMFAAuthRepo) GetUserMFAState(_ context.Context, userID uuid.UUID) (*database.UserMFAState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok := s.mfa[userID]
	if !ok {
		return &database.UserMFAState{}, nil
	}
	cp := *st
	cp.BackupCodeHashes = append([]string(nil), st.BackupCodeHashes...)
	return &cp, nil
}

func (s *spyMFAAuthRepo) SetPendingMFASetup(_ context.Context, userID uuid.UUID, plainSecret string, backupHashes []string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.mfa[userID] = &database.UserMFAState{
		Enabled:          false,
		Secret:           plainSecret,
		BackupCodeHashes: append([]string(nil), backupHashes...),
	}
	return nil
}

func (s *spyMFAAuthRepo) EnableUserMFA(_ context.Context, userID uuid.UUID) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.mfa[userID]
	if st == nil || st.Secret == "" {
		return http.ErrMissingFile
	}
	now := time.Now().UTC()
	st.Enabled = true
	st.EnrolledAt = &now
	return nil
}

func (s *spyMFAAuthRepo) UpdateMFABackupCodes(_ context.Context, userID uuid.UUID, hashes []string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.mfa[userID]
	if st == nil {
		return nil
	}
	st.BackupCodeHashes = append([]string(nil), hashes...)
	return nil
}

func (s *spyMFAAuthRepo) DisableUserMFA(_ context.Context, userID uuid.UUID) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.mfa, userID)
	return nil
}

func TestAuthController_TOTP_MFA_FullLifecycleAndAntiBypass(t *testing.T) {
	const secret = "test-mfa-controller-jwt-secret-32b"
	const userPassword = "Strong!Password2026"
	authSvc := auth.NewAuthenticator(secret)
	repo := newSpyMFAAuthRepo()

	wsID := uuid.New()
	userID := uuid.New()
	pwHash, err := auth.HashPassword(userPassword)
	require.NoError(t, err)
	u := &database.UserRecord{
		UUID:           userID,
		Email:          "mfa-user@acme.dev",
		Password:       pwHash,
		Role:           string(models.RoleOwner),
		Status:         "active",
		OrganizationID: &wsID,
		CreatedAt:      time.Now().UTC(),
		UpdatedAt:      time.Now().UTC(),
	}
	repo.usersByID[userID] = u
	repo.usersByEmail[u.Email] = u

	ctrl := controllers.NewAuthController(authSvc, repo)
	attachTestCacheForSuite(ctrl)
	ctrl.SetJWTSecret(secret)

	r := chi.NewRouter()
	r.Mount("/auth", ctrl.Routes())

	// 1. Unauthenticated MFA status fails closed
	recUnauth := httptest.NewRecorder()
	r.ServeHTTP(recUnauth, httptest.NewRequest(http.MethodGet, "/auth/mfa/status", nil))
	require.Equal(t, http.StatusUnauthorized, recUnauth.Code)

	bearer := mintTestUserBearer(t, authSvc, userID, wsID, models.RoleOwner, u.Email)

	// 2. Enroll TOTP -> returns secret, otpauthUrl, and 8 backup codes, still disabled until verified
	recEnroll := httptest.NewRecorder()
	reqEnroll := httptest.NewRequest(http.MethodPost, "/auth/mfa/enroll", nil)
	reqEnroll.Header.Set("Authorization", bearer)
	r.ServeHTTP(recEnroll, reqEnroll)
	require.Equal(t, http.StatusOK, recEnroll.Code, recEnroll.Body.String())

	var enrollResp struct {
		Secret      string   `json:"secret"`
		OtpauthURL  string   `json:"otpauthUrl"`
		BackupCodes []string `json:"backupCodes"`
		Enabled     bool     `json:"enabled"`
	}
	require.NoError(t, json.Unmarshal(recEnroll.Body.Bytes(), &enrollResp))
	require.False(t, enrollResp.Enabled)
	require.NotEmpty(t, enrollResp.Secret)
	require.Contains(t, enrollResp.OtpauthURL, "otpauth://totp/")
	require.Len(t, enrollResp.BackupCodes, 8)

	// Verify wrong setup code is rejected
	recBadSetup := httptest.NewRecorder()
	reqBadSetup := httptest.NewRequest(http.MethodPost, "/auth/mfa/verify-setup", strings.NewReader(`{"code":"000000"}`))
	reqBadSetup.Header.Set("Authorization", bearer)
	r.ServeHTTP(recBadSetup, reqBadSetup)
	require.Equal(t, http.StatusUnauthorized, recBadSetup.Code)

	// 3. Verify valid setup TOTP activates MFA (using distinct time steps [-1, 0, +1] across single-use actions)
	now := time.Now().UTC()
	setupCode, err := auth.GenerateTOTPCode(enrollResp.Secret, now.Add(-30*time.Second))
	require.NoError(t, err)
	validCode, err := auth.GenerateTOTPCode(enrollResp.Secret, now)
	require.NoError(t, err)
	regenCode, err := auth.GenerateTOTPCode(enrollResp.Secret, now.Add(30*time.Second))
	require.NoError(t, err)
	recVerifySetup := httptest.NewRecorder()
	reqVerifySetup := httptest.NewRequest(http.MethodPost, "/auth/mfa/verify-setup", strings.NewReader(`{"code":"`+setupCode+`"}`))
	reqVerifySetup.Header.Set("Authorization", bearer)
	r.ServeHTTP(recVerifySetup, reqVerifySetup)
	require.Equal(t, http.StatusOK, recVerifySetup.Code, recVerifySetup.Body.String())

	// Re-enroll while active is rejected with 409 Conflict
	recReenroll := httptest.NewRecorder()
	reqReenroll := httptest.NewRequest(http.MethodPost, "/auth/mfa/enroll", nil)
	reqReenroll.Header.Set("Authorization", bearer)
	r.ServeHTTP(recReenroll, reqReenroll)
	require.Equal(t, http.StatusConflict, recReenroll.Code)

	// 4. Password login returns mfaRequired + mfaChallengeToken and NO session tokens
	recLogin := httptest.NewRecorder()
	reqLogin := httptest.NewRequest(http.MethodPost, "/auth/login", strings.NewReader(`{"email":"mfa-user@acme.dev","password":"`+userPassword+`"}`))
	reqLogin.Header.Set("X-Forwarded-For", "198.51.100.11")
	r.ServeHTTP(recLogin, reqLogin)
	require.Equal(t, http.StatusOK, recLogin.Code, recLogin.Body.String())
	require.Empty(t, recLogin.Result().Cookies(), "login before MFA must not set scandrix_token cookie")

	var loginResp struct {
		MFARequired       bool   `json:"mfaRequired"`
		MFAChallengeToken string `json:"mfaChallengeToken"`
		AccessToken       string `json:"accessToken"`
		RefreshToken      string `json:"refreshToken"`
	}
	require.NoError(t, json.Unmarshal(recLogin.Body.Bytes(), &loginResp))
	require.True(t, loginResp.MFARequired)
	require.NotEmpty(t, loginResp.MFAChallengeToken)
	require.Empty(t, loginResp.AccessToken)
	require.Empty(t, loginResp.RefreshToken)

	// Challenge token MUST NOT authenticate /auth/me directly
	recMeWithChallenge := httptest.NewRecorder()
	reqMeWithChallenge := httptest.NewRequest(http.MethodGet, "/auth/me", nil)
	reqMeWithChallenge.Header.Set("Authorization", "Bearer "+loginResp.MFAChallengeToken)
	r.ServeHTTP(recMeWithChallenge, reqMeWithChallenge)
	require.Equal(t, http.StatusUnauthorized, recMeWithChallenge.Code)

	// Brute-forcing invalid TOTP codes 5 times triggers lockout (checked before resetting with valid code)
	for i := 0; i < 4; i++ {
		recFail := httptest.NewRecorder()
		reqFail := httptest.NewRequest(http.MethodPost, "/auth/mfa/challenge", strings.NewReader(`{"mfaChallengeToken":"`+loginResp.MFAChallengeToken+`","code":"999999"}`))
		reqFail.RemoteAddr = "198.51.100.14:12345"
		r.ServeHTTP(recFail, reqFail)
		require.Equal(t, http.StatusUnauthorized, recFail.Code)
	}
	recLock := httptest.NewRecorder()
	reqLock := httptest.NewRequest(http.MethodPost, "/auth/mfa/challenge", strings.NewReader(`{"mfaChallengeToken":"`+loginResp.MFAChallengeToken+`","code":"999999"}`))
	reqLock.RemoteAddr = "198.51.100.14:12345"
	r.ServeHTTP(recLock, reqLock)
	require.Equal(t, http.StatusTooManyRequests, recLock.Code)

	// Valid TOTP must be rejected while account is locked
	recDuringLock := httptest.NewRecorder()
	reqDuringLock := httptest.NewRequest(http.MethodPost, "/auth/mfa/challenge", strings.NewReader(`{"mfaChallengeToken":"`+loginResp.MFAChallengeToken+`","code":"`+validCode+`"}`))
	reqDuringLock.RemoteAddr = "198.51.100.15:12345"
	r.ServeHTTP(recDuringLock, reqDuringLock)
	require.Equal(t, http.StatusTooManyRequests, recDuringLock.Code)
	ctrl.ClearFailedLogins(t.Context(), u.Email)

	// 5. Complete step-2 MFA challenge with valid TOTP -> receives full session tokens + cookie
	recChalOK := httptest.NewRecorder()
	reqChalOK := httptest.NewRequest(http.MethodPost, "/auth/mfa/challenge", strings.NewReader(`{"mfaChallengeToken":"`+loginResp.MFAChallengeToken+`","code":"`+validCode+`"}`))
	reqChalOK.RemoteAddr = "198.51.100.16:12345"
	r.ServeHTTP(recChalOK, reqChalOK)
	require.Equal(t, http.StatusOK, recChalOK.Code, recChalOK.Body.String())

	var chalOKResp struct {
		AccessToken  string `json:"accessToken"`
		RefreshToken string `json:"refreshToken"`
	}
	require.NoError(t, json.Unmarshal(recChalOK.Body.Bytes(), &chalOKResp))
	require.NotEmpty(t, chalOKResp.AccessToken)
	require.NotEmpty(t, chalOKResp.RefreshToken)

	// 6. Log in again for a fresh MFA challenge, then complete step-2 with single-use backup code
	// (single-use challenge tokens cannot be replayed across multiple sessions).
	loginForBackup := func(ip string) string {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/auth/login", strings.NewReader(`{"email":"mfa-user@acme.dev","password":"`+userPassword+`"}`))
		req.Header.Set("X-Forwarded-For", ip)
		r.ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var resp struct {
			MFAChallengeToken string `json:"mfaChallengeToken"`
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		require.NotEmpty(t, resp.MFAChallengeToken)
		return resp.MFAChallengeToken
	}

	chalTok2 := loginForBackup("198.51.100.161")
	recBackupOK := httptest.NewRecorder()
	reqBackupOK := httptest.NewRequest(http.MethodPost, "/auth/mfa/challenge", strings.NewReader(`{"mfaChallengeToken":"`+chalTok2+`","code":"`+enrollResp.BackupCodes[0]+`"}`))
	reqBackupOK.RemoteAddr = "198.51.100.17:12345"
	r.ServeHTTP(recBackupOK, reqBackupOK)
	require.Equal(t, http.StatusOK, recBackupOK.Code, recBackupOK.Body.String())

	// Replaying an already-completed MFA challenge JWT must fail even with valid TOTP
	recChallengeReplay := httptest.NewRecorder()
	reqChallengeReplay := httptest.NewRequest(http.MethodPost, "/auth/mfa/challenge", strings.NewReader(`{"mfaChallengeToken":"`+chalTok2+`","code":"`+validCode+`"}`))
	reqChallengeReplay.RemoteAddr = "198.51.100.18:12345"
	r.ServeHTTP(recChallengeReplay, reqChallengeReplay)
	require.Equal(t, http.StatusUnauthorized, recChallengeReplay.Code)

	// Using the consumed backup code against a fresh MFA challenge must also fail
	chalTok3 := loginForBackup("198.51.100.181")
	recBackupReplay := httptest.NewRecorder()
	reqBackupReplay := httptest.NewRequest(http.MethodPost, "/auth/mfa/challenge", strings.NewReader(`{"mfaChallengeToken":"`+chalTok3+`","code":"`+enrollResp.BackupCodes[0]+`"}`))
	reqBackupReplay.RemoteAddr = "198.51.100.18:12345"
	r.ServeHTTP(recBackupReplay, reqBackupReplay)
	require.Equal(t, http.StatusUnauthorized, recBackupReplay.Code)

	// Remaining backup codes decremented from 8 -> 7
	recStatus := httptest.NewRecorder()
	reqStatus := httptest.NewRequest(http.MethodGet, "/auth/mfa/status", nil)
	reqStatus.Header.Set("Authorization", "Bearer "+chalOKResp.AccessToken)
	r.ServeHTTP(recStatus, reqStatus)
	require.Equal(t, http.StatusOK, recStatus.Code)
	var stResp struct {
		Enabled              bool `json:"enabled"`
		BackupCodesRemaining int  `json:"backupCodesRemaining"`
	}
	require.NoError(t, json.Unmarshal(recStatus.Body.Bytes(), &stResp))
	require.True(t, stResp.Enabled)
	require.Equal(t, 7, stResp.BackupCodesRemaining)

	// Regenerate single-use backup codes requires password + valid TOTP and invalidates prior codes
	recRegen := httptest.NewRecorder()
	reqRegen := httptest.NewRequest(http.MethodPost, "/auth/mfa/backup-codes", strings.NewReader(`{"password":"`+userPassword+`","code":"`+regenCode+`"}`))
	reqRegen.Header.Set("Authorization", bearer)
	r.ServeHTTP(recRegen, reqRegen)
	require.Equal(t, http.StatusOK, recRegen.Code, recRegen.Body.String())

	var regenResp struct {
		BackupCodes          []string `json:"backupCodes"`
		BackupCodesRemaining int      `json:"backupCodesRemaining"`
	}
	require.NoError(t, json.Unmarshal(recRegen.Body.Bytes(), &regenResp))
	require.Len(t, regenResp.BackupCodes, 8)
	require.Equal(t, 8, regenResp.BackupCodesRemaining)

	// Old unconsumed backup code[1] must no longer work, while /auth/mfa/verify alias accepts new code[0]
	recOldBackup := httptest.NewRecorder()
	reqOldBackup := httptest.NewRequest(http.MethodPost, "/auth/mfa/verify", strings.NewReader(`{"mfaChallengeToken":"`+chalTok3+`","code":"`+enrollResp.BackupCodes[1]+`"}`))
	reqOldBackup.RemoteAddr = "198.51.100.20:12345"
	r.ServeHTTP(recOldBackup, reqOldBackup)
	require.Equal(t, http.StatusUnauthorized, recOldBackup.Code)

	recNewBackup := httptest.NewRecorder()
	reqNewBackup := httptest.NewRequest(http.MethodPost, "/auth/mfa/verify", strings.NewReader(`{"mfaChallengeToken":"`+chalTok3+`","code":"`+regenResp.BackupCodes[0]+`"}`))
	reqNewBackup.RemoteAddr = "198.51.100.21:12345"
	r.ServeHTTP(recNewBackup, reqNewBackup)
	require.Equal(t, http.StatusOK, recNewBackup.Code, recNewBackup.Body.String())

	// TOTP single-use replay check: reusing validCode across a fresh login challenge must be rejected!
	chalTokReplay := loginForBackup("198.51.100.199")
	recTOTPReplay := httptest.NewRecorder()
	reqTOTPReplay := httptest.NewRequest(http.MethodPost, "/auth/mfa/challenge", strings.NewReader(`{"mfaChallengeToken":"`+chalTokReplay+`","code":"`+validCode+`"}`))
	reqTOTPReplay.RemoteAddr = "198.51.100.22:12345"
	r.ServeHTTP(recTOTPReplay, reqTOTPReplay)
	require.Equal(t, http.StatusUnauthorized, recTOTPReplay.Code, "replayed 6-digit TOTP step must be rejected")

	// 7. Disabling MFA requires both current password and valid TOTP/backup code
	recDisableWrongPw := httptest.NewRecorder()
	reqDisableWrongPw := httptest.NewRequest(http.MethodPost, "/auth/mfa/disable", strings.NewReader(`{"password":"wrong-pw","code":"`+regenResp.BackupCodes[1]+`"}`))
	reqDisableWrongPw.Header.Set("Authorization", bearer)
	r.ServeHTTP(recDisableWrongPw, reqDisableWrongPw)
	require.Equal(t, http.StatusUnauthorized, recDisableWrongPw.Code)

	recDisableOK := httptest.NewRecorder()
	reqDisableOK := httptest.NewRequest(http.MethodPost, "/auth/mfa/disable", strings.NewReader(`{"password":"`+userPassword+`","code":"`+regenResp.BackupCodes[1]+`"}`))
	reqDisableOK.Header.Set("Authorization", bearer)
	r.ServeHTTP(recDisableOK, reqDisableOK)
	require.Equal(t, http.StatusOK, recDisableOK.Code, recDisableOK.Body.String())

	// Subsequent login issues direct session tokens without MFA prompt
	recPostDisableLogin := httptest.NewRecorder()
	reqPostDisableLogin := httptest.NewRequest(http.MethodPost, "/auth/login", strings.NewReader(`{"email":"mfa-user@acme.dev","password":"`+userPassword+`"}`))
	reqPostDisableLogin.RemoteAddr = "198.51.100.19:12345"
	r.ServeHTTP(recPostDisableLogin, reqPostDisableLogin)
	require.Equal(t, http.StatusOK, recPostDisableLogin.Code)
	var postDisableResp struct {
		MFARequired bool   `json:"mfaRequired"`
		AccessToken string `json:"accessToken"`
	}
	require.NoError(t, json.Unmarshal(recPostDisableLogin.Body.Bytes(), &postDisableResp))
	require.False(t, postDisableResp.MFARequired)
	require.NotEmpty(t, postDisableResp.AccessToken)
}

// TestOAuthCallback_EnforcesMFAChallengeBeforeIssuingSessionTokens verifies SEC-002:
// OAuth login for an MFA-enabled user must issue an MFA challenge and NEVER set session/refresh
// tokens or cookies until the second factor is verified.
func TestOAuthCallback_EnforcesMFAChallengeBeforeIssuingSessionTokens(t *testing.T) {
	const oauthSecret = "test-oauth-mfa-secret-key-1234567890"
	authenticator := auth.NewAuthenticator(oauthSecret)
	repo := newSpyMFAAuthRepo()

	wsID := uuid.New()
	userID := uuid.New()
	email := "mfa-oauth@acme.dev"
	passHash, err := auth.HashPassword("StrongOAuthPass!99")
	require.NoError(t, err)
	u := &database.UserRecord{
		UUID:           userID,
		Email:          email,
		Password:       passHash,
		OrganizationID: &wsID,
		Role:           string(models.RoleOwner),
		Status:         "active",
	}
	repo.usersByEmail[email] = u
	repo.usersByID[userID] = u

	// Enable MFA for this account
	mfaSecret, err := auth.GenerateTOTPSecret()
	require.NoError(t, err)
	require.NoError(t, repo.SetPendingMFASetup(context.Background(), userID, mfaSecret, nil))
	require.NoError(t, repo.EnableUserMFA(context.Background(), userID))

	ghServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/login/oauth/access_token":
			_, _ = w.Write([]byte(`{"access_token":"gh-access-tok","token_type":"bearer"}`))
		case "/user":
			_, _ = w.Write([]byte(`{"id":777,"login":"mfa-oauth","name":"MFA User","email":"` + email + `"}`))
		case "/user/emails":
			_, _ = w.Write([]byte(`[{"email":"` + email + `","verified":true,"primary":true}]`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer ghServer.Close()

	stateStore := oauth.NewStateStore(5 * time.Minute)
	oauthSvc := oauth.NewOAuthService(
		oauth.ProviderConfig{
			ClientID:     "gh-id",
			ClientSecret: "gh-sec",
			AuthURL:      ghServer.URL + "/login/oauth/authorize",
			TokenURL:     ghServer.URL + "/login/oauth/access_token",
			UserURL:      ghServer.URL + "/user",
			EmailURL:     ghServer.URL + "/user/emails",
		},
		oauth.ProviderConfig{},
	)
	oauthSvc.SetHTTPClient(ghServer.Client())
	ctrl := controllers.NewAuthController(authenticator, repo)
	attachTestCacheForSuite(ctrl)
	ctrl.SetJWTSecret(oauthSecret)
	ctrl.SetOAuthStateStore(stateStore)
	ctrl.SetOAuthService(oauthSvc)
	ctrl.SetAppBaseURL("https://app.scandrix.test")

	r := chi.NewRouter()
	r.Mount("/auth", ctrl.Routes())

	// Case 1: POST /auth/oauth/github/callback returns mfaRequired + mfaChallengeToken with NO session tokens/cookies
	state1, _, _, err := stateStore.GeneratePKCEWithRedirect(oauth.ProviderGitHub, "https://app.scandrix.test", "/dashboard")
	require.NoError(t, err)
	reqPost := httptest.NewRequest(http.MethodPost, "/auth/oauth/github/callback", strings.NewReader(`{"code":"oauth-code-1","state":"`+state1+`"}`))
	reqPost.Header.Set("Content-Type", "application/json")
	reqPost.AddCookie(&http.Cookie{Name: "scandrix_oauth_state", Value: stateStore.Bind(state1)})
	recPost := httptest.NewRecorder()
	r.ServeHTTP(recPost, reqPost)
	require.Equal(t, http.StatusOK, recPost.Code, recPost.Body.String())
	require.Empty(t, recPost.Result().Cookies(), "OAuth login before MFA must not set scandrix_token cookie")

	var postResp struct {
		MFARequired       bool   `json:"mfaRequired"`
		MFAChallengeToken string `json:"mfaChallengeToken"`
		AccessToken       string `json:"accessToken"`
		RefreshToken      string `json:"refreshToken"`
	}
	require.NoError(t, json.Unmarshal(recPost.Body.Bytes(), &postResp))
	require.True(t, postResp.MFARequired)
	require.NotEmpty(t, postResp.MFAChallengeToken)
	require.Empty(t, postResp.AccessToken)
	require.Empty(t, postResp.RefreshToken)
	require.Empty(t, repo.refreshTokens, "must not persist refresh token before MFA verification")

	// Case 2: GET browser redirect flow produces a one-time handoff that exchanges into MFA challenge (never access tokens)
	state2, _, _, err := stateStore.GeneratePKCEWithRedirect(oauth.ProviderGitHub, "https://app.scandrix.test", "/dashboard")
	require.NoError(t, err)
	reqGet := httptest.NewRequest(http.MethodGet, "/auth/oauth/github/callback?code=oauth-code-2&state="+state2, nil)
	reqGet.AddCookie(&http.Cookie{Name: "scandrix_oauth_state", Value: stateStore.Bind(state2)})
	recGet := httptest.NewRecorder()
	r.ServeHTTP(recGet, reqGet)
	require.Equal(t, http.StatusFound, recGet.Code)
	require.Empty(t, recGet.Result().Cookies(), "GET OAuth redirect before MFA must not set scandrix_token cookie")
	loc := recGet.Header().Get("Location")
	require.Contains(t, loc, "/api/auth/oauth/complete?code=")
	handoffCode := strings.Split(loc, "code=")[1]

	recEx := httptest.NewRecorder()
	reqEx := httptest.NewRequest(http.MethodPost, "/auth/oauth/session", strings.NewReader(`{"code":"`+handoffCode+`"}`))
	reqEx.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(recEx, reqEx)
	require.Equal(t, http.StatusOK, recEx.Code, recEx.Body.String())
	var exResp struct {
		MFARequired       bool   `json:"mfaRequired"`
		MFAChallengeToken string `json:"mfaChallengeToken"`
		AccessToken       string `json:"accessToken"`
		RefreshToken      string `json:"refreshToken"`
	}
	require.NoError(t, json.Unmarshal(recEx.Body.Bytes(), &exResp))
	require.True(t, exResp.MFARequired)
	require.NotEmpty(t, exResp.MFAChallengeToken)
	require.Empty(t, exResp.AccessToken)
	require.Empty(t, exResp.RefreshToken)

	// Completing MFA challenge with valid TOTP grants session tokens
	code, err := auth.GenerateTOTPCode(mfaSecret, time.Now().UTC())
	require.NoError(t, err)
	recChal := httptest.NewRecorder()
	reqChal := httptest.NewRequest(http.MethodPost, "/auth/mfa/challenge", strings.NewReader(`{"mfaChallengeToken":"`+exResp.MFAChallengeToken+`","code":"`+code+`"}`))
	reqChal.RemoteAddr = "198.51.100.55:12345"
	r.ServeHTTP(recChal, reqChal)
	require.Equal(t, http.StatusOK, recChal.Code, recChal.Body.String())
	var chalResp struct {
		AccessToken  string `json:"accessToken"`
		RefreshToken string `json:"refreshToken"`
	}
	require.NoError(t, json.Unmarshal(recChal.Body.Bytes(), &chalResp))
	require.NotEmpty(t, chalResp.AccessToken)
	require.NotEmpty(t, chalResp.RefreshToken)
}
