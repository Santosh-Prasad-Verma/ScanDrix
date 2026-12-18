package database

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/scandrix/backend/pkg/crypto"
	"github.com/scandrix/backend/pkg/models"
)

func deriveWorkspaceWebhookKey(wsID uuid.UUID) ([]byte, error) {
	if wsID == uuid.Nil {
		return nil, errors.New("workspace id is required for webhook secret encryption")
	}
	masterKey, err := resolveMasterIntegrationKey(true)
	if err != nil {
		return nil, err
	}
	mac := hmac.New(sha256.New, masterKey[:])
	mac.Write([]byte("scandrix_outbound_webhook_kdf_v1:" + wsID.String()))
	return mac.Sum(nil), nil
}

func generateOutboundWebhookSecret() (plain string, prefix string, err error) {
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", "", fmt.Errorf("failed generating random webhook secret: %w", err)
	}
	hexPart := hex.EncodeToString(raw[:])
	plain = "whsec_" + hexPart
	prefix = "whsec_" + hexPart[:6] + "..."
	return plain, prefix, nil
}

func encryptOutboundWebhookSecret(wsID uuid.UUID, plainSecret string) (string, error) {
	key, err := deriveWorkspaceWebhookKey(wsID)
	if err != nil {
		return "", err
	}
	return crypto.EncryptStringAESGCM(key, plainSecret)
}

func decryptOutboundWebhookSecret(wsID uuid.UUID, cipherText string) (string, error) {
	if strings.TrimSpace(cipherText) == "" {
		return "", nil
	}
	key, err := deriveWorkspaceWebhookKey(wsID)
	if err != nil {
		return "", err
	}
	return crypto.DecryptStringAESGCM(key, cipherText)
}

// ListOutboundWebhookSubscriptions returns masked outbound webhook subscriptions for a workspace.
func (r *Repository) ListOutboundWebhookSubscriptions(ctx context.Context, wsID uuid.UUID) ([]models.OutboundWebhookSubscription, error) {
	if r == nil || r.client == nil {
		return nil, errors.New("database repository not initialized")
	}
	if wsID == uuid.Nil {
		return nil, errors.New("workspace id is required")
	}

	const query = `
		SELECT id, workspace_id, name, url, description, events, secret_prefix,
		       enabled, failure_count, last_delivery_at, last_status_code,
		       created_by, created_at, updated_at
		FROM outbound_webhook_subscriptions
		WHERE workspace_id = $1
		ORDER BY created_at DESC;
	`
	out := make([]models.OutboundWebhookSubscription, 0)
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		rows, qErr := tx.Query(ctx, query, wsID)
		if qErr != nil {
			return qErr
		}
		defer rows.Close()
		for rows.Next() {
			var s models.OutboundWebhookSubscription
			if scanErr := rows.Scan(
				&s.ID, &s.WorkspaceID, &s.Name, &s.URL, &s.Description,
				&s.Events, &s.SecretPrefix, &s.Enabled, &s.FailureCount,
				&s.LastDeliveryAt, &s.LastStatusCode, &s.CreatedBy, &s.CreatedAt, &s.UpdatedAt,
			); scanErr != nil {
				return scanErr
			}
			s.HasSecret = s.SecretPrefix != ""
			out = append(out, s)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// GetOutboundWebhookSubscription returns a single masked subscription within wsID.
func (r *Repository) GetOutboundWebhookSubscription(ctx context.Context, wsID, subID uuid.UUID) (*models.OutboundWebhookSubscription, error) {
	if r == nil || r.client == nil {
		return nil, errors.New("database repository not initialized")
	}
	if wsID == uuid.Nil || subID == uuid.Nil {
		return nil, errors.New("workspace and subscription ids are required")
	}

	const query = `
		SELECT id, workspace_id, name, url, description, events, secret_prefix,
		       enabled, failure_count, last_delivery_at, last_status_code,
		       created_by, created_at, updated_at
		FROM outbound_webhook_subscriptions
		WHERE workspace_id = $1 AND id = $2;
	`
	var s models.OutboundWebhookSubscription
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, query, wsID, subID).Scan(
			&s.ID, &s.WorkspaceID, &s.Name, &s.URL, &s.Description,
			&s.Events, &s.SecretPrefix, &s.Enabled, &s.FailureCount,
			&s.LastDeliveryAt, &s.LastStatusCode, &s.CreatedBy, &s.CreatedAt, &s.UpdatedAt,
		)
	})
	if err != nil {
		return nil, err
	}
	s.HasSecret = s.SecretPrefix != ""
	return &s, nil
}

