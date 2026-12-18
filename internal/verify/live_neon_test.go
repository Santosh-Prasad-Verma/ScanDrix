package verify

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/scandrix/backend/internal/database"
)

func TestVerifyStores_LiveNeonRoundtripAndRLS(t *testing.T) {
	dsn := os.Getenv("SCANDRIX_E2E_RUNTIME_DSN")
	if dsn == "" {
		t.Skip("set SCANDRIX_E2E_RUNTIME_DSN to exercise Wave 6 Verify store against live Neon")
	}

	ctx := context.Background()
	client, err := database.NewClient(ctx, dsn)
	if err != nil {
		t.Fatalf("connect neon: %v", err)
	}
	defer client.Close()

	wsA, wsB, repoA, envA, userA := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	defer func() {
		_ = client.ExecAsSystem(context.Background(), func(tx pgx.Tx) error {
			_, _ = tx.Exec(context.Background(), `DELETE FROM public.workspaces WHERE id IN ($1, $2)`, wsA, wsB)
			return nil
		})
	}()

	if err := client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		for _, ws := range []uuid.UUID{wsA, wsB} {
			if _, err := tx.Exec(ctx, `INSERT INTO public.workspaces (id, name, slug) VALUES ($1, $2, $2)`, ws, "verify-"+ws.String()[:8]); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO public.tracked_repositories (id, workspace_id, provider, namespace_path, external_id)
			VALUES ($1, $2, 'github', $3, $4)
		`, repoA, wsA, "acme/verify-repo-"+repoA.String()[:8], repoA.String()[:12]); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `
			INSERT INTO public.coding_environments (id, workspace_id, repository_id, name, provider, base_branch, snapshot_status)
			VALUES ($1, $2, $3, 'default-verify-env', 'e2b', 'main', 'ready')
		`, envA, wsA, repoA)
		return err
	}); err != nil {
		t.Fatalf("seed workspaces/repo/env: %v", err)
	}

	store := NewPostgresStore(client)

	if err := store.UpdateEnvironmentVerifySpec(ctx, wsA, envA, userA, "npm run dev", json.RawMessage(`[{"port":3000}]`), json.RawMessage(`{"NODE_ENV":"test"}`), []byte("sealed")); err != nil {
		t.Fatalf("UpdateEnvironmentVerifySpec: %v", err)
	}

	cfg, err := store.UpsertRepoConfig(ctx, VerifyRepoConfig{
		RepositoryID:         repoA,
		WorkspaceID:          wsA,
		EnvironmentID:        envA,
		DefaultJourneyBranch: "main",
		PRTestingEnabled:     true,
		AutoVerifyOnOpen:     true,
	})
	if err != nil || !cfg.PRTestingEnabled {
		t.Fatalf("UpsertRepoConfig: %+v err=%v", cfg, err)
	}

	j, err := store.UpsertJourney(ctx, UserJourney{
		WorkspaceID:  wsA,
		RepositoryID: repoA,
		Title:        "Checkout Smoke Journey",
		Persona:      "Buyer",
		Goal:         "Load checkout cleanly",
		Steps:        []JourneyStep{{Action: "goto", URL: "/checkout"}},
		Assertions:   []string{"HTTP 200"},
		SourceKind:   "manual",
		Status:       "active",
	})
	if err != nil {
		t.Fatalf("UpsertJourney: %v", err)
	}

	// Create two runs and confirm cross-run bug deduplication increments occurrence_count == 2.
	run1, err := store.CreateRun(ctx, VerifyRun{
		WorkspaceID:   wsA,
		RepositoryID:  repoA,
		RunType:       "user_journey",
		EnvironmentID: envA,
		CommitSHA:     "main",
		TriggerSource: "manual_journey",
	})
	if err != nil {
		t.Fatalf("CreateRun 1: %v", err)
	}
	sc, err := store.UpsertScenario(ctx, VerifyScenario{
		WorkspaceID:  wsA,
		RepositoryID: repoA,
		JourneyID:    &j.ID,
		Title:        "Checkout Smoke Scenario",
		Goal:         j.Goal,
		Steps:        j.Steps,
		Origin:       "journey_snapshot",
		ActiveOnPR:   true,
	})
	if err != nil {
		t.Fatalf("UpsertScenario: %v", err)
	}
	exec1, err := store.SaveScenarioExecution(ctx, ScenarioExecution{
		WorkspaceID: wsA,
		RunID:       run1.ID,
		ScenarioID:  sc.ID,
		Outcome:     OutcomeBugs,
		ActionsUsed: 2,
	})
	if err != nil {
		t.Fatalf("SaveScenarioExecution 1: %v", err)
	}

	actual := "HTTP 500 on POST /api/checkout"
	f1, err := store.RecordOrDedupFinding(ctx, VerifyFinding{
		WorkspaceID:       wsA,
		RepositoryID:      repoA,
		ScopeKind:         "repository_journey",
		FindingType:       "bug",
		Title:             "Checkout fails with HTTP 500",
		Description:       "Observed 500 error",
		ActualBehavior:    &actual,
		FirstRunID:        run1.ID,
		LastRunID:         run1.ID,
		LatestExecutionID: exec1.ID,
	})
	if err != nil || f1.OccurrenceCount != 1 {
		t.Fatalf("expected OccurrenceCount=1, got %+v err=%v", f1, err)
	}

	run2, err := store.CreateRun(ctx, VerifyRun{
		WorkspaceID:   wsA,
		RepositoryID:  repoA,
		RunType:       "user_journey",
		EnvironmentID: envA,
		CommitSHA:     "main",
		TriggerSource: "schedule",
	})
	if err != nil {
		t.Fatalf("CreateRun 2: %v", err)
	}
	exec2, err := store.SaveScenarioExecution(ctx, ScenarioExecution{
		WorkspaceID: wsA,
		RunID:       run2.ID,
		ScenarioID:  sc.ID,
		Outcome:     OutcomeBugs,
		ActionsUsed: 2,
	})
	if err != nil {
		t.Fatalf("SaveScenarioExecution 2: %v", err)
	}
	f2, err := store.RecordOrDedupFinding(ctx, VerifyFinding{
		WorkspaceID:       wsA,
		RepositoryID:      repoA,
		ScopeKind:         "repository_journey",
		FindingType:       "bug",
		Title:             "Checkout fails with HTTP 500",
		Description:       "Reproduced on schedule",
		ActualBehavior:    &actual,
		FirstRunID:        run2.ID,
		LastRunID:         run2.ID,
		LatestExecutionID: exec2.ID,
	})
	if err != nil || f2.ID != f1.ID || f2.OccurrenceCount != 2 {
		t.Fatalf("expected deduplicated finding OccurrenceCount=2 matching %s, got %+v err=%v", f1.ID, f2, err)
	}

	// Cross-tenant isolation check
	if _, _, crossErr := store.GetRunWithExecutions(ctx, wsB, run1.ID, nil); !errors.Is(crossErr, ErrRunNotFound) {
		t.Fatalf("RLS leak: workspace B read workspace A verify run")
	}
}
