package main

import (
	"testing"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/queue"
	"github.com/scandrix/backend/internal/queue/consumer"
	"github.com/scandrix/backend/pkg/models"
)

func TestResolveOutboxTargetQueue(t *testing.T) {
	cases := []struct {
		eventType string
		wantQueue string
		wantPub   bool
	}{
		{"review.triggered", queue.ReviewTaskQueue, true},
		{"scm.pull_request.opened", queue.ReviewTaskQueue, true},
		{"billing.invoice.paid", queue.BillingEventQueue, true},
		{"scm.lifecycle.installation_created", queue.LifecycleEventQueue, true},
		{"scm.pull_request.ignored", "", false},
		{"scm.pull_request.closed", "", false},
	}

	for _, tc := range cases {
		gotQueue, gotPub := resolveOutboxTargetQueue(tc.eventType)
		if gotQueue != tc.wantQueue || gotPub != tc.wantPub {
			t.Fatalf("resolveOutboxTargetQueue(%q) = (%q, %v), want (%q, %v)",
				tc.eventType, gotQueue, gotPub, tc.wantQueue, tc.wantPub)
		}
	}
}

func TestBuildReviewExecutionTaskPreservesMetadataAndPreFetchedDiff(t *testing.T) {
	taskID := uuid.New()
	wsID := uuid.New()
	repoID := uuid.New()

	payload := consumer.ReviewTaskPayload{
		TaskID:            taskID,
		WorkspaceID:       wsID,
		RepositoryID:      repoID,
		Provider:          models.ProviderGitHub,
		RepoNamespace:     "Santosh-Prasad-Verma/ScanDrix",
		PullRequestNumber: 16,
		Title:             "Fix review execution pipeline",
		BaseBranch:        "main",
		HeadSHA:           "abc123",
		BaseSHA:           "def456",
		Sender:            "tarun",
		RawDiff:           "diff --git a/a.go b/a.go\n+ok\n",
		CustomRules:       "no-secrets",
		CheckRunID:        777,
		Manual:            true,
	}

	execTask := buildReviewExecutionTask(payload, "", 4242, models.ProviderGitHub, nil)
	if execTask.ReviewID != taskID || execTask.PullNumber != 16 {
		t.Fatalf("unexpected ReviewID/PullNumber: %+v", execTask)
	}
	if execTask.Title != "Fix review execution pipeline" || execTask.BaseBranch != "main" {
		t.Fatalf("expected title/baseBranch preserved, got: %+v", execTask)
	}
	if execTask.RawDiff != payload.RawDiff || !execTask.Manual || execTask.CheckRunID != 777 || execTask.InstallationID != 4242 {
		t.Fatalf("expected RawDiff, Manual, CheckRunID, InstallationID preserved, got: %+v", execTask)
	}
}
