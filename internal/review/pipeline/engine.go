package pipeline

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/review/checkpoint"
)

// PipelineEngine executes an ordered sequence of review stages on a pull request.
type PipelineEngine struct {
	stages       []PipelineStage
	checkpointDB checkpoint.PgxExecutor
}

// NewPipelineEngine creates a review pipeline with configured stages.
func NewPipelineEngine(stages ...PipelineStage) *PipelineEngine {
	return &PipelineEngine{stages: stages}
}

// SetCheckpointDB attaches a PostgreSQL database executor for crash-durable stage checkpointing.
func (e *PipelineEngine) SetCheckpointDB(db checkpoint.PgxExecutor) {
	e.checkpointDB = db
}

// Execute runs each stage in sequence, tracking execution duration and metrics.
func (e *PipelineEngine) Execute(ctx context.Context, pCtx *PipelineContext) error {
	pCtx.StartTime = time.Now().UTC()
	defer func() {
		pCtx.EndTime = time.Now().UTC()
		if pCtx.SandboxHandle != nil {
			_ = pCtx.SandboxHandle.Cleanup(ctx)
		}
	}()

	for idx, stage := range e.stages {
		stageStart := time.Now()
		var err error

		if e.checkpointDB != nil && pCtx.WorkspaceID != uuid.Nil && pCtx.ReviewID != uuid.Nil && pCtx.HeadSHA != "" {
			stageIndex := int16(idx + 1)
			_, err = checkpoint.RunStageIdempotent[any](
				ctx,
				e.checkpointDB,
				pCtx.WorkspaceID.String(),
				pCtx.ReviewID.String(),
				pCtx.HeadSHA,
				stageIndex,
				stage.Name(),
				func(sCtx context.Context) (any, int, int, error) {
					execErr := stage.Execute(sCtx, pCtx)
					return map[string]any{
						"status":         "completed",
						"findings_count": len(pCtx.AllFindings),
					}, 0, 0, execErr
				},
			)
		} else {
			err = stage.Execute(ctx, pCtx)
		}

		duration := time.Since(stageStart)
		success := err == nil
		pCtx.AddMetric(stage.Name(), duration, success, err, len(pCtx.AllFindings))

		if err != nil {
			return fmt.Errorf("stage %s failed: %w", stage.Name(), err)
		}
	}

	return nil
}
