package database

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/scandrix/backend/pkg/models"
)

// InsertOutboxEvent records an event inside the transactional boundary for guaranteed delivery (Outbox Pattern).
func (r *Repository) InsertOutboxEvent(ctx context.Context, event *models.OutboxRecord) error {
	if r == nil || r.client == nil {
		return nil
	}
	query := `
		INSERT INTO outbox_events (id, workspace_id, event_type, payload, status, retry_count, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		ON CONFLICT (id) DO NOTHING
	`
	now := time.Now().UTC()
	event.CreatedAt = now
	if event.ID == uuid.Nil {
		event.ID = uuid.New()
	}

	runner := func(tx pgx.Tx) error {
		var wsParam interface{} = event.WorkspaceID
		if event.WorkspaceID == uuid.Nil {
			wsParam = nil
		}
		_, err := tx.Exec(ctx, query,
			event.ID, wsParam, event.EventType, event.Payload,
			models.OutboxPending, 0, event.CreatedAt,
		)
		return err
	}

	if event.WorkspaceID == uuid.Nil {
		return r.client.ExecAsSystem(ctx, runner)
	}
	return r.client.ExecWithTenant(ctx, event.WorkspaceID, runner)
}

// IngestWebhookEventTx atomically creates the incoming pull request review record and the outbox event within a single tenant transaction.
func (r *Repository) IngestWebhookEventTx(ctx context.Context, rev *models.PullRequestReview, event *models.OutboxRecord) error {
	if r == nil || r.client == nil {
		return errors.New("repository or database client is nil")
	}
	wsID := uuid.Nil
	if event != nil && event.WorkspaceID != uuid.Nil {
		wsID = event.WorkspaceID
	} else if rev != nil && rev.WorkspaceID != uuid.Nil {
		wsID = rev.WorkspaceID
	}

	runner := func(tx pgx.Tx) error {
		if rev != nil && rev.WorkspaceID != uuid.Nil && rev.RepositoryID != uuid.Nil {
			queryReview := `
				INSERT INTO pull_request_reviews (
					id, workspace_id, repository_id, pull_number, title, head_sha, base_sha, author_username, state, findings_count, created_at
				) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
				ON CONFLICT (id) DO NOTHING
			`
			if rev.ID == uuid.Nil {
				rev.ID = uuid.New()
			}
			if rev.CreatedAt.IsZero() {
				rev.CreatedAt = time.Now().UTC()
			}
			if _, err := tx.Exec(ctx, queryReview,
				rev.ID, rev.WorkspaceID, rev.RepositoryID, rev.PullNumber, rev.Title,
				rev.HeadSHA, rev.BaseSHA, rev.AuthorUsername, rev.State, rev.FindingsCount, rev.CreatedAt,
			); err != nil {
				return fmt.Errorf("failed inserting pull_request_review inside transaction: %w", err)
			}
		}

		if event != nil {
			queryOutbox := `
				INSERT INTO outbox_events (id, workspace_id, event_type, payload, status, retry_count, created_at)
				VALUES ($1, $2, $3, $4, $5, $6, $7)
				ON CONFLICT (id) DO NOTHING
			`
			if event.ID == uuid.Nil {
				event.ID = uuid.New()
			}
			if event.CreatedAt.IsZero() {
				event.CreatedAt = time.Now().UTC()
			}
			var wsParam interface{} = event.WorkspaceID
			if event.WorkspaceID == uuid.Nil {
				wsParam = nil
			}
			if _, err := tx.Exec(ctx, queryOutbox,
				event.ID, wsParam, event.EventType, event.Payload,
				models.OutboxPending, 0, event.CreatedAt,
			); err != nil {
				return fmt.Errorf("failed inserting outbox_event inside transaction: %w", err)
			}
		}
		return nil
	}

	if wsID == uuid.Nil {
		return r.client.ExecAsSystem(ctx, runner)
	}
	return r.client.ExecWithTenant(ctx, wsID, runner)
}

// FetchPendingOutboxEvents retrieves un-dispatched events for the background publisher relay.
func (r *Repository) FetchPendingOutboxEvents(ctx context.Context, limit int) ([]models.OutboxRecord, error) {
	return r.fetchPendingOutboxEventsWhere(ctx, limit, "")
}

