package controllers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"

	"github.com/scandrix/backend/internal/api/controllers"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/auth/mailer"
	"github.com/scandrix/backend/internal/cache"
	"github.com/scandrix/backend/internal/cache/limiter"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/pkg/models"
)

type spyMailer struct {
	mailer.NoopSender
	mu           sync.Mutex
	confirmCalls int
}

func (m *spyMailer) SendEmailConfirmation(context.Context, string, string) error {
	m.mu.Lock()
	m.confirmCalls++
	m.mu.Unlock()
	return nil
}

func (m *spyMailer) calls() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.confirmCalls
}

type enumTestAuthRepo struct {
	controllers.AuthRepository
	usersByEmail map[string]*database.UserRecord
	usersByID    map[uuid.UUID]*database.UserRecord
	duplicateErr bool
}

func newEnumTestAuthRepo() *enumTestAuthRepo {
	return &enumTestAuthRepo{
		usersByEmail: make(map[string]*database.UserRecord),
		usersByID:    make(map[uuid.UUID]*database.UserRecord),
	}
}

func (r *enumTestAuthRepo) GetUserByEmail(_ context.Context, email string) (*database.UserRecord, error) {
	u, ok := r.usersByEmail[strings.ToLower(strings.TrimSpace(email))]
	if !ok {
		return nil, errors.New("not found")
	}
	return u, nil
}

func (r *enumTestAuthRepo) GetUserByID(_ context.Context, userID uuid.UUID) (*database.UserRecord, error) {
	u, ok := r.usersByID[userID]
	if !ok {
		return nil, errors.New("not found")
	}
	return u, nil
}

func (r *enumTestAuthRepo) CreateWorkspaceWithUser(_ context.Context, ws *models.Workspace, userEmail, passwordHash, role, _ string) (*database.UserRecord, error) {
	key := strings.ToLower(strings.TrimSpace(userEmail))
	if r.duplicateErr || r.usersByEmail[key] != nil {
		return nil, errors.New("duplicate key value violates unique constraint")
	}
	wsID := ws.ID
	u := &database.UserRecord{
		UUID:           uuid.New(),
		Email:          key,
		Password:       passwordHash,
		Role:           role,
		Status:         "active",
		OrganizationID: &wsID,
		CreatedAt:      time.Now().UTC(),
		UpdatedAt:      time.Now().UTC(),
	}
	r.usersByEmail[key] = u
	r.usersByID[u.UUID] = u
	return u, nil
}

func (r *enumTestAuthRepo) UpdateUserStatus(_ context.Context, userID uuid.UUID, status string) error {
	if u, ok := r.usersByID[userID]; ok {
		u.Status = status
	}
	return nil
}

func (r *enumTestAuthRepo) ConfirmUserEmail(_ context.Context, userID uuid.UUID, _ string) error {
	if u, ok := r.usersByID[userID]; ok {
		u.Status = "active"
	}
	return nil
}

func (r *enumTestAuthRepo) GetWorkspaceByID(_ context.Context, id uuid.UUID) (*models.Workspace, error) {
	return &models.Workspace{ID: id, Name: "Acme Trial Org"}, nil
}

func (r *enumTestAuthRepo) TouchAccountActivity(context.Context, uuid.UUID, string) error { return nil }
func (r *enumTestAuthRepo) CreateRefreshToken(context.Context, uuid.UUID, string, time.Time) error {
	return nil
}
func (r *enumTestAuthRepo) IsAccessTokenRevoked(context.Context, uuid.UUID, int64) (bool, error) {
	return false, nil
}
func (r *enumTestAuthRepo) RotateRefreshTokenSession(_ context.Context, oldToken, _ string, _ time.Time) (*database.UserRecord, error) {
	for _, u := range r.usersByID {
		if oldToken == "rt-"+u.UUID.String() {
			return u, nil
		}
	}
	return nil, errors.New("invalid refresh token")
}

var (
	sharedMiniRedis   *miniredis.Miniredis
	sharedMiniRedisMu sync.Mutex
)

func attachTestCacheForSuite(ctrl *controllers.AuthController) {
	sharedMiniRedisMu.Lock()
	defer sharedMiniRedisMu.Unlock()
	if sharedMiniRedis == nil {
		mr, err := miniredis.Run()
		if err != nil {
			panic(err)
		}
		sharedMiniRedis = mr
	}
	rdb := redis.NewClient(&redis.Options{Addr: sharedMiniRedis.Addr()})
	ctrl.SetCacheClient(cache.NewClientFromRedis(rdb))
}

