package main

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
)

type mockOutboxVisibilityExtender struct {
	mu    sync.Mutex
	calls [][]uuid.UUID
	lease time.Duration
}

func (m *mockOutboxVisibilityExtender) ExtendOutboxVisibility(_ context.Context, ids []uuid.UUID, leaseDuration time.Duration) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	cp := append([]uuid.UUID(nil), ids...)
	m.calls = append(m.calls, cp)
	m.lease = leaseDuration
	return nil
}

func (m *mockOutboxVisibilityExtender) count() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.calls)
}

func TestRunWithOutboxVisibilityHeartbeat(t *testing.T) {
	ext := &mockOutboxVisibilityExtender{}
	evtID := uuid.New()

	err := runWithOutboxVisibilityHeartbeat(context.Background(), ext, evtID, 60*time.Second, 15*time.Millisecond, func() error {
		time.Sleep(55 * time.Millisecond)
		return nil
	})
	if err != nil {
		t.Fatalf("runWithOutboxVisibilityHeartbeat returned unexpected error: %v", err)
	}

	afterDone := ext.count()
	if afterDone < 2 {
		t.Fatalf("expected at least 2 visibility heartbeat extensions while executing, got %d", afterDone)
	}
	if ext.lease != 60*time.Second {
		t.Fatalf("expected lease duration 60s, got %v", ext.lease)
	}

	// Ensure heartbeat goroutine stopped cleanly after fn returned.
	time.Sleep(35 * time.Millisecond)
	if got := ext.count(); got != afterDone {
		t.Fatalf("expected heartbeat extensions to stop after fn completion (%d -> %d)", afterDone, got)
	}
}
