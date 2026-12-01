package cron

import (
	"context"
	"log/slog"
	"reflect"
	"time"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/database"
)

// EmailDeadLetterQueueStore abstracts Postgres dead-letter claim/completion operations.
type EmailDeadLetterQueueStore interface {
	ClaimDueEmailDeadLetters(ctx context.Context, limit int) ([]database.EmailDeadLetterRecord, error)
	MarkEmailDeadLetterSent(ctx context.Context, id uuid.UUID) error
	RescheduleOrKillEmailDeadLetter(ctx context.Context, id uuid.UUID, lastErr string) error
}

// RawEmailDispatcher delivers pre-rendered email payloads without re-enqueuing to the DLQ.
type RawEmailDispatcher interface {
	SendRawHTML(ctx context.Context, recipientEmail, subject, htmlBody, plainBody, category string) error
}

// EmailDeadLetterCron drains due failed outbound emails with exponential backoff up to max_attempts.
type EmailDeadLetterCron struct {
	store      EmailDeadLetterQueueStore
	dispatcher RawEmailDispatcher
	interval   time.Duration
}

// NewEmailDeadLetterCron constructs an email dead-letter retry cron job.
func NewEmailDeadLetterCron(store EmailDeadLetterQueueStore, dispatcher RawEmailDispatcher, interval time.Duration) *EmailDeadLetterCron {
	if store == nil || (reflect.ValueOf(store).Kind() == reflect.Ptr && reflect.ValueOf(store).IsNil()) {
		store = nil
	}
	if dispatcher == nil || (reflect.ValueOf(dispatcher).Kind() == reflect.Ptr && reflect.ValueOf(dispatcher).IsNil()) {
		dispatcher = nil
	}
	if interval <= 0 {
		interval = 5 * time.Minute
	}
	return &EmailDeadLetterCron{
		store:      store,
		dispatcher: dispatcher,
		interval:   interval,
	}
}

func (c *EmailDeadLetterCron) Name() string {
	return "EmailDeadLetterCron"
}

func (c *EmailDeadLetterCron) Interval() time.Duration {
	return c.interval
}

func (c *EmailDeadLetterCron) Run(ctx context.Context) error {
	if c.store == nil || c.dispatcher == nil {
		return nil
	}
	due, err := c.store.ClaimDueEmailDeadLetters(ctx, 25)
	if err != nil {
		slog.Warn("EmailDeadLetterCron failed claiming due emails", "error", err)
		return err
	}
	for _, rec := range due {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if sendErr := c.dispatcher.SendRawHTML(ctx, rec.Recipient, rec.Subject, rec.HTMLBody, rec.PlainBody, rec.Category); sendErr != nil {
			slog.Warn("EmailDeadLetterCron retry failed", "dlq_id", rec.ID, "attempt", rec.Attempts, "error", sendErr)
			_ = c.store.RescheduleOrKillEmailDeadLetter(ctx, rec.ID, sendErr.Error())
			continue
		}
		_ = c.store.MarkEmailDeadLetterSent(ctx, rec.ID)
	}
	return nil
}
