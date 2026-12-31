package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/storage"
	"github.com/scandrix/backend/internal/verify"
)

var workerVerifyMediaStore atomic.Value

func setWorkerVerifyMediaStorage(s storage.RawMediaStorage) {
	if s != nil {
		workerVerifyMediaStore.Store(s)
	}
}

func getWorkerVerifyMediaStorage() storage.RawMediaStorage {
	if v := workerVerifyMediaStore.Load(); v != nil {
		if s, ok := v.(storage.RawMediaStorage); ok {
			return s
		}
	}
	return nil
}

// verifyMaintenanceCron periodically claims due `verify_schedules` cron entries and runs
// recurring User Journey verification jobs under strict tenant boundaries.
type verifyMaintenanceCron struct {
	repo       *database.Repository
	store      *verify.PostgresStore
	mediaStore storage.RawMediaStorage
	interval   time.Duration
}

func newVerifyMaintenanceCron(repo *database.Repository, mediaStore storage.RawMediaStorage, interval time.Duration) *verifyMaintenanceCron {
	if interval <= 0 {
		interval = 2 * time.Minute
	}
	var dbc *database.Client
	if repo != nil {
		dbc = repo.Client()
	}
	return &verifyMaintenanceCron{
		repo:       repo,
		store:      verify.NewPostgresStore(dbc),
		mediaStore: mediaStore,
		interval:   interval,
	}
}

func (c *verifyMaintenanceCron) Name() string {
	return "Wave6VerifyScheduleCron"
}

func (c *verifyMaintenanceCron) Interval() time.Duration {
	return c.interval
}

func (c *verifyMaintenanceCron) Run(ctx context.Context) error {
	if c.store == nil {
		return nil
	}
	due, err := c.store.ClaimDueSchedules(ctx, 10)
	if err != nil {
		slog.Warn("Verify schedule claim failed", "error", err)
		return nil
	}
	for _, sc := range due {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		run, rErr := c.store.CreateRun(ctx, verify.VerifyRun{
			WorkspaceID:       sc.WorkspaceID,
			RepositoryID:      sc.RepositoryID,
			RunType:           "user_journey",
			EnvironmentID:     sc.EnvironmentID,
			CommitSHA:         sc.Branch,
			TriggerSource:     "schedule",
			ActionBudgetLimit: 50,
		})
		if rErr != nil {
			slog.Warn("Failed creating scheduled verify run", "schedule_id", sc.ID, "error", rErr)
			continue
		}
		executeVerifyRunScenarios(ctx, c.repo, c.store, c.mediaStore, run, sc.JourneyIDs)
	}
	return nil
}

func handleVerifyOutboxEvent(
	ctx context.Context,
	repo *database.Repository,
	mediaStore storage.RawMediaStorage,
	payload []byte,
) error {
	if repo == nil || repo.Client() == nil {
		return nil
	}
	var evt struct {
		RunID       string `json:"run_id"`
		WorkspaceID string `json:"workspace_id"`
	}
	if err := json.Unmarshal(payload, &evt); err != nil {
		return err
	}
	wsID, err := uuid.Parse(evt.WorkspaceID)
	runID, err2 := uuid.Parse(evt.RunID)
	if err != nil || err2 != nil || wsID == uuid.Nil || runID == uuid.Nil {
		return nil
	}
	store := verify.NewPostgresStore(repo.Client())
	run, _, err := store.GetRunWithExecutions(ctx, wsID, runID, nil)
	if err != nil {
		return err
	}
	executeVerifyRunScenarios(ctx, repo, store, mediaStore, run, nil)
	return nil
}

func resolveEnvironmentTargetURL(ctx context.Context, repo *database.Repository, wsID, envID uuid.UUID) string {
	if repo == nil || repo.Client() == nil || wsID == uuid.Nil || envID == uuid.Nil {
		return ""
	}
	var targetURL string
	_ = repo.Client().ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		var envVarsB []byte
		if err := tx.QueryRow(ctx, `
			SELECT env_vars_plain_json
			FROM public.coding_environments
			WHERE workspace_id = $1 AND id = $2
		`, wsID, envID).Scan(&envVarsB); err != nil {
			return err
		}
		var envVars map[string]string
		if json.Unmarshal(envVarsB, &envVars) == nil {
			targetURL = strings.TrimSpace(envVars["VERIFY_TARGET_URL"])
		}
		return nil
	})
	return targetURL
}

