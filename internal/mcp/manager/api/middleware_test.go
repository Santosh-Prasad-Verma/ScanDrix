package api_test

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/golang-jwt/jwt/v5"
	mcpapi "github.com/scandrix/backend/internal/mcp/manager/api"
	"github.com/scandrix/backend/internal/mcp/manager/internalauth"
)

func TestMCPAuthGuard_RejectsAlgNoneAndMissingExpiration(t *testing.T) {
	const secret = "mcp-manager-test-secret-32-bytes-long!"
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	handler := mcpapi.AuthGuard(secret)(next)

	t.Run("rejects alg=none unsigned JWT", func(t *testing.T) {
		tok := jwt.NewWithClaims(jwt.SigningMethodNone, jwt.MapClaims{
			"organizationId": "org-1",
			"exp":            time.Now().Add(time.Hour).Unix(),
		})
		signed, err := tok.SignedString(jwt.UnsafeAllowNoneSignatureType)
		if err != nil {
			t.Fatalf("sign none token: %v", err)
		}
		req := httptest.NewRequest(http.MethodGet, "/mcp/status", nil)
		req.Header.Set("Authorization", "Bearer "+signed)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("expected 401 for alg=none JWT, got %d", rec.Code)
		}
	})

	t.Run("rejects JWT missing required exp claim", func(t *testing.T) {
		tok := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
			"organizationId": "org-1",
		})
		signed, err := tok.SignedString([]byte(secret))
		if err != nil {
			t.Fatalf("sign token without exp: %v", err)
		}
		req := httptest.NewRequest(http.MethodGet, "/mcp/status", nil)
		req.Header.Set("Authorization", "Bearer "+signed)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("expected 401 for JWT without exp claim, got %d", rec.Code)
		}
	})

	t.Run("rejects valid signature when jwtSecret is empty", func(t *testing.T) {
		emptyHandler := mcpapi.AuthGuard("")(next)
		tok := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
			"organizationId": "org-1",
			"exp":            time.Now().Add(time.Hour).Unix(),
		})
		signed, err := tok.SignedString([]byte(""))
		if err != nil {
			t.Fatalf("sign empty-secret token: %v", err)
		}
		req := httptest.NewRequest(http.MethodGet, "/mcp/status", nil)
		req.Header.Set("Authorization", "Bearer "+signed)
		rec := httptest.NewRecorder()
		emptyHandler.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("expected 401 when AuthGuard secret is empty, got %d", rec.Code)
		}
	})

	t.Run("rejects HS256 JWT without explicit legacy opt-in", func(t *testing.T) {
		tok := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
			"organizationId": "org-1",
			"role":           "MEMBER",
			"exp":            time.Now().Add(time.Hour).Unix(),
		})
		signed, err := tok.SignedString([]byte(secret))
		if err != nil {
			t.Fatalf("sign hs256 token: %v", err)
		}
		req := httptest.NewRequest(http.MethodGet, "/mcp/status", nil)
		req.Header.Set("Authorization", "Bearer "+signed)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("expected 401 when HS256 legacy opt-in is disabled, got %d: %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("accepts valid HS256 JWT with explicit opt-in, exp, organizationId, and role", func(t *testing.T) {
		t.Setenv("MCP_ALLOW_LEGACY_HS256", "true")
		optInHandler := mcpapi.AuthGuard(secret)(next)
		tok := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
			"organizationId": "org-1",
			"role":           "MEMBER",
			"exp":            time.Now().Add(time.Hour).Unix(),
		})
		signed, err := tok.SignedString([]byte(secret))
		if err != nil {
			t.Fatalf("sign valid token: %v", err)
		}
		req := httptest.NewRequest(http.MethodGet, "/mcp/status", nil)
		req.Header.Set("Authorization", "Bearer "+signed)
		rec := httptest.NewRecorder()
		optInHandler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("expected 200 for valid JWT with legacy opt-in, got %d: %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("rejects JWT missing role claim on protected routes", func(t *testing.T) {
		t.Setenv("MCP_ALLOW_LEGACY_HS256", "true")
		optInHandler := mcpapi.AuthGuard(secret)(next)
		tok := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
			"organizationId": "org-1",
			"exp":            time.Now().Add(time.Hour).Unix(),
		})
		signed, err := tok.SignedString([]byte(secret))
		if err != nil {
			t.Fatalf("sign token without role: %v", err)
		}
		req := httptest.NewRequest(http.MethodGet, "/mcp/status", nil)
		req.Header.Set("Authorization", "Bearer "+signed)
		rec := httptest.NewRecorder()
		optInHandler.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("expected 403 for JWT missing role claim, got %d: %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("requires issuer in production", func(t *testing.T) {
		t.Setenv("MCP_ALLOW_LEGACY_HS256", "true")
		t.Setenv("APP_ENV", "production")
		t.Setenv("MCP_JWT_ISSUER", "")
		prodHandler := mcpapi.AuthGuard(secret)(next)
		tok := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
			"organizationId": "org-1",
			"role":           "MEMBER",
			"exp":            time.Now().Add(time.Hour).Unix(),
		})
		signed, err := tok.SignedString([]byte(secret))
		if err != nil {
			t.Fatalf("sign prod token: %v", err)
		}
		req := httptest.NewRequest(http.MethodGet, "/mcp/status", nil)
		req.Header.Set("Authorization", "Bearer "+signed)
		rec := httptest.NewRecorder()
		prodHandler.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("expected 401 in production without MCP_JWT_ISSUER, got %d: %s", rec.Code, rec.Body.String())
		}
	})
}

