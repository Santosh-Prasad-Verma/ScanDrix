package middleware_test

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"github.com/scandrix/backend/internal/api/middleware"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/cache/limiter"
	"github.com/scandrix/backend/pkg/models"
)

func TestSecurityHeadersMiddleware(t *testing.T) {
	handler := middleware.SecurityHeaders(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))

	req := httptest.NewRequest(http.MethodGet, "/test", nil)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	if w.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Errorf("expected X-Content-Type-Options: nosniff, got %s", w.Header().Get("X-Content-Type-Options"))
	}
	if w.Header().Get("X-Frame-Options") != "DENY" {
		t.Errorf("expected X-Frame-Options: DENY, got %s", w.Header().Get("X-Frame-Options"))
	}
	if w.Header().Get("X-XSS-Protection") != "0" {
		t.Errorf("expected X-XSS-Protection: 0, got %s", w.Header().Get("X-XSS-Protection"))
	}
	if w.Header().Get("Strict-Transport-Security") == "" {
		t.Errorf("expected Strict-Transport-Security header to be present")
	}
	if !strings.HasPrefix(w.Header().Get("Content-Security-Policy"), "default-src 'self'") {
		t.Errorf("expected CSP header, got %s", w.Header().Get("Content-Security-Policy"))
	}
	if !strings.Contains(w.Header().Get("Content-Security-Policy"), "frame-ancestors 'none'") {
		t.Errorf("expected CSP frame-ancestors 'none', got %s", w.Header().Get("Content-Security-Policy"))
	}
	if strings.Contains(w.Header().Get("Content-Security-Policy"), "'unsafe-inline'") {
		t.Errorf("API SecurityHeaders CSP must not allow 'unsafe-inline', got %s", w.Header().Get("Content-Security-Policy"))
	}
}

func TestCORSMiddlewarePreflightAndOrigin(t *testing.T) {
	corsHandler := middleware.CORS(middleware.DefaultCORSConfig())(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	// 1. Preflight OPTIONS request from allowed origin
	reqOptions := httptest.NewRequest(http.MethodOptions, "/api/v1/resource", nil)
	reqOptions.Header.Set("Origin", "http://localhost:3000")
	wOptions := httptest.NewRecorder()
	corsHandler.ServeHTTP(wOptions, reqOptions)

	if wOptions.Code != http.StatusNoContent {
		t.Fatalf("expected 204 No Content for OPTIONS preflight, got %d", wOptions.Code)
	}
	if wOptions.Header().Get("Access-Control-Allow-Origin") != "http://localhost:3000" {
		t.Fatalf("expected allow origin header for localhost:3000, got %s", wOptions.Header().Get("Access-Control-Allow-Origin"))
	}
	if wOptions.Header().Get("Access-Control-Allow-Credentials") != "true" {
		t.Fatalf("expected allow credentials: true")
	}

	// 2. Disallowed Origin
	reqDisallowed := httptest.NewRequest(http.MethodGet, "/api/v1/resource", nil)
	reqDisallowed.Header.Set("Origin", "http://evil-attacker.com")
	wDisallowed := httptest.NewRecorder()
	corsHandler.ServeHTTP(wDisallowed, reqDisallowed)

	if wDisallowed.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Fatalf("expected empty allow origin header for untrusted origin, got %s", wDisallowed.Header().Get("Access-Control-Allow-Origin"))
	}
}