// CreateOutboundWebhookSubscription inserts a new subscription with an encrypted CSPRNG signing secret
// and returns the masked subscription alongside the one-time plaintext signing secret.
func (r *Repository) CreateOutboundWebhookSubscription(
	ctx context.Context,
	wsID uuid.UUID,
	createdBy *uuid.UUID,
	name, targetURL, description string,
	events []string,
) (*models.OutboundWebhookSubscription, string, error) {
	if r == nil || r.client == nil {
		return nil, "", errors.New("database repository not initialized")
	}
	if wsID == uuid.Nil {
		return nil, "", errors.New("workspace id is required")
	}

	plainSecret, prefix, err := generateOutboundWebhookSecret()
	if err != nil {
		return nil, "", err
	}
	encSecret, err := encryptOutboundWebhookSecret(wsID, plainSecret)
	if err != nil {
		return nil, "", fmt.Errorf("encrypt webhook secret: %w", err)
	}

	const query = `
		INSERT INTO outbound_webhook_subscriptions (
			workspace_id, name, url, description, events, secret_encrypted, secret_prefix, enabled, created_by
		)
		VALUES ($1, $2, $3, $4, $5, $6, $7, true, $8)
		RETURNING id, workspace_id, name, url, description, events, secret_prefix,
		          enabled, failure_count, last_delivery_at, last_status_code,
		          created_by, created_at, updated_at;
	`
	var s models.OutboundWebhookSubscription
	err = r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, query, wsID, name, targetURL, description, events, encSecret, prefix, createdBy).Scan(
			&s.ID, &s.WorkspaceID, &s.Name, &s.URL, &s.Description,
			&s.Events, &s.SecretPrefix, &s.Enabled, &s.FailureCount,
			&s.LastDeliveryAt, &s.LastStatusCode, &s.CreatedBy, &s.CreatedAt, &s.UpdatedAt,
		)
	})
	if err != nil {
		return nil, "", err
	}
	s.HasSecret = true
	return &s, plainSecret, nil
}

// UpdateOutboundWebhookSubscription mutates non-secret subscription fields inside wsID.
func (r *Repository) UpdateOutboundWebhookSubscription(
	ctx context.Context,
	wsID, subID uuid.UUID,
	name, targetURL, description *string,
	events []string,
	enabled *bool,
) (*models.OutboundWebhookSubscription, error) {
	if r == nil || r.client == nil {
		return nil, errors.New("database repository not initialized")
	}
	if wsID == uuid.Nil || subID == uuid.Nil {
		return nil, errors.New("workspace and subscription ids are required")
	}

	var eventsArg any
	if events != nil {
		eventsArg = events
	}
	const query = `
		UPDATE outbound_webhook_subscriptions
		SET name        = COALESCE($3, name),
		    url         = COALESCE($4, url),
		    description = COALESCE($5, description),
		    events      = COALESCE($6::text[], events),
		    enabled     = COALESCE($7, enabled),
		    updated_at  = NOW()
		WHERE workspace_id = $1 AND id = $2
		RETURNING id, workspace_id, name, url, description, events, secret_prefix,
		          enabled, failure_count, last_delivery_at, last_status_code,
		          created_by, created_at, updated_at;
	`
	var s models.OutboundWebhookSubscription
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, query, wsID, subID, name, targetURL, description, eventsArg, enabled).Scan(
			&s.ID, &s.WorkspaceID, &s.Name, &s.URL, &s.Description,
			&s.Events, &s.SecretPrefix, &s.Enabled, &s.FailureCount,
			&s.LastDeliveryAt, &s.LastStatusCode, &s.CreatedBy, &s.CreatedAt, &s.UpdatedAt,
		)
	})
	if err != nil {
		return nil, err
	}
	s.HasSecret = s.SecretPrefix != ""
	return &s, nil
}

// DeleteOutboundWebhookSubscription deletes a subscription and cascades its delivery logs inside wsID.
func (r *Repository) DeleteOutboundWebhookSubscription(ctx context.Context, wsID, subID uuid.UUID) error {
	if r == nil || r.client == nil {
		return errors.New("database repository not initialized")
	}
	if wsID == uuid.Nil || subID == uuid.Nil {
		return errors.New("workspace and subscription ids are required")
	}

	const query = `DELETE FROM outbound_webhook_subscriptions WHERE workspace_id = $1 AND id = $2;`
	return r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		tag, execErr := tx.Exec(ctx, query, wsID, subID)
		if execErr != nil {
			return execErr
		}
		if tag.RowsAffected() == 0 {
			return pgx.ErrNoRows
		}
		return nil
	})
}