func TestDocsBasicAuthFailsClosedWhenUnconfigured(t *testing.T) {
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	handler := mcpapi.DocsBasicAuth("", "")(next)
	req := httptest.NewRequest(http.MethodGet, "/docs", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected DocsBasicAuth with empty creds to fail closed 401, got %d", rec.Code)
	}
}

func TestMCPRouter_DoesNotTrustSpoofedXForwardedFor(t *testing.T) {
	handler := mcpapi.NewRouter(mcpapi.RouterConfig{
		Handler: &mcpapi.MCPHandler{},
	})
	router, ok := handler.(chi.Router)
	if !ok {
		t.Fatalf("expected chi.Router")
	}
	var seenRemoteAddr string
	router.Get("/_test/client-ip", func(w http.ResponseWriter, r *http.Request) {
		seenRemoteAddr = r.RemoteAddr
		w.WriteHeader(http.StatusOK)
	})

	req := httptest.NewRequest(http.MethodGet, "/_test/client-ip", nil)
	req.RemoteAddr = "198.51.100.25:12345"
	req.Header.Set("X-Forwarded-For", "127.0.0.1")
	req.Header.Set("CF-Connecting-IP", "10.0.0.5")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected /_test/client-ip 200, got %d", rec.Code)
	}
	if seenRemoteAddr != "198.51.100.25" {
		t.Fatalf("expected MCP router TrustedClientIP not to trust spoofed headers from public peer, got %q", seenRemoteAddr)
	}

	reqProxy := httptest.NewRequest(http.MethodGet, "/_test/client-ip", nil)
	reqProxy.RemoteAddr = "127.0.0.1:12345"
	reqProxy.Header.Set("X-Forwarded-For", "203.0.113.77, 127.0.0.1")
	recProxy := httptest.NewRecorder()
	router.ServeHTTP(recProxy, reqProxy)
	if recProxy.Code != http.StatusOK {
		t.Fatalf("expected /_test/client-ip 200 for trusted proxy, got %d", recProxy.Code)
	}
	if seenRemoteAddr != "203.0.113.77" {
		t.Fatalf("expected MCP router TrustedClientIP to resolve rightmost untrusted client 203.0.113.77 behind loopback proxy, got %q", seenRemoteAddr)
	}
}

