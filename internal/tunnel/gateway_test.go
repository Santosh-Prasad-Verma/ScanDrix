package tunnel

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"golang.org/x/net/websocket"
)

func TestReverseTunnelMultiplexingLoopback(t *testing.T) {
	// Mock air-walled internal target API server
	internalTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Internal-Probe", "ok")
		_, _ = w.Write([]byte(`{"internal_ok":true,"path":"` + r.URL.Path + `","q":"` + r.URL.RawQuery + `"}`))
	}))
	defer internalTarget.Close()

	gw := NewGateway(nil)
	wsA := uuid.New()
	wsB := uuid.New()
	agentID := uuid.New()
	done := make(chan struct{})

	wsSrv := httptest.NewServer(websocket.Handler(func(ws *websocket.Conn) {
		gw.RegisterAndServeWS(context.Background(), wsA, agentID, ws)
		close(done)
	}))
	defer wsSrv.Close()

	wsURL := "ws" + strings.TrimPrefix(wsSrv.URL, "http")
	conn, err := websocket.Dial(wsURL, "", "http://localhost")
	if err != nil {
		t.Fatalf("websocket.Dial failed: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		_ = ServeConnectorLoop(ctx, conn, internalTarget.URL, internalTarget.Client())
	}()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if gw.effectiveStatus(agentID, "offline") == "online" {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	// Cross-tenant IDOR must be rejected fail-closed.
	if _, err := gw.ProxyRequest(ctx, wsB, agentID, http.MethodGet, "/api/v4/projects", nil, nil); err != ErrForbiddenAgent {
		t.Fatalf("expected ErrForbiddenAgent for cross-tenant call, got %v", err)
	}
	// Path traversal must be rejected fail-closed.
	if _, err := gw.ProxyRequest(ctx, wsA, agentID, http.MethodGet, "/../etc/passwd", nil, nil); err == nil {
		t.Fatalf("expected path traversal rejection")
	}

	resp, err := gw.ProxyRequest(ctx, wsA, agentID, http.MethodGet, "/api/v4/projects?page=2", nil, nil)
	if err != nil {
		t.Fatalf("ProxyRequest failed: %v", err)
	}
	if resp.Status != http.StatusOK || !strings.Contains(string(resp.Body), `"q":"page=2"`) || resp.Headers["X-Internal-Probe"] != "ok" {
		t.Fatalf("unexpected proxied response: %+v", resp)
	}

	// Revoke immediately drops live session.
	if err := gw.RevokeAgent(ctx, wsA, agentID); err != nil {
		t.Fatalf("RevokeAgent failed: %v", err)
	}
	cancel()
	<-done
}
