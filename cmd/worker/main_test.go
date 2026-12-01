package main

import (
	"context"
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

type mockWorkerTrialStore struct {
	plan       *models.WorkspacePlanDetails
	onTrial    bool
	allowed    bool
	reason     string
	remaining  float64
	consumed   []string
	refunded   []string
}

func (m *mockWorkerTrialStore) GetWorkspacePlanDetails(context.Context, uuid.UUID) (*models.WorkspacePlanDetails, error) {
	return m.plan, nil
}
func (m *mockWorkerTrialStore) HasActiveWorkspaceTrial(context.Context, uuid.UUID) (bool, error) {
	return m.onTrial, nil
}
func (m *mockWorkerTrialStore) ConsumeTrialReviewCredit(_ context.Context, _ uuid.UUID, usageKey string) (bool, string, float64, error) {
	m.consumed = append(m.consumed, usageKey)
	return m.allowed, m.reason, m.remaining, nil
}
func (m *mockWorkerTrialStore) RefundTrialReviewCredit(_ context.Context, _ uuid.UUID, usageKey string) error {
	m.refunded = append(m.refunded, usageKey)
	return nil
}

func TestWorkerTrialCreditGuard(t *testing.T) {
	wsID := uuid.New()
	task := consumer.ReviewTaskPayload{
		TaskID:            uuid.New(),
		WorkspaceID:       wsID,
		RepoNamespace:     "acme/repo",
		PullRequestNumber: 12,
		HeadSHA:           "deadbeef",
	}

	// 1. Active unpaid trial consumes 1 deterministic PR SHA credit before execution
	storeAllowed := &mockWorkerTrialStore{
		plan:      &models.WorkspacePlanDetails{PlanTier: "COMMUNITY"},
		onTrial:   true,
		allowed:   true,
		remaining: 4,
	}
	_, key, consumed, err := enforceAndConsumeWorkerTrialCredit(context.Background(), storeAllowed, task)
	if err != nil {
		t.Fatalf("expected allowed trial task, got err: %v", err)
	}
	if !consumed || key != "worker:acme/repo:12:deadbeef" {
		t.Fatalf("expected consumed=true with deterministic key, got consumed=%v key=%q", consumed, key)
	}

	// 2. Exhausted trial refuses review before LLM call
	storeExhausted := &mockWorkerTrialStore{
		plan:    &models.WorkspacePlanDetails{PlanTier: "COMMUNITY"},
		onTrial: true,
		allowed: false,
		reason:  "TRIAL_REVIEW_CREDITS_EXHAUSTED",
	}
	_, _, consumedEx, errEx := enforceAndConsumeWorkerTrialCredit(context.Background(), storeExhausted, task)
	if errEx == nil || consumedEx {
		t.Fatalf("expected error and consumed=false on exhausted trial, got consumed=%v err=%v", consumedEx, errEx)
	}

	// 3. Active paid TEAM subscription bypasses trial consumption
	storePaid := &mockWorkerTrialStore{
		plan:    &models.WorkspacePlanDetails{PlanTier: "TEAM", SubscriptionStatus: "ACTIVE"},
		onTrial: true,
		allowed: false,
	}
	_, _, consumedPaid, errPaid := enforceAndConsumeWorkerTrialCredit(context.Background(), storePaid, task)
	if errPaid != nil || consumedPaid || len(storePaid.consumed) != 0 {
		t.Fatalf("paid TEAM workspace must skip trial credit decrement, got consumed=%v err=%v", consumedPaid, errPaid)
	}

	// 4. Pre-LLM failure refunds the consumed credit idempotently
	refundWorkerTrialCreditOnPreLLMFailure(context.Background(), storeAllowed, wsID, key)
	if len(storeAllowed.refunded) != 1 || storeAllowed.refunded[0] != key {
		t.Fatalf("expected refund for %q, got %+v", key, storeAllowed.refunded)
	}
}

type mockBillingExec struct {
	calls [][]byte
}

func (m *mockBillingExec) ProcessVerifiedWebhook(_ context.Context, payload []byte) error {
	m.calls = append(m.calls, payload)
	return nil
}

func TestHandleWorkerBillingMessage(t *testing.T) {
	exec := &mockBillingExec{}

	// 1. Razorpay webhook envelope routes to ProcessVerifiedWebhook
	rzpBody := []byte(`{"event":"payment.captured","payload":{}}`)
	if err := handleWorkerBillingMessage(context.Background(), nil, exec, nil, "billing.razorpay.webhook", rzpBody); err != nil {
		t.Fatalf("unexpected error routing razorpay webhook: %v", err)
	}
	if len(exec.calls) != 1 {
		t.Fatalf("expected 1 webhook execution call, got %d", len(exec.calls))
	}

	// 2. Internal billing.trial_expiring event succeeds without error even when not a Razorpay webhook
	internalBody := []byte(`{"workspace_id":"` + uuid.NewString() + `","daysRemaining":3}`)
	if err := handleWorkerBillingMessage(context.Background(), nil, exec, nil, "billing.trial_expiring", internalBody); err != nil {
		t.Fatalf("internal billing.trial_expiring event failed: %v", err)
	}
	if len(exec.calls) != 1 {
		t.Fatalf("internal event must not hit ProcessVerifiedWebhook, got %d calls", len(exec.calls))
	}
}