// FetchPendingInProcessOutboxEvents claims pending review, sandbox invalidation, SCM lifecycle,
// and notification outbox events so workers can process them in-process when RabbitMQ is offline.
func (r *Repository) FetchPendingInProcessOutboxEvents(ctx context.Context, limit int) ([]models.OutboxRecord, error) {
	return r.fetchPendingOutboxEventsWhere(
		ctx,
		limit,
		` AND (event_type = 'ide.review.requested' OR event_type = 'sandbox.invalidate' OR event_type LIKE 'scm.pull_request.%' OR event_type LIKE 'github.pull_request.%' OR event_type LIKE 'billing.%' OR event_type LIKE 'scm.lifecycle.%' OR event_type LIKE 'notification.%' OR event_type LIKE 'spend_limit.alert.%' OR event_type = 'repo.digest.generated' OR event_type = 'rule.learning.candidate_synthesized')`,
	)
}

// FetchPendingIDEOutboxEvents claims pending ide.review.requested outbox events atomically with SKIP LOCKED.
func (r *Repository) FetchPendingIDEOutboxEvents(ctx context.Context, limit int) ([]models.OutboxRecord, error) {
	return r.fetchPendingOutboxEventsWhere(ctx, limit, ` AND event_type = 'ide.review.requested'`)
}

func (r *Repository) fetchPendingOutboxEventsWhere(ctx context.Context, limit int, extraCondition string) ([]models.OutboxRecord, error) {
	if r == nil || r.client == nil {
		return nil, fmt.Errorf("database unavailable")
	}

	// A PROCESSING row is only reclaimable once its *claim* is older than the
	// timeout. Keying this off created_at instead meant a row that sat in
	// PENDING before being claimed was re-published on the next relay pass.
	query := `
		UPDATE outbox_events
		SET status = 'PROCESSING',
		    visibility_timeout = NOW() + $2::interval
		WHERE id IN (
			SELECT id
			FROM outbox_events
			WHERE status IN ('PENDING', 'PROCESSING')
			  AND (status = 'PENDING'
			   OR (status = 'PROCESSING' AND visibility_timeout < NOW()))` + extraCondition + `
			ORDER BY created_at ASC
			LIMIT $1
			FOR UPDATE SKIP LOCKED
		)
		RETURNING id, workspace_id, event_type, payload, status, retry_count, created_at;
	`
	// reclaimAfter is how long a PROCESSING claim may stand before another
	// relay is allowed to take the row.
	const reclaimAfter = "60 seconds"

	var records []models.OutboxRecord
	err := r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, query, limit, reclaimAfter)
		if err != nil {
			return fmt.Errorf("failed to fetch pending outbox events: %w", err)
		}
		defer rows.Close()

		for rows.Next() {
			var rec models.OutboxRecord
			if err := rows.Scan(
				&rec.ID, &rec.WorkspaceID, &rec.EventType, &rec.Payload,
				&rec.Status, &rec.RetryCount, &rec.CreatedAt,
			); err != nil {
				return fmt.Errorf("error scanning outbox row: %w", err)
			}
			records = append(records, rec)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return records, nil
}

// ExtendOutboxVisibility extends visibility_timeout by leaseDuration for active in-flight PROCESSING
// outbox events so long-running in-process dispatches are not reclaimed prematurely by peer workers.
func (r *Repository) ExtendOutboxVisibility(ctx context.Context, ids []uuid.UUID, leaseDuration time.Duration) error {
	if r == nil || r.client == nil {
		return fmt.Errorf("database unavailable")
	}
	if len(ids) == 0 {
		return nil
	}
	if leaseDuration <= 0 {
		leaseDuration = 60 * time.Second
	}
	query := `
		UPDATE outbox_events
		SET visibility_timeout = GREATEST(COALESCE(visibility_timeout, NOW()), NOW()) + ($2::double precision * interval '1 second')
		WHERE id = ANY($1::uuid[]) AND status = 'PROCESSING'
	`
	return r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, query, uuidsToStrings(ids), leaseDuration.Seconds())
		return err
	})
}

// MarkOutboxEventPublished marks an event as successfully published to the message broker.
func (r *Repository) MarkOutboxEventPublished(ctx context.Context, eventID uuid.UUID) error {
	if r == nil || r.client == nil {
		return fmt.Errorf("database unavailable")
	}
	query := `
		UPDATE outbox_events
		SET status = $1, published_at = $2
		WHERE id = $3
	`
	now := time.Now().UTC()
	return r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, query, models.OutboxPublished, now, eventID)
		return err
	})
}

