package cron

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/scandrix/backend/internal/database"
)

// DORAAggregatorCron periodically computes rolling DORA metrics and performance indicators.
type DORAAggregatorCron struct {
	repo     *database.Repository
	interval time.Duration
}

// NewDORAAggregatorCron creates a DORA metrics rollup cron job (default: runs every 6h).
func NewDORAAggregatorCron(repo *database.Repository, interval time.Duration) *DORAAggregatorCron {
	if interval <= 0 {
		interval = 6 * time.Hour
	}
	return &DORAAggregatorCron{
		repo:     repo,
		interval: interval,
	}
}

func (d *DORAAggregatorCron) Name() string {
	return "DORAAggregatorCron"
}

func (d *DORAAggregatorCron) Interval() time.Duration {
	return d.interval
}

func (d *DORAAggregatorCron) Run(ctx context.Context) error {
	if d.repo == nil {
		return nil
	}

	if err := d.repo.AggregateDORARollup(ctx); err != nil {
		slog.Error("DORA domain events rollup calculation failed", "error", err)
	}

	// Recompute both yesterday and today (UTC) so late-arriving PR events and
	// missed midnight ticks are captured in materialized_dora_daily_rollups.
	now := time.Now().UTC()
	var rollupErrs []error
	for _, day := range []time.Time{now.Add(-24 * time.Hour), now} {
		if err := d.repo.ComputeAndStoreDORARollups(ctx, day); err != nil {
			slog.Error("Materialized DORA daily rollups calculation failed", "date", day.Format("2006-01-02"), "error", err)
			rollupErrs = append(rollupErrs, err)
		}
	}
	if len(rollupErrs) > 0 {
		return errors.Join(rollupErrs...)
	}

	slog.Debug("DORA metrics rollup calculation executed successfully")
	return nil
}