func TestCSRFProtectionMiddleware(t *testing.T) {
	csrfHandler := middleware.CSRFProtection([]string{"http://localhost:3000"})(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))

	// 1. Safe GET request is allowed
	reqGet := httptest.NewRequest(http.MethodGet, "/api/v1/resource", nil)
	wGet := httptest.NewRecorder()
	csrfHandler.ServeHTTP(wGet, reqGet)
	if wGet.Code != http.StatusOK {
		t.Fatalf("expected 200 OK for GET, got %d", wGet.Code)
	}

	// 2. Cross-site browser POST without authorization is blocked
	reqCrossSite := httptest.NewRequest(http.MethodPost, "/api/v1/resource", nil)
	reqCrossSite.Header.Set("Sec-Fetch-Site", "cross-site")
	wCrossSite := httptest.NewRecorder()
	csrfHandler.ServeHTTP(wCrossSite, reqCrossSite)
	if wCrossSite.Code != http.StatusForbidden {
		t.Fatalf("expected 403 Forbidden for cross-site POST, got %d", wCrossSite.Code)
	}

	// 3. POST with Authorization Bearer header is allowed (API / CLI client)
	reqAuth := httptest.NewRequest(http.MethodPost, "/api/v1/resource", nil)
	reqAuth.Header.Set("Authorization", "Bearer eyJhbGciOi...")
	wAuth := httptest.NewRecorder()
	csrfHandler.ServeHTTP(wAuth, reqAuth)
	if wAuth.Code != http.StatusOK {
		t.Fatalf("expected 200 OK for authorized POST, got %d", wAuth.Code)
	}

	// 4. POST from allowed origin is permitted
	reqAllowed := httptest.NewRequest(http.MethodPost, "/api/v1/resource", nil)
	reqAllowed.Header.Set("Origin", "http://localhost:3000")
	wAllowed := httptest.NewRecorder()
	csrfHandler.ServeHTTP(wAllowed, reqAllowed)
	if wAllowed.Code != http.StatusOK {
		t.Fatalf("expected 200 OK for allowed origin POST, got %d", wAllowed.Code)
	}

	// 5. POST from disallowed origin is blocked
	reqEvil := httptest.NewRequest(http.MethodPost, "/api/v1/resource", nil)
	reqEvil.Header.Set("Origin", "http://evil-attacker.com")
	wEvil := httptest.NewRecorder()
	csrfHandler.ServeHTTP(wEvil, reqEvil)
	if wEvil.Code != http.StatusForbidden {
		t.Fatalf("expected 403 Forbidden for evil origin POST, got %d", wEvil.Code)
	}

	// 5b. POST with spoofed Host header matching arbitrary Origin must be blocked (SEC-015)
	reqHostSpoof := httptest.NewRequest(http.MethodPost, "/api/v1/resource", nil)
	reqHostSpoof.Host = "evil-spoofed-host.com"
	reqHostSpoof.Header.Set("Origin", "https://evil-spoofed-host.com")
	wHostSpoof := httptest.NewRecorder()
	csrfHandler.ServeHTTP(wHostSpoof, reqHostSpoof)
	if wHostSpoof.Code != http.StatusForbidden {
		t.Fatalf("expected 403 Forbidden for Host-header matched untrusted Origin, got %d", wHostSpoof.Code)
	}

	// 5c. SecurityHeaders must set Permissions-Policy (SEC-015)
	secH := middleware.SecurityHeaders(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	secW := httptest.NewRecorder()
	secH.ServeHTTP(secW, httptest.NewRequest(http.MethodGet, "/", nil))
	if pp := secW.Header().Get("Permissions-Policy"); pp == "" {
		t.Fatal("expected Permissions-Policy header from SecurityHeaders")
	}

	// 6. POST carrying ambient session cookies without Origin or Sec-Fetch-Site must fail closed
	reqCookieNoOrigin := httptest.NewRequest(http.MethodPost, "/api/v1/resource", nil)
	reqCookieNoOrigin.Header.Set("Cookie", "scandrix_token=ambient.cookie.jwt")
	wCookieNoOrigin := httptest.NewRecorder()
	csrfHandler.ServeHTTP(wCookieNoOrigin, reqCookieNoOrigin)
	if wCookieNoOrigin.Code != http.StatusForbidden {
		t.Fatalf("expected 403 Forbidden for cookie-bearing POST missing Origin/Sec-Fetch-Site, got %d", wCookieNoOrigin.Code)
	}

	// 7. POST carrying ambient session cookies with Sec-Fetch-Site: same-origin is permitted
	reqSameOrigin := httptest.NewRequest(http.MethodPost, "/api/v1/resource", nil)
	reqSameOrigin.Header.Set("Cookie", "scandrix_token=ambient.cookie.jwt")
	reqSameOrigin.Header.Set("Sec-Fetch-Site", "same-origin")
	wSameOrigin := httptest.NewRecorder()
	csrfHandler.ServeHTTP(wSameOrigin, reqSameOrigin)
	if wSameOrigin.Code != http.StatusOK {
		t.Fatalf("expected 200 OK for Sec-Fetch-Site: same-origin POST, got %d", wSameOrigin.Code)
	}
}