func newUnlimitedCtrl(secret string, repo controllers.AuthRepository) *controllers.AuthController {
	authSvc := auth.NewAuthenticator(secret)
	ctrl := controllers.NewAuthController(authSvc, repo)
	attachTestCacheForSuite(ctrl)
	ctrl.SetJWTSecret(secret)
	noLimit := limiter.NewTokenBucketLimiter(limiter.RateLimitConfig{Capacity: 1000, RefillRatePerSec: 1000, ExpirationTimeout: time.Minute})
	ctrl.SetRateLimiter(noLimit)
	ctrl.SetRegisterRateLimiter(noLimit)
	ctrl.SetAccountLimiter(noLimit)
	return ctrl
}

func TestEmailEnumerationNeutralityAndProdVerifyDefault(t *testing.T) {
	const secret = "enumeration-test-jwt-secret-key-0123456"
	repo := newEnumTestAuthRepo()
	pwHash, _ := auth.HashPassword("Zq7-Kv4-Mn9-Tb2-Xc6-Rp8")
	wsID := uuid.New()
	activeUser := &database.UserRecord{
		UUID:           uuid.New(),
		Email:          "existing@gmail.com",
		Password:       pwHash,
		Role:           "owner",
		Status:         "active",
		OrganizationID: &wsID,
	}
	pendingUser := &database.UserRecord{
		UUID:           uuid.New(),
		Email:          "pending@gmail.com",
		Password:       pwHash,
		Role:           "owner",
		Status:         "pending_email",
		OrganizationID: &wsID,
	}
	repo.usersByEmail[activeUser.Email] = activeUser
	repo.usersByID[activeUser.UUID] = activeUser
	repo.usersByEmail[pendingUser.Email] = pendingUser
	repo.usersByID[pendingUser.UUID] = pendingUser

	mailer := &spyMailer{}
	t.Setenv("APP_ENV", "production")
	ctrl := newUnlimitedCtrl(secret, repo)
	ctrl.SetMailer(mailer)
	router := ctrl.Routes()
	userCtrl := controllers.NewUserController(ctrl, nil)

	// 1. Both HandleCheckEmail and UserController /user/email must return identical 200 OK payload.
	reqExisting := httptest.NewRequest(http.MethodGet, "/email?email=existing@gmail.com", nil)
	wExisting := httptest.NewRecorder()
	userCtrl.Routes().ServeHTTP(wExisting, reqExisting)

	reqMissing := httptest.NewRequest(http.MethodGet, "/email?email=nobody@gmail.com", nil)
	wMissing := httptest.NewRecorder()
	userCtrl.Routes().ServeHTTP(wMissing, reqMissing)

	if wExisting.Code != http.StatusOK || wMissing.Code != http.StatusOK {
		t.Fatalf("expected 200 for both /user/email checks, got existing=%d missing=%d", wExisting.Code, wMissing.Code)
	}
	if wExisting.Body.String() != wMissing.Body.String() {
		t.Fatalf("/user/email differs between existing and missing accounts:\nexisting: %s\nmissing:  %s", wExisting.Body.String(), wMissing.Body.String())
	}
	if strings.Contains(wExisting.Body.String(), "DUPLICATE_USER_EMAIL") {
		t.Fatalf("/user/email leaked DUPLICATE_USER_EMAIL oracle: %s", wExisting.Body.String())
	}

	// 2. /confirm-email for unknown user must not return 404 "user not found".
	ghostTok, err := auth.CreateEmailConfirmationToken(uuid.New(), "ghost@gmail.com", secret, time.Hour)
	if err != nil {
		t.Fatalf("mint confirm token: %v", err)
	}
	reqConfirm := httptest.NewRequest(http.MethodPost, "/confirm-email", bytes.NewBufferString(`{"token":"`+ghostTok+`"}`))
	wConfirm := httptest.NewRecorder()
	router.ServeHTTP(wConfirm, reqConfirm)
	if wConfirm.Code != http.StatusUnauthorized || strings.Contains(wConfirm.Body.String(), "user not found") {
		t.Fatalf("expected uniform 401 on unknown user confirm-email, got %d: %s", wConfirm.Code, wConfirm.Body.String())
	}

	// 3. /resend-email must return identical 200 without emailing already-active or missing accounts.
	for _, email := range []string{"nobody@gmail.com", "existing@gmail.com"} {
		reqResend := httptest.NewRequest(http.MethodPost, "/resend-email", bytes.NewBufferString(`{"email":"`+email+`"}`))
		wResend := httptest.NewRecorder()
		router.ServeHTTP(wResend, reqResend)
		if wResend.Code != http.StatusOK {
			t.Fatalf("resend-email(%s): expected 200, got %d", email, wResend.Code)
		}
	}
	ctrl.WaitPendingEmails()
	if mailer.calls() != 0 {
		t.Fatalf("expected 0 confirmation emails sent for active/nonexistent accounts, got %d", mailer.calls())
	}
	reqResendPending := httptest.NewRequest(http.MethodPost, "/resend-email", bytes.NewBufferString(`{"email":"pending@gmail.com"}`))
	wResendPending := httptest.NewRecorder()
	router.ServeHTTP(wResendPending, reqResendPending)
	ctrl.WaitPendingEmails()
	if wResendPending.Code != http.StatusOK || mailer.calls() != 1 {
		t.Fatalf("expected pending user resend to email once (got calls=%d code=%d)", mailer.calls(), wResendPending.Code)
	}

	// 4. Production fails closed (503) when Turnstile secret is unset, and once configured
	//    defaults to RequireEmailVerification=true without leaking a 409 Conflict oracle.
	newPayloadUnverified := `{"email":"brandnew@gmail.com","password":"Zq7-Kv4-Mn9-Tb2-Xc6-Rp8","workspace_name":"New Org"}`
	reqNoTurnstile := httptest.NewRequest(http.MethodPost, "/register", bytes.NewBufferString(newPayloadUnverified))
	wNoTurnstile := httptest.NewRecorder()
	router.ServeHTTP(wNoTurnstile, reqNoTurnstile)
	if wNoTurnstile.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 when Turnstile secret is unset in production, got %d: %s", wNoTurnstile.Code, wNoTurnstile.Body.String())
	}

	ctrl.SetTurnstileSecretKey("test-turnstile-secret")
	ctrl.SetTurnstileVerifier(func(context.Context, string, string, string) error { return nil })

	newPayload := `{"email":"brandnew@gmail.com","password":"Zq7-Kv4-Mn9-Tb2-Xc6-Rp8","workspace_name":"New Org","turnstile_token":"ok-tok"}`
	reqNew := httptest.NewRequest(http.MethodPost, "/register", bytes.NewBufferString(newPayload))
	wNew := httptest.NewRecorder()
	router.ServeHTTP(wNew, reqNew)
	if wNew.Code != http.StatusCreated {
		t.Fatalf("expected 201 on new prod signup, got %d: %s", wNew.Code, wNew.Body.String())
	}
	var newBody map[string]any
	_ = json.Unmarshal(wNew.Body.Bytes(), &newBody)
	if reqVerify, _ := newBody["requiresEmailVerification"].(bool); !reqVerify {
		t.Fatalf("expected production NewAuthController to enforce requiresEmailVerification=true by default, got %s", wNew.Body.String())
	}
	if newBody["accessToken"] != nil {
		t.Fatalf("must not mint accessToken before email confirmation")
	}

	dupPayload := `{"email":"existing@gmail.com","password":"Zq7-Kv4-Mn9-Tb2-Xc6-Rp8","workspace_name":"Dup Org","turnstile_token":"ok-tok"}`
	reqDup := httptest.NewRequest(http.MethodPost, "/register", bytes.NewBufferString(dupPayload))
	wDup := httptest.NewRecorder()
	router.ServeHTTP(wDup, reqDup)
	if wDup.Code == http.StatusConflict {
		t.Fatalf("duplicate signup under email verification must not expose 409 Conflict oracle: %s", wDup.Body.String())
	}
}

