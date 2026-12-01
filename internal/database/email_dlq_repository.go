package database

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/scandrix/backend/internal/auth/mailer"
)

// EmailDeadLetterRecord holds a persisted failed outbound email pending retry or permanent dead-letter status.
type EmailDeadLetterRecord struct {
	ID          uuid.UUID
	Recipient   string
	Subject     string
	HTMLBody    string
	PlainBody   string
	Category    string
	LastError   string
	Attempts    int
	MaxAttempts int
	NextRetryAt time.Time
	Status      string
}

// EnqueueEmailDeadLetter persists a retryable failed outbound email into email_dead_letters.
func (r *Repository) EnqueueEmailDeadLetter(ctx context.Context, entry mailer.DeadLetterEntry) error {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return nil
	}
	recipient := strings.TrimSpace(entry.Recipient)
	if recipient == "" || strings.TrimSpace(entry.Subject) == "" {
		return fmt.Errorf("email dead letter requires recipient and subject")
	}
	lastErr := strings.TrimSpace(entry.LastError)
	if len(lastErr) > 1000 {
		lastErr = lastErr[:1000]
	}
	return r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO email_dead_letters (
				recipient, subject, html_body, plain_body, category, last_error,
				attempts, max_attempts, next_retry_at, status, created_at, updated_at
			) VALUES (
				$1, $2, $3, $4, $5, $6,
				1, 5, NOW() + INTERVAL '5 minutes', 'pending', NOW(), NOW()
			)
		`, recipient, entry.Subject, entry.HTMLBody, entry.PlainBody, strings.TrimSpace(entry.Category), lastErr)
		return err
	})
}

// ClaimDueEmailDeadLetters atomically leases up to limit due pending dead-letter rows for retry.
func (r *Repository) ClaimDueEmailDeadLetters(ctx context.Context, limit int) ([]EmailDeadLetterRecord, error) {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return nil, nil
	}
	if limit <= 0 {
		limit = 25
	}
	var records []EmailDeadLetterRecord
	err := r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			WITH due AS (
				SELECT id
				FROM email_dead_letters
				WHERE status = 'pending'
				  AND next_retry_at <= NOW()
				ORDER BY next_retry_at ASC
				LIMIT $1
				FOR UPDATE SKIP LOCKED
			)
			UPDATE email_dead_letters edl
			SET next_retry_at = NOW() + INTERVAL '2 minutes',
			    updated_at = NOW()
			FROM due
			WHERE edl.id = due.id
			RETURNING edl.id, edl.recipient, edl.subject, edl.html_body, edl.plain_body,
			          edl.category, edl.last_error, edl.attempts, edl.max_attempts,
			          edl.next_retry_at, edl.status
		`, limit)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var rec EmailDeadLetterRecord
			if scanErr := rows.Scan(
				&rec.ID, &rec.Recipient, &rec.Subject, &rec.HTMLBody, &rec.PlainBody,
				&rec.Category, &rec.LastError, &rec.Attempts, &rec.MaxAttempts,
				&rec.NextRetryAt, &rec.Status,
			); scanErr != nil {
				return scanErr
			}
			records = append(records, rec)
		}
		return rows.Err()
	})
	return records, err
}

// MarkEmailDeadLetterSent marks a retried email record as delivered cleanly.
func (r *Repository) MarkEmailDeadLetterSent(ctx context.Context, id uuid.UUID) error {
	if r == nil || r.client == nil || id == uuid.Nil {
		return nil
	}
	return r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			UPDATE email_dead_letters
			SET status = 'sent', updated_at = NOW()
			WHERE id = $1
		`, id)
		return err
	})
}

// RescheduleOrKillEmailDeadLetter increments attempts and backs off exponentially or transitions to 'dead'.
func (r *Repository) RescheduleOrKillEmailDeadLetter(ctx context.Context, id uuid.UUID, lastErr string) error {
	if r == nil || r.client == nil || id == uuid.Nil {
		return nil
	}
	cleanErr := strings.TrimSpace(lastErr)
	if len(cleanErr) > 1000 {
		cleanErr = cleanErr[:1000]
	}
	return r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			UPDATE email_dead_letters
			SET attempts = attempts + 1,
			    last_error = $2,
			    status = CASE WHEN attempts + 1 >= max_attempts THEN 'dead' ELSE 'pending' END,
			    next_retry_at = NOW() + (LEAST(240, 5 * POWER(2, LEAST(attempts, 6))) || ' minutes')::interval,
			    updated_at = NOW()
			WHERE id = $1
		`, id, cleanErr)
		return err
	})
}
