package application_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/scandrix/backend/internal/notifications/application"
)

func TestNotificationSseService_BridgesWorkerToAPIPodsViaRedis(t *testing.T) {
	mr := miniredis.RunT(t)
	rdbWorker := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	defer func() { _ = rdbWorker.Close() }()
	rdbAPI := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	defer func() { _ = rdbAPI.Close() }()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	workerSSE := application.NewNotificationSseService()
	workerSSE.AttachRedis(ctx, rdbWorker)
	defer workerSSE.Close()

	apiSSE := application.NewNotificationSseService()
	apiSSE.AttachRedis(ctx, rdbAPI)
	defer apiSSE.Close()

	userCh := make(chan []byte, 4)
	apiSSE.AddConnection("user-123", userCh)
	defer apiSSE.RemoveConnection("user-123", userCh)

	// Push from worker pod; verify API pod connected stream receives it once via Redis Pub/Sub.
	workerSSE.PushEvent("user-123", "review.completed", map[string]any{"pr": 42})

	select {
	case msg := <-userCh:
		if !strings.Contains(string(msg), "event: review.completed") || !strings.Contains(string(msg), `"pr":42`) {
			t.Fatalf("unexpected SSE payload delivered across pods: %s", string(msg))
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for cross-pod notification SSE delivery via Redis")
	}

	// Ensure origin echo did not double-deliver if pushed directly on API pod.
	apiSSE.PushEvent("user-123", "ping.local", map[string]any{"ok": true})
	select {
	case msg := <-userCh:
		if !strings.Contains(string(msg), "ping.local") {
			t.Fatalf("expected ping.local, got %s", string(msg))
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for local SSE push")
	}
	select {
	case extra := <-userCh:
		t.Fatalf("unexpected duplicate SSE delivery from Redis origin echo: %s", string(extra))
	case <-time.After(80 * time.Millisecond):
	}
}