func TestRateLimitMiddleware(t *testing.T) {
	tb := limiter.NewTokenBucketLimiter(limiter.RateLimitConfig{
		Capacity:         2,
		RefillRatePerSec: 0.1,
	})
	defer tb.Stop()

	nextHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})

	limiterHandler := middleware.RateLimit(tb)(nextHandler)

	// First 2 requests should succeed
	for i := 0; i < 2; i++ {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/test", nil)
		req.RemoteAddr = "203.0.113.195:12345"
		w := httptest.NewRecorder()
		limiterHandler.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("expected 200 OK on request %d, got %d", i+1, w.Code)
		}
	}

	// Third request from same IP should be 429 Too Many Requests
	reqThrottled := httptest.NewRequest(http.MethodGet, "/api/v1/test", nil)
	reqThrottled.RemoteAddr = "203.0.113.195:12345"
	wThrottled := httptest.NewRecorder()
	limiterHandler.ServeHTTP(wThrottled, reqThrottled)
	if wThrottled.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 Too Many Requests, got %d", wThrottled.Code)
	}

	// Probe endpoints (/healthz) should bypass rate limiting
	reqHealth := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	reqHealth.RemoteAddr = "203.0.113.195:12345"
	wHealth := httptest.NewRecorder()
	limiterHandler.ServeHTTP(wHealth, reqHealth)
	if wHealth.Code != http.StatusOK {
		t.Fatalf("expected 200 OK on /healthz bypass, got %d", wHealth.Code)
	}
}

func TestExtractClientIPTrustedProxySecurity(t *testing.T) {
	// Configure only 10.50.0.0/16 as trusted proxy
	middleware.SetTrustedProxies([]string{"10.50.0.0/16"})

	// 1. Untrusted direct client attempting to spoof X-Forwarded-For
	reqUntrusted := httptest.NewRequest(http.MethodGet, "/api/v1/test", nil)
	reqUntrusted.RemoteAddr = "192.168.1.100:12345"
	reqUntrusted.Header.Set("X-Forwarded-For", "8.8.8.8, 1.1.1.1")
	reqUntrusted.Header.Set("X-Real-IP", "8.8.8.8")

	ip := middleware.ExtractClientIP(reqUntrusted)
	if ip != "192.168.1.100" {
		t.Fatalf("expected untrusted IP to ignore spoofed headers, got %s", ip)
	}

	// 2. Trusted proxy forwarding client IP
	reqTrusted := httptest.NewRequest(http.MethodGet, "/api/v1/test", nil)
	reqTrusted.RemoteAddr = "10.50.1.10:12345"
	reqTrusted.Header.Set("X-Forwarded-For", "203.0.113.50, 10.50.1.20")

	ipTrusted := middleware.ExtractClientIP(reqTrusted)
	if ipTrusted != "203.0.113.50" {
		t.Fatalf("expected trusted proxy to extract real client IP 203.0.113.50, got %s", ipTrusted)
	}
}

func TestExtractClientIPPrivateProxyExpansion(t *testing.T) {
	middleware.ResetTrustedProxies()
	defer middleware.ResetTrustedProxies()

	t.Setenv("TRUST_PRIVATE_PROXIES", "true")

	// Direct connecting peer is an internal VPC address (e.g. AWS ALB 10.0.1.5)
	req := httptest.NewRequest(http.MethodGet, "/api/v1/test", nil)
	req.RemoteAddr = "10.0.1.5:4321"
	req.Header.Set("X-Forwarded-For", "198.51.100.25, 10.0.1.20")

	ip := middleware.ExtractClientIP(req)
	if ip != "198.51.100.25" {
		t.Fatalf("expected private proxy expansion to extract client IP 198.51.100.25, got %s", ip)
	}
}

func TestExtractClientIPCloudflareHeader(t *testing.T) {
	middleware.ResetTrustedProxies()
	defer middleware.ResetTrustedProxies()

	// Direct connecting peer is trusted loopback/ingress
	middleware.SetTrustedProxies([]string{"127.0.0.1/32"})

	req := httptest.NewRequest(http.MethodGet, "/api/v1/test", nil)
	req.RemoteAddr = "127.0.0.1:8080"
	req.Header.Set("CF-Connecting-IP", "203.0.113.99")
	req.Header.Set("X-Forwarded-For", "198.51.100.1")

	ip := middleware.ExtractClientIP(req)
	if ip != "203.0.113.99" {
		t.Fatalf("expected CF-Connecting-IP priority to return 203.0.113.99, got %s", ip)
	}
}