// MarkOutboxEventFailed marks an event as failed, incrementing retries and resetting to PENDING or FAILED.
func (r *Repository) MarkOutboxEventFailed(ctx context.Context, eventID uuid.UUID, errMsg string) error {
	if r == nil || r.client == nil {
		return fmt.Errorf("database unavailable")
	}
	query := `
		UPDATE outbox_events
		SET status = CASE WHEN retry_count >= 5 THEN 'FAILED' ELSE 'PENDING' END,
		    retry_count = retry_count + 1,
		    last_error = $1
		WHERE id = $2
	`
	return r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, query, errMsg, eventID)
		return err
	})
}

// RetryDeadLetterOutboxEvents resets failed or DLQ outbox events strictly within wsID back to PENDING status.
func (r *Repository) RetryDeadLetterOutboxEvents(ctx context.Context, wsID uuid.UUID, limit int) (int, error) {
	if r == nil || r.client == nil {
		return 0, nil
	}
	if wsID == uuid.Nil {
		return 0, fmt.Errorf("workspace id is required")
	}
	if limit <= 0 {
		limit = 100
	}
	if limit > 500 {
		limit = 500
	}

	var count int
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		var txErr error
		count, txErr = retryDeadLetterOutboxEventsTx(ctx, tx, wsID, limit)
		return txErr
	})
	if err != nil {
		return 0, err
	}
	return count, nil
}

func retryDeadLetterOutboxEventsTx(ctx context.Context, tx pgx.Tx, wsID uuid.UUID, limit int) (int, error) {
	query := `
		UPDATE outbox_events
		SET status = 'PENDING', retry_count = 0, last_error = NULL
		WHERE workspace_id = $1
		  AND id IN (
			SELECT id FROM outbox_events
			WHERE workspace_id = $1
			  AND status IN ('FAILED', 'DEAD_LETTER', 'RETRYING')
			LIMIT $2
		)
	`
	cmdTag, err := tx.Exec(ctx, query, wsID, limit)
	if err != nil {
		return 0, err
	}
	return int(cmdTag.RowsAffected()), nil
}

// GetOutboxMetrics queries delivery stats from outbox_events.
func (r *Repository) GetOutboxMetrics(ctx context.Context, wsID uuid.UUID) (totalDelivered, pending, retrying, dlq int64, lastEventAt *time.Time, err error) {
	if r == nil || r.client == nil {
		return 0, 0, 0, 0, nil, nil
	}

	query := `
		SELECT
			COALESCE(COUNT(*) FILTER (WHERE status = 'PUBLISHED'), 0),
			COALESCE(COUNT(*) FILTER (WHERE status = 'PENDING'), 0),
			COALESCE(COUNT(*) FILTER (WHERE status = 'PENDING' AND retry_count > 0), 0),
			COALESCE(COUNT(*) FILTER (WHERE status = 'FAILED'), 0),
			MAX(created_at)
		FROM outbox_events
		WHERE workspace_id = $1;
	`
	err = r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, query, wsID).Scan(&totalDelivered, &pending, &retrying, &dlq, &lastEventAt)
	})
	return totalDelivered, pending, retrying, dlq, lastEventAt, err
}

// GetOldestPendingOutboxAt returns the creation timestamp of the oldest PENDING outbox event.
func (r *Repository) GetOldestPendingOutboxAt(ctx context.Context, wsID uuid.UUID) (*time.Time, error) {
	if r == nil || r.client == nil {
		return nil, nil
	}
	var oldest *time.Time
	query := `
		SELECT MIN(created_at)
		FROM outbox_events
		WHERE workspace_id = $1 AND status = 'PENDING';
	`
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, query, wsID).Scan(&oldest)
	})
	return oldest, err
}

// ListOutboxEvents returns recent outbox records for a workspace.
func (r *Repository) ListOutboxEvents(ctx context.Context, wsID uuid.UUID, limit int, status string) ([]models.OutboxRecord, error) {
	if r == nil || r.client == nil {
		return []models.OutboxRecord{}, nil
	}
	if limit <= 0 || limit > 200 {
		limit = 50
	}

	query := `
		SELECT id, workspace_id, event_type, payload, status, retry_count, COALESCE(last_error, ''), created_at, published_at
		FROM outbox_events
		WHERE workspace_id = $1 AND ($2 = '' OR status = $2)
		ORDER BY created_at DESC
		LIMIT $3;
	`
	var records []models.OutboxRecord
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, query, wsID, status, limit)
		if err != nil {
			return err
		}
		defer rows.Close()

		for rows.Next() {
			var rec models.OutboxRecord
			var lastErr string
			if err := rows.Scan(
				&rec.ID, &rec.WorkspaceID, &rec.EventType, &rec.Payload,
				&rec.Status, &rec.RetryCount, &lastErr, &rec.CreatedAt, &rec.PublishedAt,
			); err != nil {
				return err
			}
			rec.LastError = lastErr
			records = append(records, rec)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return records, nil
}

