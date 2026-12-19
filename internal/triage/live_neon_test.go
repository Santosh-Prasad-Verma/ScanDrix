package triage

import (
	"context"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/scandrix/backend/internal/database"
)

func TestTriageStores_LiveNeonRoundtripAndRLS(t *testing.T) {
	dsn := os.Getenv("SCANDRIX_E2E_RUNTIME_DSN")
	if dsn == "" {
		t.Skip("set SCANDRIX_E2E_RUNTIME_DSN to exercise Wave 6 Triage store against live Neon")
	}

	ctx := context.Background()
	client, err := database.NewClient(ctx, dsn)
	if err != nil {
		t.Fatalf("connect neon: %v", err)
	}
	defer client.Close()

	wsA, wsB, repoA, userA, otherAdmin := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	defer func() {
		_ = client.ExecAsSystem(context.Background(), func(tx pgx.Tx) error {
			_, _ = tx.Exec(context.Background(), `DELETE FROM public.workspaces WHERE id IN ($1, $2)`, wsA, wsB)
			return nil
		})
	}()

	if err := client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		for _, ws := range []uuid.UUID{wsA, wsB} {
			if _, err := tx.Exec(ctx, `INSERT INTO public.workspaces (id, name, slug) VALUES ($1, $2, $2)`, ws, "triage-"+ws.String()[:8]); err != nil {
				return err
			}
		}
		_, err := tx.Exec(ctx, `
			INSERT INTO public.tracked_repositories (id, workspace_id, provider, namespace_path, external_id)
			VALUES ($1, $2, 'github', $3, $4)
		`, repoA, wsA, "acme/triage-repo-"+repoA.String()[:8], repoA.String()[:12])
		return err
	}); err != nil {
		t.Fatalf("seed workspaces/repo: %v", err)
	}

	store := NewPostgresStore(client)

	// 1. Project PR & sync signals on commit sha-1
	pr1, err := store.ProjectPullRequestEvent(ctx, TriagePR{
		WorkspaceID:  wsA,
		RepositoryID: repoA,
		Provider:     "github",
		ExternalPRID: "101",
		PRNumber:     101,
		HeadSHA:      "sha-1",
		BaseBranch:   "main",
		State:        "open",
		AuthorGitID:  "alice",
		Title:        "Add Stripe webhook idempotency check",
		Additions:    45,
		Deletions:    10,
	})
	if err != nil {
		t.Fatalf("ProjectPullRequestEvent: %v", err)
	}
	if err := store.SyncReviewSignals(ctx, wsA, repoA, 101, "sha-1", "feature", "critical", "wide", "high", "medium", nil, []string{"internal/billing/stripe.go"}); err != nil {
		t.Fatalf("SyncReviewSignals: %v", err)
	}
	loaded, err := store.GetPR(ctx, wsA, userA, pr1.ID)
	if err != nil || !loaded.SignalsFresh || loaded.SignalsCommitSHA == nil || *loaded.SignalsCommitSHA != "sha-1" {
		t.Fatalf("expected fresh signals on sha-1, got %+v err=%v", loaded, err)
	}

	// Cross-tenant isolation check
	if _, crossErr := store.GetPR(ctx, wsB, userA, pr1.ID); !errors.Is(crossErr, ErrPRNotFound) {
		t.Fatalf("RLS leak: workspace B read workspace A PR")
	}

	// 2. Synchronous push signal withdrawal on new head sha-2
	affected, err := store.WithdrawSignalsOnPush(ctx, wsA, repoA, "refs/heads/feat/stripe", "sha-2")
	if err != nil || affected != 1 {
		t.Fatalf("expected WithdrawSignalsOnPush affected=1, got %d err=%v", affected, err)
	}
	afterPush, err := store.GetPR(ctx, wsA, userA, pr1.ID)
	if err != nil || afterPush.SignalsFresh || afterPush.SignalsCommitSHA != nil || afterPush.WorkflowBucket != BucketNotReviewed {
		t.Fatalf("expected signals withdrawn & bucket=not_reviewed after push, got %+v err=%v", afterPush, err)
	}

	// 3. Enforce 50-view per-user cap SQL trigger
	for i := 1; i <= 50; i++ {
		if _, vErr := store.CreateSavedView(ctx, SavedView{
			WorkspaceID: wsA,
			UserID:      userA,
			Name:        fmt.Sprintf("Saved View %02d", i),
			GroupBy:     "workflow_bucket",
			Layout:      "list",
		}); vErr != nil {
			t.Fatalf("CreateSavedView %d failed: %v", i, vErr)
		}
	}
	if _, capErr := store.CreateSavedView(ctx, SavedView{
		WorkspaceID: wsA,
		UserID:      userA,
		Name:        "51st View",
		GroupBy:     "workflow_bucket",
		Layout:      "list",
	}); !errors.Is(capErr, ErrSavedViewLimitExceeded) {
		t.Fatalf("expected ErrSavedViewLimitExceeded on 51st view, got %v", capErr)
	}

	// 4. DNF Rule dual authority enforcement
	closeAct := "close"
	rule, err := store.UpsertRule(ctx, TriageRule{
		WorkspaceID:   wsA,
		Title:         "Stale PR rule",
		Status:        "draft_paused",
		RepoScopeMode: "all",
		GitActionType: &closeAct,
		CreatedBy:     userA,
		TriggerGroups: []TriggerGroup{{All: []RuleCondition{{Field: "author", Op: "eq", Value: "bot"}}}},
	})
	if err != nil {
		t.Fatalf("UpsertRule: %v", err)
	}
	if _, selfApproveErr := store.ApproveRule(ctx, wsA, rule.ID, userA, true); selfApproveErr == nil {
		t.Fatalf("expected dual authority rejection when creator self-approves")
	}
	approved, err := store.ApproveRule(ctx, wsA, rule.ID, otherAdmin, true)
	if err != nil || approved.Status != "active" {
		t.Fatalf("expected second admin approval to activate rule, got %+v err=%v", approved, err)
	}

	// 5. Slack daily digest subscription persistence
	freq := "once_daily"
	ch := "C09TEST"
	sub, err := store.UpsertSlackSubscription(ctx, SlackSubscription{
		WorkspaceID:     wsA,
		UserID:          userA,
		Kind:            "daily_digest",
		Frequency:       &freq,
		TargetChannelID: &ch,
	})
	if err != nil || sub.ID == uuid.Nil {
		t.Fatalf("UpsertSlackSubscription: %v", err)
	}
	_ = store.MarkDigestDelivered(ctx, wsA, sub.ID, "fp-"+time.Now().UTC().Format("150405"))
}
