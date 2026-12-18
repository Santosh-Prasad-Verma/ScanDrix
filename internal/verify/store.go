package verify

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/storage"
)

var (
	ErrRunNotFound     = errors.New("verify run not found")
	ErrFindingNotFound = errors.New("verify finding not found")
)

// PostgresStore persists and queries Wave 6.2 CodeRabbit Verify schemas under strict tenant FORCE RLS.
type PostgresStore struct {
	db *database.Client
}

// NewPostgresStore binds Verify persistence to a database client.
func NewPostgresStore(db *database.Client) *PostgresStore {
	if db == nil || db.Pool == nil {
		return nil
	}
	return &PostgresStore{db: db}
}

// GetRepoConfig returns repository verify config if configured.
func (s *PostgresStore) GetRepoConfig(ctx context.Context, workspaceID, repoID uuid.UUID) (*VerifyRepoConfig, error) {
	var cfg VerifyRepoConfig
	err := s.db.ExecWithTenant(ctx, workspaceID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT repository_id, workspace_id, environment_id, default_journey_branch,
			       test_instructions, pr_testing_enabled, auto_verify_on_open, auto_verify_on_push,
			       custom_selection_rules, updated_at
			FROM public.verify_repo_configs
			WHERE workspace_id = $1 AND repository_id = $2
		`, workspaceID, repoID).Scan(
			&cfg.RepositoryID, &cfg.WorkspaceID, &cfg.EnvironmentID, &cfg.DefaultJourneyBranch,
			&cfg.TestInstructions, &cfg.PRTestingEnabled, &cfg.AutoVerifyOnOpen, &cfg.AutoVerifyOnPush,
			&cfg.CustomSelectionRules, &cfg.UpdatedAt,
		)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &cfg, nil
}

// UpsertRepoConfig persists repository-level Verify settings.
func (s *PostgresStore) UpsertRepoConfig(ctx context.Context, cfg VerifyRepoConfig) (*VerifyRepoConfig, error) {
	if cfg.DefaultJourneyBranch == "" {
		cfg.DefaultJourneyBranch = "main"
	}
	var out VerifyRepoConfig
	err := s.db.ExecWithTenant(ctx, cfg.WorkspaceID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			INSERT INTO public.verify_repo_configs (
				repository_id, workspace_id, environment_id, default_journey_branch,
				test_instructions, pr_testing_enabled, auto_verify_on_open, auto_verify_on_push,
				custom_selection_rules, updated_at
			) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,now())
			ON CONFLICT (repository_id) DO UPDATE SET
				environment_id = EXCLUDED.environment_id,
				default_journey_branch = EXCLUDED.default_journey_branch,
				test_instructions = EXCLUDED.test_instructions,
				pr_testing_enabled = EXCLUDED.pr_testing_enabled,
				auto_verify_on_open = EXCLUDED.auto_verify_on_open,
				auto_verify_on_push = EXCLUDED.auto_verify_on_push,
				custom_selection_rules = EXCLUDED.custom_selection_rules,
				updated_at = now()
			RETURNING repository_id, workspace_id, environment_id, default_journey_branch,
			          test_instructions, pr_testing_enabled, auto_verify_on_open, auto_verify_on_push,
			          custom_selection_rules, updated_at
		`, cfg.RepositoryID, cfg.WorkspaceID, cfg.EnvironmentID, cfg.DefaultJourneyBranch,
			cfg.TestInstructions, cfg.PRTestingEnabled, cfg.AutoVerifyOnOpen, cfg.AutoVerifyOnPush,
			cfg.CustomSelectionRules).Scan(
			&out.RepositoryID, &out.WorkspaceID, &out.EnvironmentID, &out.DefaultJourneyBranch,
			&out.TestInstructions, &out.PRTestingEnabled, &out.AutoVerifyOnOpen, &out.AutoVerifyOnPush,
			&out.CustomSelectionRules, &out.UpdatedAt,
		)
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// UpdateEnvironmentVerifySpec updates additive Verify columns on Wave 1 `coding_environments`.
func (s *PostgresStore) UpdateEnvironmentVerifySpec(
	ctx context.Context,
	workspaceID, envID, updatedBy uuid.UUID,
	startupInstructions string,
	healthChecks json.RawMessage,
	envVarsPlain json.RawMessage,
	envSecretsEnc []byte,
) error {
	if len(healthChecks) == 0 {
		healthChecks = json.RawMessage(`[]`)
	}
	if len(envVarsPlain) == 0 {
		envVarsPlain = json.RawMessage(`{}`)
	}
	return s.db.ExecWithTenant(ctx, workspaceID, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
			UPDATE public.coding_environments
			SET startup_instructions = $3,
			    health_checks_json = $4,
			    env_vars_plain_json = $5,
			    env_secrets_enc = COALESCE($6, env_secrets_enc),
			    updated_by = $7,
			    updated_at = now()
			WHERE workspace_id = $1 AND id = $2
		`, workspaceID, envID, startupInstructions, string(healthChecks), string(envVarsPlain), envSecretsEnc, updatedBy)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return errors.New("coding environment not found")
		}
		return nil
	})
}

// ListJourneys lists repository user journeys.
func (s *PostgresStore) ListJourneys(ctx context.Context, workspaceID uuid.UUID, repoID *uuid.UUID) ([]UserJourney, error) {
	var out []UserJourney
	err := s.db.ExecWithTenant(ctx, workspaceID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT id, workspace_id, repository_id, title, persona, goal, steps_json, assertions_json,
			       source_kind, status, created_by, created_at, updated_at
			FROM public.verify_user_journeys
			WHERE workspace_id = $1 AND ($2::uuid IS NULL OR repository_id = $2)
			ORDER BY updated_at DESC
		`, workspaceID, repoID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var j UserJourney
			var stepsB, assertB []byte
			if err := rows.Scan(&j.ID, &j.WorkspaceID, &j.RepositoryID, &j.Title, &j.Persona, &j.Goal, &stepsB, &assertB,
				&j.SourceKind, &j.Status, &j.CreatedBy, &j.CreatedAt, &j.UpdatedAt); err != nil {
				return err
			}
			_ = json.Unmarshal(stepsB, &j.Steps)
			_ = json.Unmarshal(assertB, &j.Assertions)
			out = append(out, j)
		}
		return rows.Err()
	})
	return out, err
}

