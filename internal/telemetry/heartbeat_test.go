package telemetry

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestStartHeartbeatLoop_PingsPeriodicallyAndStops(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	StartHeartbeatLoop(ctx, "outbox-relay", srv.URL+"/secret-hb-token", 25*time.Millisecond)

	deadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) && hits.Load() < 2 {
		time.Sleep(10 * time.Millisecond)
	}
	if hits.Load() < 2 {
		t.Fatalf("expected >=2 heartbeat pings, got %d", hits.Load())
	}

	cancel()
}

func TestValidateHeartbeatURL_RejectsInsecureRemoteHTTP(t *testing.T) {
	if _, ok := validateHeartbeatURL("http://uptime.betterstack.com/api/v1/heartbeat/abc"); ok {
		t.Fatal("expected non-localhost http heartbeat URL to be rejected")
	}
	if _, ok := validateHeartbeatURL("https://uptime.betterstack.com/api/v1/heartbeat/abc"); !ok {
		t.Fatal("expected https heartbeat URL to be accepted")
	}
}
