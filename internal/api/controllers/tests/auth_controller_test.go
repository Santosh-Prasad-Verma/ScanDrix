package controllers_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"github.com/scandrix/backend/internal/api/controllers"
	"github.com/scandrix/backend/internal/api/dtos"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/cache"
	"github.com/scandrix/backend/internal/cache/limiter"
	"github.com/scandrix/backend/pkg/models"
)

func attachTestRedis(t *testing.T, ctrl *controllers.AuthController) {
	t.Helper()
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	ctrl.SetCacheClient(cache.NewClientFromRedis(rdb))
}

func TestAuthRateLimiterThrottling(t *testing.T) {
	authService := auth.NewAuthenticator("test-secret-key-1234567890123456")
	ctrl := controllers.NewAuthController(authService, nil)
	attachTestRedis(t, ctrl)

	// Configure a tight rate limiter for testing: Capacity = 3, Refill = 0.01/sec
	testLimiter := limiter.NewTokenBucketLimiter(limiter.RateLimitConfig{
		Capacity:          3,
		RefillRatePerSec:  0.01,
		ExpirationTimeout: 1 * time.Minute,
	})
	ctrl.SetRateLimiter(testLimiter)
	router := ctrl.Routes()

	loginBody := `{"email":"admin@example.com","password":"Zq7-Kv4-Mn9-Tb2-Xc6-Rp8"}`

	// 1. Send 3 valid requests -> Should all pass through without 429
	for i := 1; i <= 3; i++ {
		req := httptest.NewRequest(http.MethodPost, "/login", bytes.NewBufferString(loginBody))
		req.RemoteAddr = "192.168.1.100:54321"
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)

		if w.Code == http.StatusTooManyRequests {
			t.Fatalf("request %d should have been allowed, got 429 Too Many Requests", i)
		}
	}

	// 2. Fourth request from the same IP -> Must be blocked with 429 Too Many Requests
	reqBlocked := httptest.NewRequest(http.MethodPost, "/login", bytes.NewBufferString(loginBody))
	reqBlocked.RemoteAddr = "192.168.1.100:54321"
	wBlocked := httptest.NewRecorder()
	router.ServeHTTP(wBlocked, reqBlocked)

	if wBlocked.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 4th request to be blocked with 429 Too Many Requests, got %d", wBlocked.Code)
	}

	retryAfter := wBlocked.Header().Get("Retry-After")
	if retryAfter == "" {
		t.Error("expected Retry-After header to be set on 429 response")
	}

	// 3. Request from a different IP -> Should still be allowed (IP isolation)
	reqOtherIP := httptest.NewRequest(http.MethodPost, "/login", bytes.NewBufferString(loginBody))
	reqOtherIP.RemoteAddr = "192.168.1.200:54321"
	wOther := httptest.NewRecorder()
	router.ServeHTTP(wOther, reqOtherIP)

	if wOther.Code == http.StatusTooManyRequests {
		t.Errorf("request from different IP should be allowed, got 429")
	}
}

func TestAuthFailClosedWhenRepoNil(t *testing.T) {
	authService := auth.NewAuthenticator("test-jwt-secret-key-123456789012")
	ctrl := controllers.NewAuthController(authService, nil)
	attachTestRedis(t, ctrl)
	router := ctrl.Routes()

	// 1. /login must fail with 503 Service Unavailable when repo is nil
	loginPayload := `{"email":"engineer@company.com","password":"Zq7-Kv4-Mn9-Tb2-Xc6-Rp8"}`
	reqLogin := httptest.NewRequest(http.MethodPost, "/login", bytes.NewBufferString(loginPayload))
	wLogin := httptest.NewRecorder()
	router.ServeHTTP(wLogin, reqLogin)

	if wLogin.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 Service Unavailable from /login when repo is nil, got %d: %s", wLogin.Code, wLogin.Body.String())
	}

	// 2. /register must fail with 503 Service Unavailable when repo is nil
	regPayload := `{"email":"engineer@company.com","password":"Zq7-Kv4-Mn9-Tb2-Xc6-Rp8","display_name":"Engineer"}`
	reqReg := httptest.NewRequest(http.MethodPost, "/register", bytes.NewBufferString(regPayload))
	wReg := httptest.NewRecorder()
	router.ServeHTTP(wReg, reqReg)

	if wReg.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 Service Unavailable from /register when repo is nil, got %d: %s", wReg.Code, wReg.Body.String())
	}

	// 3. /refresh must fail with 503 Service Unavailable when repo is nil
	refreshPayload := `{"refresh_token":"some_refresh_token"}`
	reqRefresh := httptest.NewRequest(http.MethodPost, "/refresh", bytes.NewBufferString(refreshPayload))
	wRefresh := httptest.NewRecorder()
	router.ServeHTTP(wRefresh, reqRefresh)

	if wRefresh.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 Service Unavailable from /refresh when repo is nil, got %d: %s", wRefresh.Code, wRefresh.Body.String())
	}
}

