package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/queue/relay"
	"github.com/scandrix/backend/internal/webhooks/ingestion"
)

func TestRunCanary_EndToEndAgainstRealJWKSAndWebhookHandler(t *testing.T) {
	const webhookSecret = "canary-test-webhook-secret-key-0123456"
	authSvc := auth.NewAuthenticator("canary-test-auth-secret-key-0123456789")
	resolver := ingestion.NewDynamicSecretResolver(nil, map[string]string{"github": webhookSecret})
	whHandler := ingestion.NewIngestionHandler(resolver, relay.NewOutboxStore())

	apiMux := http.NewServeMux()
	apiMux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
	})
	apiMux.HandleFunc("/readyz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"status": "ready"})
	})
	apiMux.HandleFunc("/.well-known/jwks.json", authSvc.HandleJWKS)
	apiMux.Handle("/webhooks/github", whHandler)
	apiSrv := httptest.NewServer(apiMux)
	defer apiSrv.Close()

	dashMux := http.NewServeMux()
	dashMux.HandleFunc("/sign-in", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.WriteHeader(http.StatusOK)
	})
	dashMux.HandleFunc("/api/version", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'; base-uri 'none'")
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"version": "1.0.0"})
	})
	dashSrv := httptest.NewServer(dashMux)
	defer dashSrv.Close()

	report, err := RunCanary(context.Background(), Config{
		APIURL:        apiSrv.URL,
		DashboardURL:  dashSrv.URL,
		WebhookSecret: webhookSecret,
		Timeout:       5 * time.Second,
	})
	if err != nil {
		t.Fatalf("expected canary to succeed, got error: %v (report=%+v)", err, report)
	}
	if !report.Passed || len(report.Checks) != 7 {
		t.Fatalf("expected 7 passing checks, got passed=%v len=%d", report.Passed, len(report.Checks))
	}
}

func TestRunCanary_FailsClosedOnMissingJWKS(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/.well-known/jwks.json" {
			_, _ = w.Write([]byte(`{"keys":[]}`))
			return
		}
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	}))
	defer srv.Close()

	report, err := RunCanary(context.Background(), Config{
		APIURL:  srv.URL,
		Timeout: 2 * time.Second,
	})
	if err == nil || report.Passed {
		t.Fatalf("expected canary to fail on empty JWKS, got err=%v report=%+v", err, report)
	}
}