func TestMCPRouter_ConnectionConfigMovedToInternalHMACAndRBACEnforced(t *testing.T) {
	const jwtSecret = "mcp-jwt-secret-test-32-bytes-minimum!!"
	const internalSecret = "mcp-internal-hmac-secret-32-bytes-!!"

	signUserJWT := func(role string) string {
		claims := jwt.MapClaims{
			"organizationId": "org-42",
			"exp":            time.Now().Add(time.Hour).Unix(),
		}
		if role != "" {
			claims["role"] = role
		}
		tok := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
		s, err := tok.SignedString([]byte(jwtSecret))
		if err != nil {
			t.Fatalf("sign user jwt: %v", err)
		}
		return s
	}

	t.Setenv("MCP_ALLOW_LEGACY_HS256", "true")
	r := mcpapi.NewRouter(mcpapi.RouterConfig{
		Handler:        &mcpapi.MCPHandler{},
		JWTSecret:      jwtSecret,
		InternalSecret: internalSecret,
	})

	// 1. User or Admin JWT hitting removed public connection-config routes gets 404
	for _, path := range []string{
		"/mcp/integration/scandrixmcp/linear-default/connection-config",
		"/mcp/integration/custom/custom-123/connection-config",
	} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Authorization", "Bearer "+signUserJWT("OWNER"))
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("expected %s to return 404 from public router, got %d", path, rec.Code)
		}
	}

	// 2. Internal connection-config endpoint rejects unauthenticated or user-JWT requests (401)
	reqNoHMAC := httptest.NewRequest(http.MethodGet, "/internal/mcp/integration/custom/custom-123/connection-config", nil)
	reqNoHMAC.Header.Set("Authorization", "Bearer "+signUserJWT("OWNER"))
	recNoHMAC := httptest.NewRecorder()
	r.ServeHTTP(recNoHMAC, reqNoHMAC)
	if recNoHMAC.Code != http.StatusUnauthorized {
		t.Fatalf("expected /internal/mcp without HMAC to return 401, got %d", recNoHMAC.Code)
	}

	// Empty internalSecret fails closed 401 even if caller supplies HMAC headers
	closedGuard := mcpapi.InternalServiceAuthGuard("")(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	reqClosed := httptest.NewRequest(http.MethodGet, "/internal/mcp/integration/custom/c1/connection-config", nil)
	_ = internalauth.SignRequest(reqClosed, internalSecret, "org-42", time.Now().UTC())
	recClosed := httptest.NewRecorder()
	closedGuard.ServeHTTP(recClosed, reqClosed)
	if recClosed.Code != http.StatusUnauthorized {
		t.Fatalf("expected empty InternalServiceAuthGuard secret to fail closed 401, got %d", recClosed.Code)
	}

	// Valid HMAC signature succeeds and binds verified org ID
	var capturedOrg string
	openGuard := mcpapi.InternalServiceAuthGuard(internalSecret)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		capturedOrg = mcpapi.GetOrgIDFromContext(r.Context())
		w.WriteHeader(http.StatusOK)
	}))
	reqValidInternal := httptest.NewRequest(http.MethodGet, "/internal/mcp/integration/custom/c1/connection-config", nil)
	if err := internalauth.SignRequest(reqValidInternal, internalSecret, "org-42", time.Now().UTC()); err != nil {
		t.Fatalf("sign internal req: %v", err)
	}
	recValidInternal := httptest.NewRecorder()
	openGuard.ServeHTTP(recValidInternal, reqValidInternal)
	if recValidInternal.Code != http.StatusOK || capturedOrg != "org-42" {
		t.Fatalf("expected valid HMAC internal request 200 with org-42, got code=%d org=%q", recValidInternal.Code, capturedOrg)
	}

	// Tampered URL path fails HMAC verification (401)
	reqTamperedPath := httptest.NewRequest(http.MethodGet, "/internal/mcp/integration/custom/other-id/connection-config", nil)
	reqTamperedPath.Header = reqValidInternal.Header.Clone()
	recTampered := httptest.NewRecorder()
	openGuard.ServeHTTP(recTampered, reqTamperedPath)
	if recTampered.Code != http.StatusUnauthorized {
		t.Fatalf("expected path-tampered internal request to fail 401, got %d", recTampered.Code)
	}

	// 3. Secret-mutating /mcp endpoints reject MEMBER, VIEWER, and missing role with 403
	mutatingReq := func(method, path, role string) int {
		req := httptest.NewRequest(method, path, nil)
		req.Header.Set("Authorization", "Bearer "+signUserJWT(role))
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		return rec.Code
	}
	for _, role := range []string{"", "MEMBER", "VIEWER"} {
		for _, tc := range []struct {
			m, p string
		}{
			{http.MethodPost, "/mcp/integration/scandrixmcp/linear/token"},
			{http.MethodPut, "/mcp/integration/custom/c1"},
			{http.MethodDelete, "/mcp/integration/custom/c1"},
			{http.MethodPost, "/mcp/integration/custom/oauth/initialize"},
		} {
			if code := mutatingReq(tc.m, tc.p, role); code != http.StatusForbidden {
				t.Fatalf("expected role=%q %s %s -> 403 Forbidden, got %d", role, tc.m, tc.p, code)
			}
		}
	}
}