// UpsertJourney creates or updates a user journey.
func (s *PostgresStore) UpsertJourney(ctx context.Context, j UserJourney) (*UserJourney, error) {
	if j.ID == uuid.Nil {
		j.ID = uuid.New()
	}
	if j.SourceKind == "" {
		j.SourceKind = "manual"
	}
	if j.Status == "" {
		j.Status = "active"
	}
	stepsB, _ := json.Marshal(nonNilSteps(j.Steps))
	assertB, _ := json.Marshal(nonNilStrs(j.Assertions))
	var out UserJourney
	err := s.db.ExecWithTenant(ctx, j.WorkspaceID, func(tx pgx.Tx) error {
		var sB, aB []byte
		err := tx.QueryRow(ctx, `
			INSERT INTO public.verify_user_journeys (
				id, workspace_id, repository_id, title, persona, goal, steps_json, assertions_json,
				source_kind, status, created_by, created_at, updated_at
			) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,now(),now())
			ON CONFLICT (id) DO UPDATE SET
				title = EXCLUDED.title,
				persona = EXCLUDED.persona,
				goal = EXCLUDED.goal,
				steps_json = EXCLUDED.steps_json,
				assertions_json = EXCLUDED.assertions_json,
				status = EXCLUDED.status,
				updated_at = now()
			RETURNING id, workspace_id, repository_id, title, persona, goal, steps_json, assertions_json,
			          source_kind, status, created_by, created_at, updated_at
		`, j.ID, j.WorkspaceID, j.RepositoryID, j.Title, j.Persona, j.Goal, string(stepsB), string(assertB),
			j.SourceKind, j.Status, j.CreatedBy).Scan(
			&out.ID, &out.WorkspaceID, &out.RepositoryID, &out.Title, &out.Persona, &out.Goal, &sB, &aB,
			&out.SourceKind, &out.Status, &out.CreatedBy, &out.CreatedAt, &out.UpdatedAt,
		)
		if err != nil {
			return err
		}
		_ = json.Unmarshal(sB, &out.Steps)
		_ = json.Unmarshal(aB, &out.Assertions)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// DeleteJourney removes a user journey.
func (s *PostgresStore) DeleteJourney(ctx context.Context, workspaceID, journeyID uuid.UUID) error {
	return s.db.ExecWithTenant(ctx, workspaceID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `DELETE FROM public.verify_user_journeys WHERE workspace_id = $1 AND id = $2`, workspaceID, journeyID)
		return err
	})
}

// ListSchedules returns scheduled journey cron jobs for a workspace.
func (s *PostgresStore) ListSchedules(ctx context.Context, workspaceID uuid.UUID, repoID *uuid.UUID) ([]VerifySchedule, error) {
	var out []VerifySchedule
	err := s.db.ExecWithTenant(ctx, workspaceID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT id, workspace_id, repository_id, branch, environment_id, journey_ids,
			       cron_expr, timezone, auto_ticket_provider, auto_ticket_config, enabled, next_run_at, last_run_at, created_at, updated_at
			FROM public.verify_schedules
			WHERE workspace_id = $1 AND ($2::uuid IS NULL OR repository_id = $2)
			ORDER BY updated_at DESC
		`, workspaceID, repoID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var sc VerifySchedule
			if err := rows.Scan(&sc.ID, &sc.WorkspaceID, &sc.RepositoryID, &sc.Branch, &sc.EnvironmentID, &sc.JourneyIDs,
				&sc.CronExpr, &sc.Timezone, &sc.AutoTicketProvider, &sc.AutoTicketConfig, &sc.Enabled, &sc.NextRunAt, &sc.LastRunAt, &sc.CreatedAt, &sc.UpdatedAt); err != nil {
				return err
			}
			out = append(out, sc)
		}
		return rows.Err()
	})
	return out, err
}

// UpsertSchedule validates the 5-field cron expression and stores/updates a recurring journey schedule.
func (s *PostgresStore) UpsertSchedule(ctx context.Context, sc VerifySchedule) (*VerifySchedule, error) {
	if sc.ID == uuid.Nil {
		sc.ID = uuid.New()
	}
	if sc.Branch == "" {
		sc.Branch = "main"
	}
	if sc.Timezone == "" {
		sc.Timezone = "UTC"
	}
	nextAt, err := NextCronRunAfter(sc.CronExpr, sc.Timezone, time.Now().UTC())
	if err != nil {
		return nil, err
	}
	if sc.Enabled {
		sc.NextRunAt = &nextAt
	}
	if sc.JourneyIDs == nil {
		sc.JourneyIDs = []uuid.UUID{}
	}
	var out VerifySchedule
	err = s.db.ExecWithTenant(ctx, sc.WorkspaceID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			INSERT INTO public.verify_schedules (
				id, workspace_id, repository_id, branch, environment_id, journey_ids,
				cron_expr, timezone, auto_ticket_provider, auto_ticket_config, enabled, next_run_at, created_at, updated_at
			) VALUES ($1,$2,$3,$4,$5,$6::uuid[],$7,$8,$9,$10,$11,$12,now(),now())
			ON CONFLICT (id) DO UPDATE SET
				branch = EXCLUDED.branch,
				environment_id = EXCLUDED.environment_id,
				journey_ids = EXCLUDED.journey_ids,
				cron_expr = EXCLUDED.cron_expr,
				timezone = EXCLUDED.timezone,
				auto_ticket_provider = EXCLUDED.auto_ticket_provider,
				auto_ticket_config = EXCLUDED.auto_ticket_config,
				enabled = EXCLUDED.enabled,
				next_run_at = EXCLUDED.next_run_at,
				updated_at = now()
			RETURNING id, workspace_id, repository_id, branch, environment_id, journey_ids,
			          cron_expr, timezone, auto_ticket_provider, auto_ticket_config, enabled, next_run_at, last_run_at, created_at, updated_at
		`, sc.ID, sc.WorkspaceID, sc.RepositoryID, sc.Branch, sc.EnvironmentID, verifyUUIDsToStrings(sc.JourneyIDs),
			sc.CronExpr, sc.Timezone, sc.AutoTicketProvider, nullableVerifyJSONStr(sc.AutoTicketConfig), sc.Enabled, sc.NextRunAt).Scan(
			&out.ID, &out.WorkspaceID, &out.RepositoryID, &out.Branch, &out.EnvironmentID, &out.JourneyIDs,
			&out.CronExpr, &out.Timezone, &out.AutoTicketProvider, &out.AutoTicketConfig, &out.Enabled, &out.NextRunAt, &out.LastRunAt, &out.CreatedAt, &out.UpdatedAt,
		)
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// DeleteSchedule removes a verify schedule.
func (s *PostgresStore) DeleteSchedule(ctx context.Context, workspaceID, scheduleID uuid.UUID) error {
	return s.db.ExecWithTenant(ctx, workspaceID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `DELETE FROM public.verify_schedules WHERE workspace_id = $1 AND id = $2`, workspaceID, scheduleID)
		return err
	})
}

