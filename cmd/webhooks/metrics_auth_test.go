package main

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
)

func TestWebhooksMetricsEndpoint_RequiresAuth(t *testing.T) {
	t.Setenv("METRICS_SCRAPE_TOKEN", "webhooks-secret-scrape-token")
	r := chi.NewRouter()
	mountWebhooksMetrics(r)

	// Unauthenticated request rejected with 401
	reqUnauth := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	recUnauth := httptest.NewRecorder()
	r.ServeHTTP(recUnauth, reqUnauth)
	if recUnauth.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without bearer token, got %d", recUnauth.Code)
	}

	// Wrong token rejected with 403
	reqWrong := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	reqWrong.Header.Set("Authorization", "Bearer wrong-token")
	recWrong := httptest.NewRecorder()
	r.ServeHTTP(recWrong, reqWrong)
	if recWrong.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on wrong bearer token, got %d", recWrong.Code)
	}

	// Valid token returns 200
	reqOK := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	reqOK.Header.Set("Authorization", "Bearer webhooks-secret-scrape-token")
	recOK := httptest.NewRecorder()
	r.ServeHTTP(recOK, reqOK)
	if recOK.Code != http.StatusOK {
		t.Fatalf("expected 200 on valid bearer token, got %d", recOK.Code)
	}
}