// RotateOutboundWebhookSecret generates a new CSPRNG signing secret, stores it encrypted at rest,
// and returns the masked subscription alongside the new one-time plaintext secret.
func (r *Repository) RotateOutboundWebhookSecret(ctx context.Context, wsID, subID uuid.UUID) (*models.OutboundWebhookSubscription, string, error) {
	if r == nil || r.client == nil {
		return nil, "", errors.New("database repository not initialized")
	}
	if wsID == uuid.Nil || subID == uuid.Nil {
		return nil, "", errors.New("workspace and subscription ids are required")
	}

	plainSecret, prefix, err := generateOutboundWebhookSecret()
	if err != nil {
		return nil, "", err
	}
	encSecret, err := encryptOutboundWebhookSecret(wsID, plainSecret)
	if err != nil {
		return nil, "", fmt.Errorf("encrypt rotated webhook secret: %w", err)
	}

	const query = `
		UPDATE outbound_webhook_subscriptions
		SET secret_encrypted = $3,
		    secret_prefix    = $4,
		    updated_at       = NOW()
		WHERE workspace_id = $1 AND id = $2
		RETURNING id, workspace_id, name, url, description, events, secret_prefix,
		          enabled, failure_count, last_delivery_at, last_status_code,
		          created_by, created_at, updated_at;
	`
	var s models.OutboundWebhookSubscription
	err = r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, query, wsID, subID, encSecret, prefix).Scan(
			&s.ID, &s.WorkspaceID, &s.Name, &s.URL, &s.Description,
			&s.Events, &s.SecretPrefix, &s.Enabled, &s.FailureCount,
			&s.LastDeliveryAt, &s.LastStatusCode, &s.CreatedBy, &s.CreatedAt, &s.UpdatedAt,
		)
	})
	if err != nil {
		return nil, "", err
	}
	s.HasSecret = true
	return &s, plainSecret, nil
}

// GetOutboundWebhookTarget loads and decrypts a single subscription target strictly for backend delivery.
func (r *Repository) GetOutboundWebhookTarget(ctx context.Context, wsID, subID uuid.UUID) (*models.OutboundWebhookTarget, error) {
	if r == nil || r.client == nil {
		return nil, errors.New("database repository not initialized")
	}
	const query = `
		SELECT id, workspace_id, name, url, description, events, secret_prefix, secret_encrypted,
		       enabled, failure_count, last_delivery_at, last_status_code,
		       created_by, created_at, updated_at
		FROM outbound_webhook_subscriptions
		WHERE workspace_id = $1 AND id = $2;
	`
	var s models.OutboundWebhookSubscription
	var encSecret string
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, query, wsID, subID).Scan(
			&s.ID, &s.WorkspaceID, &s.Name, &s.URL, &s.Description,
			&s.Events, &s.SecretPrefix, &encSecret, &s.Enabled, &s.FailureCount,
			&s.LastDeliveryAt, &s.LastStatusCode, &s.CreatedBy, &s.CreatedAt, &s.UpdatedAt,
		)
	})
	if err != nil {
		return nil, err
	}
	plainSecret, err := decryptOutboundWebhookSecret(wsID, encSecret)
	if err != nil {
		return nil, fmt.Errorf("decrypt webhook secret: %w", err)
	}
	s.HasSecret = s.SecretPrefix != ""
	return &models.OutboundWebhookTarget{Subscription: s, SigningSecret: plainSecret}, nil
}