// ClaimDueSchedules claims enabled due verify schedules using system RLS bypass and advances next_run_at.
func (s *PostgresStore) ClaimDueSchedules(ctx context.Context, limit int) ([]VerifySchedule, error) {
	if s == nil || s.db == nil {
		return nil, nil
	}
	if limit <= 0 {
		limit = 20
	}
	var out []VerifySchedule
	err := s.db.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT id, workspace_id, repository_id, branch, environment_id, journey_ids,
			       cron_expr, timezone, auto_ticket_provider, auto_ticket_config, enabled, next_run_at, last_run_at, created_at, updated_at
			FROM public.verify_schedules
			WHERE enabled = true AND next_run_at IS NOT NULL AND next_run_at <= now()
			ORDER BY next_run_at ASC
			LIMIT $1
			FOR UPDATE SKIP LOCKED
		`, limit)
		if err != nil {
			return err
		}
		for rows.Next() {
			var sc VerifySchedule
			if err := rows.Scan(&sc.ID, &sc.WorkspaceID, &sc.RepositoryID, &sc.Branch, &sc.EnvironmentID, &sc.JourneyIDs,
				&sc.CronExpr, &sc.Timezone, &sc.AutoTicketProvider, &sc.AutoTicketConfig, &sc.Enabled, &sc.NextRunAt, &sc.LastRunAt, &sc.CreatedAt, &sc.UpdatedAt); err != nil {
				rows.Close()
				return err
			}
			out = append(out, sc)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		now := time.Now().UTC()
		for i := range out {
			nextAt, nErr := NextCronRunAfter(out[i].CronExpr, out[i].Timezone, now)
			if nErr != nil {
				nextAt = now.Add(24 * time.Hour)
			}
			_, _ = tx.Exec(ctx, `
				UPDATE public.verify_schedules
				SET last_run_at = $2, next_run_at = $3, updated_at = now()
				WHERE id = $1
			`, out[i].ID, now, nextAt)
		}
		return nil
	})
	return out, err
}

// CreateRun inserts a new verify_runs record and supersedes older in-flight runs on the same PR.
func (s *PostgresStore) CreateRun(ctx context.Context, run VerifyRun) (*VerifyRun, error) {
	if run.ID == uuid.Nil {
		run.ID = uuid.New()
	}
	if run.Stage == "" {
		run.Stage = StageQueued
	}
	if run.Outcome == "" {
		run.Outcome = OutcomeInProgress
	}
	if run.ActionBudgetLimit <= 0 {
		run.ActionBudgetLimit = 50
	}
	if run.WorkflowID == "" {
		run.WorkflowID = "verify-" + run.ID.String()
	}
	var saved VerifyRun
	err := s.db.ExecWithTenant(ctx, run.WorkspaceID, func(tx pgx.Tx) error {
		if run.RunType == "pull_request" && run.PullNumber != nil {
			_, _ = tx.Exec(ctx, `
				UPDATE public.verify_runs
				SET stage = 'done', outcome = 'superseded', completed_at = now(), updated_at = now()
				WHERE workspace_id = $1 AND repository_id = $2 AND pull_number = $3
				  AND commit_sha <> $4 AND stage <> 'done'
			`, run.WorkspaceID, run.RepositoryID, *run.PullNumber, run.CommitSHA)
		}
		if err := tx.QueryRow(ctx, `
			INSERT INTO public.verify_runs (
				id, workspace_id, repository_id, run_type, environment_id, pr_id, pull_number,
				commit_sha, base_sha, trigger_source, triggered_by_user_id, trigger_comment_id,
				steering_instructions, workflow_id, stage, outcome, action_budget_limit, action_budget_used
			) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18)
			RETURNING id, workspace_id, repository_id, run_type, environment_id, pr_id, pull_number,
			          commit_sha, base_sha, trigger_source, triggered_by_user_id, trigger_comment_id,
			          steering_instructions, workflow_id, stage, outcome, action_budget_limit, action_budget_used,
			          pr_comment_id, error_summary, started_at, completed_at, created_at, updated_at
		`, run.ID, run.WorkspaceID, run.RepositoryID, run.RunType, run.EnvironmentID, run.PRID, run.PullNumber,
			run.CommitSHA, run.BaseSHA, run.TriggerSource, run.TriggeredByUserID, run.TriggerCommentID,
			run.SteeringInstructions, run.WorkflowID, string(run.Stage), string(run.Outcome), run.ActionBudgetLimit, run.ActionBudgetUsed).
			Scan(&saved.ID, &saved.WorkspaceID, &saved.RepositoryID, &saved.RunType, &saved.EnvironmentID, &saved.PRID, &saved.PullNumber,
				&saved.CommitSHA, &saved.BaseSHA, &saved.TriggerSource, &saved.TriggeredByUserID, &saved.TriggerCommentID,
				&saved.SteeringInstructions, &saved.WorkflowID, &saved.Stage, &saved.Outcome, &saved.ActionBudgetLimit, &saved.ActionBudgetUsed,
				&saved.PRCommentID, &saved.ErrorSummary, &saved.StartedAt, &saved.CompletedAt, &saved.CreatedAt, &saved.UpdatedAt); err != nil {
			return err
		}
		if run.RunType != "local_cli" {
			payload, mErr := json.Marshal(map[string]any{
				"run_id":        saved.ID.String(),
				"workspace_id":  saved.WorkspaceID.String(),
				"repository_id": saved.RepositoryID.String(),
			})
			if mErr != nil {
				return mErr
			}
			outboxID := uuid.NewSHA1(uuid.NameSpaceOID, []byte("verify.run.requested:"+saved.ID.String()))
			if _, oErr := tx.Exec(ctx, `
				INSERT INTO public.outbox_events (id, workspace_id, event_type, payload, status, retry_count, created_at)
				VALUES ($1, $2, 'verify.run.requested', $3, 'pending', 0, now())
				ON CONFLICT (id) DO NOTHING
			`, outboxID, saved.WorkspaceID, payload); oErr != nil {
				return fmt.Errorf("failed queueing verify run outbox event: %w", oErr)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &saved, nil
}

// UpdateRunState transitions verify_runs stage/outcome and records budget or errors cleanly.
func (s *PostgresStore) UpdateRunState(ctx context.Context, workspaceID, runID uuid.UUID, stage VerifyStage, outcome VerifyOutcome, actionsUsed int, errSummary string) error {
	var errPtr *string
	if strings.TrimSpace(errSummary) != "" {
		trimmed := strings.TrimSpace(errSummary)
		errPtr = &trimmed
	}
	return s.db.ExecWithTenant(ctx, workspaceID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			UPDATE public.verify_runs
			SET stage = $3,
			    outcome = $4,
			    action_budget_used = $5,
			    error_summary = COALESCE($6, error_summary),
			    started_at = CASE WHEN started_at IS NULL AND $3 <> 'queued' THEN now() ELSE started_at END,
			    completed_at = CASE WHEN $3 = 'done' THEN now() ELSE completed_at END,
			    updated_at = now()
			WHERE workspace_id = $1 AND id = $2
		`, workspaceID, runID, string(stage), string(outcome), actionsUsed, errPtr)
		return err
	})
}

