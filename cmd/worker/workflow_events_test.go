package main

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/scandrix/backend/internal/sandbox/lease"
)

func TestHandleWorkerWorkflowEvent_RoutesCleanly(t *testing.T) {
	ctx := context.Background()

	// 1. repo_reindex
	if err := handleWorkerWorkflowEvent(ctx, nil, nil, "workflow.repo_reindex", []byte(`{"event":"workflow.repo_reindex","workspace_id":"11111111-1111-1111-1111-111111111111","repo_name":"acme/app"}`)); err != nil {
		t.Fatalf("repo_reindex failed: %v", err)
	}

	// 2. trial_nurturing
	if err := handleWorkerWorkflowEvent(ctx, nil, nil, "workflow.trial_nurturing", []byte(`{"event":"workflow.trial_nurturing","stage":"day_3_check"}`)); err != nil {
		t.Fatalf("trial_nurturing failed: %v", err)
	}

	// 3. watchdog_sweep via handleLifecycleEvent dispatch path
	payload, _ := json.Marshal(map[string]any{
		"event":        "workflow.watchdog_sweep",
		"workspace_id": "11111111-1111-1111-1111-111111111111",
	})
	var dummyReaper *lease.SandboxLeaseReaper
	if err := handleWorkerWorkflowEvent(ctx, nil, dummyReaper, "", payload); err != nil {
		t.Fatalf("watchdog_sweep failed: %v", err)
	}
	if err := handleLifecycleEvent(ctx, nil, nil, payload); err != nil {
		t.Fatalf("handleLifecycleEvent workflow delegation failed: %v", err)
	}
}