func TestCSRFProtectionRejectsXRequestedWithBypass(t *testing.T) {
	csrfHandler := middleware.CSRFProtection([]string{"http://localhost:3000"})(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))

	// Attempt to bypass CSRF on a state-changing POST from evil origin using X-Requested-With
	reqEvil := httptest.NewRequest(http.MethodPost, "/api/v1/sensitive", nil)
	reqEvil.Header.Set("Origin", "http://evil-attacker.com")
	reqEvil.Header.Set("X-Requested-With", "XMLHttpRequest")
	wEvil := httptest.NewRecorder()

	csrfHandler.ServeHTTP(wEvil, reqEvil)
	if wEvil.Code != http.StatusForbidden {
		t.Fatalf("expected 403 Forbidden for evil origin even with X-Requested-With, got %d", wEvil.Code)
	}
}

type mockTierResolver struct {
	plans map[uuid.UUID]*models.WorkspacePlanDetails
}

func (m *mockTierResolver) GetWorkspacePlanDetails(ctx context.Context, wsID uuid.UUID) (*models.WorkspacePlanDetails, error) {
	if p, ok := m.plans[wsID]; ok {
		return p, nil
	}
	return &models.WorkspacePlanDetails{PlanTier: "COMMUNITY"}, nil
}

func TestTierRateLimitMiddleware(t *testing.T) {
	limiter := middleware.NewTierAwareRateLimiter()
	defer limiter.Stop()

	communityWs := uuid.New()
	teamWs := uuid.New()
	trialWs := uuid.New()

	resolver := &mockTierResolver{
		plans: map[uuid.UUID]*models.WorkspacePlanDetails{
			communityWs: {PlanTier: "COMMUNITY"},
			teamWs:      {PlanTier: "TEAM"},
			trialWs:     {PlanTier: "TRIAL"},
		},
	}

	nextHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})

	handler := middleware.TierRateLimit(limiter, resolver)(nextHandler)

	// 1. Unauthenticated request without workspace context bypasses tier limiter
	reqNoAuth := httptest.NewRequest(http.MethodGet, "/api/v1/reviews", nil)
	wNoAuth := httptest.NewRecorder()
	handler.ServeHTTP(wNoAuth, reqNoAuth)
	if wNoAuth.Code != http.StatusOK {
		t.Fatalf("expected 200 OK for request without workspace context, got %d", wNoAuth.Code)
	}

	// 2. Healthz bypasses tier limiter
	reqHealth := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	reqHealth = reqHealth.WithContext(auth.WithWorkspaceContext(reqHealth.Context(), communityWs))
	wHealth := httptest.NewRecorder()
	handler.ServeHTTP(wHealth, reqHealth)
	if wHealth.Code != http.StatusOK {
		t.Fatalf("expected 200 OK for /healthz bypass, got %d", wHealth.Code)
	}

	// 3. Community Tier allows up to 120 requests
	for i := 0; i < 120; i++ {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/reviews", nil)
		req = req.WithContext(auth.WithWorkspaceContext(req.Context(), communityWs))
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("expected 200 OK on community request %d, got %d", i+1, w.Code)
		}
	}

	// 4. 121st request for Community Tier receives 429 Too Many Requests
	reqCommunityExceeded := httptest.NewRequest(http.MethodGet, "/api/v1/reviews", nil)
	reqCommunityExceeded = reqCommunityExceeded.WithContext(auth.WithWorkspaceContext(reqCommunityExceeded.Context(), communityWs))
	wCommunityExceeded := httptest.NewRecorder()
	handler.ServeHTTP(wCommunityExceeded, reqCommunityExceeded)
	if wCommunityExceeded.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 Too Many Requests for community tier on request 121, got %d", wCommunityExceeded.Code)
	}

	var errResp map[string]any
	if err := json.Unmarshal(wCommunityExceeded.Body.Bytes(), &errResp); err != nil {
		t.Fatalf("failed to decode error response: %v", err)
	}
	if errResp["tier"] != "COMMUNITY" {
		t.Fatalf("expected tier COMMUNITY in error response, got %v", errResp["tier"])
	}

	// 5. Team Tier with higher capacity (1200) allows 121 requests without throttling
	for i := 0; i < 121; i++ {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/reviews", nil)
		req = req.WithContext(auth.WithWorkspaceContext(req.Context(), teamWs))
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("expected 200 OK on team tier request %d (higher capacity), got %d", i+1, w.Code)
		}
	}

	// Trial tier must share Team capacity so active dashboard onboarding never hits 120-req cap storms
	for i := 0; i < 150; i++ {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/pull-requests/executions", nil)
		req = req.WithContext(auth.WithWorkspaceContext(req.Context(), trialWs))
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("expected 200 OK on trial tier request %d, got %d", i+1, w.Code)
		}
	}
}