func TestSAMLRequiredBlocksPasswordRefreshAndSignup(t *testing.T) {
	const secret = "saml-enforcement-test-secret-0123456789"
	repo := newEnumTestAuthRepo()
	pw := "Zq7-Kv4-Mn9-Tb2-Xc6-Rp8"
	pwHash, _ := auth.HashPassword(pw)
	ssoWS := uuid.New()
	regularWS := uuid.New()

	ssoUser := &database.UserRecord{
		UUID:           uuid.New(),
		Email:          "alice@acme-sso.com",
		Password:       pwHash,
		Role:           "member",
		Status:         "active",
		OrganizationID: &ssoWS,
	}
	regularUser := &database.UserRecord{
		UUID:           uuid.New(),
		Email:          "bob@gmail.com",
		Password:       pwHash,
		Role:           "owner",
		Status:         "active",
		OrganizationID: &regularWS,
	}
	repo.usersByEmail[ssoUser.Email] = ssoUser
	repo.usersByID[ssoUser.UUID] = ssoUser
	repo.usersByEmail[regularUser.Email] = regularUser
	repo.usersByID[regularUser.UUID] = regularUser

	t.Setenv("APP_ENV", "test")
	ctrl := newUnlimitedCtrl(secret, repo)
	ctrl.SetSAMLRequirementChecker(func(_ context.Context, email string, wsID uuid.UUID) (bool, error) {
		return strings.HasSuffix(strings.ToLower(email), "@acme-sso.com") || wsID == ssoWS, nil
	})
	router := ctrl.Routes()

	// 1. Password login blocked with 403 SAML_REQUIRED for SAML-enforced user.
	reqSSO := httptest.NewRequest(http.MethodPost, "/login", bytes.NewBufferString(`{"email":"alice@acme-sso.com","password":"`+pw+`"}`))
	wSSO := httptest.NewRecorder()
	router.ServeHTTP(wSSO, reqSSO)
	if wSSO.Code != http.StatusForbidden || !strings.Contains(wSSO.Body.String(), "SAML_REQUIRED") {
		t.Fatalf("expected 403 SAML_REQUIRED on password login for SSO org, got %d: %s", wSSO.Code, wSSO.Body.String())
	}
	if strings.Contains(wSSO.Body.String(), "accessToken") {
		t.Fatal("must not issue accessToken when SAML SSO is required")
	}

	// 2. Refresh token blocked with 403 SAML_REQUIRED for SAML-enforced user.
	reqRefresh := httptest.NewRequest(http.MethodPost, "/refresh", bytes.NewBufferString(`{"refresh_token":"rt-`+ssoUser.UUID.String()+`"}`))
	wRefresh := httptest.NewRecorder()
	router.ServeHTTP(wRefresh, reqRefresh)
	if wRefresh.Code != http.StatusForbidden || !strings.Contains(wRefresh.Body.String(), "SAML_REQUIRED") {
		t.Fatalf("expected 403 SAML_REQUIRED on refresh for SSO org, got %d: %s", wRefresh.Code, wRefresh.Body.String())
	}

	// 3. Signup blocked on SAML-enforced domain.
	reqReg := httptest.NewRequest(http.MethodPost, "/register", bytes.NewBufferString(`{"email":"new@acme-sso.com","password":"`+pw+`","workspace_name":"Bypass"}`))
	wReg := httptest.NewRecorder()
	router.ServeHTTP(wReg, reqReg)
	if wReg.Code != http.StatusForbidden || !strings.Contains(wReg.Body.String(), "SAML_REQUIRED") {
		t.Fatalf("expected 403 SAML_REQUIRED on register for SSO domain, got %d: %s", wReg.Code, wReg.Body.String())
	}

	// 4. Control: non-SAML user continues to log in and refresh normally.
	reqRegLogin := httptest.NewRequest(http.MethodPost, "/login", bytes.NewBufferString(`{"email":"bob@gmail.com","password":"`+pw+`"}`))
	wRegLogin := httptest.NewRecorder()
	router.ServeHTTP(wRegLogin, reqRegLogin)
	if wRegLogin.Code != http.StatusOK || !strings.Contains(wRegLogin.Body.String(), "accessToken") {
		t.Fatalf("expected non-SAML user login 200 OK, got %d: %s", wRegLogin.Code, wRegLogin.Body.String())
	}
}

