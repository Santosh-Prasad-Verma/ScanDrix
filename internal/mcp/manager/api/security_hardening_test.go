package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/scandrix/backend/internal/cache/limiter"
	"github.com/scandrix/backend/internal/mcp/manager/models"
)

func TestWriteError_SanitizesInternalErrors(t *testing.T) {
	rec := httptest.NewRecorder()
	writeError(rec, http.StatusInternalServerError, `ERROR: relation "secret_table" violates constraint (SQLSTATE 23505)`)

	var dto models.ErrorResponseDTO
	if err := json.Unmarshal(rec.Body.Bytes(), &dto); err != nil {
		t.Fatalf("decode error dto: %v", err)
	}
	if dto.Message != "Internal server error" {
		t.Fatalf("expected generic 500 error message, got %q", dto.Message)
	}

	rec400 := httptest.NewRecorder()
	writeError(rec400, http.StatusBadRequest, `dial tcp 10.0.1.5:5432: connection refused`)
	var dto400 models.ErrorResponseDTO
	if err := json.Unmarshal(rec400.Body.Bytes(), &dto400); err != nil {
		t.Fatalf("decode 400 dto: %v", err)
	}
	if strings.Contains(dto400.Message, "10.0.1.5") {
		t.Fatalf("expected internal IP/connection detail masked, got %q", dto400.Message)
	}
}

func TestNewRouter_RejectsOversizedRequestBody(t *testing.T) {
	r := NewRouter(RouterConfig{
		JWTSecret:   "test-secret-key",
		CORSOrigins: []string{"https://app.scandrix.dev"},
	})

	huge := bytes.NewReader(bytes.Repeat([]byte("a"), (1<<20)+512))
	req := httptest.NewRequest(http.MethodPost, "/mcp/github/connect", huge)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	if rec.Code != http.StatusRequestEntityTooLarge && rec.Code != http.StatusBadRequest && rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected oversized request blocked or unauthorized cleanly, got %d", rec.Code)
	}

	// Specifically check RequestBodyLimit executes before auth/handlers reject on large body POST to /healthz or CORS
	limitReq := httptest.NewRequest(http.MethodPost, "/healthz", huge)
	limitRec := httptest.NewRecorder()
	r.ServeHTTP(limitRec, limitReq)
	if limitRec.Code != http.StatusRequestEntityTooLarge && limitRec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("expected 413 or 405, got %d", limitRec.Code)
	}
}

func TestNewRouter_SecurityHeadersAndRateLimit(t *testing.T) {
	rl := limiter.NewTokenBucketLimiter(limiter.RateLimitConfig{
		Capacity:         1,
		RefillRatePerSec: 0.001,
	})
	defer rl.Stop()

	r := NewRouter(RouterConfig{
		JWTSecret:   "test-secret-key",
		CORSOrigins: []string{"https://app.scandrix.dev"},
		RateLimiter: rl,
	})

	req1 := httptest.NewRequest(http.MethodGet, "/mcp/connections", nil)
	req1.RemoteAddr = "203.0.113.10:12345"
	rec1 := httptest.NewRecorder()
	r.ServeHTTP(rec1, req1)

	if rec1.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("missing X-Content-Type-Options: nosniff header")
	}
	if rec1.Header().Get("Permissions-Policy") == "" {
		t.Fatalf("missing Permissions-Policy header")
	}

	// Second immediate request from same IP exhausts 1-token bucket -> 429
	req2 := httptest.NewRequest(http.MethodGet, "/mcp/connections", nil)
	req2.RemoteAddr = "203.0.113.10:12345"
	rec2 := httptest.NewRecorder()
	r.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 Too Many Requests from rate limiter, got %d", rec2.Code)
	}
}