func TestAuthProtectedEndpoints(t *testing.T) {
	authService := auth.NewAuthenticator("test-jwt-secret-key-123456789012")
	ctrl := controllers.NewAuthController(authService, nil)
	router := ctrl.Routes()

	userID := uuid.New()
	wsID := uuid.New()
	accessToken, refreshToken, err := authService.GenerateTokenPair(userID, wsID, models.RoleOwner)
	if err != nil {
		t.Fatalf("failed generating token pair: %v", err)
	}

	// 1. Call protected /me endpoint with valid access token -> Expect 200 OK
	reqMe := httptest.NewRequest(http.MethodGet, "/me", nil)
	reqMe.Header.Set("Authorization", "Bearer "+accessToken)
	wMe := httptest.NewRecorder()
	router.ServeHTTP(wMe, reqMe)

	if wMe.Code != http.StatusOK {
		t.Fatalf("expected 200 OK from /me with valid JWT, got %d: %s", wMe.Code, wMe.Body.String())
	}

	// 2. Call /me with tampered token -> Expect 401 Unauthorized
	reqTampered := httptest.NewRequest(http.MethodGet, "/me", nil)
	reqTampered.Header.Set("Authorization", "Bearer "+accessToken+"invalid")
	wTampered := httptest.NewRecorder()
	router.ServeHTTP(wTampered, reqTampered)

	if wTampered.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 Unauthorized for tampered token, got %d", wTampered.Code)
	}

	// 3. Call /logout with refresh token.
	//
	// This controller was built with a nil repository, and logout cannot end a
	// session without one: the access token has to be revoked server-side, and
	// with no store the only honest answer is "the session could not be ended".
	// It previously returned 200 here, which told the caller they were logged
	// out while their bearer token kept working (AUDIT_REMEDIATION.md F-18).
	// Cookies are still cleared, which is why the cookie-flag test above can
	// keep exercising this endpoint; see logout_revocation_test.go for the
	// successful path with a real repository.
	logoutPayload, _ := json.Marshal(dtos.LogoutRequest{
		RefreshToken: refreshToken,
	})
	reqLogout := httptest.NewRequest(http.MethodPost, "/logout", bytes.NewReader(logoutPayload))
	wLogout := httptest.NewRecorder()
	router.ServeHTTP(wLogout, reqLogout)

	if wLogout.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 from /logout when no repository is available, got %d: %s",
			wLogout.Code, wLogout.Body.String())
	}
	if len(wLogout.Result().Cookies()) == 0 {
		t.Error("logout must still clear the session cookies even when it cannot revoke")
	}
}