type spyAuthTrialStarter struct {
	startedWS []uuid.UUID
	claimedWS map[uuid.UUID]bool
}

func (s *spyAuthTrialStarter) HasWorkspaceVerifiedBYOK(context.Context, uuid.UUID) (bool, error) {
	return false, nil
}

func (s *spyAuthTrialStarter) StartWorkspaceTrial(_ context.Context, wsID uuid.UUID, planTier string, _ int, baseCredits float64, byok bool) (*database.WorkspaceTrialState, error) {
	s.startedWS = append(s.startedWS, wsID)
	return &database.WorkspaceTrialState{
		Valid:                       true,
		SubscriptionStatus:          "trial",
		PlanType:                    planTier,
		BYOK:                        byok,
		TrialEnd:                    time.Now().UTC().Add(14 * 24 * time.Hour).Format(time.RFC3339),
		TrialReviewCreditsTotal:     baseCredits,
		TrialReviewCreditsRemaining: baseCredits,
	}, nil
}

func (s *spyAuthTrialStarter) MarkWorkspaceTrialStartedEmailSent(_ context.Context, wsID uuid.UUID) (bool, error) {
	if s.claimedWS == nil {
		s.claimedWS = make(map[uuid.UUID]bool)
	}
	if s.claimedWS[wsID] {
		return false, nil
	}
	s.claimedWS[wsID] = true
	return true, nil
}