// RetrySingleOutboxEvent resets a specific outbox event back to PENDING for redelivery.
func (r *Repository) RetrySingleOutboxEvent(ctx context.Context, wsID, eventID uuid.UUID) (bool, error) {
	if r == nil || r.client == nil {
		return true, nil
	}
	query := `
		UPDATE outbox_events
		SET status = 'PENDING', retry_count = 0, last_error = NULL
		WHERE id = $1 AND workspace_id = $2;
	`
	var updated bool
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		cmdTag, err := tx.Exec(ctx, query, eventID, wsID)
		if err != nil {
			return err
		}
		updated = cmdTag.RowsAffected() > 0
		return nil
	})
	return updated, err
}

// ClaimInboxMessage atomically claims a message in the database for processing with a default 5-minute lease.
func (r *Repository) ClaimInboxMessage(ctx context.Context, messageID, consumerID string) (bool, error) {
	return r.ClaimInboxMessageWithLease(ctx, messageID, consumerID, 5*time.Minute)
}

// ClaimInboxMessageWithLease atomically claims an inbox record for processing with an expiring lease,
// allowing another worker in the same logical consumer group to reclaim expired in-flight rows cleanly.
func (r *Repository) ClaimInboxMessageWithLease(ctx context.Context, messageID, consumerID string, leaseTTL time.Duration) (bool, error) {
	if r == nil || r.client == nil {
		return true, nil
	}
	if leaseTTL <= 0 {
		leaseTTL = 5 * time.Minute
	}

	key := fmt.Sprintf("%s:%s", messageID, consumerID)
	now := time.Now().UTC()
	leaseExpiresAt := now.Add(leaseTTL)

	var claimed bool
	err := r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		query := `
			INSERT INTO inbox_records (id, message_id, consumer_id, status, attempt_count, processed_at, lease_expires_at)
			VALUES ($1, $2, $3, 'PROCESSING', 0, $4, $5)
			ON CONFLICT (id) DO UPDATE
			SET status = 'PROCESSING',
				attempt_count = CASE
					WHEN inbox_records.status = 'PROCESSING' AND inbox_records.lease_expires_at IS NOT NULL AND inbox_records.lease_expires_at <= $4
					THEN inbox_records.attempt_count + 1
					ELSE inbox_records.attempt_count
				END,
				processed_at = $4,
				lease_expires_at = $5
			WHERE inbox_records.status <> 'COMPLETED'
			  AND (inbox_records.status <> 'PROCESSING' OR (inbox_records.lease_expires_at IS NOT NULL AND inbox_records.lease_expires_at <= $4))
			RETURNING TRUE;
		`
		err := tx.QueryRow(ctx, query, key, messageID, consumerID, now, leaseExpiresAt).Scan(&claimed)
		if errors.Is(err, pgx.ErrNoRows) {
			claimed = false
			return nil
		}
		return err
	})

	return claimed, err
}

// ReclaimStaleInboxLeases moves expired PROCESSING inbox_records rows back to RETRYING
// (or FAILED once attempt_count reaches maxAttempts) so dead worker leases remain visible
// and never stay permanently stuck in PROCESSING.
func (r *Repository) ReclaimStaleInboxLeases(ctx context.Context, staleAfter time.Duration, maxAttempts, limit int) (int64, error) {
	if r == nil || r.client == nil {
		return 0, nil
	}
	if staleAfter <= 0 {
		staleAfter = 15 * time.Minute
	}
	if maxAttempts <= 0 {
		maxAttempts = 5
	}
	if limit <= 0 {
		limit = 500
	}
	cutoff := time.Now().UTC().Add(-staleAfter)
	var affected int64
	err := r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		tag, execErr := tx.Exec(ctx, `
			WITH stale AS (
				SELECT id, attempt_count
				FROM public.inbox_records
				WHERE status = 'PROCESSING'
				  AND (
				      (lease_expires_at IS NOT NULL AND lease_expires_at < $1)
				      OR (lease_expires_at IS NULL AND processed_at < ($1::timestamptz - interval '24 hours'))
				  )
				ORDER BY COALESCE(lease_expires_at, processed_at) ASC
				LIMIT $2
			)
			UPDATE public.inbox_records i
			SET status = CASE WHEN s.attempt_count + 1 >= $3 THEN 'FAILED' ELSE 'RETRYING' END,
			    attempt_count = s.attempt_count + 1,
			    lease_expires_at = NULL,
			    last_error = CASE
			        WHEN s.attempt_count + 1 >= $3 THEN 'lease_expired_max_attempts'
			        ELSE 'lease_expired_reclaimed'
			    END,
			    processed_at = NOW()
			FROM stale s
			WHERE i.id = s.id
		`, cutoff, limit, maxAttempts)
		if execErr != nil {
			return execErr
		}
		affected = tag.RowsAffected()
		return nil
	})
	return affected, err
}