// ListMatchingEnabledWebhookTargets loads enabled subscriptions matching eventType (or "*")
// with decrypted signing secrets strictly for backend dispatch.
func (r *Repository) ListMatchingEnabledWebhookTargets(ctx context.Context, wsID uuid.UUID, eventType string) ([]models.OutboundWebhookTarget, error) {
	if r == nil || r.client == nil || wsID == uuid.Nil {
		return nil, nil
	}
	const query = `
		SELECT id, workspace_id, name, url, description, events, secret_prefix, secret_encrypted,
		       enabled, failure_count, last_delivery_at, last_status_code,
		       created_by, created_at, updated_at
		FROM outbound_webhook_subscriptions
		WHERE workspace_id = $1
		  AND enabled = true
		  AND ('*' = ANY(events) OR $2 = ANY(events))
		ORDER BY created_at ASC;
	`
	targets := make([]models.OutboundWebhookTarget, 0)
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		rows, qErr := tx.Query(ctx, query, wsID, strings.TrimSpace(eventType))
		if qErr != nil {
			return qErr
		}
		defer rows.Close()
		for rows.Next() {
			var s models.OutboundWebhookSubscription
			var encSecret string
			if scanErr := rows.Scan(
				&s.ID, &s.WorkspaceID, &s.Name, &s.URL, &s.Description,
				&s.Events, &s.SecretPrefix, &encSecret, &s.Enabled, &s.FailureCount,
				&s.LastDeliveryAt, &s.LastStatusCode, &s.CreatedBy, &s.CreatedAt, &s.UpdatedAt,
			); scanErr != nil {
				return scanErr
			}
			plain, decErr := decryptOutboundWebhookSecret(wsID, encSecret)
			if decErr != nil {
				return decErr
			}
			s.HasSecret = s.SecretPrefix != ""
			targets = append(targets, models.OutboundWebhookTarget{Subscription: s, SigningSecret: plain})
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return targets, nil
}

// RecordOutboundWebhookDelivery persists an outbound delivery record and updates subscription
// failure/last-delivery telemetry atomically under tenant RLS.
func (r *Repository) RecordOutboundWebhookDelivery(ctx context.Context, rec *models.OutboundWebhookDelivery) error {
	if r == nil || r.client == nil || rec == nil {
		return errors.New("invalid repository or delivery record")
	}
	if rec.WorkspaceID == uuid.Nil || rec.SubscriptionID == uuid.Nil {
		return errors.New("workspaceId and subscriptionId are required")
	}

	const insertQuery = `
		INSERT INTO outbound_webhook_deliveries (
			workspace_id, subscription_id, event_type, delivery_id, status, http_status, error_message, duration_ms, attempt_count
		)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
		RETURNING id, created_at;
	`
	const updateSubQuery = `
		UPDATE outbound_webhook_subscriptions
		SET last_delivery_at = NOW(),
		    last_status_code = $3,
		    failure_count    = CASE WHEN $4 = 'delivered' THEN 0 ELSE failure_count + 1 END,
		    updated_at       = NOW()
		WHERE workspace_id = $1 AND id = $2;
	`
	attempts := rec.AttemptCount
	if attempts <= 0 {
		attempts = 1
	}

	return r.client.ExecWithTenant(ctx, rec.WorkspaceID, func(tx pgx.Tx) error {
		if err := tx.QueryRow(
			ctx,
			insertQuery,
			rec.WorkspaceID,
			rec.SubscriptionID,
			rec.EventType,
			rec.DeliveryID,
			rec.Status,
			rec.HTTPStatus,
			rec.ErrorMessage,
			rec.DurationMs,
			attempts,
		).Scan(&rec.ID, &rec.CreatedAt); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, updateSubQuery, rec.WorkspaceID, rec.SubscriptionID, rec.HTTPStatus, rec.Status)
		return err
	})
}

// ListOutboundWebhookDeliveries lists recent delivery attempts for subID scoped to wsID.
func (r *Repository) ListOutboundWebhookDeliveries(ctx context.Context, wsID, subID uuid.UUID, limit, offset int) ([]models.OutboundWebhookDelivery, int, error) {
	if r == nil || r.client == nil {
		return nil, 0, errors.New("database repository not initialized")
	}
	if wsID == uuid.Nil || subID == uuid.Nil {
		return nil, 0, errors.New("workspace and subscription ids are required")
	}
	if limit <= 0 || limit > 100 {
		limit = 25
	}
	if offset < 0 {
		offset = 0
	}

	const countQuery = `
		SELECT COUNT(*)
		FROM outbound_webhook_deliveries
		WHERE workspace_id = $1 AND subscription_id = $2;
	`
	const query = `
		SELECT id, workspace_id, subscription_id, event_type, delivery_id, status,
		       http_status, error_message, duration_ms, attempt_count, created_at
		FROM outbound_webhook_deliveries
		WHERE workspace_id = $1 AND subscription_id = $2
		ORDER BY created_at DESC
		LIMIT $3 OFFSET $4;
	`
	var total int
	items := make([]models.OutboundWebhookDelivery, 0)
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		if cErr := tx.QueryRow(ctx, countQuery, wsID, subID).Scan(&total); cErr != nil {
			return cErr
		}
		rows, qErr := tx.Query(ctx, query, wsID, subID, limit, offset)
		if qErr != nil {
			return qErr
		}
		defer rows.Close()
		for rows.Next() {
			var d models.OutboundWebhookDelivery
			if sErr := rows.Scan(
				&d.ID, &d.WorkspaceID, &d.SubscriptionID, &d.EventType,
				&d.DeliveryID, &d.Status, &d.HTTPStatus, &d.ErrorMessage,
				&d.DurationMs, &d.AttemptCount, &d.CreatedAt,
			); sErr != nil {
				return sErr
			}
			items = append(items, d)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, 0, err
	}
	return items, total, nil
}