// F-26: the exemption used to be `strings.HasPrefix(path, "/cli")`, which
// covered every /cli route. That made /cli/business-validation reachable with
// nothing but an ambient session cookie. The exemption is now an explicit list of
// device-flow *initiation* endpoints; everything else under /cli gets the normal
// Sec-Fetch-Site / Origin check.
//
// These tests drive the middleware directly with a cross-site browser request,
// which is exactly the case the prefix match used to wave through.
func TestCSRFExemptionIsLimitedToDeviceFlowInitiation(t *testing.T) {
	csrf := middleware.CSRFProtection([]string{"http://localhost:3000"})
	hit := func(path string) *httptest.ResponseRecorder {
		h := csrf(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))
		}))
		// No Authorization header: this is an ambient-cookie browser request.
		req := httptest.NewRequest(http.MethodPost, path, nil)
		req.Header.Set("Sec-Fetch-Site", "cross-site")
		req.Header.Set("Origin", "https://evil.example")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// Without explicit auth headers or webhook/oauth exemption, cross-site POSTs fail closed with 403.
	for _, p := range []string{
		"/api/v1/cli/auth/login-init",
		"/api/v1/cli/auth/device-init",
		"/api/v1/cli/authorize/approve",
		"/api/v1/cli/business-validation",
		"/api/v1/cli/validate-key",
		"/api/v1/cli/sessions/events",
		"/api/v1/cli/memory/captures",
		"/cli/anything",
		"/clievil",
	} {
		if rec := hit(p); rec.Code != http.StatusForbidden {
			t.Errorf("%s must be CSRF-checked, got %d (want 403)", p, rec.Code)
		}
	}
}

// The non-/cli exemptions must survive the narrowing.
func TestCSRFNonCLIBypassesStillApply(t *testing.T) {
	csrf := middleware.CSRFProtection([]string{"http://localhost:3000"})
	hit := func(path string) int {
		h := csrf(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))
		req := httptest.NewRequest(http.MethodPost, path, nil)
		req.Header.Set("Sec-Fetch-Site", "cross-site")
		req.Header.Set("Origin", "https://evil.example")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}

	for _, p := range []string{"/api/v1/webhooks/github", "/api/v1/auth/oauth/callback"} {
		if code := hit(p); code != http.StatusOK {
			t.Errorf("%s should remain exempt, got %d", p, code)
		}
	}

	// An explicit bearer token is inherently CSRF-immune and still bypasses.
	h := csrf(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	req := httptest.NewRequest(http.MethodPost, "/api/v1/cli/business-validation", nil)
	req.Header.Set("Authorization", "Bearer some-token")
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Errorf("bearer-authenticated CLI call should bypass CSRF, got %d", rec.Code)
	}
}

func TestRequestBodyLimitMiddleware(t *testing.T) {
	// Limit to 100 bytes
	limit := int64(100)
	handler := middleware.RequestBodyLimit(limit)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		buf := make([]byte, 200)
		n, err := r.Body.Read(buf)
		if err != nil && err.Error() == "http: request body too large" {
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			_, _ = w.Write([]byte("too large"))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(buf[:n])
	}))

	// 1. Small payload under limit succeeds
	smallPayload := strings.Repeat("a", 50)
	reqSmall := httptest.NewRequest(http.MethodPost, "/test", strings.NewReader(smallPayload))
	recSmall := httptest.NewRecorder()
	handler.ServeHTTP(recSmall, reqSmall)
	if recSmall.Code != http.StatusOK {
		t.Fatalf("expected 200 OK for payload under limit, got %d", recSmall.Code)
	}

	// 2. Large payload over limit gets capped / rejected by MaxBytesReader
	largePayload := strings.Repeat("b", 150)
	reqLarge := httptest.NewRequest(http.MethodPost, "/test", strings.NewReader(largePayload))
	recLarge := httptest.NewRecorder()
	handler.ServeHTTP(recLarge, reqLarge)
	if recLarge.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 Payload Too Large on read over limit, got %d", recLarge.Code)
	}
}

type countingTierResolver struct {
	calls int
}

