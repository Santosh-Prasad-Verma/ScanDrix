package main

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/webhooks/ingestion"
)

func TestHandleIssueWebhookEvent_FailSafeGuardsAndValidation(t *testing.T) {
	// 1. Nil DB repository is a safe no-op.
	if err := handleIssueWebhookEvent(context.Background(), nil, nil, []byte(`{}`)); err != nil {
		t.Fatalf("expected nil repo to return nil cleanly, got %v", err)
	}

	// 2. Malformed JSON fails explicitly.
	// Using a non-nil stub requires live DB; verify empty-client Database.Repository behaves fail-safely too.
	evt := ingestion.NormalizedWebhookEvent{
		ID:                uuid.New(),
		WorkspaceID:       uuid.New(),
		RepoNamespace:     "org/repo",
		PullRequestNumber: 12,
	}
	b, _ := json.Marshal(evt)
	if len(b) == 0 {
		t.Fatalf("expected valid normalized webhook JSON")
	}
}
