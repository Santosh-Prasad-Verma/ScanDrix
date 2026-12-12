package cron

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/database"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeEmailDLQStore struct {
	records     []database.EmailDeadLetterRecord
	sentIDs     []uuid.UUID
	rescheduled []uuid.UUID
}

func (f *fakeEmailDLQStore) ClaimDueEmailDeadLetters(context.Context, int) ([]database.EmailDeadLetterRecord, error) {
	return f.records, nil
}
func (f *fakeEmailDLQStore) MarkEmailDeadLetterSent(_ context.Context, id uuid.UUID) error {
	f.sentIDs = append(f.sentIDs, id)
	return nil
}
func (f *fakeEmailDLQStore) RescheduleOrKillEmailDeadLetter(_ context.Context, id uuid.UUID, _ string) error {
	f.rescheduled = append(f.rescheduled, id)
	return nil
}

type fakeRawEmailDispatcher struct {
	failRecipient string
	sentTo        []string
}

func (d *fakeRawEmailDispatcher) SendRawHTML(_ context.Context, recipientEmail, _, _, _, _ string) error {
	if recipientEmail == d.failRecipient {
		return errors.New("smtp 421 temporary overload")
	}
	d.sentTo = append(d.sentTo, recipientEmail)
	return nil
}

func TestEmailDeadLetterCron_RetriesAndMarksSentOrReschedules(t *testing.T) {
	okID := uuid.New()
	failID := uuid.New()
	store := &fakeEmailDLQStore{
		records: []database.EmailDeadLetterRecord{
			{ID: okID, Recipient: "billing@ok.dev", Subject: "Invoice", HTMLBody: "<p>Paid</p>", Category: "billing_reminders"},
			{ID: failID, Recipient: "flaky@err.dev", Subject: "Alert", HTMLBody: "<p>Alert</p>", Category: "usage_alerts"},
		},
	}
	disp := &fakeRawEmailDispatcher{failRecipient: "flaky@err.dev"}
	job := NewEmailDeadLetterCron(store, disp, 0)

	require.NoError(t, job.Run(context.Background()))
	assert.Equal(t, []string{"billing@ok.dev"}, disp.sentTo)
	assert.Equal(t, []uuid.UUID{okID}, store.sentIDs)
	assert.Equal(t, []uuid.UUID{failID}, store.rescheduled)
}