func (c *countingTierResolver) GetWorkspacePlanDetails(ctx context.Context, wsID uuid.UUID) (*models.WorkspacePlanDetails, error) {
	c.calls++
	return &models.WorkspacePlanDetails{PlanTier: "COMMUNITY"}, nil
}

func TestTierRateLimitCachesCommunityTier(t *testing.T) {
	limiter := middleware.NewTierAwareRateLimiter()
	defer limiter.Stop()

	resolver := &countingTierResolver{}
	wsID := uuid.New()
	handler := middleware.TierRateLimit(limiter, resolver)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	for i := 0; i < 5; i++ {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/capabilities", nil)
		req = req.WithContext(auth.WithWorkspaceContext(req.Context(), wsID))
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("expected 200 on request %d, got %d", i+1, rec.Code)
		}
	}

	if resolver.calls != 1 {
		t.Fatalf("expected COMMUNITY tier to be cached after 1 resolver lookup, got %d lookups", resolver.calls)
	}

	limiter.Invalidate(wsID)
	req := httptest.NewRequest(http.MethodGet, "/api/v1/capabilities", nil)
	req = req.WithContext(auth.WithWorkspaceContext(req.Context(), wsID))
	handler.ServeHTTP(httptest.NewRecorder(), req)
	if resolver.calls != 2 {
		t.Fatalf("expected resolver to refresh once after Invalidate, got %d lookups", resolver.calls)
	}
}

func TestCORSEmptyAllowlistFailsClosed(t *testing.T) {
	handler := middleware.CORS(middleware.CORSConfig{
		AllowedOrigins:   nil,
		AllowedMethods:   []string{"GET", "POST"},
		AllowedHeaders:   []string{"Content-Type", "Authorization"},
		AllowCredentials: true,
	})(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	req := httptest.NewRequest(http.MethodGet, "/api/v1/workspaces", nil)
	req.Header.Set("Origin", "https://evil.test")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if acao := rec.Header().Get("Access-Control-Allow-Origin"); acao != "" {
		t.Fatalf("empty CORS AllowedOrigins must NEVER reflect Origin %q, got %q", "https://evil.test", acao)
	}
	if acac := rec.Header().Get("Access-Control-Allow-Credentials"); acac != "" {
		t.Fatalf("empty CORS AllowedOrigins must NEVER set Allow-Credentials, got %q", acac)
	}
}

func TestCSRFRejectsArbitraryVercelPreviewOrigin(t *testing.T) {
	csrf := middleware.CSRFProtection([]string{"https://app.scandrix.dev"})(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	// Attacker preview hosted on vercel.app MUST be rejected with 403
	reqEvil := httptest.NewRequest(http.MethodPost, "/api/v1/rules", nil)
	reqEvil.Host = "api.scandrix.dev"
	reqEvil.Header.Set("Origin", "https://attacker-preview.vercel.app")
	recEvil := httptest.NewRecorder()
	csrf.ServeHTTP(recEvil, reqEvil)
	if recEvil.Code != http.StatusForbidden {
		t.Fatalf("expected 403 Forbidden for untrusted .vercel.app origin, got %d", recEvil.Code)
	}

	// Plaintext http://evil.scandrix.dev MUST also be rejected
	reqHTTPSub := httptest.NewRequest(http.MethodPost, "/api/v1/rules", nil)
	reqHTTPSub.Host = "api.scandrix.dev"
	reqHTTPSub.Header.Set("Origin", "http://evil.scandrix.dev")
	recHTTPSub := httptest.NewRecorder()
	csrf.ServeHTTP(recHTTPSub, reqHTTPSub)
	if recHTTPSub.Code != http.StatusForbidden {
		t.Fatalf("expected 403 Forbidden for non-HTTPS .scandrix.dev subdomain origin, got %d", recHTTPSub.Code)
	}

	// Empty allowedOrigins MUST still reject arbitrary cross-origin POSTs
	csrfEmpty := middleware.CSRFProtection(nil)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	reqCross := httptest.NewRequest(http.MethodPost, "/api/v1/rules", nil)
	reqCross.Host = "api.scandrix.dev"
	reqCross.Header.Set("Origin", "https://evil.example")
	recCross := httptest.NewRecorder()
	csrfEmpty.ServeHTTP(recCross, reqCross)
	if recCross.Code != http.StatusForbidden {
		t.Fatalf("expected 403 Forbidden when allowedOrigins is empty on cross-origin POST, got %d", recCross.Code)
	}

	// Exact configured origin still allowed
	reqOK := httptest.NewRequest(http.MethodPost, "/api/v1/rules", nil)
	reqOK.Host = "api.scandrix.dev"
	reqOK.Header.Set("Origin", "https://app.scandrix.dev")
	recOK := httptest.NewRecorder()
	csrf.ServeHTTP(recOK, reqOK)
	if recOK.Code != http.StatusOK {
		t.Fatalf("expected 200 OK for exact allowed origin, got %d", recOK.Code)
	}
}

type failingRateLimiter struct{}

func (failingRateLimiter) Allow(ctx context.Context, key string, tokens float64) (*limiter.RateLimitResult, error) {
	return nil, errors.New("redis connection refused")
}

func TestRateLimitMiddlewareFailsClosedOnLimiterError(t *testing.T) {
	called := false
	handler := middleware.RateLimit(failingRateLimiter{})(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		w.WriteHeader(http.StatusOK)
	}))

	req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", nil)
	req.RemoteAddr = "203.0.113.10:44321"
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if called {
		t.Fatal("next handler must NOT execute when rate limiter fails")
	}
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 Service Unavailable on rate limiter error, got %d", rec.Code)
	}
	if rec.Header().Get("Retry-After") != "5" {
		t.Fatalf("expected Retry-After: 5 header, got %q", rec.Header().Get("Retry-After"))
	}
}

