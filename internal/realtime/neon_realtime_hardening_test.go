package realtime

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/database"
)

func TestPgReviewEventWriter_FailsClosedOnMissingScopeOrConflictingPublicFlag(t *testing.T) {
	writer := NewPgReviewEventWriter(&database.Client{})

	err := writer.WriteReviewEvent(context.Background(), ReviewEventRecord{
		ReviewID:  uuid.New(),
		EventType: "stage_started",
		IsPublic:  false,
		// Missing OrganizationID must be rejected before attempting SQL insert.
	})
	if err == nil || !strings.Contains(err.Error(), "organization_id") {
		t.Fatalf("expected fail-closed error for private event without organization_id, got %v", err)
	}

	err = writer.WriteReviewEvent(context.Background(), ReviewEventRecord{
		ReviewID:       uuid.New(),
		OrganizationID: uuid.New(),
		IsPublic:       true,
		EventType:      "stage_started",
	})
	if err == nil || !strings.Contains(err.Error(), "must not include organization_id") {
		t.Fatalf("expected fail-closed error for public event with organization_id, got %v", err)
	}
}

func TestNeonReviewMirror_PropagatesRegisteredScopeAndScopedEvents(t *testing.T) {
	writer := &mockReviewWriter{}
	mirror := NewNeonReviewMirror("wss://ep-demo.rt.c-5.ap-southeast-1.aws.neon.tech/", writer)
	if mirror == nil {
		t.Fatal("expected non-nil mirror")
	}

	ridPrivate := uuid.New()
	orgID := uuid.New()
	mirror.RegisterReviewScope(ridPrivate, orgID, false)
	mirror.MirrorReviewEvent(ridPrivate, "stage_started", "PARSE", map[string]string{"ok": "1"}, time.Now())

	ridPublic := uuid.New()
	mirror.MirrorScopedReviewEvent(ridPublic, uuid.Nil, true, "stage_started", "TRY", map[string]string{"ok": "2"}, time.Now())
	mirror.Close()

	writer.mu.Lock()
	defer writer.mu.Unlock()
	if len(writer.records) != 2 {
		t.Fatalf("expected 2 records, got %d", len(writer.records))
	}
	if writer.records[0].OrganizationID != orgID || writer.records[0].IsPublic {
		t.Fatalf("unexpected private record scope: %+v", writer.records[0])
	}
	if writer.records[1].OrganizationID != uuid.Nil || !writer.records[1].IsPublic {
		t.Fatalf("unexpected public record scope: %+v", writer.records[1])
	}
}
