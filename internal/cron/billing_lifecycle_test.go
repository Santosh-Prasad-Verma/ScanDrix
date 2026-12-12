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

type mockBillingLifecycleRepo struct {
	downgradesProcessed int
	expiring            []database.ExpiringLicenseNotice
	claimed             map[uuid.UUID]bool
}

func (m *mockBillingLifecycleRepo) ExecuteScheduledDowngradesAndDunning(context.Context) (int, error) {
	return m.downgradesProcessed, nil
}

func (m *mockBillingLifecycleRepo) ListExpiringLicenses(context.Context, int) ([]database.ExpiringLicenseNotice, error) {
	return m.expiring, nil
}

func (m *mockBillingLifecycleRepo) MarkLicenseExpiringEmailSent(_ context.Context, wsID uuid.UUID) (bool, error) {
	if m.claimed == nil {
		m.claimed = make(map[uuid.UUID]bool)
	}
	if m.claimed[wsID] {
		return false, nil
	}
	m.claimed[wsID] = true
	return true, nil
}

func TestBillingLifecycleCronSendsSingleExpiringNoticeAndRunsDowngrades(t *testing.T) {
	wsID := uuid.New()
	repo := &mockBillingLifecycleRepo{
		downgradesProcessed: 2,
		expiring: []database.ExpiringLicenseNotice{
			{
				WorkspaceID:   wsID,
				WorkspaceName: "Acme Corp",
				PlanTier:      "TEAM",
				ExpiresAt:     time.Now().UTC().Add(48 * time.Hour),
				DaysRemaining: 2,
				OwnerEmail:    "owner@acme.com",
				OwnerName:     "Alice",
			},
		},
	}
	spyMailer := mailer.NewNoopSender()
	job := NewBillingLifecycleCron(repo, 15*time.Minute).WithMailer(spyMailer, "https://app.scandrix.dev")

	require.NoError(t, job.Run(context.Background()))
	assert.Equal(t, "owner@acme.com", spyMailer.LastRecipient)
	assert.True(t, repo.claimed[wsID])

	// Second run must not re-send to already claimed workspace
	spyMailer.LastRecipient = ""
	require.NoError(t, job.Run(context.Background()))
	assert.Empty(t, spyMailer.LastRecipient)
}

type stagedMockBillingRepo struct {
	mockBillingLifecycleRepo
	days      int
	stageSent map[uuid.UUID]int
}

func (m *stagedMockBillingRepo) ListExpiringLicensesByStage(_ context.Context, _ int) ([]database.ExpiringLicenseNotice, error) {
	if m.stageSent == nil {
		m.stageSent = make(map[uuid.UUID]int)
	}
	target := 1
	if m.days <= 1 {
		target = 2
	}
	var out []database.ExpiringLicenseNotice
	for _, n := range m.expiring {
		if m.stageSent[n.WorkspaceID] < target {
			cp := n
			cp.DaysRemaining = m.days
			cp.TargetStage = target
			out = append(out, cp)
		}
	}
	return out, nil
}

func (m *stagedMockBillingRepo) MarkLicenseRenewalStageSent(_ context.Context, wsID uuid.UUID, stage int) (bool, error) {
	if m.stageSent == nil {
		m.stageSent = make(map[uuid.UUID]int)
	}
	if m.stageSent[wsID] >= stage {
		return false, nil
	}
	m.stageSent[wsID] = stage
	return true, nil
}

func TestBillingLifecycleCron_Staged7dAnd1dReminders(t *testing.T) {
	wsID := uuid.New()
	repo := &stagedMockBillingRepo{days: 7}
	repo.expiring = []database.ExpiringLicenseNotice{
		{WorkspaceID: wsID, WorkspaceName: "Acme Corp", PlanTier: "TEAM", ExpiresAt: time.Now().UTC().Add(7 * 24 * time.Hour), OwnerEmail: "owner@acme.com", OwnerName: "Alice"},
	}
	spyMailer := mailer.NewNoopSender()
	job := NewBillingLifecycleCron(repo, 15*time.Minute).WithMailer(spyMailer, "https://app.scandrix.dev")

	// 7-day pre-renewal/expiring reminder fires once
	require.NoError(t, job.Run(context.Background()))
	require.NoError(t, job.Run(context.Background()))
	assert.Equal(t, []string{"license_expiring"}, spyMailer.SentActions)

	// 1-day final reminder fires once
	repo.days = 1
	require.NoError(t, job.Run(context.Background()))
	require.NoError(t, job.Run(context.Background()))
	assert.Equal(t, []string{"license_expiring", "license_expiring"}, spyMailer.SentActions)
	assert.Equal(t, 2, repo.stageSent[wsID])
}
