package review

import (
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
)

type recordingRealtimeMirror struct {
	mu     sync.Mutex
	events []string
}

func (m *recordingRealtimeMirror) MirrorReviewEvent(_ uuid.UUID, eventType, stage string, _ any, _ time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.events = append(m.events, eventType+":"+stage)
}

func TestStreamHub_MirrorsBroadcastToNeonRealtime(t *testing.T) {
	hub := NewStreamHub()
	mirror := &recordingRealtimeMirror{}
	hub.SetRealtimeMirror(mirror)

	rid := uuid.New()
	hub.Broadcast(rid, "stage_started", "PARSING_DIFF", map[string]string{"title": "PR #12"})

	mirror.mu.Lock()
	defer mirror.mu.Unlock()
	if len(mirror.events) != 1 || mirror.events[0] != "stage_started:PARSING_DIFF" {
		t.Fatalf("expected mirrored event 'stage_started:PARSING_DIFF', got %+v", mirror.events)
	}
}