func TestExtractClientIPCloudflareHeaderDeniedUnderPrivateProxyWithoutOptIn(t *testing.T) {
	middleware.ResetTrustedProxies()
	defer middleware.ResetTrustedProxies()

	t.Setenv("TRUST_PRIVATE_PROXIES", "true")
	t.Setenv("TRUST_CLOUDFLARE_HEADERS", "")

	req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/forgot-password", nil)
	req.RemoteAddr = "10.0.1.5:4321"
	req.Header.Set("CF-Connecting-IP", "1.2.3.4")
	req.Header.Set("True-Client-IP", "5.6.7.8")
	req.Header.Set("X-Forwarded-For", "198.51.100.77, 10.0.1.20")

	if got := middleware.ExtractClientIP(req); got != "198.51.100.77" {
		t.Fatalf("expected spoofed CF/True-Client-IP to be ignored under TRUST_PRIVATE_PROXIES without opt-in, got %q", got)
	}

	middleware.ResetTrustedProxies()
	t.Setenv("TRUST_CLOUDFLARE_HEADERS", "true")
	if got := middleware.ExtractClientIP(req); got != "1.2.3.4" {
		t.Fatalf("expected CF-Connecting-IP when TRUST_CLOUDFLARE_HEADERS=true, got %q", got)
	}
}

func signTestBFFIP(secret, clientIP string, ts int64) string {
	kMac := hmac.New(sha256.New, []byte(secret))
	kMac.Write([]byte("scandrix-bff-client-ip-v1"))
	derivedKey := kMac.Sum(nil)

	sigMac := hmac.New(sha256.New, derivedKey)
	sigMac.Write([]byte(fmt.Sprintf("%d:%s", ts, clientIP)))
	return hex.EncodeToString(sigMac.Sum(nil))
}

func TestExtractClientIPSignedBFFHeader(t *testing.T) {
	const testSecret = "super-secret-internal-proxy-signing-key"
	t.Setenv("INTERNAL_PROXY_HMAC_SECRET", testSecret)

	now := time.Now().UTC().Unix()
	clientIP := "198.51.100.42"
	sig := signTestBFFIP(testSecret, clientIP, now)

	// Valid HMAC signature must restore true client IP
	reqValid := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", nil)
	reqValid.RemoteAddr = "172.17.0.5:50000"
	reqValid.Header.Set("X-ScanDrix-Client-IP", clientIP)
	reqValid.Header.Set("X-ScanDrix-Client-IP-Ts", strconv.FormatInt(now, 10))
	reqValid.Header.Set("X-ScanDrix-Client-IP-Sig", sig)
	if got := middleware.ExtractClientIP(reqValid); got != clientIP {
		t.Fatalf("expected valid signed BFF IP %q, got %q", clientIP, got)
	}

	// Tampered IP must fail HMAC verification and fall back to RemoteAddr
	reqTampered := reqValid.Clone(context.Background())
	reqTampered.Header.Set("X-ScanDrix-Client-IP", "203.0.113.99")
	if got := middleware.ExtractClientIP(reqTampered); got != "172.17.0.5" {
		t.Fatalf("expected tampered signed header to fall back to 172.17.0.5, got %q", got)
	}

	// Expired timestamp (>120s) must fail verification and fall back to RemoteAddr
	expiredTs := now - 180
	reqExpired := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", nil)
	reqExpired.RemoteAddr = "172.17.0.5:50000"
	reqExpired.Header.Set("X-ScanDrix-Client-IP", clientIP)
	reqExpired.Header.Set("X-ScanDrix-Client-IP-Ts", strconv.FormatInt(expiredTs, 10))
	reqExpired.Header.Set("X-ScanDrix-Client-IP-Sig", signTestBFFIP(testSecret, clientIP, expiredTs))
	if got := middleware.ExtractClientIP(reqExpired); got != "172.17.0.5" {
		t.Fatalf("expected expired signed header to fall back to 172.17.0.5, got %q", got)
	}
}