func TestHelpdeskSSOTokenEndpoint(t *testing.T) {
	authService := auth.NewAuthenticator("test-jwt-secret-key-123456789012")
	ctrl := controllers.NewAuthController(authService, nil)

	privKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("failed generating test RSA key: %v", err)
	}
	helpdeskSvc := auth.NewHelpdeskTokenServiceWithKey(privKey, "scandrix-api", "scandrix-helpdesk")
	ctrl.SetHelpdeskTokenService(helpdeskSvc)
	router := ctrl.Routes()

	userID := uuid.New()
	wsID := uuid.New()
	accessToken, _, _ := authService.GenerateTokenPairWithEmail(userID, wsID, models.RoleOwner, "support-user@company.com")

	// 1. Call protected /helpdesk-token with Bearer token
	req := httptest.NewRequest(http.MethodPost, "/helpdesk-token", nil)
	req.Header.Set("Authorization", "Bearer "+accessToken)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 OK from /helpdesk-token, got %d: %s", w.Code, w.Body.String())
	}

	var res struct {
		Token     string `json:"token"`
		TokenType string `json:"token_type"`
		ExpiresIn int    `json:"expires_in"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil || res.Token == "" {
		t.Fatalf("failed unmarshaling helpdesk token: %v", err)
	}
	if res.ExpiresIn != 300 || res.TokenType != "Bearer" {
		t.Errorf("expected 300s TTL and Bearer type, got expires_in=%d token_type=%s", res.ExpiresIn, res.TokenType)
	}

	// 2. Cryptographically verify the minted RS256 token against the public key
	claims, err := helpdeskSvc.VerifyHelpdeskToken(res.Token)
	if err != nil {
		t.Fatalf("failed verifying minted helpdesk token: %v", err)
	}
	if claims.Email != "support-user@company.com" || claims.Sub != userID.String() {
		t.Errorf("claims mismatch: email=%s, sub=%v", claims.Email, claims.Sub)
	}
}

func TestSSOCheckEndpoint(t *testing.T) {
	authService := auth.NewAuthenticator("test-jwt-secret-key-123456789012")
	ctrl := controllers.NewAuthController(authService, nil)
	router := ctrl.Routes()

	t.Run("empty domain returns active false", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/sso/check", nil)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)

		if w.Code != http.StatusOK {
			t.Fatalf("expected 200 OK, got %d", w.Code)
		}
		var resp map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &resp)
		if resp["active"] != false {
			t.Errorf("expected active: false, got %v", resp["active"])
		}
	})

	t.Run("domain check query parameter", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/sso/check?domain=acme-corp.com", nil)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)

		if w.Code != http.StatusOK {
			t.Fatalf("expected 200 OK, got %d", w.Code)
		}
	})
}

func TestEmailConfirmationEndpoint(t *testing.T) {
	authService := auth.NewAuthenticator("test-jwt-secret-key-123456789012")
	ctrl := controllers.NewAuthController(authService, nil)
	ctrl.SetJWTSecret("test-jwt-secret-key-123456789012")
	router := ctrl.Routes()

	userID := uuid.New()
	token, err := auth.CreateEmailConfirmationToken(userID, "dev@scandrix.io", "test-jwt-secret-key-123456789012", 15*time.Minute)
	if err != nil {
		t.Fatalf("failed creating token: %v", err)
	}

	t.Run("valid token confirms email", func(t *testing.T) {
		body := fmt.Sprintf(`{"token":"%s"}`, token)
		req := httptest.NewRequest(http.MethodPost, "/confirm-email", bytes.NewBufferString(body))
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)

		if w.Code != http.StatusOK {
			t.Fatalf("expected 200 OK, got %d: %s", w.Code, w.Body.String())
		}
		var resp map[string]string
		_ = json.Unmarshal(w.Body.Bytes(), &resp)
		if resp["message"] != "Email confirmed successfully" {
			t.Errorf("expected 'Email confirmed successfully', got %s", resp["message"])
		}
	})

	t.Run("invalid token fails confirmation", func(t *testing.T) {
		body := `{"token":"invalid-tampered-token"}`
		req := httptest.NewRequest(http.MethodPost, "/confirm-email", bytes.NewBufferString(body))
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)

		if w.Code != http.StatusUnauthorized {
			t.Fatalf("expected 401 Unauthorized, got %d", w.Code)
		}
	})

	t.Run("resend email confirmation", func(t *testing.T) {
		body := `{"email":"dev@scandrix.io"}`
		req := httptest.NewRequest(http.MethodPost, "/resend-email", bytes.NewBufferString(body))
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)

		if w.Code != http.StatusOK {
			t.Fatalf("expected 200 OK, got %d", w.Code)
		}
		var resp map[string]string
		_ = json.Unmarshal(w.Body.Bytes(), &resp)
		if resp["message"] != "Verification email sent" {
			t.Errorf("expected 'Verification email sent', got %s", resp["message"])
		}
	})
}

func TestPermissionsAndOrganizationParity(t *testing.T) {
	authService := auth.NewAuthenticator("test-jwt-secret-key-123456789012")
	permCtrl := controllers.NewPermissionsController()
	orgCtrl := controllers.NewOrganizationController(nil)

	r := chi.NewRouter()
	r.Use(authService.Middleware)
	r.Mount("/permissions", permCtrl.Routes())
	r.Mount("/organization", orgCtrl.Routes())

	wsID := uuid.New()
	userID := uuid.New()
	jwtToken, _, _ := authService.GenerateTokenPairWithEmail(userID, wsID, models.RoleOwner, "owner@scandrix.io")

	t.Run("permissions can-access check", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/permissions/can-access?action=read&resource=review", nil)
		req.Header.Set("Authorization", "Bearer "+jwtToken)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		if w.Code != http.StatusOK {
			t.Fatalf("expected 200 OK, got %d", w.Code)
		}
		var resp map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &resp)
		if resp["allowed"] != true {
			t.Errorf("expected allowed: true for owner, got %v", resp["allowed"])
		}
	})

	t.Run("organization release-track", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/organization/release-track", nil)
		req.Header.Set("Authorization", "Bearer "+jwtToken)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		if w.Code != http.StatusOK {
			t.Fatalf("expected 200 OK, got %d", w.Code)
		}
		var resp map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &resp)
		if resp["releaseTrack"] != "beta" {
			t.Errorf("expected beta release track, got %v", resp["releaseTrack"])
		}
	})

	t.Run("per-user repository assignment and access restriction", func(t *testing.T) {
		devUser := uuid.New()
		repo1 := uuid.New()
		repo2 := uuid.New()
		devToken, _, _ := authService.GenerateTokenPairWithEmail(devUser, wsID, models.RoleMember, "dev@scandrix.io")

		// 1. Assign repo1 to devUser
		assignBody := bytes.NewBufferString(fmt.Sprintf(`{"repo_ids":["%s"]}`, repo1.String()))
		assignReq := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/permissions/users/%s/repositories", devUser.String()), assignBody)
		assignReq.Header.Set("Authorization", "Bearer "+jwtToken) // Admin assigns
		assignReq.Header.Set("Content-Type", "application/json")
		assignW := httptest.NewRecorder()
		r.ServeHTTP(assignW, assignReq)

		if assignW.Code != http.StatusOK {
			t.Fatalf("assign repositories expected 200, got %d: %s", assignW.Code, assignW.Body.String())
		}

		// 2. Query assigned repos
		getReq := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/permissions/users/%s/repositories", devUser.String()), nil)
		getReq.Header.Set("Authorization", "Bearer "+jwtToken)
		getW := httptest.NewRecorder()
		r.ServeHTTP(getW, getReq)

		if getW.Code != http.StatusOK {
			t.Fatalf("get assigned repositories expected 200, got %d", getW.Code)
		}

		// 3. Check access: devUser can access repo1
		canReq1 := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/permissions/can-access?action=read&resource=repository&repository_id=%s", repo1.String()), nil)
		canReq1.Header.Set("Authorization", "Bearer "+devToken)
		canW1 := httptest.NewRecorder()
		r.ServeHTTP(canW1, canReq1)
		var canResp1 map[string]any
		_ = json.Unmarshal(canW1.Body.Bytes(), &canResp1)
		if canResp1["allowed"] != true {
			t.Errorf("expected allowed: true for assigned repo1, got %v", canResp1["allowed"])
		}

		// 4. Check access: devUser CANNOT access repo2
		canReq2 := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/permissions/can-access?action=read&resource=repository&repository_id=%s", repo2.String()), nil)
		canReq2.Header.Set("Authorization", "Bearer "+devToken)
		canW2 := httptest.NewRecorder()
		r.ServeHTTP(canW2, canReq2)
		var canResp2 map[string]any
		_ = json.Unmarshal(canW2.Body.Bytes(), &canResp2)
		if canResp2["allowed"] != false {
			t.Errorf("expected allowed: false for unassigned repo2, got %v", canResp2["allowed"])
		}

		// 5. Revoke repo1
		revokeReq := httptest.NewRequest(http.MethodDelete, fmt.Sprintf("/permissions/users/%s/repositories/%s", devUser.String(), repo1.String()), nil)
		revokeReq.Header.Set("Authorization", "Bearer "+jwtToken)
		revokeW := httptest.NewRecorder()
		r.ServeHTTP(revokeW, revokeReq)

		if revokeW.Code != http.StatusOK {
			t.Fatalf("revoke repo expected 200, got %d", revokeW.Code)
		}
	})

	t.Run("legacy assign-repos and assigned-repos wire parity", func(t *testing.T) {
		devUser := uuid.New()
		repoX := uuid.New()

		// Legacy assign
		legacyBody := bytes.NewBufferString(fmt.Sprintf(`{"userId":"%s","repoIds":["%s"]}`, devUser.String(), repoX.String()))
		legacyReq := httptest.NewRequest(http.MethodPost, "/permissions/assign-repos", legacyBody)
		legacyReq.Header.Set("Authorization", "Bearer "+jwtToken)
		legacyReq.Header.Set("Content-Type", "application/json")
		legacyW := httptest.NewRecorder()
		r.ServeHTTP(legacyW, legacyReq)

		if legacyW.Code != http.StatusOK {
			t.Fatalf("legacy assign-repos expected 200, got %d: %s", legacyW.Code, legacyW.Body.String())
		}

		// Legacy get
		legacyGetReq := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/permissions/assigned-repos?userId=%s", devUser.String()), nil)
		legacyGetReq.Header.Set("Authorization", "Bearer "+jwtToken)
		legacyGetW := httptest.NewRecorder()
		r.ServeHTTP(legacyGetW, legacyGetReq)

		if legacyGetW.Code != http.StatusOK {
			t.Fatalf("legacy assigned-repos expected 200, got %d", legacyGetW.Code)
		}
	})
}

func TestEmailConfirmationFailsClosedWhenSecretEmpty(t *testing.T) {
	authService := auth.NewAuthenticator("test-secret-1234567890123456")
	ctrl := controllers.NewAuthController(authService, nil)
	// Explicitly configure empty JWT secret to test fail-closed behavior (no fallback secret allowed)
	ctrl.SetJWTSecret("")
	router := ctrl.Routes()

	body := `{"token":"crafted.email.confirmation.token"}`
	req := httptest.NewRequest(http.MethodPost, "/confirm-email", bytes.NewBufferString(body))
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	// Must return 503 Service Unavailable, not accept fallback "scandrix-default-jwt-secret"
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 Service Unavailable when secret is empty, got %d: %s", w.Code, w.Body.String())
	}
}

func TestHeaderSpoofingRateLimitIsolation(t *testing.T) {
	authService := auth.NewAuthenticator("test-secret-1234567890123456")
	ctrl := controllers.NewAuthController(authService, nil)
	attachTestRedis(t, ctrl)

	testLimiter := limiter.NewTokenBucketLimiter(limiter.RateLimitConfig{
		Capacity:          2,
		RefillRatePerSec:  0.01,
		ExpirationTimeout: 1 * time.Minute,
	})
	ctrl.SetRateLimiter(testLimiter)
	router := ctrl.Routes()

	loginBody := `{"email":"admin@example.com","password":"Zq7-Kv4-Mn9-Tb2-Xc6-Rp8"}`

	// 1. Send 2 requests from client IP 198.51.100.50
	for i := 1; i <= 2; i++ {
		req := httptest.NewRequest(http.MethodPost, "/login", bytes.NewBufferString(loginBody))
		req.RemoteAddr = "198.51.100.50:54321"
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)

		if w.Code == http.StatusTooManyRequests {
			t.Fatalf("request %d should have passed, got 429", i)
		}
	}

	// 2. Third request from 198.51.100.50 attempting to spoof X-Real-IP and X-Forwarded-For
	reqSpoofed := httptest.NewRequest(http.MethodPost, "/login", bytes.NewBufferString(loginBody))
	reqSpoofed.RemoteAddr = "198.51.100.50:54321"
	reqSpoofed.Header.Set("X-Real-IP", "203.0.113.199")
	reqSpoofed.Header.Set("X-Forwarded-For", "203.0.113.199")
	wSpoofed := httptest.NewRecorder()
	router.ServeHTTP(wSpoofed, reqSpoofed)

	// Must be blocked because untrusted socket connection cannot spoof IP headers
	if wSpoofed.Code != http.StatusTooManyRequests {
		t.Fatalf("expected request with spoofed IP header from untrusted peer to be blocked with 429, got %d", wSpoofed.Code)
	}
}

func TestStandardPasswordVerification(t *testing.T) {
	pw := "CorrectHorseBatteryStaple123!"
	hashed, err := auth.HashPassword(pw)
	if err != nil {
		t.Fatalf("failed hashing password: %v", err)
	}

	if !auth.VerifyPassword(pw, hashed) {
		t.Fatal("expected valid password to verify successfully")
	}

	if auth.VerifyPassword("WrongPassword!", hashed) {
		t.Fatal("expected wrong password to return false")
	}

	if auth.VerifyPassword(pw, "") {
		t.Fatal("expected empty hash to return false")
	}
}

func TestRegisterDisposableEmailRejected(t *testing.T) {
	authService := auth.NewAuthenticator("test-secret-key-1234567890123456")
	ctrl := controllers.NewAuthController(authService, nil)
	router := ctrl.Routes()

	disposableEmails := []string{
		"bot@mailinator.com",
		"spam@tempmail.com",
		"attacker@10minutemail.com",
		"sybil@guerrillamail.com",
		"throwaway@sharklasers.com",
	}

	for idx, email := range disposableEmails {
		t.Run(email, func(t *testing.T) {
			payload := fmt.Sprintf(`{"email":"%s","password":"Zq7-Kv4-Mn9-Tb2-Xc6-Rp8","workspace_name":"Spam Org"}`, email)
			req := httptest.NewRequest(http.MethodPost, "/register", bytes.NewBufferString(payload))
			req.RemoteAddr = fmt.Sprintf("192.168.1.%d:12345", idx+50)
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)

			if w.Code != http.StatusBadRequest {
				t.Fatalf("expected 400 Bad Request for disposable email %s, got %d", email, w.Code)
			}
			if !bytes.Contains(w.Body.Bytes(), []byte("disposable or temporary email")) {
				t.Fatalf("expected disposable email error message, got: %s", w.Body.String())
			}
		})
	}
}

func TestRegisterHoneypotTriggered(t *testing.T) {
	authService := auth.NewAuthenticator("test-secret-key-1234567890123456")
	ctrl := controllers.NewAuthController(authService, nil)
	router := ctrl.Routes()

	// Honeypot website_url is filled by an automated scraper/bot
	botPayload := `{"email":"legit@gmail.com","password":"Zq7-Kv4-Mn9-Tb2-Xc6-Rp8","workspace_name":"My Workspace","website_url":"https://spam-link.com"}`
	req := httptest.NewRequest(http.MethodPost, "/register", bytes.NewBufferString(botPayload))
	req.RemoteAddr = "192.168.1.51:12345"
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 Bad Request when honeypot field is filled, got %d", w.Code)
	}
	if !bytes.Contains(w.Body.Bytes(), []byte("registration request could not be processed")) {
		t.Fatalf("expected honeypot rejection error message, got: %s", w.Body.String())
	}
}

func TestRegisterRateLimiterThrottling(t *testing.T) {
	authService := auth.NewAuthenticator("test-secret-key-1234567890123456")
	ctrl := controllers.NewAuthController(authService, nil)

	// Inject tight register rate limiter: Capacity = 2
	testLimiter := limiter.NewTokenBucketLimiter(limiter.RateLimitConfig{
		Capacity:          2,
		RefillRatePerSec:  0.0001,
		ExpirationTimeout: 1 * time.Minute,
	})
	ctrl.SetRegisterRateLimiter(testLimiter)
	router := ctrl.Routes()

	registerBody := `{"email":"newuser@gmail.com","password":"Zq7-Kv4-Mn9-Tb2-Xc6-Rp8","workspace_name":"Test Workspace"}`

	// First 2 requests pass rate limit
	for i := 1; i <= 2; i++ {
		req := httptest.NewRequest(http.MethodPost, "/register", bytes.NewBufferString(registerBody))
		req.RemoteAddr = "203.0.113.88:45678"
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)

		if w.Code == http.StatusTooManyRequests {
			t.Fatalf("request %d should not have been rate limited, got 429", i)
		}
	}

	// Third request from same IP is throttled
	reqBlocked := httptest.NewRequest(http.MethodPost, "/register", bytes.NewBufferString(registerBody))
	reqBlocked.RemoteAddr = "203.0.113.88:45678"
	wBlocked := httptest.NewRecorder()
	router.ServeHTTP(wBlocked, reqBlocked)

	if wBlocked.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 3rd registration request to be blocked with 429 Too Many Requests, got %d", wBlocked.Code)
	}
	if !bytes.Contains(wBlocked.Body.Bytes(), []byte("too many registration attempts")) {
		t.Fatalf("expected rate limit error message, got: %s", wBlocked.Body.String())
	}
}

func TestRegisterCustomBlockedDomains(t *testing.T) {
	authService := auth.NewAuthenticator("test-secret-key-1234567890123456")
	ctrl := controllers.NewAuthController(authService, nil)
	ctrl.SetBlockedEmailDomains([]string{"scamdomain.com", "phishing.org"})
	router := ctrl.Routes()

	blockedPayload := `{"email":"attacker@scamdomain.com","password":"Zq7-Kv4-Mn9-Tb2-Xc6-Rp8","workspace_name":"Scam Team"}`
	req := httptest.NewRequest(http.MethodPost, "/register", bytes.NewBufferString(blockedPayload))
	req.RemoteAddr = "192.168.1.52:12345"
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 Bad Request for custom blocked domain, got %d", w.Code)
	}
	if !bytes.Contains(w.Body.Bytes(), []byte("disposable or temporary email")) {
		t.Fatalf("expected disposable domain error message, got: %s", w.Body.String())
	}
}

func TestDualAxisAccountLockout(t *testing.T) {
	ctx := context.Background()
	authService := auth.NewAuthenticator("test-secret-key-1234567890123456")
	ctrl := controllers.NewAuthController(authService, nil)
	attachTestRedis(t, ctrl)
	router := ctrl.Routes()

	targetEmail := "victim.user@enterprise.com"

	// 1. Initial state: account is not locked
	locked, _ := ctrl.IsAccountLocked(ctx, targetEmail)
	if locked {
		t.Fatal("account should not be locked initially")
	}

	// 2. Record 4 failed logins: account should still not be locked
	for i := 1; i <= 4; i++ {
		isLocked, _ := ctrl.RecordFailedLogin(ctx, targetEmail)
		if isLocked {
			t.Fatalf("attempt %d should not have triggered lockout yet", i)
		}
	}

	// 3. 5th failed login triggers account lockout (OWASP ASVS V2.2.1)
	isLocked, retryAfter := ctrl.RecordFailedLogin(ctx, targetEmail)
	if !isLocked {
		t.Fatal("5th failed attempt must trigger account lockout")
	}
	if retryAfter <= 0 {
		t.Fatal("lockout must have positive retryAfter duration")
	}

	// Verify IsAccountLocked reports true
	nowLocked, retrySec := ctrl.IsAccountLocked(ctx, targetEmail)
	if !nowLocked || retrySec <= 0 {
		t.Fatal("IsAccountLocked should report true after 5 failures")
	}

	// 4. HTTP /login request for the locked account from a COMPLETELY NEW IP must be blocked with 429
	loginBody := fmt.Sprintf(`{"email":"%s","password":"SomePassword123!"}`, targetEmail)
	req := httptest.NewRequest(http.MethodPost, "/login", bytes.NewBufferString(loginBody))
	req.RemoteAddr = "198.51.100.99:34567" // brand new IP
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusTooManyRequests {
		t.Fatalf("expected locked account to be blocked with 429 Too Many Requests, got %d", w.Code)
	}
	if !bytes.Contains(w.Body.Bytes(), []byte("account temporarily locked")) {
		t.Fatalf("expected account locked error message, got: %s", w.Body.String())
	}
	if w.Header().Get("Retry-After") == "" {
		t.Fatal("expected Retry-After header to be set on 429 response")
	}

	// 5. A different account is unaffected
	otherEmail := "other.user@enterprise.com"
	otherLocked, _ := ctrl.IsAccountLocked(ctx, otherEmail)
	if otherLocked {
		t.Fatal("unrelated account should not be locked")
	}

	// 6. ClearFailedLogins (e.g. after successful auth) clears lockout
	ctrl.ClearFailedLogins(ctx, targetEmail)
	stillLocked, _ := ctrl.IsAccountLocked(ctx, targetEmail)
	if stillLocked {
		t.Fatal("lockout should be removed after ClearFailedLogins")
	}
}

func TestDualAxisAccountTargetedLimiter(t *testing.T) {
	authService := auth.NewAuthenticator("test-secret-key-1234567890123456")
	ctrl := controllers.NewAuthController(authService, nil)
	attachTestRedis(t, ctrl)

	// Configure account limiter with capacity 2 (burst 2)
	accountLimiter := limiter.NewTokenBucketLimiter(limiter.RateLimitConfig{
		Capacity:          2,
		RefillRatePerSec:  0.0001,
		ExpirationTimeout: 1 * time.Minute,
	})
	ctrl.SetAccountLimiter(accountLimiter)
	router := ctrl.Routes()

	targetPayload := `{"email":"targeted.executive@corp.com","password":"PasswordGuess1"}`

	// Request 1 from Proxy IP 1 -> Passes account limiter (fails with 503 because repo is nil)
	req1 := httptest.NewRequest(http.MethodPost, "/login", bytes.NewBufferString(targetPayload))
	req1.RemoteAddr = "101.0.0.1:1111"
	w1 := httptest.NewRecorder()
	router.ServeHTTP(w1, req1)
	if w1.Code == http.StatusTooManyRequests {
		t.Fatal("1st request should not have been rate limited")
	}

	// Request 2 from Proxy IP 2 -> Passes account limiter
	req2 := httptest.NewRequest(http.MethodPost, "/login", bytes.NewBufferString(targetPayload))
	req2.RemoteAddr = "102.0.0.2:2222"
	w2 := httptest.NewRecorder()
	router.ServeHTTP(w2, req2)
	if w2.Code == http.StatusTooManyRequests {
		t.Fatal("2nd request should not have been rate limited")
	}

	// Request 3 from Proxy IP 3 -> BLOCKED with 429 Too Many Requests because the account bucket is exhausted!
	req3 := httptest.NewRequest(http.MethodPost, "/login", bytes.NewBufferString(targetPayload))
	req3.RemoteAddr = "103.0.0.3:3333"
	w3 := httptest.NewRecorder()
	router.ServeHTTP(w3, req3)

	if w3.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 3rd request from rotating proxy to be blocked with 429 Too Many Requests, got %d", w3.Code)
	}
	if !bytes.Contains(w3.Body.Bytes(), []byte("too many login attempts for this account")) {
		t.Fatalf("expected account rate limit message, got: %s", w3.Body.String())
	}
}

func TestPasswordResetTokenRoundTripParsing(t *testing.T) {
	jwtSecret := "jwt-reset-test-secret-32-chars-long!"
	authService := auth.NewAuthenticator(jwtSecret)
	ctrl := controllers.NewAuthController(authService, nil)
	ctrl.SetJWTSecret(jwtSecret)
	router := ctrl.Routes()

	userID := uuid.New()
	email := "developer@scandrix.dev"
	currentPasswordHash := "$2a$10$abcdefghijklmnopqrstuvwxyz123456"

	token, err := auth.CreatePasswordResetToken(userID, email, currentPasswordHash, jwtSecret, 15*time.Minute)
	if err != nil {
		t.Fatalf("failed creating password reset token: %v", err)
	}

	// 1. Sending valid reset token without DB initialized returns 503 (repo nil), confirming payload parsing succeeded
	resetBody := fmt.Sprintf(`{"token":"%s","new_password":"NewZq7-Kv4-Mn9-Tb2-Xc6-Rp8"}`, token)
	req := httptest.NewRequest(http.MethodPost, "/reset-password", bytes.NewBufferString(resetBody))
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	// Since repo is nil in this unit test, it reaches "password reset not configured" (503 Service Unavailable)
	// ONLY if token format and JSON payload are valid.
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 Service Unavailable when repo is nil, got %d: %s", w.Code, w.Body.String())
	}

	// 2. Sending corrupted token fails with 400 Bad Request
	corruptedBody := `{"token":"invalid.token","new_password":"NewZq7-Kv4-Mn9-Tb2-Xc6-Rp8"}`
	reqCorrupt := httptest.NewRequest(http.MethodPost, "/reset-password", bytes.NewBufferString(corruptedBody))
	wCorrupt := httptest.NewRecorder()
	router.ServeHTTP(wCorrupt, reqCorrupt)

	if wCorrupt.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 Bad Request for corrupted token, got %d", wCorrupt.Code)
	}
}

func TestSecureCookieFlagsEvaluation(t *testing.T) {
	authService := auth.NewAuthenticator("test-secret-1234567890123456")
	ctrl := controllers.NewAuthController(authService, nil)
	router := ctrl.Routes()

	// 1. Secure is now applied by DEFAULT, including to a plain-HTTP request.
	//
	// AUDIT_REMEDIATION.md F-19: this assertion used to require Secure=false
	// for a non-TLS development request, which is the fail-open behaviour the
	// finding describes -- browsers then send the session cookie over
	// plaintext HTTP. The corrected contract is that the attribute is on unless
	// an operator explicitly opts out.
	for _, k := range []string{"ENVIRONMENT", "APP_ENV", "SCANDRIX_ENV", "GO_ENV", "COOKIE_SECURE"} {
		t.Setenv(k, "")
		if err := os.Unsetenv(k); err != nil {
			t.Fatalf("unset %s: %v", k, err)
		}
	}
	reqDev := httptest.NewRequest(http.MethodPost, "/logout", bytes.NewBufferString(`{}`))
	wDev := httptest.NewRecorder()
	router.ServeHTTP(wDev, reqDev)

	cookiesDev := wDev.Result().Cookies()
	for _, c := range cookiesDev {
		if c.Name == "scandrix_token" {
			if !c.Secure {
				t.Errorf("expected Secure=true by default on a non-TLS request, got false")
			}
			if !c.HttpOnly {
				t.Errorf("expected HttpOnly=true, got false")
			}
		}
	}

	// 2. Secure stays on, and a client-supplied header cannot change it.
	//    X-Forwarded-Proto is no longer an input to this decision.
	reqTLS := httptest.NewRequest(http.MethodPost, "/logout", bytes.NewBufferString(`{}`))
	reqTLS.Header.Set("X-Forwarded-Proto", "https")
	wTLS := httptest.NewRecorder()
	router.ServeHTTP(wTLS, reqTLS)

	cookiesTLS := wTLS.Result().Cookies()
	foundTLS := false
	for _, c := range cookiesTLS {
		if c.Name == "scandrix_token" {
			foundTLS = true
			if !c.Secure {
				t.Errorf("expected Secure=true, got false")
			}
		}
	}
	if !foundTLS {
		t.Error("expected scandrix_token cookie in logout response")
	}

	// 3. In production environment, cookie prefix __Host- is used for secure cookies
	t.Setenv("ENVIRONMENT", "production")
	reqProd := httptest.NewRequest(http.MethodPost, "/logout", bytes.NewBufferString(`{}`))
	reqProd.Header.Set("X-Forwarded-Proto", "https")
	wProd := httptest.NewRecorder()
	router.ServeHTTP(wProd, reqProd)

	cookiesProd := wProd.Result().Cookies()
	foundProd := false
	for _, c := range cookiesProd {
		if c.Name == "__Host-scandrix_token" {
			foundProd = true
			if !c.Secure {
				t.Errorf("expected Secure=true in production, got false")
			}
			if !c.HttpOnly {
				t.Errorf("expected HttpOnly=true in production, got false")
			}
		}
	}
	if !foundProd {
		t.Error("expected __Host-scandrix_token cookie in production logout response")
	}
}

func TestSSODomainVerificationAndTestConnectionEndpoints(t *testing.T) {
	jwtSecret := "test-secret-key-12345678901234567890123456789012"
	authenticator := auth.NewAuthenticator(jwtSecret)
	ctrl := controllers.NewAuthController(authenticator, nil)
	router := ctrl.Routes()

	wsID := uuid.New()
	otherWSID := uuid.New()
	userUUID := uuid.New()
	adminToken, _ := authenticator.GenerateToken(userUUID, wsID, models.RoleAdmin)
	ownerToken, _ := authenticator.GenerateToken(userUUID, wsID, models.RoleOwner)
	otherOwnerToken, _ := authenticator.GenerateToken(uuid.New(), otherWSID, models.RoleOwner)

	// 0. RBAC: Admin / Member are denied Owner-only SSO domain & test-connection controls
	reqAdmin := httptest.NewRequest(http.MethodPost, "/sso/domains/request-verification", bytes.NewBufferString(`{"domain":"acme.corp","contact_email":"admin@acme.corp"}`))
	reqAdmin.Header.Set("Authorization", "Bearer "+adminToken)
	reqAdmin.Header.Set("Content-Type", "application/json")
	wAdmin := httptest.NewRecorder()
	router.ServeHTTP(wAdmin, reqAdmin)
	if wAdmin.Code != http.StatusForbidden {
		t.Fatalf("Admin RequestDomainVerification expected 403, got %d: %s", wAdmin.Code, wAdmin.Body.String())
	}

	// 1. Request Domain Verification as Owner; token MUST NOT leak in HTTP response JSON
	reqBody := bytes.NewBufferString(`{"domain":"acme.corp","contact_email":"admin@acme.corp"}`)
	req := httptest.NewRequest(http.MethodPost, "/sso/domains/request-verification", reqBody)
	req.Header.Set("Authorization", "Bearer "+ownerToken)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("RequestDomainVerification expected 200, got %d: %s", w.Code, w.Body.String())
	}

	var verifResp map[string]any
	if err := json.NewDecoder(w.Body).Decode(&verifResp); err != nil {
		t.Fatalf("Failed parsing verification response: %v", err)
	}
	if verifResp["domain"] != "acme.corp" {
		t.Fatalf("Expected domain acme.corp, got %v", verifResp["domain"])
	}
	if _, leaked := verifResp["token"]; leaked {
		t.Fatalf("RequestDomainVerification leaked email token in JSON response: %+v", verifResp)
	}
	txtExpected, _ := verifResp["txt_record_expected"].(string)
	txtSecret := strings.TrimPrefix(txtExpected, "scandrix-domain-verification=")
	if txtSecret == "" {
		t.Fatalf("Expected non-empty txt_record_expected, got %v", txtExpected)
	}

	// Presenting DNS TXT challenge secret to /sso/domains/confirm-token must fail closed
	reqTXTSpoof := httptest.NewRequest(http.MethodPost, "/sso/domains/confirm-token", bytes.NewBufferString(`{"token":"`+txtSecret+`"}`))
	reqTXTSpoof.Header.Set("Authorization", "Bearer "+ownerToken)
	reqTXTSpoof.Header.Set("Content-Type", "application/json")
	wTXTSpoof := httptest.NewRecorder()
	router.ServeHTTP(wTXTSpoof, reqTXTSpoof)
	if wTXTSpoof.Code != http.StatusBadRequest {
		t.Fatalf("Expected 400 when spoofing confirm-token with DNS TXT secret, got %d", wTXTSpoof.Code)
	}

	// Cross-workspace token confirmation must fail even with the real out-of-band token
	recStatus, _ := ctrl.DomainVerifier().GetDomainStatus(context.Background(), wsID, "acme.corp")
	if recStatus != nil && recStatus.Token != "" {
		reqCross := httptest.NewRequest(http.MethodPost, "/sso/domains/confirm-token", bytes.NewBufferString(`{"token":"`+recStatus.Token+`"}`))
		reqCross.Header.Set("Authorization", "Bearer "+otherOwnerToken)
		reqCross.Header.Set("Content-Type", "application/json")
		wCross := httptest.NewRecorder()
		router.ServeHTTP(wCross, reqCross)
		if wCross.Code != http.StatusBadRequest {
			t.Fatalf("Expected cross-workspace ConfirmToken to fail, got %d", wCross.Code)
		}
	}

	// 2. Get Domain Status
	reqStatus := httptest.NewRequest(http.MethodGet, "/sso/domains/status?domain=acme.corp", nil)
	reqStatus.Header.Set("Authorization", "Bearer "+ownerToken)
	wStatus := httptest.NewRecorder()
	router.ServeHTTP(wStatus, reqStatus)

	if wStatus.Code != http.StatusOK {
		t.Fatalf("GetDomainStatus expected 200, got %d: %s", wStatus.Code, wStatus.Body.String())
	}

	// 3. Start SSO Connection Test (Owner only; use RFC 5737 IP so test works offline with fail-closed netguard DNS)
	startBody := bytes.NewBufferString(`{"provider_type":"SAML2","sso_url":"https://198.51.100.10/sso","domains":["acme.corp"]}`)
	reqStart := httptest.NewRequest(http.MethodPost, "/sso/test-connection/start", startBody)
	reqStart.Header.Set("Authorization", "Bearer "+ownerToken)
	reqStart.Header.Set("Content-Type", "application/json")
	wStart := httptest.NewRecorder()
	router.ServeHTTP(wStart, reqStart)

	if wStart.Code != http.StatusOK {
		t.Fatalf("StartSSOConnectionTest expected 200, got %d: %s", wStart.Code, wStart.Body.String())
	}

	var startResp map[string]any
	if err := json.NewDecoder(wStart.Body).Decode(&startResp); err != nil {
		t.Fatalf("Failed parsing start response: %v", err)
	}
	sessionID, ok := startResp["session_id"].(string)
	if !ok || sessionID == "" {
		t.Fatalf("Expected valid session_id, got %v", startResp["session_id"])
	}

	// 4. Poll SSO Connection Test Result (requires authenticated Owner workspace token and matching workspace)
	reqUnauthResult := httptest.NewRequest(http.MethodGet, "/sso/test-connection/result?session_id="+sessionID, nil)
	wUnauthResult := httptest.NewRecorder()
	router.ServeHTTP(wUnauthResult, reqUnauthResult)
	if wUnauthResult.Code != http.StatusUnauthorized {
		t.Fatalf("Unauthenticated GetSSOConnectionTestResult expected 401, got %d", wUnauthResult.Code)
	}

	reqResult := httptest.NewRequest(http.MethodGet, "/sso/test-connection/result?session_id="+sessionID, nil)
	reqResult.Header.Set("Authorization", "Bearer "+ownerToken)
	wResult := httptest.NewRecorder()
	router.ServeHTTP(wResult, reqResult)

	if wResult.Code != http.StatusOK {
		t.Fatalf("GetSSOConnectionTestResult expected 200, got %d: %s", wResult.Code, wResult.Body.String())
	}
	var resResp map[string]any
	if err := json.NewDecoder(wResult.Body).Decode(&resResp); err != nil {
		t.Fatalf("Failed parsing test result: %v", err)
	}
	if resResp["status"] != "PENDING" {
		t.Fatalf("Expected status PENDING, got %v", resResp["status"])
	}

	// 5. Test Callback rejects unbound requests (403) and rejects empty SAML response (400) when bound
	cbBody := bytes.NewBufferString(`{"session_id":"` + sessionID + `","saml_response":""}`)
	reqCbUnbound := httptest.NewRequest(http.MethodPost, "/sso/test-connection/callback", cbBody)
	reqCbUnbound.Header.Set("Content-Type", "application/json")
	wCbUnbound := httptest.NewRecorder()
	router.ServeHTTP(wCbUnbound, reqCbUnbound)
	if wCbUnbound.Code != http.StatusForbidden {
		t.Fatalf("Expected 403 on unbound SSO callback, got %d", wCbUnbound.Code)
	}

	reqCb := httptest.NewRequest(http.MethodPost, "/sso/test-connection/callback", bytes.NewBufferString(`{"session_id":"`+sessionID+`","saml_response":""}`))
	reqCb.Header.Set("Content-Type", "application/json")
	for _, c := range wStart.Result().Cookies() {
		reqCb.AddCookie(c)
	}
	wCb := httptest.NewRecorder()
	router.ServeHTTP(wCb, reqCb)

	if wCb.Code != http.StatusBadRequest {
		t.Fatalf("Expected 400 on empty SAML response, got %d", wCb.Code)
	}
}
