package pipeline

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/review/checkpoint"
	"github.com/scandrix/backend/pkg/models"
)

// ═══════════════════════════════════════════════════════════════
// 1. CANONICAL 16-STAGE DEFINITIONS
// ═══════════════════════════════════════════════════════════════

const (
	Stage1ValidatePrerequisites   = "validate_prerequisites"
	Stage2ValidateNewCommits      = "validate_new_commits"
	Stage3ResolveConfig           = "resolve_config"
	Stage4ValidateConfig          = "validate_config"
	Stage5FetchChangedFiles       = "fetch_changed_files"
	Stage6LoadExternalContext     = "load_external_context"
	Stage7InitialComment          = "initial_comment"
	Stage8BusinessLogicValidation = "business_logic_validation"
	Stage9CreateSandbox           = "create_sandbox"
	Stage10AgentReview            = "agent_review"
	Stage11CreatePRLevelComments  = "create_pr_level_comments"
	Stage12ValidateSuggestions    = "validate_suggestions"
	Stage13CreateFileComments     = "create_file_comments"
	Stage14AggregateResults       = "aggregate_results"
	Stage15FinishComments         = "finish_comments"
	Stage16FinishProcessReview    = "finish_process_review"
)

// Canonical16StageOrder specifies the deterministic execution order of the review pipeline.
var Canonical16StageOrder = [16]string{
	Stage1ValidatePrerequisites,
	Stage2ValidateNewCommits,
	Stage3ResolveConfig,
	Stage4ValidateConfig,
	Stage5FetchChangedFiles,
	Stage6LoadExternalContext,
	Stage7InitialComment,
	Stage8BusinessLogicValidation,
	Stage9CreateSandbox,
	Stage10AgentReview,
	Stage11CreatePRLevelComments,
	Stage12ValidateSuggestions,
	Stage13CreateFileComments,
	Stage14AggregateResults,
	Stage15FinishComments,
	Stage16FinishProcessReview,
}

// ═══════════════════════════════════════════════════════════════
// 2. STAGE STATE SNAPSHOT & REHYDRATION SCHEMA
// ═══════════════════════════════════════════════════════════════

// StageStateSnapshot captures the cumulative or differential state produced by a stage.
type StageStateSnapshot struct {
	StageIndex           int16                        `json:"stage_index"`
	StageName            string                       `json:"stage_name"`
	Status               string                       `json:"status"`
	DurationMs           int                          `json:"duration_ms"`
	PromptTokens         int                          `json:"prompt_tokens"`
	CompletionTokens     int                          `json:"completion_tokens"`
	PRSummaryBody        string                       `json:"pr_summary_body,omitempty"`
	AgentFindings        []models.CodeFinding         `json:"agent_findings,omitempty"`
	AllFindings          []models.CodeFinding         `json:"all_findings,omitempty"`
	InlineComments       []SCMInlineComment           `json:"inline_comments,omitempty"`
	ValidatedSuggestions []ValidatedSuggestion        `json:"validated_suggestions,omitempty"`
	CustomMetadata       map[string]any               `json:"custom_metadata,omitempty"`
	Timestamp            time.Time                    `json:"timestamp"`
}

// ═══════════════════════════════════════════════════════════════
// 3. POSTGRES 16-STAGE IDEMPOTENT CHECKPOINT RUNNER
// ═══════════════════════════════════════════════════════════════

// Postgres16StageCheckpointRunner coordinates the crash-durable, idempotent execution of all 16 stages.
type Postgres16StageCheckpointRunner struct {
	db     checkpoint.PgxExecutor
	stages []PipelineStage
	logger *slog.Logger
}

// NewPostgres16StageCheckpointRunner constructs a 16-stage checkpoint runner.
func NewPostgres16StageCheckpointRunner(
	db checkpoint.PgxExecutor,
	stages []PipelineStage,
	logger *slog.Logger,
) *Postgres16StageCheckpointRunner {
	if logger == nil {
		logger = slog.Default()
	}
	return &Postgres16StageCheckpointRunner{
		db:     db,
		stages: stages,
		logger: logger,
	}
}

// Execute runs all 16 stages in deterministic sequence with PostgreSQL checkpointing and instant replay.
func (r *Postgres16StageCheckpointRunner) Execute(ctx context.Context, pCtx *PipelineContext) error {
	_, err := r.ExecuteWithReplay(ctx, pCtx)
	return err
}

