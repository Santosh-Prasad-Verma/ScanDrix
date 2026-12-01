package cron

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSecurityScanScheduler_Lifecycle(t *testing.T) {
	called := false
	job := NewSecurityScanScheduler(nil, 2*time.Minute, func(_ context.Context, _, _, _ uuid.UUID, _ string, _ *string, _ *float64, _ *int64) {
		called = true
	})

	assert.Equal(t, "SecurityScanScheduler", job.Name())
	assert.Equal(t, 2*time.Minute, job.Interval())
	require.NoError(t, job.Run(context.Background()))
	assert.False(t, called)

	// Default non-positive interval falls back to 5 minutes
	defJob := NewSecurityScanScheduler(nil, 0, nil)
	assert.Equal(t, 5*time.Minute, defJob.Interval())

	sched := NewScheduler()
	sched.Register(defJob)
	ctx, cancel := context.WithCancel(context.Background())
	sched.Start(ctx)
	cancel()
	sched.Stop()
}