func executeVerifyRunScenarios(
	ctx context.Context,
	repo *database.Repository,
	store *verify.PostgresStore,
	mediaStore storage.RawMediaStorage,
	run *verify.VerifyRun,
	journeyIDs []uuid.UUID,
) {
	if store == nil || run == nil {
		return
	}
	_ = store.UpdateRunState(ctx, run.WorkspaceID, run.ID, verify.StagePreparing, verify.OutcomeInProgress, 0, "")
	targetBaseURL := resolveEnvironmentTargetURL(ctx, repo, run.WorkspaceID, run.EnvironmentID)

	scenarios, _ := store.ListScenarios(ctx, run.WorkspaceID, run.RepositoryID, run.PullNumber)
	if len(scenarios) == 0 {
		journeys, _ := store.ListJourneys(ctx, run.WorkspaceID, &run.RepositoryID)
		wanted := make(map[uuid.UUID]bool, len(journeyIDs))
		for _, id := range journeyIDs {
			wanted[id] = true
		}
		for _, j := range journeys {
			if j.Status != "active" {
				continue
			}
			if len(wanted) > 0 && !wanted[j.ID] {
				continue
			}
			jid := j.ID
			saved, sErr := store.UpsertScenario(ctx, verify.VerifyScenario{
				WorkspaceID:  run.WorkspaceID,
				RepositoryID: run.RepositoryID,
				PRID:         run.PRID,
				PullNumber:   run.PullNumber,
				JourneyID:    &jid,
				Title:        j.Title,
				Goal:         j.Goal,
				Steps:        j.Steps,
				Assertions:   j.Assertions,
				Origin:       "journey_snapshot",
				ActiveOnPR:   true,
			})
			if sErr == nil {
				scenarios = append(scenarios, *saved)
			}
		}
	}

	if len(scenarios) == 0 {
		_ = store.UpdateRunState(ctx, run.WorkspaceID, run.ID, verify.StageDone, verify.OutcomeGeneratedNotRun, 0, "no active Verify scenarios or journeys found")
		return
	}
	const maxVerifyScenariosPerRun = 20
	if len(scenarios) > maxVerifyScenariosPerRun {
		scenarios = scenarios[:maxVerifyScenariosPerRun]
	}

	runCtx, cancelRun := context.WithTimeout(ctx, 10*time.Minute)
	defer cancelRun()

	_ = store.UpdateRunState(runCtx, run.WorkspaceID, run.ID, verify.StageTesting, verify.OutcomeInProgress, 0, "")
	var outcomes []verify.VerifyOutcome
	totalActions := 0
	for _, sc := range scenarios {
		if runCtx.Err() != nil {
			slog.Warn("Verify run stopped due to context timeout/cancellation", "run_id", run.ID, "err", runCtx.Err())
			break
		}
		scCtx, cancelSc := context.WithTimeout(runCtx, 2*time.Minute)
		execID := uuid.New()
		out := verify.ExecuteScenarioLocalPlaywright(scCtx, verify.PlaywrightExecutionConfig{
			TargetBaseURL: targetBaseURL,
			Headless:      true,
			ActionBudget:  run.ActionBudgetLimit,
			RawMediaStore: mediaStore,
		}, run.WorkspaceID, run.ID, execID, sc)
		cancelSc()
		totalActions += out.ActionsUsed
		outcomes = append(outcomes, out.Outcome)

		summary := out.Summary
		var fixPtr, fullPtr, shortPtr *string
		if out.FixPromptMD != "" {
			fixPtr = &out.FixPromptMD
		}
		if out.FullVideoKey != "" {
			fullPtr = &out.FullVideoKey
		}
		if out.ShortenedVideoKey != "" {
			shortPtr = &out.ShortenedVideoKey
		}
		savedExec, _ := store.SaveScenarioExecution(ctx, verify.ScenarioExecution{
			ID:                execID,
			WorkspaceID:       run.WorkspaceID,
			RunID:             run.ID,
			ScenarioID:        sc.ID,
			Outcome:           out.Outcome,
			RunSummary:        &summary,
			FixPromptMD:       fixPtr,
			ActionsUsed:       out.ActionsUsed,
			FullVideoKey:      fullPtr,
			ShortenedVideoKey: shortPtr,
			TimelineMarkers:   out.Markers,
			APIRequests:       out.HTTPTraces,
		})
		if out.FindingType != "" && savedExec != nil {
			scope := "repository_journey"
			if run.RunType == "pull_request" {
				scope = "pull_request"
			}
			title := out.FindingTitle
			if title == "" {
				title = fmt.Sprintf("Verify failure in %s", sc.Title)
			}
			_, _ = store.RecordOrDedupFinding(ctx, verify.VerifyFinding{
				WorkspaceID:       run.WorkspaceID,
				RepositoryID:      run.RepositoryID,
				ScopeKind:         scope,
				EnvironmentID:     &run.EnvironmentID,
				JourneyID:         sc.JourneyID,
				FindingType:       out.FindingType,
				Title:             title,
				Description:       out.Summary,
				ActualBehavior:    &out.ActualResult,
				FirstRunID:        run.ID,
				LastRunID:         run.ID,
				LatestExecutionID: savedExec.ID,
			})
		}
	}
	_ = store.UpdateRunState(ctx, run.WorkspaceID, run.ID, verify.StageDone, verify.AggregateRunOutcome(outcomes), totalActions, "")
}