func TestTrustedClientIPMiddleware_IgnoresSpoofedHeadersFromUntrustedPeer(t *testing.T) {
	var seenAddr string
	h := middleware.TrustedClientIP(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenAddr = r.RemoteAddr
		w.WriteHeader(http.StatusOK)
	}))

	req := httptest.NewRequest(http.MethodGet, "/mcp/health", nil)
	req.RemoteAddr = "198.51.100.50:44444"
	req.Header.Set("X-Forwarded-For", "127.0.0.1")
	req.Header.Set("X-Real-IP", "10.0.0.1")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if seenAddr != "198.51.100.50" {
		t.Fatalf("expected untrusted peer IP to remain 198.51.100.50, got %q", seenAddr)
	}

	reqProxy := httptest.NewRequest(http.MethodGet, "/mcp/health", nil)
	reqProxy.RemoteAddr = "127.0.0.1:44444"
	reqProxy.Header.Set("X-Forwarded-For", "203.0.113.88, 127.0.0.1")
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, reqProxy)
	if seenAddr != "203.0.113.88" {
		t.Fatalf("expected loopback proxy to resolve rightmost untrusted client 203.0.113.88, got %q", seenAddr)
	}
}

func TestTierRateLimitFailsClosedInProductionOnMissingOrDownRedis(t *testing.T) {
	wsID := uuid.New()
	resolver := &mockTierResolver{
		plans: map[uuid.UUID]*models.WorkspacePlanDetails{
			wsID: {PlanTier: "ENTERPRISE"},
		},
	}

	for _, env := range []string{"production", "staging", "stage"} {
		t.Run("missing_redis_"+env, func(t *testing.T) {
			t.Setenv("APP_ENV", env)
			tl := middleware.NewTierAwareRateLimiterWithRedis(nil)
			defer tl.Stop()

			called := false
			h := middleware.TierRateLimit(tl, resolver)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				called = true
				w.WriteHeader(http.StatusOK)
			}))

			req := httptest.NewRequest(http.MethodGet, "/api/v1/reviews", nil)
			req = req.WithContext(auth.WithWorkspaceContext(req.Context(), wsID))
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)

			if called {
				t.Fatalf("next handler must NOT run in %s when shared tier rate limiter store is missing", env)
			}
			if rec.Code != http.StatusServiceUnavailable {
				t.Fatalf("expected 503 Service Unavailable in %s, got %d", env, rec.Code)
			}
		})
	}

	t.Run("unreachable_redis_production_fails_closed", func(t *testing.T) {
		t.Setenv("APP_ENV", "production")
		rdb := redis.NewClient(&redis.Options{
			Addr:        "127.0.0.1:1",
			DialTimeout: 50 * time.Millisecond,
			MaxRetries:  0,
		})
		defer func() { _ = rdb.Close() }()

		tl := middleware.NewTierAwareRateLimiterWithRedis(rdb)
		defer tl.Stop()

		called := false
		h := middleware.TierRateLimit(tl, resolver)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			called = true
			w.WriteHeader(http.StatusOK)
		}))

		req := httptest.NewRequest(http.MethodGet, "/api/v1/reviews", nil)
		req = req.WithContext(auth.WithWorkspaceContext(req.Context(), wsID))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)

		if called {
			t.Fatal("next handler must NOT run in production when Redis is unreachable")
		}
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("expected 503 Service Unavailable on Redis outage in production, got %d", rec.Code)
		}
	})
}