// ExecuteWithReplay runs all stages and returns the exact number of stages that were replayed from checkpoints.
func (r *Postgres16StageCheckpointRunner) ExecuteWithReplay(ctx context.Context, pCtx *PipelineContext) (int, error) {
	pCtx.StartTime = time.Now().UTC()
	defer func() {
		pCtx.EndTime = time.Now().UTC()
		if pCtx.SandboxHandle != nil {
			_ = pCtx.SandboxHandle.Cleanup(ctx)
		}
	}()

	tenantIDStr := pCtx.WorkspaceID.String()
	reviewIDStr := pCtx.ReviewID.String()
	commitSHA := pCtx.HeadSHA
	replayedCount := 0

	// If database executor is present, set tenant session variable for RLS enforcement
	if r.db != nil && pCtx.WorkspaceID != uuid.Nil {
		_, _ = r.db.Exec(ctx, `SELECT set_config('app.current_tenant_id', $1, true)`, tenantIDStr)
		_, _ = r.db.Exec(ctx, `SELECT set_config('app.is_system_worker', 'true', true)`)
	}

	for idx, stage := range r.stages {
		stageIdx := int16(idx + 1)
		stageName := stage.Name()
		stageStart := time.Now()

		// 1. Check if stage was previously persisted in review_stage_checkpoints
		if r.db != nil && pCtx.WorkspaceID != uuid.Nil && pCtx.ReviewID != uuid.Nil && commitSHA != "" {
			var cachedJSON []byte
			var promptTok, compTok, durMs int
			queryErr := r.db.QueryRow(ctx, `
				SELECT output_json, prompt_tokens, completion_tokens, duration_ms 
				FROM review_stage_checkpoints
				WHERE tenant_id = $1::uuid AND review_id = $2::uuid AND commit_sha = $3 AND stage_index = $4
			`, tenantIDStr, reviewIDStr, commitSHA, stageIdx).Scan(&cachedJSON, &promptTok, &compTok, &durMs)

			if queryErr == nil && len(cachedJSON) > 0 {
				var snapshot StageStateSnapshot
				if err := json.Unmarshal(cachedJSON, &snapshot); err == nil {
					// Instant zero-token recovery: rehydrate PipelineContext state
					r.rehydrateContext(pCtx, snapshot)
					replayedCount++

					r.logger.Info("replayed pipeline stage from postgres checkpoint",
						slog.String("stage", stageName),
						slog.Int("index", int(stageIdx)),
						slog.Int("prompt_tokens_saved", promptTok),
						slog.Int("completion_tokens_saved", compTok),
						slog.Int("duration_ms", durMs),
					)

					pCtx.AddMetric(stageName, time.Duration(durMs)*time.Millisecond, true, nil, len(pCtx.AllFindings))
					continue // Proceed to next stage without calling stage.Execute()
				}
			}
		}

		// 2. Execute Stage
		execErr := stage.Execute(ctx, pCtx)
		duration := time.Since(stageStart)
		durMs := int(duration.Milliseconds())

		pCtx.AddMetric(stageName, duration, execErr == nil, execErr, len(pCtx.AllFindings))

		if execErr != nil {
			r.logger.Error("stage execution failed; pipeline halted",
				slog.String("stage", stageName),
				slog.Int("index", int(stageIdx)),
				slog.String("error", execErr.Error()),
			)
			// Return error immediately without saving a failed checkpoint
			return replayedCount, fmt.Errorf("stage %d (%s) failed: %w", stageIdx, stageName, execErr)
		}

		// 3. Atomically persist stage checkpoint to PostgreSQL
		if r.db != nil && pCtx.WorkspaceID != uuid.Nil && pCtx.ReviewID != uuid.Nil && commitSHA != "" {
			snapshot := r.captureSnapshot(stageIdx, stageName, durMs, pCtx)
			outputBytes, err := json.Marshal(snapshot)
			if err == nil {
				_, insertErr := r.db.Exec(ctx, `
					INSERT INTO review_stage_checkpoints 
						(tenant_id, review_id, commit_sha, stage_index, stage_name, output_json, prompt_tokens, completion_tokens, duration_ms)
					VALUES ($1::uuid, $2::uuid, $3, $4, $5, $6::jsonb, $7, $8, $9)
					ON CONFLICT (tenant_id, review_id, commit_sha, stage_index) DO NOTHING
				`, tenantIDStr, reviewIDStr, commitSHA, stageIdx, stageName, string(outputBytes), snapshot.PromptTokens, snapshot.CompletionTokens, durMs)
				if insertErr != nil {
					r.logger.Warn("failed to persist stage checkpoint",
						slog.String("stage", stageName),
						slog.Int("index", int(stageIdx)),
						slog.String("error", insertErr.Error()),
					)
				}
			}
		}
	}

	return replayedCount, nil
}

// ResumeFromCheckpoint runs the pipeline, reporting how many stages were replayed from existing checkpoints.
func (r *Postgres16StageCheckpointRunner) ResumeFromCheckpoint(ctx context.Context, pCtx *PipelineContext) (int, error) {
	return r.ExecuteWithReplay(ctx, pCtx)
}

// InvalidateCheckpoints drops all checkpoint rows for a review commit (e.g. on force-push or explicit retry).
func (r *Postgres16StageCheckpointRunner) InvalidateCheckpoints(ctx context.Context, tenantID, reviewID uuid.UUID, commitSHA string) error {
	return checkpoint.InvalidateCheckpoints(ctx, r.db, tenantID.String(), reviewID.String(), commitSHA)
}

// captureSnapshot constructs a serializable state snapshot for the current stage.
func (r *Postgres16StageCheckpointRunner) captureSnapshot(stageIdx int16, stageName string, durMs int, pCtx *PipelineContext) StageStateSnapshot {
	return StageStateSnapshot{
		StageIndex:           stageIdx,
		StageName:            stageName,
		Status:               "COMPLETED",
		DurationMs:           durMs,
		PromptTokens:         0,
		CompletionTokens:     0,
		PRSummaryBody:        pCtx.PRSummaryBody,
		AgentFindings:        pCtx.AgentFindings,
		AllFindings:          pCtx.AllFindings,
		InlineComments:       pCtx.InlineComments,
		ValidatedSuggestions: pCtx.Suggestions,
		Timestamp:            time.Now().UTC(),
	}
}

// rehydrateContext restores cached state into the active PipelineContext.
func (r *Postgres16StageCheckpointRunner) rehydrateContext(pCtx *PipelineContext, snap StageStateSnapshot) {
	if snap.PRSummaryBody != "" {
		pCtx.PRSummaryBody = snap.PRSummaryBody
	}
	if len(snap.AgentFindings) > 0 {
		pCtx.AgentFindings = snap.AgentFindings
	}
	if len(snap.AllFindings) > 0 {
		pCtx.AllFindings = snap.AllFindings
	}
	if len(snap.InlineComments) > 0 {
		pCtx.InlineComments = snap.InlineComments
	}
	if len(snap.ValidatedSuggestions) > 0 {
		pCtx.Suggestions = snap.ValidatedSuggestions
	}
}
