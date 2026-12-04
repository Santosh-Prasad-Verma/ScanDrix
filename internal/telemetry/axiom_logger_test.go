package telemetry

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

func TestNewConfiguredJSONLogger_ShipsAndRedactsSecrets(t *testing.T) {
	var mu sync.Mutex
	var received []map[string]any
	var authHeader string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authHeader = r.Header.Get("Authorization")
		body, _ := io.ReadAll(r.Body)
		var items []map[string]any
		if err := json.Unmarshal(body, &items); err == nil {
			mu.Lock()
			received = append(received, items...)
			mu.Unlock()
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	t.Setenv("AXIOM_INGEST_TOKEN", "xaat-test-ingest")
	t.Setenv("AXIOM_ENDPOINT", srv.URL)
	t.Setenv("AXIOM_LOGS_DATASET", "scandrix-prd-logs")
	t.Setenv("BETTERSTACK_SOURCE_TOKEN", "")

	logger, shutdown := NewConfiguredJSONLogger("scandrix-test", nil)
	logger.Info("review completed",
		"repo", "acme/app",
		"api_key", "super-secret-should-redact",
	)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	shutdown(ctx)

	mu.Lock()
	defer mu.Unlock()
	if authHeader != "Bearer xaat-test-ingest" {
		t.Fatalf("unexpected auth header: %q", authHeader)
	}
	if len(received) != 1 {
		t.Fatalf("expected 1 log entry, got %d", len(received))
	}
	if received[0]["service"] != "scandrix-test" || received[0]["repo"] != "acme/app" {
		t.Fatalf("unexpected payload: %#v", received[0])
	}
	if received[0]["api_key"] != "[REDACTED]" {
		t.Fatalf("expected secret attribute redacted, got %#v", received[0]["api_key"])
	}
	_ = slog.LevelInfo
}
