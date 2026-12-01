package cron

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/auth/mailer"
	"github.com/scandrix/backend/internal/database"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeTrialLifecycleStore struct {
	expiring     []database.WorkspaceTrialNotificationTarget
	ended        []database.WorkspaceTrialNotificationTarget
	markedExp    []uuid.UUID
	markedEnded  []uuid.UUID
}

func (f *fakeTrialLifecycleStore) ListExpiringWorkspaceTrials(context.Context, int) ([]database.WorkspaceTrialNotificationTarget, error) {
	return f.expiring, nil
}
func (f *fakeTrialLifecycleStore) MarkWorkspaceTrialExpiringEmailSent(_ context.Context, wsID uuid.UUID) error {
	f.markedExp = append(f.markedExp, wsID)
	return nil
}
func (f *fakeTrialLifecycleStore) ListAndExpireEndedWorkspaceTrials(context.Context) ([]database.WorkspaceTrialNotificationTarget, error) {
	return f.ended, nil
}
func (f *fakeTrialLifecycleStore) MarkWorkspaceTrialEndedEmailSent(_ context.Context, wsID uuid.UUID) error {
	f.markedEnded = append(f.markedEnded, wsID)
	return nil
}

func TestTrialLifecycleCron_SendsExpiringAndEndedEmailsAndMarksOnce(t *testing.T) {
	wsExp := uuid.New()
	wsEnd := uuid.New()
	store := &fakeTrialLifecycleStore{
		expiring: []database.WorkspaceTrialNotificationTarget{
			{
				WorkspaceID:   wsExp,
				OwnerEmail:    "founder@acme.io",
				OwnerName:     "Alice",
				OrgName:       "Acme",
				DaysRemaining: 2,
				EndsAt:        time.Now().UTC().Add(48 * time.Hour),
				PRsScanned:    18,
				IssuesBlocked: 4,
			},
		},
		ended: []database.WorkspaceTrialNotificationTarget{
			{
				WorkspaceID:   wsEnd,
				OwnerEmail:    "cto@beta.io",
				OwnerName:     "Bob",
				OrgName:       "Beta",
				EndsAt:        time.Now().UTC().Add(-2 * time.Hour),
				PRsScanned:    30,
				IssuesBlocked: 7,
			},
		},
	}

	noop := mailer.NewNoopSender()
	job := NewTrialLifecycleCron(store, time.Hour).WithMailer(noop, "https://app.scandrix.test")
	require.NoError(t, job.Run(context.Background()))

	assert.Equal(t, []string{"trial_expiring", "trial_ended"}, noop.SentActions)
	assert.Equal(t, []uuid.UUID{wsExp}, store.markedExp)
	assert.Equal(t, []uuid.UUID{wsEnd}, store.markedEnded)
}

type stagedFakeTrialStore struct {
	fakeTrialLifecycleStore
	stageSent map[uuid.UUID]int
	days      int
}

func (s *stagedFakeTrialStore) ListExpiringWorkspaceTrialsByStage(_ context.Context, _ int) ([]database.WorkspaceTrialNotificationTarget, error) {
	if s.stageSent == nil {
		s.stageSent = make(map[uuid.UUID]int)
	}
	target := 1
	if s.days <= 1 {
		target = 3
	} else if s.days <= 3 {
		target = 2
	}
	var out []database.WorkspaceTrialNotificationTarget
	for _, tr := range s.expiring {
		if s.stageSent[tr.WorkspaceID] < target {
			cp := tr
			cp.DaysRemaining = s.days
			cp.TargetStage = target
			out = append(out, cp)
		}
	}
	return out, nil
}

func (s *stagedFakeTrialStore) MarkWorkspaceTrialReminderStageSent(_ context.Context, wsID uuid.UUID, stage int) (bool, error) {
	if s.stageSent == nil {
		s.stageSent = make(map[uuid.UUID]int)
	}
	if s.stageSent[wsID] >= stage {
		return false, nil
	}
	s.stageSent[wsID] = stage
	return true, nil
}

func TestTrialLifecycleCron_Staged7d3d1dReminders(t *testing.T) {
	wsID := uuid.New()
	store := &stagedFakeTrialStore{
		days: 7,
	}
	store.expiring = []database.WorkspaceTrialNotificationTarget{
		{WorkspaceID: wsID, OwnerEmail: "owner@acme.io", OwnerName: "Alice", OrgName: "Acme", EndsAt: time.Now().UTC().Add(7 * 24 * time.Hour)},
	}
	noop := mailer.NewNoopSender()
	job := NewTrialLifecycleCron(store, time.Hour).WithMailer(noop, "https://app.scandrix.test")

	// Day 7 -> stage 1 sent once
	require.NoError(t, job.Run(context.Background()))
	require.NoError(t, job.Run(context.Background()))
	assert.Equal(t, []string{"trial_expiring"}, noop.SentActions)

	// Day 3 -> stage 2 sent once
	store.days = 3
	require.NoError(t, job.Run(context.Background()))
	require.NoError(t, job.Run(context.Background()))
	assert.Equal(t, []string{"trial_expiring", "trial_expiring"}, noop.SentActions)

	// Day 1 -> stage 3 sent once
	store.days = 1
	require.NoError(t, job.Run(context.Background()))
	require.NoError(t, job.Run(context.Background()))
	assert.Equal(t, []string{"trial_expiring", "trial_expiring", "trial_expiring"}, noop.SentActions)
	assert.Equal(t, 3, store.stageSent[wsID])
}