// ListRuns lists verify runs ordered by newest first.
func (s *PostgresStore) ListRuns(ctx context.Context, workspaceID uuid.UUID, repoID *uuid.UUID, pullNumber *int, limit int) ([]VerifyRun, error) {
	if limit <= 0 || limit > 100 {
		limit = 50
	}
	var out []VerifyRun
	err := s.db.ExecWithTenant(ctx, workspaceID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT id, workspace_id, repository_id, run_type, environment_id, pr_id, pull_number,
			       commit_sha, base_sha, trigger_source, triggered_by_user_id, trigger_comment_id,
			       steering_instructions, workflow_id, stage, outcome, action_budget_limit, action_budget_used,
			       pr_comment_id, error_summary, started_at, completed_at, created_at, updated_at
			FROM public.verify_runs
			WHERE workspace_id = $1
			  AND ($2::uuid IS NULL OR repository_id = $2)
			  AND ($3::int IS NULL OR pull_number = $3)
			ORDER BY created_at DESC
			LIMIT $4
		`, workspaceID, repoID, pullNumber, limit)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var r VerifyRun
			if err := rows.Scan(&r.ID, &r.WorkspaceID, &r.RepositoryID, &r.RunType, &r.EnvironmentID, &r.PRID, &r.PullNumber,
				&r.CommitSHA, &r.BaseSHA, &r.TriggerSource, &r.TriggeredByUserID, &r.TriggerCommentID,
				&r.SteeringInstructions, &r.WorkflowID, &r.Stage, &r.Outcome, &r.ActionBudgetLimit, &r.ActionBudgetUsed,
				&r.PRCommentID, &r.ErrorSummary, &r.StartedAt, &r.CompletedAt, &r.CreatedAt, &r.UpdatedAt); err != nil {
				return err
			}
			out = append(out, r)
		}
		return rows.Err()
	})
	return out, err
}

// GetRunWithExecutions loads a verify run alongside its scenario executions and optionally attaches
// 5-minute CMEK pre-signed video URLs when rawMedia is provided.
func (s *PostgresStore) GetRunWithExecutions(ctx context.Context, workspaceID, runID uuid.UUID, rawMedia storage.RawMediaStorage) (*VerifyRun, []ScenarioExecution, error) {
	var run VerifyRun
	var execs []ScenarioExecution
	err := s.db.ExecWithTenant(ctx, workspaceID, func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `
			SELECT id, workspace_id, repository_id, run_type, environment_id, pr_id, pull_number,
			       commit_sha, base_sha, trigger_source, triggered_by_user_id, trigger_comment_id,
			       steering_instructions, workflow_id, stage, outcome, action_budget_limit, action_budget_used,
			       pr_comment_id, error_summary, started_at, completed_at, created_at, updated_at
			FROM public.verify_runs
			WHERE workspace_id = $1 AND id = $2
		`, workspaceID, runID).Scan(&run.ID, &run.WorkspaceID, &run.RepositoryID, &run.RunType, &run.EnvironmentID, &run.PRID, &run.PullNumber,
			&run.CommitSHA, &run.BaseSHA, &run.TriggerSource, &run.TriggeredByUserID, &run.TriggerCommentID,
			&run.SteeringInstructions, &run.WorkflowID, &run.Stage, &run.Outcome, &run.ActionBudgetLimit, &run.ActionBudgetUsed,
			&run.PRCommentID, &run.ErrorSummary, &run.StartedAt, &run.CompletedAt, &run.CreatedAt, &run.UpdatedAt)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrRunNotFound
			}
			return err
		}
		rows, err := tx.Query(ctx, `
			SELECT id, workspace_id, run_id, scenario_id, outcome, run_summary, fix_prompt_md, actions_used,
			       full_video_key, shortened_video_key, timeline_markers_json, screenshots_json, api_requests_json, text_artifacts_json,
			       created_at, updated_at
			FROM public.verify_scenario_executions
			WHERE workspace_id = $1 AND run_id = $2
			ORDER BY created_at ASC
		`, workspaceID, runID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var e ScenarioExecution
			var markersB, shotsB, apiB, txtB []byte
			if err := rows.Scan(&e.ID, &e.WorkspaceID, &e.RunID, &e.ScenarioID, &e.Outcome, &e.RunSummary, &e.FixPromptMD, &e.ActionsUsed,
				&e.FullVideoKey, &e.ShortenedVideoKey, &markersB, &shotsB, &apiB, &txtB, &e.CreatedAt, &e.UpdatedAt); err != nil {
				return err
			}
			_ = json.Unmarshal(markersB, &e.TimelineMarkers)
			_ = json.Unmarshal(shotsB, &e.Screenshots)
			_ = json.Unmarshal(apiB, &e.APIRequests)
			_ = json.Unmarshal(txtB, &e.TextArtifacts)
			execs = append(execs, e)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, nil, err
	}
	if rawMedia != nil {
		for i := range execs {
			if execs[i].FullVideoKey != nil && *execs[i].FullVideoKey != "" {
				if urlStr, uErr := rawMedia.PresignGetObject(ctx, *execs[i].FullVideoKey, PresignedMediaTTL); uErr == nil {
					execs[i].FullVideoPresignedURL = &urlStr
				}
			}
			if execs[i].ShortenedVideoKey != nil && *execs[i].ShortenedVideoKey != "" {
				if urlStr, uErr := rawMedia.PresignGetObject(ctx, *execs[i].ShortenedVideoKey, PresignedMediaTTL); uErr == nil {
					execs[i].ShortenedVideoPresignedURL = &urlStr
				}
			}
		}
	}
	return &run, execs, nil
}

// UpsertScenario creates or edits a PR or Journey QA scenario.
func (s *PostgresStore) UpsertScenario(ctx context.Context, sc VerifyScenario) (*VerifyScenario, error) {
	if sc.ID == uuid.Nil {
		sc.ID = uuid.New()
	}
	if sc.Origin == "" {
		sc.Origin = "user_added"
	}
	stepsB, _ := json.Marshal(nonNilSteps(sc.Steps))
	assertB, _ := json.Marshal(nonNilStrs(sc.Assertions))
	var out VerifyScenario
	err := s.db.ExecWithTenant(ctx, sc.WorkspaceID, func(tx pgx.Tx) error {
		var sB, aB []byte
		err := tx.QueryRow(ctx, `
			INSERT INTO public.verify_scenarios (
				id, workspace_id, repository_id, pr_id, pull_number, journey_id,
				title, goal, steps_json, assertions_json, origin, active_on_pr, created_at, updated_at
			) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,now(),now())
			ON CONFLICT (id) DO UPDATE SET
				title = EXCLUDED.title,
				goal = EXCLUDED.goal,
				steps_json = EXCLUDED.steps_json,
				assertions_json = EXCLUDED.assertions_json,
				origin = EXCLUDED.origin,
				active_on_pr = EXCLUDED.active_on_pr,
				updated_at = now()
			RETURNING id, workspace_id, repository_id, pr_id, pull_number, journey_id,
			          title, goal, steps_json, assertions_json, origin, active_on_pr, created_at, updated_at
		`, sc.ID, sc.WorkspaceID, sc.RepositoryID, sc.PRID, sc.PullNumber, sc.JourneyID,
			sc.Title, sc.Goal, string(stepsB), string(assertB), sc.Origin, sc.ActiveOnPR).Scan(
			&out.ID, &out.WorkspaceID, &out.RepositoryID, &out.PRID, &out.PullNumber, &out.JourneyID,
			&out.Title, &out.Goal, &sB, &aB, &out.Origin, &out.ActiveOnPR, &out.CreatedAt, &out.UpdatedAt,
		)
		if err != nil {
			return err
		}
		_ = json.Unmarshal(sB, &out.Steps)
		_ = json.Unmarshal(aB, &out.Assertions)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// ListScenarios returns active scenarios for a repository or PR.
func (s *PostgresStore) ListScenarios(ctx context.Context, workspaceID, repoID uuid.UUID, pullNumber *int) ([]VerifyScenario, error) {
	var out []VerifyScenario
	err := s.db.ExecWithTenant(ctx, workspaceID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT id, workspace_id, repository_id, pr_id, pull_number, journey_id,
			       title, goal, steps_json, assertions_json, origin, active_on_pr, created_at, updated_at
			FROM public.verify_scenarios
			WHERE workspace_id = $1 AND repository_id = $2 AND ($3::int IS NULL OR pull_number = $3)
			ORDER BY updated_at DESC
		`, workspaceID, repoID, pullNumber)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var sc VerifyScenario
			var sB, aB []byte
			if err := rows.Scan(&sc.ID, &sc.WorkspaceID, &sc.RepositoryID, &sc.PRID, &sc.PullNumber, &sc.JourneyID,
				&sc.Title, &sc.Goal, &sB, &aB, &sc.Origin, &sc.ActiveOnPR, &sc.CreatedAt, &sc.UpdatedAt); err != nil {
				return err
			}
			_ = json.Unmarshal(sB, &sc.Steps)
			_ = json.Unmarshal(aB, &sc.Assertions)
			out = append(out, sc)
		}
		return rows.Err()
	})
	return out, err
}

