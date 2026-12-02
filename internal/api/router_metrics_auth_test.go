package api

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestMetricsAuthMiddleware(t *testing.T) {
	handler := metricsAuthMiddleware()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))

	t.Run("requires token in production when configured", func(t *testing.T) {
		t.Setenv("ENVIRONMENT", "production")
		t.Setenv("METRICS_SCRAPE_TOKEN", "prom-secret-token-xyz")

		reqNoAuth := httptest.NewRequest(http.MethodGet, "/metrics", nil)
		wNoAuth := httptest.NewRecorder()
		handler.ServeHTTP(wNoAuth, reqNoAuth)
		assert.Equal(t, http.StatusUnauthorized, wNoAuth.Code)

		reqWrong := httptest.NewRequest(http.MethodGet, "/metrics", nil)
		reqWrong.Header.Set("Authorization", "Bearer wrong-token")
		wWrong := httptest.NewRecorder()
		handler.ServeHTTP(wWrong, reqWrong)
		assert.Equal(t, http.StatusForbidden, wWrong.Code)

		reqOK := httptest.NewRequest(http.MethodGet, "/metrics", nil)
		reqOK.Header.Set("Authorization", "Bearer prom-secret-token-xyz")
		wOK := httptest.NewRecorder()
		handler.ServeHTTP(wOK, reqOK)
		assert.Equal(t, http.StatusOK, wOK.Code)
	})

	t.Run("fails closed in production when METRICS_SCRAPE_TOKEN is unset", func(t *testing.T) {
		t.Setenv("ENVIRONMENT", "production")
		t.Setenv("METRICS_SCRAPE_TOKEN", "")

		reqLoop := httptest.NewRequest(http.MethodGet, "/metrics", nil)
		reqLoop.RemoteAddr = "127.0.0.1:4444"
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, reqLoop)
		assert.Equal(t, http.StatusForbidden, w.Code)
	})

	t.Run("non-production denies non-loopback without token and permits loopback", func(t *testing.T) {
		t.Setenv("ENVIRONMENT", "development")
		t.Setenv("APP_ENV", "")
		t.Setenv("SCANDRIX_ENV", "")
		t.Setenv("GO_ENV", "")
		t.Setenv("METRICS_SCRAPE_TOKEN", "")

		reqRemote := httptest.NewRequest(http.MethodGet, "/metrics", nil)
		reqRemote.RemoteAddr = "203.0.113.5:5555"
		wRemote := httptest.NewRecorder()
		handler.ServeHTTP(wRemote, reqRemote)
		assert.Equal(t, http.StatusForbidden, wRemote.Code)

		reqLoop := httptest.NewRequest(http.MethodGet, "/metrics", nil)
		reqLoop.RemoteAddr = "127.0.0.1:5555"
		wLoop := httptest.NewRecorder()
		handler.ServeHTTP(wLoop, reqLoop)
		assert.Equal(t, http.StatusOK, wLoop.Code)
	})
}