func TestAutoTrialStartAndEmailOnRegisterAndConfirmEmail(t *testing.T) {
	const secret = "auto-trial-activation-test-secret-0123456"
	const pw = "Zq7-Kv4-Mn9-Tb2-Xc6-Rp8"

	// 1. Immediate activation when verification is disabled starts trial & sends trial_started email.
	repo := newEnumTestAuthRepo()
	starter := &spyAuthTrialStarter{}
	spy := &spyMailer{}
	ctrl := newUnlimitedCtrl(secret, repo)
	ctrl.SetMailer(spy)
	ctrl.SetTrialStarter(starter)
	ctrl.SetRequireEmailVerification(false)

	req := httptest.NewRequest(http.MethodPost, "/register", bytes.NewBufferString(`{"email":"founder1@acme-dev.com","password":"`+pw+`","workspace_name":"Acme Dev"}`))
	w := httptest.NewRecorder()
	ctrl.Routes().ServeHTTP(w, req)
	if w.Code != http.StatusCreated {
		t.Fatalf("expected 201 on register, got %d: %s", w.Code, w.Body.String())
	}
	if len(starter.startedWS) != 1 {
		t.Fatalf("expected automatic trial start on immediate activation, got %d calls", len(starter.startedWS))
	}
	foundTrialStarted := false
	for _, a := range spy.SentActions {
		if a == "trial_started" {
			foundTrialStarted = true
		}
	}
	if !foundTrialStarted {
		t.Fatalf("expected trial_started email to be sent on register, got actions %+v", spy.SentActions)
	}

	// 2. When verification is required, /register stays pending (no trial started yet), then /confirm-email starts trial once.
	repo2 := newEnumTestAuthRepo()
	starter2 := &spyAuthTrialStarter{}
	spy2 := &spyMailer{}
	ctrl2 := newUnlimitedCtrl(secret, repo2)
	ctrl2.SetMailer(spy2)
	ctrl2.SetTrialStarter(starter2)
	ctrl2.SetRequireEmailVerification(true)

	req2 := httptest.NewRequest(http.MethodPost, "/register", bytes.NewBufferString(`{"email":"founder2@acme-dev.com","password":"`+pw+`","workspace_name":"Beta Dev"}`))
	w2 := httptest.NewRecorder()
	ctrl2.Routes().ServeHTTP(w2, req2)
	if w2.Code != http.StatusCreated {
		t.Fatalf("expected 201 on register with verification, got %d: %s", w2.Code, w2.Body.String())
	}
	if len(starter2.startedWS) != 0 {
		t.Fatalf("expected pending verification user not to start trial until email confirmed")
	}

	u2, err := repo2.GetUserByEmail(context.Background(), "founder2@acme-dev.com")
	if err != nil {
		t.Fatalf("expected pending user in repo: %v", err)
	}
	confirmTok, err := auth.CreateEmailConfirmationToken(u2.UUID, u2.Email, secret, time.Hour)
	if err != nil {
		t.Fatalf("CreateEmailConfirmationToken: %v", err)
	}
	reqConfirm := httptest.NewRequest(http.MethodPost, "/confirm-email", bytes.NewBufferString(`{"token":"`+confirmTok+`"}`))
	wConfirm := httptest.NewRecorder()
	ctrl2.Routes().ServeHTTP(wConfirm, reqConfirm)
	if wConfirm.Code != http.StatusOK {
		t.Fatalf("expected 200 on confirm-email, got %d: %s", wConfirm.Code, wConfirm.Body.String())
	}
	if len(starter2.startedWS) != 1 {
		t.Fatalf("expected auto trial start upon confirm-email, got %d calls", len(starter2.startedWS))
	}
}