// SaveScenarioExecution records or updates a scenario execution result.
func (s *PostgresStore) SaveScenarioExecution(ctx context.Context, exec ScenarioExecution) (*ScenarioExecution, error) {
	if exec.ID == uuid.Nil {
		exec.ID = uuid.New()
	}
	markersB, _ := json.Marshal(nonNilMarkers(exec.TimelineMarkers))
	shotsB, _ := json.Marshal(nonNilStrs(exec.Screenshots))
	apiB, _ := json.Marshal(nonNilTraces(exec.APIRequests))
	txtB, _ := json.Marshal(nonNilStrs(exec.TextArtifacts))
	var out ScenarioExecution
	err := s.db.ExecWithTenant(ctx, exec.WorkspaceID, func(tx pgx.Tx) error {
		var mB, sB, aB, tB []byte
		err := tx.QueryRow(ctx, `
			INSERT INTO public.verify_scenario_executions (
				id, workspace_id, run_id, scenario_id, outcome, run_summary, fix_prompt_md, actions_used,
				full_video_key, shortened_video_key, timeline_markers_json, screenshots_json, api_requests_json, text_artifacts_json, created_at, updated_at
			) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,now(),now())
			ON CONFLICT (id) DO UPDATE SET
				outcome = EXCLUDED.outcome,
				run_summary = EXCLUDED.run_summary,
				fix_prompt_md = EXCLUDED.fix_prompt_md,
				actions_used = EXCLUDED.actions_used,
				full_video_key = COALESCE(EXCLUDED.full_video_key, verify_scenario_executions.full_video_key),
				shortened_video_key = COALESCE(EXCLUDED.shortened_video_key, verify_scenario_executions.shortened_video_key),
				timeline_markers_json = EXCLUDED.timeline_markers_json,
				screenshots_json = EXCLUDED.screenshots_json,
				api_requests_json = EXCLUDED.api_requests_json,
				text_artifacts_json = EXCLUDED.text_artifacts_json,
				updated_at = now()
			RETURNING id, workspace_id, run_id, scenario_id, outcome, run_summary, fix_prompt_md, actions_used,
			          full_video_key, shortened_video_key, timeline_markers_json, screenshots_json, api_requests_json, text_artifacts_json, created_at, updated_at
		`, exec.ID, exec.WorkspaceID, exec.RunID, exec.ScenarioID, string(exec.Outcome), exec.RunSummary, exec.FixPromptMD, exec.ActionsUsed,
			exec.FullVideoKey, exec.ShortenedVideoKey, string(markersB), string(shotsB), string(apiB), string(txtB)).Scan(
			&out.ID, &out.WorkspaceID, &out.RunID, &out.ScenarioID, &out.Outcome, &out.RunSummary, &out.FixPromptMD, &out.ActionsUsed,
			&out.FullVideoKey, &out.ShortenedVideoKey, &mB, &sB, &aB, &tB, &out.CreatedAt, &out.UpdatedAt,
		)
		if err != nil {
			return err
		}
		_ = json.Unmarshal(mB, &out.TimelineMarkers)
		_ = json.Unmarshal(sB, &out.Screenshots)
		_ = json.Unmarshal(aB, &out.APIRequests)
		_ = json.Unmarshal(tB, &out.TextArtifacts)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// RecordOrDedupFinding performs cross-run bug/blocker deduplication within (workspace, repository, scope_kind)
// via exact dedup_signature match before inserting a fresh finding.
func (s *PostgresStore) RecordOrDedupFinding(ctx context.Context, f VerifyFinding) (*VerifyFinding, error) {
	if f.ID == uuid.Nil {
		f.ID = uuid.New()
	}
	if f.Status == "" {
		f.Status = "open"
	}
	if f.DedupSignature == nil || *f.DedupSignature == "" {
		sig := ComputeFindingDedupSignature(f.FindingType, f.Title, derefStrPtr(f.ActualBehavior))
		f.DedupSignature = &sig
	}
	reproB, _ := json.Marshal(nonNilSteps(f.ReproSteps))
	blockedB, _ := json.Marshal(nonNilStrs(f.BlockedTasks))

	var out VerifyFinding
	err := s.db.ExecWithTenant(ctx, f.WorkspaceID, func(tx pgx.Tx) error {
		var existingID uuid.UUID
		err := tx.QueryRow(ctx, `
			SELECT id FROM public.verify_findings
			WHERE workspace_id = $1 AND repository_id = $2 AND scope_kind = $3
			  AND status = 'open' AND dedup_signature = $4
			LIMIT 1
		`, f.WorkspaceID, f.RepositoryID, f.ScopeKind, *f.DedupSignature).Scan(&existingID)
		if err == nil && existingID != uuid.Nil {
			var rB, bB []byte
			err = tx.QueryRow(ctx, `
				UPDATE public.verify_findings
				SET occurrence_count = occurrence_count + 1,
				    last_run_id = $2,
				    latest_execution_id = $3,
				    description = $4,
				    updated_at = now()
				WHERE workspace_id = $1 AND id = $5
				RETURNING id, workspace_id, repository_id, scope_kind, branch, environment_id, journey_id,
				          finding_type, dedup_signature, title, description, expected_behavior, actual_behavior,
				          repro_steps_json, blocker_impact, blocked_tasks_json, suggested_remediation, status,
				          occurrence_count, first_run_id, last_run_id, latest_execution_id, external_ticket_ref, created_at, updated_at
			`, f.WorkspaceID, f.LastRunID, f.LatestExecutionID, f.Description, existingID).Scan(
				&out.ID, &out.WorkspaceID, &out.RepositoryID, &out.ScopeKind, &out.Branch, &out.EnvironmentID, &out.JourneyID,
				&out.FindingType, &out.DedupSignature, &out.Title, &out.Description, &out.ExpectedBehavior, &out.ActualBehavior,
				&rB, &out.BlockerImpact, &bB, &out.SuggestedRemediation, &out.Status,
				&out.OccurrenceCount, &out.FirstRunID, &out.LastRunID, &out.LatestExecutionID, &out.ExternalTicketRef, &out.CreatedAt, &out.UpdatedAt,
			)
			if err != nil {
				return err
			}
			_ = json.Unmarshal(rB, &out.ReproSteps)
			_ = json.Unmarshal(bB, &out.BlockedTasks)
			return nil
		}

		var rB, bB []byte
		err = tx.QueryRow(ctx, `
			INSERT INTO public.verify_findings (
				id, workspace_id, repository_id, scope_kind, branch, environment_id, journey_id,
				finding_type, dedup_signature, title, description, expected_behavior, actual_behavior,
				repro_steps_json, blocker_impact, blocked_tasks_json, suggested_remediation, status,
				occurrence_count, first_run_id, last_run_id, latest_execution_id
			) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,1,$19,$20,$21)
			RETURNING id, workspace_id, repository_id, scope_kind, branch, environment_id, journey_id,
			          finding_type, dedup_signature, title, description, expected_behavior, actual_behavior,
			          repro_steps_json, blocker_impact, blocked_tasks_json, suggested_remediation, status,
			          occurrence_count, first_run_id, last_run_id, latest_execution_id, external_ticket_ref, created_at, updated_at
		`, f.ID, f.WorkspaceID, f.RepositoryID, f.ScopeKind, f.Branch, f.EnvironmentID, f.JourneyID,
			f.FindingType, f.DedupSignature, f.Title, f.Description, f.ExpectedBehavior, f.ActualBehavior,
			string(reproB), f.BlockerImpact, string(blockedB), f.SuggestedRemediation, f.Status,
			f.FirstRunID, f.LastRunID, f.LatestExecutionID).Scan(
			&out.ID, &out.WorkspaceID, &out.RepositoryID, &out.ScopeKind, &out.Branch, &out.EnvironmentID, &out.JourneyID,
			&out.FindingType, &out.DedupSignature, &out.Title, &out.Description, &out.ExpectedBehavior, &out.ActualBehavior,
			&rB, &out.BlockerImpact, &bB, &out.SuggestedRemediation, &out.Status,
			&out.OccurrenceCount, &out.FirstRunID, &out.LastRunID, &out.LatestExecutionID, &out.ExternalTicketRef, &out.CreatedAt, &out.UpdatedAt,
		)
		if err != nil {
			return err
		}
		_ = json.Unmarshal(rB, &out.ReproSteps)
		_ = json.Unmarshal(bB, &out.BlockedTasks)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// ListFindings lists deduplicated bugs & blockers tracked across Verify runs.
func (s *PostgresStore) ListFindings(ctx context.Context, workspaceID uuid.UUID, repoID *uuid.UUID, status string) ([]VerifyFinding, error) {
	var out []VerifyFinding
	err := s.db.ExecWithTenant(ctx, workspaceID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT id, workspace_id, repository_id, scope_kind, branch, environment_id, journey_id,
			       finding_type, dedup_signature, title, description, expected_behavior, actual_behavior,
			       repro_steps_json, blocker_impact, blocked_tasks_json, suggested_remediation, status,
			       occurrence_count, first_run_id, last_run_id, latest_execution_id, external_ticket_ref, created_at, updated_at
			FROM public.verify_findings
			WHERE workspace_id = $1
			  AND ($2::uuid IS NULL OR repository_id = $2)
			  AND ($3 = '' OR status = $3)
			ORDER BY updated_at DESC
			LIMIT 150
		`, workspaceID, repoID, status)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var f VerifyFinding
			var rB, bB []byte
			if err := rows.Scan(&f.ID, &f.WorkspaceID, &f.RepositoryID, &f.ScopeKind, &f.Branch, &f.EnvironmentID, &f.JourneyID,
				&f.FindingType, &f.DedupSignature, &f.Title, &f.Description, &f.ExpectedBehavior, &f.ActualBehavior,
				&rB, &f.BlockerImpact, &bB, &f.SuggestedRemediation, &f.Status,
				&f.OccurrenceCount, &f.FirstRunID, &f.LastRunID, &f.LatestExecutionID, &f.ExternalTicketRef, &f.CreatedAt, &f.UpdatedAt); err != nil {
				return err
			}
			_ = json.Unmarshal(rB, &f.ReproSteps)
			_ = json.Unmarshal(bB, &f.BlockedTasks)
			out = append(out, f)
		}
		return rows.Err()
	})
	return out, err
}

// UpdateFindingStatus transitions open/closed state on a tracked verify finding.
func (s *PostgresStore) UpdateFindingStatus(ctx context.Context, workspaceID, findingID uuid.UUID, status string) error {
	return s.db.ExecWithTenant(ctx, workspaceID, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
			UPDATE public.verify_findings
			SET status = $3, updated_at = now()
			WHERE workspace_id = $1 AND id = $2
		`, workspaceID, findingID, status)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return ErrFindingNotFound
		}
		return nil
	})
}

// NextCronRunAfter computes the next execution timestamp for standard 5-field cron expressions (`min hr dom mon dow`)
// supporting wildcards `*`, step values `*/n`, and exact integers in the configured IANA timezone.
func NextCronRunAfter(expr, tz string, from time.Time) (time.Time, error) {
	parts := strings.Fields(strings.TrimSpace(expr))
	if len(parts) != 5 {
		return time.Time{}, fmt.Errorf("cron expression must have 5 fields, got %d", len(parts))
	}
	loc := time.UTC
	if strings.TrimSpace(tz) != "" {
		if loaded, err := time.LoadLocation(tz); err == nil {
			loc = loaded
		}
	}
	matchField := func(spec string, val, minV, maxV int) (bool, error) {
		if spec == "*" {
			return true, nil
		}
		if strings.HasPrefix(spec, "*/") {
			step, err := strconv.Atoi(strings.TrimPrefix(spec, "*/"))
			if err != nil || step <= 0 {
				return false, fmt.Errorf("invalid cron step %q", spec)
			}
			return (val-minV)%step == 0, nil
		}
		for _, tok := range strings.Split(spec, ",") {
			n, err := strconv.Atoi(strings.TrimSpace(tok))
			if err != nil || n < minV || n > maxV {
				return false, fmt.Errorf("invalid cron value %q", tok)
			}
			if n == val {
				return true, nil
			}
		}
		return false, nil
	}

	cur := from.In(loc).Truncate(time.Minute).Add(time.Minute)
	// Scan up to 31 days in 1-minute increments (bounded 44,640 iterations) or fail invalid cron early.
	for _, pair := range []struct {
		s      string
		mn, mx int
	}{{parts[0], 0, 59}, {parts[1], 0, 23}, {parts[2], 1, 31}, {parts[3], 1, 12}, {parts[4], 0, 6}} {
		if _, err := matchField(pair.s, pair.mn, pair.mn, pair.mx); err != nil {
			return time.Time{}, err
		}
	}
	for i := 0; i < 44640; i++ {
		okMin, _ := matchField(parts[0], cur.Minute(), 0, 59)
		okHr, _ := matchField(parts[1], cur.Hour(), 0, 23)
		okDOM, _ := matchField(parts[2], cur.Day(), 1, 31)
		okMon, _ := matchField(parts[3], int(cur.Month()), 1, 12)
		okDOW, _ := matchField(parts[4], int(cur.Weekday()), 0, 6)
		if okMin && okHr && okDOM && okMon && okDOW {
			return cur.UTC(), nil
		}
		cur = cur.Add(time.Minute)
	}
	return time.Time{}, fmt.Errorf("cron expression %q had no matching time within 31 days", expr)
}

func nonNilSteps(s []JourneyStep) []JourneyStep {
	if s == nil {
		return []JourneyStep{}
	}
	return s
}

func nonNilStrs(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

func nonNilMarkers(m []TimelineMarker) []TimelineMarker {
	if m == nil {
		return []TimelineMarker{}
	}
	return m
}

func nonNilTraces(t []HTTPTraceEntry) []HTTPTraceEntry {
	if t == nil {
		return []HTTPTraceEntry{}
	}
	return t
}

func derefStrPtr(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func nullableVerifyJSONStr(b []byte) *string {
	if len(b) == 0 {
		return nil
	}
	s := string(b)
	return &s
}

func verifyUUIDsToStrings(ids []uuid.UUID) []string {
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		if id != uuid.Nil {
			out = append(out, id.String())
		}
	}
	return out
}