// GetInboxAttemptCount retrieves the attempt count for an inbox record.
func (r *Repository) GetInboxAttemptCount(ctx context.Context, messageID, consumerID string) int {
	if r == nil || r.client == nil {
		return 0
	}
	key := fmt.Sprintf("%s:%s", messageID, consumerID)
	var count int
	_ = r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, "SELECT attempt_count FROM inbox_records WHERE id = $1", key).Scan(&count)
	})
	return count
}

// MarkInboxCompleted marks the inbox message as completed.
func (r *Repository) MarkInboxCompleted(ctx context.Context, messageID, consumerID string) error {
	if r == nil || r.client == nil {
		return nil
	}
	key := fmt.Sprintf("%s:%s", messageID, consumerID)
	return r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, "UPDATE inbox_records SET status = 'COMPLETED', lease_expires_at = NULL, processed_at = NOW() WHERE id = $1", key)
		return err
	})
}

// MarkInboxFailed marks the inbox message as failed.
func (r *Repository) MarkInboxFailed(ctx context.Context, messageID, consumerID string, failErr error) error {
	if r == nil || r.client == nil {
		return nil
	}
	key := fmt.Sprintf("%s:%s", messageID, consumerID)
	errMsg := ""
	if failErr != nil {
		errMsg = failErr.Error()
	}
	return r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, "UPDATE inbox_records SET status = 'FAILED', lease_expires_at = NULL, last_error = $2, processed_at = NOW() WHERE id = $1", key, errMsg)
		return err
	})
}

// ReleaseInboxMessage resets the status so the message can be reclaimed.
func (r *Repository) ReleaseInboxMessage(ctx context.Context, messageID, consumerID string, attemptCount int) error {
	return r.ReleaseInboxMessageWithError(ctx, messageID, consumerID, attemptCount, "")
}

// ReleaseInboxMessageWithError resets the status for retry and records a truncated last_error.
func (r *Repository) ReleaseInboxMessageWithError(ctx context.Context, messageID, consumerID string, attemptCount int, errMsg string) error {
	if r == nil || r.client == nil {
		return nil
	}
	if len(errMsg) > 1024 {
		errMsg = errMsg[:1024]
	}
	key := fmt.Sprintf("%s:%s", messageID, consumerID)
	return r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, "UPDATE inbox_records SET status = 'RETRYING', lease_expires_at = NULL, attempt_count = $2, last_error = $3, processed_at = NOW() WHERE id = $1", key, attemptCount, errMsg)
		return err
	})
}

// RecordConsumerDeadLetter durably persists exhausted worker tasks for operator audit and replay.
func (r *Repository) RecordConsumerDeadLetter(
	ctx context.Context,
	taskID uuid.UUID,
	workspaceID uuid.UUID,
	consumerGroupID string,
	queueName string,
	provider string,
	repoNamespace string,
	prNumber int,
	attemptCount int,
	errMsg string,
	payloadJSON []byte,
) error {
	if r == nil || r.client == nil {
		return nil
	}
	if len(payloadJSON) == 0 {
		payloadJSON = []byte("{}")
	}
	return r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO public.consumer_dead_letters (
				task_id, workspace_id, consumer_group_id, queue_name, provider,
				repo_namespace, pull_request_number, attempt_count, error_message, payload
			) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10::jsonb)
			ON CONFLICT (task_id, consumer_group_id) DO UPDATE
			SET attempt_count = EXCLUDED.attempt_count,
				error_message = EXCLUDED.error_message,
				payload = EXCLUDED.payload,
				dead_lettered_at = now()
		`, taskID, workspaceID, consumerGroupID, queueName, provider, repoNamespace, prNumber, attemptCount, errMsg, string(payloadJSON))
		return err
	})
}
