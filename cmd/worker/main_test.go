package main

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/notifications"
	"github.com/scandrix/backend/internal/notifications/application"
	"github.com/scandrix/backend/internal/notifications/domain/enums"
	"github.com/scandrix/backend/internal/notifications/infrastructure/adapters/email_providers"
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
		{"scm.push.pushed", "", false},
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
	plan      *models.WorkspacePlanDetails
	onTrial   bool
	allowed   bool
	reason    string
	remaining float64
	consumed  []string
	refunded  []string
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

	// 5. Option A: Cloud mode refuses COMMUNITY workspaces whose trial expired or is ineligible
	storeEndedCloud := &mockWorkerTrialStore{
		plan:    &models.WorkspacePlanDetails{PlanTier: "COMMUNITY"},
		onTrial: false,
	}
	_, _, consumedCloud, errCloud := enforceAndConsumeWorkerTrialCreditForMode(context.Background(), storeEndedCloud, task, true)
	if errCloud == nil || consumedCloud {
		t.Fatalf("cloud mode must block post-trial COMMUNITY review, got consumed=%v err=%v", consumedCloud, errCloud)
	}

	// 6. Option A: Self-hosted mode allows COMMUNITY (BYOK) when cloud trial is absent
	_, _, consumedSelf, errSelf := enforceAndConsumeWorkerTrialCreditForMode(context.Background(), storeEndedCloud, task, false)
	if errSelf != nil || consumedSelf {
		t.Fatalf("self-hosted mode must permit BYOK COMMUNITY review, got consumed=%v err=%v", consumedSelf, errSelf)
	}

	// 7. Option A: Cloud mode permits active paid TEAM workspaces even without an active trial
	storeCloudPaid := &mockWorkerTrialStore{
		plan:    &models.WorkspacePlanDetails{PlanTier: "TEAM", SubscriptionStatus: "ACTIVE"},
		onTrial: false,
	}
	_, _, consumedCloudPaid, errCloudPaid := enforceAndConsumeWorkerTrialCreditForMode(context.Background(), storeCloudPaid, task, true)
	if errCloudPaid != nil || consumedCloudPaid {
		t.Fatalf("cloud mode must permit paid TEAM subscription, got consumed=%v err=%v", consumedCloudPaid, errCloudPaid)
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

	// 3. Payment failure dispatches through NotificationEngine -> Email channel when configured
	emailMock := email_providers.NewMemoryEmailProvider()

	wsID := uuid.New()
	engine := notifications.NewEngine(nil, nil, emailMock, &mockBillingUserLookup{}, nil, notifications.Config{
		WebURL: "https://app.scandrix.dev",
	})
	if err := engine.RoutingRules.UpsertRule(context.Background(), wsID, application.UpsertRuleDto{
		Event:    "billing.payment_failed",
		Role:     "owner",
		Channels: map[string]bool{string(enums.ChannelEmail): true},
	}); err != nil {
		t.Fatalf("UpsertRule failed: %v", err)
	}
	SetWorkerBillingNotificationEngine(engine)
	defer SetWorkerBillingNotificationEngine(nil)

	failBody := []byte(`{"workspace_id":"` + wsID.String() + `","amount":4900,"currency":"USD","failureReason":"insufficient_funds"}`)
	if err := handleWorkerBillingMessage(context.Background(), nil, exec, nil, "billing.payment_failed", failBody); err != nil {
		t.Fatalf("billing.payment_failed dispatch failed: %v", err)
	}
	if len(emailMock.Sent) != 1 {
		t.Fatalf("expected billing delinquency notification dispatch, got %d emails", len(emailMock.Sent))
	}
}

type mockBillingUserLookup struct{}

func (m *mockBillingUserLookup) FindUserByID(_ context.Context, userID string) (*application.UserProfileRef, error) {
	return &application.UserProfileRef{UserID: userID, Email: "owner@acme.test", Role: "owner"}, nil
}

func (m *mockBillingUserLookup) FindUserByEmail(_ context.Context, email, _ string) (*application.UserProfileRef, error) {
	return &application.UserProfileRef{UserID: "user-1", Email: email, Role: "owner"}, nil
}

func (m *mockBillingUserLookup) FindUsersByRole(_ context.Context, _, role string) ([]*application.UserProfileRef, error) {
	return []*application.UserProfileRef{{UserID: "user-1", Email: "owner@acme.test", Role: role}}, nil
}

func (m *mockBillingUserLookup) FindAllOrgMembers(_ context.Context, _ string) ([]*application.UserProfileRef, error) {
	return []*application.UserProfileRef{{UserID: "user-1", Email: "owner@acme.test", Role: "owner"}}, nil
}
