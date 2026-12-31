package cron

import (
	"context"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/database"
)

// SecurityScanExecutor runs a queued/created security scan for a repository.
type SecurityScanExecutor func(ctx context.Context, wsID, repoID, scanID uuid.UUID, mode string, modelID *string, maxUsd *float64, maxTokens *int64)

// SecurityScanScheduler polls recurring Deep Scan schedules and launches due scans.
type SecurityScanScheduler struct {
	repo     *database.Repository
	interval time.Duration
	executor SecurityScanExecutor
	batch    int
}

// NewSecurityScanScheduler creates the recurring Deep Scan scheduler cron job.
func NewSecurityScanScheduler(repo *database.Repository, interval time.Duration, executor SecurityScanExecutor) *SecurityScanScheduler {
	if interval <= 0 {
		interval = 5 * time.Minute
	}
	return &SecurityScanScheduler{
		repo:     repo,
		interval: interval,
		executor: executor,
		batch:    10,
	}
}

func (s *SecurityScanScheduler) Name() string {
	return "SecurityScanScheduler"
}

func (s *SecurityScanScheduler) Interval() time.Duration {
	return s.interval
}

func (s *SecurityScanScheduler) Run(ctx context.Context) error {
	if s.repo == nil {
		return nil
	}
	due, err := s.repo.ListDueSecurityScanSchedules(ctx, s.batch)
	if err != nil {
		slog.Error("SecurityScanScheduler failed polling schedules", "error", err)
		return err
	}
	for _, sched := range due {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		created, cErr := s.repo.CreateSecurityScan(
			ctx,
			sched.WorkspaceID,
			sched.TeamID,
			sched.RepositoryID,
			sched.Mode,
			sched.ModelID,
			sched.MaxUsd,
			sched.MaxTokens,
		)
		if cErr != nil {
			msg := cErr.Error()
			_ = s.repo.MarkSecurityScanScheduleTriggered(ctx, sched.ScheduleID, sched.WorkspaceID, sched.Cadence, nil, &msg)
			continue
		}
		scanID, _ := uuid.Parse(created.UUID)
		_ = s.repo.MarkSecurityScanScheduleTriggered(ctx, sched.ScheduleID, sched.WorkspaceID, sched.Cadence, &scanID, nil)

		if s.executor != nil {
			scanCtx, cancel := context.WithTimeout(ctx, 10*time.Minute)
			s.executor(scanCtx, sched.WorkspaceID, sched.RepositoryID, scanID, sched.Mode, sched.ModelID, sched.MaxUsd, sched.MaxTokens)
			cancel()
		} else {
			msg := "security scan executor not attached on this node"
			_ = s.repo.UpdateSecurityScanResult(ctx, sched.WorkspaceID, scanID, "failed", nil, nil, nil, 0, 0, 0, 0, &msg)
		}
	}
	return nil
}
