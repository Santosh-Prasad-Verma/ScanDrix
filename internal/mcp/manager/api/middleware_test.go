package api_test

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	mcpapi "github.com/scandrix/backend/internal/mcp/manager/api"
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

	t.Run("accepts valid HS256 JWT with exp and organizationId", func(t *testing.T) {
		tok := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
			"organizationId": "org-1",
			"exp":            time.Now().Add(time.Hour).Unix(),
		})
		signed, err := tok.SignedString([]byte(secret))
		if err != nil {
			t.Fatalf("sign valid token: %v", err)
		}
		req := httptest.NewRequest(http.MethodGet, "/mcp/status", nil)
		req.Header.Set("Authorization", "Bearer "+signed)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("expected 200 for valid JWT, got %d: %s", rec.Code, rec.Body.String())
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
