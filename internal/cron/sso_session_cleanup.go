package cron

import (
	"context"
	"log/slog"
	"time"

	"github.com/scandrix/backend/internal/database"
)

// TestSessionWorkbenchCleaner cleans expired transient SSO test sessions.
type TestSessionWorkbenchCleaner interface {
	CleanupExpired() int
}

// SSOSessionCleanup purges expired transient SSO test sessions.
type SSOSessionCleanup struct {
	repo             *database.Repository
	interval         time.Duration
	workbenchCleaner TestSessionWorkbenchCleaner
}

// NewSSOSessionCleanup initializes the SSO session cleaner (default: runs every 1h).
func NewSSOSessionCleanup(repo *database.Repository, interval time.Duration) *SSOSessionCleanup {
	if interval <= 0 {
		interval = 1 * time.Hour
	}
	return &SSOSessionCleanup{
		repo:     repo,
		interval: interval,
	}
}

// SetWorkbenchCleaner attaches an optional workbench cleaner for ephemeral SSO test sessions.
func (s *SSOSessionCleanup) SetWorkbenchCleaner(cleaner TestSessionWorkbenchCleaner) {
	s.workbenchCleaner = cleaner
}

func (s *SSOSessionCleanup) Name() string {
	return "SSOSessionCleanup"
}

func (s *SSOSessionCleanup) Interval() time.Duration {
	return s.interval
}

func (s *SSOSessionCleanup) Run(ctx context.Context) error {
	if s.workbenchCleaner != nil {
		prunedWorkbench := s.workbenchCleaner.CleanupExpired()
		if prunedWorkbench > 0 {
			slog.Debug("Expired SSO test sessions cleaned", "pruned_count", prunedWorkbench)
		}
	}

	if s.repo == nil {
		return nil
	}

	prunedDomains, err := s.repo.CleanupExpiredSSODomainVerifications(ctx)
	if err != nil {
		return err
	}
	if prunedDomains > 0 {
		slog.Debug("Expired SSO domain verification challenges purged", "pruned_count", prunedDomains)
	}
	return nil
}
