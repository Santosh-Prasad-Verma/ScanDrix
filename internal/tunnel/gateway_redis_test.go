package tunnel

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"golang.org/x/net/websocket"
)

func TestReverseTunnelCrossPodRedisRelay(t *testing.T) {
	internalTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"relayed":true,"path":"` + r.URL.Path + `"}`))
	}))
	defer internalTarget.Close()

	mr := miniredis.RunT(t)
	rdbA := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	defer func() { _ = rdbA.Close() }()
	rdbB := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	defer func() { _ = rdbB.Close() }()

	gwPodA := NewGateway(nil)
	gwPodA.SetRedisClient(rdbA)
	gwPodB := NewGateway(nil)
	gwPodB.SetRedisClient(rdbB)

	wsA := uuid.New()
	wsOther := uuid.New()
	agentID := uuid.New()

	wsSrv := httptest.NewServer(websocket.Handler(func(ws *websocket.Conn) {
		gwPodA.RegisterAndServeWS(context.Background(), wsA, agentID, ws)
	}))
	defer wsSrv.Close()

	conn, err := websocket.Dial("ws"+strings.TrimPrefix(wsSrv.URL, "http"), "", "http://localhost")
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
		if gwPodB.effectiveStatus(agentID, "offline") == "online" {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if status := gwPodB.effectiveStatus(agentID, "offline"); status != "online" {
		t.Fatalf("expected Pod B to observe agent online via Redis, got %q", status)
	}

	// Cross-tenant relay from Pod B must still fail closed with ErrForbiddenAgent.
	if _, err := gwPodB.ProxyRequest(ctx, wsOther, agentID, http.MethodGet, "/api/projects", nil, nil); err != ErrForbiddenAgent {
		t.Fatalf("expected ErrForbiddenAgent on cross-tenant relay, got %v", err)
	}

	resp, err := gwPodB.ProxyRequest(ctx, wsA, agentID, http.MethodGet, "/api/projects", nil, nil)
	if err != nil {
		t.Fatalf("expected cross-pod ProxyRequest via Redis to succeed, got %v", err)
	}
	if resp.Status != http.StatusOK || !strings.Contains(string(resp.Body), `"relayed":true`) {
		t.Fatalf("unexpected relayed response: status=%d body=%s err=%s", resp.Status, string(resp.Body), resp.Error)
	}
}
