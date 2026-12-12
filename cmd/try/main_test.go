package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	scandrixMiddleware "github.com/scandrix/backend/internal/api/middleware"
	"github.com/scandrix/backend/internal/rules"
	"github.com/scandrix/backend/internal/try"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTryRouter_CORSAllowlistAndSecurityHeaders(t *testing.T) {
	evaluator, err := rules.NewEvaluator(rules.DefaultCatalog())
	require.NoError(t, err)
	rl := try.NewRateLimiter(2, time.Hour)
	featured := try.NewFeaturedRegistry()
	svc := try.NewPublicReviewService(rl, featured, evaluator)
	defer svc.Stop()

	corsCfg := scandrixMiddleware.CORSConfig{
		AllowedOrigins:   []string{"https://app.scandrix.dev"},
		AllowedMethods:   []string{"GET", "POST", "OPTIONS"},
		AllowedHeaders:   []string{"Content-Type", "Authorization"},
		AllowCredentials: false,
	}
	handler := buildTryRouter(corsCfg, svc, featured)

	t.Run("rejects untrusted origin with no wildcard ACAO", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodOptions, "/public/featured-reviews", nil)
		req.Header.Set("Origin", "https://evil.example")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		assert.Empty(t, rec.Header().Get("Access-Control-Allow-Origin"))
		assert.Equal(t, "nosniff", rec.Header().Get("X-Content-Type-Options"))
		assert.Equal(t, "DENY", rec.Header().Get("X-Frame-Options"))
	})

	t.Run("allows explicit allowlisted origin", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/public/featured-reviews", nil)
		req.Header.Set("Origin", "https://app.scandrix.dev")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		assert.Equal(t, http.StatusOK, rec.Code)
		assert.Equal(t, "https://app.scandrix.dev", rec.Header().Get("Access-Control-Allow-Origin"))
	})

	t.Run("embedded playground avoids innerHTML sinks", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		assert.Equal(t, http.StatusOK, rec.Code)
		assert.NotContains(t, rec.Body.String(), ".innerHTML")
	})

	t.Run("fails closed in production when Redis rate limiter is unconfigured", func(t *testing.T) {
		t.Setenv("APP_ENV", "production")
		req := httptest.NewRequest(http.MethodPost, "/public/review-pr", strings.NewReader(`{"prUrl":"https://github.com/acme/repo/pull/1"}`))
		req.Header.Set("Content-Type", "application/json")
		req.RemoteAddr = "198.51.100.10:1234"
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
		assert.Contains(t, rec.Body.String(), "service_unavailable")
	})
}
