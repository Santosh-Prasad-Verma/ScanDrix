package repositories

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/notifications/domain/contracts"
	"github.com/scandrix/backend/internal/notifications/domain/entities"
	"github.com/scandrix/backend/internal/notifications/domain/enums"
)

var errNotificationClientUnavailable = errors.New("notification repository database client unavailable")

// PostgresNotificationDeliveryRepository stores and queries delivery audits in PostgreSQL.
type PostgresNotificationDeliveryRepository struct {
	client *database.Client
}

// NewPostgresNotificationDeliveryRepository creates a delivery repository backed by a tenant-aware database Client.
func NewPostgresNotificationDeliveryRepository(client *database.Client) *PostgresNotificationDeliveryRepository {
	return &PostgresNotificationDeliveryRepository{client: client}
}

// NewPostgresNotificationDeliveryRepositoryFromPool creates a delivery repository backed by a pgxpool.Pool wrapped with database.Client.
func NewPostgresNotificationDeliveryRepositoryFromPool(pool *pgxpool.Pool) *PostgresNotificationDeliveryRepository {
	if pool == nil {
		return &PostgresNotificationDeliveryRepository{}
	}
	return &PostgresNotificationDeliveryRepository{client: database.NewClientWithPool(pool)}
}

// Create inserts a new notification delivery row within tenant RLS context.
func (r *PostgresNotificationDeliveryRepository) Create(ctx context.Context, del *entities.NotificationDelivery) error {
	if r == nil || r.client == nil {
		return errNotificationClientUnavailable
	}
	if del == nil || del.OrganizationID == uuid.Nil {
		return errors.New("notification delivery organizationId is required")
	}
	if del.UUID == uuid.Nil {
		del.UUID = uuid.New()
	}
	now := time.Now().UTC()
	if del.CreatedAt.IsZero() {
		del.CreatedAt = now
	}
	if del.UpdatedAt.IsZero() {
		del.UpdatedAt = now
	}

	query := `
		INSERT INTO notification_deliveries (
			uuid, organization_id, recipient_user_id, event, criticality, channel,
			title, body, cta_url, category, recipient_email, recipient_role,
			delivery_status, metadata, correlation_id, last_error, delivered_at,
			attempts, next_attempt_at, locked_at, locked_by, created_at, updated_at
		) VALUES (
			$1, $2, $3, $4, $5, $6,
			$7, $8, $9, $10, $11, $12,
			$13, $14, $15, $16, $17,
			$18, $19, $20, $21, $22, $23
		)
	`
	metaBytes, err := json.Marshal(del.Metadata)
	if err != nil || len(metaBytes) == 0 {
		metaBytes = []byte("{}")
	}

	return r.client.ExecWithTenant(ctx, del.OrganizationID, func(tx pgx.Tx) error {
		_, execErr := tx.Exec(ctx, query,
			del.UUID, del.OrganizationID, del.RecipientUserID, del.Event, del.Criticality, del.Channel,
			del.Title, del.Body, del.CtaURL, del.Category, del.RecipientEmail, del.RecipientRole,
			del.DeliveryStatus, metaBytes, del.CorrelationID, del.LastError, del.DeliveredAt,
			del.Attempts, del.NextAttemptAt, del.LockedAt, del.LockedBy, del.CreatedAt, del.UpdatedAt,
		)
		return execErr
	})
}

// UpdateStatus updates delivery_status, delivered_at, and error fields from a background worker context.
func (r *PostgresNotificationDeliveryRepository) UpdateStatus(
	ctx context.Context,
	deliveryID uuid.UUID,
	status enums.DeliveryStatus,
	errorMsg *string,
) error {
	if r == nil || r.client == nil {
		return errNotificationClientUnavailable
	}
	now := time.Now().UTC()
	var deliveredAt *time.Time
	if status == enums.StatusDelivered {
		deliveredAt = &now
	}

	query := `
		UPDATE notification_deliveries
		SET delivery_status = $1, delivered_at = $2, last_error = $3, locked_by = NULL, locked_at = NULL, updated_at = $4
		WHERE uuid = $5
	`
	return r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, query, status, deliveredAt, errorMsg, now, deliveryID)
		return err
	})
}

// ScheduleRetry increments attempts and sets next_attempt_at while clearing locks from the retry worker.
func (r *PostgresNotificationDeliveryRepository) ScheduleRetry(
	ctx context.Context,
	deliveryID uuid.UUID,
	nextAttemptAt time.Time,
	errorMsg string,
) error {
	if r == nil || r.client == nil {
		return errNotificationClientUnavailable
	}
	now := time.Now().UTC()
	query := `
		UPDATE notification_deliveries
		SET attempts = attempts + 1, next_attempt_at = $1, last_error = $2, locked_by = NULL, locked_at = NULL, updated_at = $3
		WHERE uuid = $4
	`
	return r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, query, nextAttemptAt, errorMsg, now, deliveryID)
		return err
	})
}

// ClaimRetryBatch atomically locks a batch of ready retry rows using SELECT ... FOR UPDATE SKIP LOCKED.
func (r *PostgresNotificationDeliveryRepository) ClaimRetryBatch(
	ctx context.Context,
	limit int,
	lockedBy string,
) ([]*entities.NotificationDelivery, error) {
	if r == nil || r.client == nil {
		return nil, errNotificationClientUnavailable
	}
	if limit <= 0 {
		limit = 50
	}
	now := time.Now().UTC()
	staleLockCutoff := now.Add(-2 * time.Minute)
	selectQuery := `
		SELECT uuid, organization_id, recipient_user_id, event, criticality, channel,
		       title, body, cta_url, category, recipient_email, recipient_role,
		       delivery_status, metadata, correlation_id, last_error, delivered_at,
		       attempts, next_attempt_at, locked_at, locked_by, created_at, updated_at
		FROM notification_deliveries
		WHERE delivery_status = 'pending'
		  AND attempts > 0
		  AND next_attempt_at <= $1
		  AND (locked_at IS NULL OR locked_at < $2)
		ORDER BY next_attempt_at ASC
		LIMIT $3
		FOR UPDATE SKIP LOCKED
	`

	var results []*entities.NotificationDelivery
	err := r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		rows, qErr := tx.Query(ctx, selectQuery, now, staleLockCutoff, limit)
		if qErr != nil {
			return qErr
		}
		var claimedIDs []uuid.UUID
		var scanErr error
		results, claimedIDs, scanErr = scanDeliveryRows(rows)
		rows.Close()
		if scanErr != nil {
			return scanErr
		}

		if len(claimedIDs) > 0 {
			updateQuery := `
				UPDATE notification_deliveries
				SET locked_by = $1, locked_at = $2, updated_at = $2
				WHERE uuid = ANY($3)
			`
			if _, uErr := tx.Exec(ctx, updateQuery, lockedBy, now, claimedIDs); uErr != nil {
				return uErr
			}
			for _, item := range results {
				lockCopy := lockedBy
				atCopy := now
				item.LockedBy = &lockCopy
				item.LockedAt = &atCopy
				item.UpdatedAt = now
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return results, nil
}

// FindByCorrelationID retrieves delivery logs by correlation ID across workspaces via system scope.
func (r *PostgresNotificationDeliveryRepository) FindByCorrelationID(ctx context.Context, correlationID string) ([]*entities.NotificationDelivery, error) {
	if r == nil || r.client == nil {
		return nil, errNotificationClientUnavailable
	}
	query := `
		SELECT uuid, organization_id, recipient_user_id, event, criticality, channel,
		       title, body, cta_url, category, recipient_email, recipient_role,
		       delivery_status, metadata, correlation_id, last_error, delivered_at,
		       attempts, next_attempt_at, locked_at, locked_by, created_at, updated_at
		FROM notification_deliveries
		WHERE correlation_id = $1
		ORDER BY created_at ASC
	`
	var results []*entities.NotificationDelivery
	err := r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		var scanErr error
		results, scanErr = scanDeliveriesTx(ctx, tx, query, correlationID)
		return scanErr
	})
	return results, err
}

// FindByID retrieves a single delivery log by ID via system scope.
func (r *PostgresNotificationDeliveryRepository) FindByID(ctx context.Context, id uuid.UUID) (*entities.NotificationDelivery, error) {
	if r == nil || r.client == nil {
		return nil, errNotificationClientUnavailable
	}
	query := `
		SELECT uuid, organization_id, recipient_user_id, event, criticality, channel,
		       title, body, cta_url, category, recipient_email, recipient_role,
		       delivery_status, metadata, correlation_id, last_error, delivered_at,
		       attempts, next_attempt_at, locked_at, locked_by, created_at, updated_at
		FROM notification_deliveries
		WHERE uuid = $1
	`
	var deliveries []*entities.NotificationDelivery
	err := r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		var scanErr error
		deliveries, scanErr = scanDeliveriesTx(ctx, tx, query, id)
		return scanErr
	})
	if err != nil {
		return nil, err
	}
	if len(deliveries) == 0 {
		return nil, nil
	}
	return deliveries[0], nil
}

// FindByOrganization returns paginated deliveries for an organization within tenant RLS scope.
func (r *PostgresNotificationDeliveryRepository) FindByOrganization(
	ctx context.Context,
	orgID uuid.UUID,
	limit, offset int,
) ([]*entities.NotificationDelivery, int, error) {
	if r == nil || r.client == nil {
		return nil, 0, errNotificationClientUnavailable
	}
	if orgID == uuid.Nil {
		return []*entities.NotificationDelivery{}, 0, nil
	}
	countQuery := `SELECT COUNT(*) FROM notification_deliveries WHERE organization_id = $1`
	query := `
		SELECT uuid, organization_id, recipient_user_id, event, criticality, channel,
		       title, body, cta_url, category, recipient_email, recipient_role,
		       delivery_status, metadata, correlation_id, last_error, delivered_at,
		       attempts, next_attempt_at, locked_at, locked_by, created_at, updated_at
		FROM notification_deliveries
		WHERE organization_id = $1
		ORDER BY created_at DESC
		LIMIT $2 OFFSET $3
	`

	var total int
	var deliveries []*entities.NotificationDelivery
	err := r.client.ExecWithTenant(ctx, orgID, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, countQuery, orgID).Scan(&total); err != nil {
			return err
		}
		var scanErr error
		deliveries, scanErr = scanDeliveriesTx(ctx, tx, query, orgID, limit, offset)
		return scanErr
	})
	if err != nil {
		return nil, 0, err
	}
	return deliveries, total, nil
}

func scanDeliveryRows(rows pgx.Rows) ([]*entities.NotificationDelivery, []uuid.UUID, error) {
	var results []*entities.NotificationDelivery
	var ids []uuid.UUID
	for rows.Next() {
		del := &entities.NotificationDelivery{}
		var metaBytes []byte
		err := rows.Scan(
			&del.UUID, &del.OrganizationID, &del.RecipientUserID, &del.Event, &del.Criticality, &del.Channel,
			&del.Title, &del.Body, &del.CtaURL, &del.Category, &del.RecipientEmail, &del.RecipientRole,
			&del.DeliveryStatus, &metaBytes, &del.CorrelationID, &del.LastError, &del.DeliveredAt,
			&del.Attempts, &del.NextAttemptAt, &del.LockedAt, &del.LockedBy, &del.CreatedAt, &del.UpdatedAt,
		)
		if err != nil {
			return nil, nil, err
		}
		if len(metaBytes) > 0 {
			_ = json.Unmarshal(metaBytes, &del.Metadata)
		}
		if del.Metadata == nil {
			del.Metadata = make(map[string]interface{})
		}
		results = append(results, del)
		ids = append(ids, del.UUID)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	return results, ids, nil
}

func scanDeliveriesTx(ctx context.Context, tx pgx.Tx, sql string, args ...interface{}) ([]*entities.NotificationDelivery, error) {
	rows, err := tx.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	results, _, scanErr := scanDeliveryRows(rows)
	return results, scanErr
}

// PostgresRoutingRuleRepository implements routing matrix persistence.
type PostgresRoutingRuleRepository struct {
	client *database.Client
}

// NewPostgresRoutingRuleRepository creates a routing rule repository backed by a tenant-aware database Client.
func NewPostgresRoutingRuleRepository(client *database.Client) *PostgresRoutingRuleRepository {
	return &PostgresRoutingRuleRepository{client: client}
}

// NewPostgresRoutingRuleRepositoryFromPool creates a routing rule repository from a pgxpool.Pool.
func NewPostgresRoutingRuleRepositoryFromPool(pool *pgxpool.Pool) *PostgresRoutingRuleRepository {
	if pool == nil {
		return &PostgresRoutingRuleRepository{}
	}
	return &PostgresRoutingRuleRepository{client: database.NewClientWithPool(pool)}
}

// FindByOrganization returns all customized routing rules for an organization.
func (r *PostgresRoutingRuleRepository) FindByOrganization(ctx context.Context, orgID uuid.UUID) ([]*entities.RoutingRule, error) {
	if r == nil || r.client == nil {
		return nil, errNotificationClientUnavailable
	}
	if orgID == uuid.Nil {
		return []*entities.RoutingRule{}, nil
	}
	query := `
		SELECT uuid, organization_id, event, category, role, channels, created_at, updated_at
		FROM notification_routing_rules
		WHERE organization_id = $1
	`
	var rules []*entities.RoutingRule
	err := r.client.ExecWithTenant(ctx, orgID, func(tx pgx.Tx) error {
		rows, qErr := tx.Query(ctx, query, orgID)
		if qErr != nil {
			return qErr
		}
		defer rows.Close()

		for rows.Next() {
			rule := &entities.RoutingRule{}
			var channelsBytes []byte
			if err := rows.Scan(&rule.UUID, &rule.OrganizationID, &rule.Event, &rule.Category, &rule.Role, &channelsBytes, &rule.CreatedAt, &rule.UpdatedAt); err != nil {
				return err
			}
			if len(channelsBytes) > 0 {
				_ = json.Unmarshal(channelsBytes, &rule.Channels)
			}
			rules = append(rules, rule)
		}
		return rows.Err()
	})
	return rules, err
}

// Resolve returns the rule matching (org, event, role) or falls back to (org, event, '*').
func (r *PostgresRoutingRuleRepository) Resolve(ctx context.Context, orgID uuid.UUID, event string, role string) (*entities.RoutingRule, error) {
	if r == nil || r.client == nil {
		return nil, errNotificationClientUnavailable
	}
	if orgID == uuid.Nil {
		return nil, nil
	}
	query := `
		SELECT uuid, organization_id, event, category, role, channels, created_at, updated_at
		FROM notification_routing_rules
		WHERE organization_id = $1 AND event = $2 AND role IN ($3, '*')
		ORDER BY CASE WHEN role = $3 THEN 0 ELSE 1 END
		LIMIT 1
	`
	var rule *entities.RoutingRule
	err := r.client.ExecWithTenant(ctx, orgID, func(tx pgx.Tx) error {
		candidate := &entities.RoutingRule{}
		var channelsBytes []byte
		err := tx.QueryRow(ctx, query, orgID, event, role).Scan(
			&candidate.UUID, &candidate.OrganizationID, &candidate.Event, &candidate.Category, &candidate.Role, &channelsBytes, &candidate.CreatedAt, &candidate.UpdatedAt,
		)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			return err
		}
		if len(channelsBytes) > 0 {
			_ = json.Unmarshal(channelsBytes, &candidate.Channels)
		}
		rule = candidate
		return nil
	})
	if err != nil {
		return nil, err
	}
	return rule, nil
}

// Upsert inserts or updates a single routing rule row within tenant RLS context.
func (r *PostgresRoutingRuleRepository) Upsert(ctx context.Context, rule *entities.RoutingRule) error {
	if r == nil || r.client == nil {
		return errNotificationClientUnavailable
	}
	if rule == nil || rule.OrganizationID == uuid.Nil {
		return errors.New("routing rule organizationId is required")
	}
	query := `
		INSERT INTO notification_routing_rules (uuid, organization_id, event, category, role, channels, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		ON CONFLICT (organization_id, event, role)
		DO UPDATE SET channels = EXCLUDED.channels, category = COALESCE(EXCLUDED.category, notification_routing_rules.category), updated_at = EXCLUDED.updated_at
	`
	channelsBytes, err := json.Marshal(rule.Channels)
	if err != nil || len(channelsBytes) == 0 {
		channelsBytes = []byte("{}")
	}
	now := time.Now().UTC()
	if rule.UUID == uuid.Nil {
		rule.UUID = uuid.New()
	}
	if rule.CreatedAt.IsZero() {
		rule.CreatedAt = now
	}
	rule.UpdatedAt = now

	return r.client.ExecWithTenant(ctx, rule.OrganizationID, func(tx pgx.Tx) error {
		_, execErr := tx.Exec(ctx, query, rule.UUID, rule.OrganizationID, rule.Event, rule.Category, rule.Role, channelsBytes, rule.CreatedAt, rule.UpdatedAt)
		return execErr
	})
}

// UpsertBatch saves multiple routing rules grouped by organization inside tenant-scoped transactions.
func (r *PostgresRoutingRuleRepository) UpsertBatch(ctx context.Context, rules []*entities.RoutingRule) error {
	if r == nil || r.client == nil {
		return errNotificationClientUnavailable
	}
	if len(rules) == 0 {
		return nil
	}
	byOrg := make(map[uuid.UUID][]*entities.RoutingRule)
	var orgOrder []uuid.UUID
	for _, rule := range rules {
		if rule == nil {
			continue
		}
		if rule.OrganizationID == uuid.Nil {
			return errors.New("routing rule organizationId is required")
		}
		if _, exists := byOrg[rule.OrganizationID]; !exists {
			orgOrder = append(orgOrder, rule.OrganizationID)
		}
		byOrg[rule.OrganizationID] = append(byOrg[rule.OrganizationID], rule)
	}

	query := `
		INSERT INTO notification_routing_rules (uuid, organization_id, event, category, role, channels, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		ON CONFLICT (organization_id, event, role)
		DO UPDATE SET channels = EXCLUDED.channels, category = COALESCE(EXCLUDED.category, notification_routing_rules.category), updated_at = EXCLUDED.updated_at
	`
	now := time.Now().UTC()
	for _, orgID := range orgOrder {
		orgRules := byOrg[orgID]
		if err := r.client.ExecWithTenant(ctx, orgID, func(tx pgx.Tx) error {
			for _, rule := range orgRules {
				if rule.UUID == uuid.Nil {
					rule.UUID = uuid.New()
				}
				if rule.CreatedAt.IsZero() {
					rule.CreatedAt = now
				}
				rule.UpdatedAt = now
				channelsBytes, err := json.Marshal(rule.Channels)
				if err != nil || len(channelsBytes) == 0 {
					channelsBytes = []byte("{}")
				}
				if _, err := tx.Exec(ctx, query, rule.UUID, rule.OrganizationID, rule.Event, rule.Category, rule.Role, channelsBytes, rule.CreatedAt, rule.UpdatedAt); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return err
		}
	}
	return nil
}

// DeleteByOrganization clears all rules for an organization within tenant RLS scope.
func (r *PostgresRoutingRuleRepository) DeleteByOrganization(ctx context.Context, orgID uuid.UUID) (int64, error) {
	if r == nil || r.client == nil {
		return 0, errNotificationClientUnavailable
	}
	if orgID == uuid.Nil {
		return 0, nil
	}
	var affected int64
	err := r.client.ExecWithTenant(ctx, orgID, func(tx pgx.Tx) error {
		tag, execErr := tx.Exec(ctx, "DELETE FROM notification_routing_rules WHERE organization_id = $1", orgID)
		if execErr == nil {
			affected = tag.RowsAffected()
		}
		return execErr
	})
	return affected, err
}

// DeleteByOrgEventRole removes a specific role rule override within tenant RLS scope.
func (r *PostgresRoutingRuleRepository) DeleteByOrgEventRole(ctx context.Context, orgID uuid.UUID, event string, role string) (int64, error) {
	if r == nil || r.client == nil {
		return 0, errNotificationClientUnavailable
	}
	if orgID == uuid.Nil {
		return 0, nil
	}
	var affected int64
	err := r.client.ExecWithTenant(ctx, orgID, func(tx pgx.Tx) error {
		tag, execErr := tx.Exec(ctx, "DELETE FROM notification_routing_rules WHERE organization_id = $1 AND event = $2 AND role = $3", orgID, event, role)
		if execErr == nil {
			affected = tag.RowsAffected()
		}
		return execErr
	})
	return affected, err
}

// PostgresUserNotificationRepository manages user-facing in-app notifications.
type PostgresUserNotificationRepository struct {
	client *database.Client
}

// NewPostgresUserNotificationRepository creates a user notification repository backed by a tenant-aware database Client.
func NewPostgresUserNotificationRepository(client *database.Client) *PostgresUserNotificationRepository {
	return &PostgresUserNotificationRepository{client: client}
}

// NewPostgresUserNotificationRepositoryFromPool creates a user notification repository from a pgxpool.Pool.
func NewPostgresUserNotificationRepositoryFromPool(pool *pgxpool.Pool) *PostgresUserNotificationRepository {
	if pool == nil {
		return &PostgresUserNotificationRepository{}
	}
	return &PostgresUserNotificationRepository{client: database.NewClientWithPool(pool)}
}

// Create inserts a user notification record scoped to the owning delivery's workspace and user.
func (r *PostgresUserNotificationRepository) Create(ctx context.Context, un *entities.UserNotification) error {
	if r == nil || r.client == nil {
		return errNotificationClientUnavailable
	}
	if un == nil || un.UserID == uuid.Nil || un.DeliveryID == uuid.Nil {
		return errors.New("user notification requires valid userId and deliveryId")
	}
	if un.UUID == uuid.Nil {
		un.UUID = uuid.New()
	}
	if un.CreatedAt.IsZero() {
		un.CreatedAt = time.Now().UTC()
	}

	var orgID uuid.UUID
	var title, body, category, ctaURL string
	if err := r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT organization_id, COALESCE(title, ''), COALESCE(body, ''), COALESCE(category, ''), COALESCE(cta_url, '')
			FROM notification_deliveries
			WHERE uuid = $1
		`, un.DeliveryID).Scan(&orgID, &title, &body, &category, &ctaURL)
	}); err != nil {
		return fmt.Errorf("failed resolving delivery workspace for user notification: %w", err)
	}

	query := `
		INSERT INTO user_notifications (
			id, uuid, workspace_id, user_id, delivery_id,
			title, message, category, link_url, is_read, read_at, created_at, updated_at
		) VALUES ($1, $1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $11)
		ON CONFLICT (delivery_id) DO NOTHING
	`
	return r.client.ExecWithTenant(ctx, orgID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, query,
			un.UUID, orgID, un.UserID, un.DeliveryID,
			title, body, category, ctaURL, un.ReadAt != nil, un.ReadAt, un.CreatedAt,
		)
		return err
	})
}

// FindByUser lists user notifications joined with delivery metadata strictly under the authenticated user's RLS scope.
func (r *PostgresUserNotificationRepository) FindByUser(
	ctx context.Context,
	userID uuid.UUID,
	limit, offset int,
	unreadOnly bool,
) ([]*contracts.UserNotificationWithDelivery, int, error) {
	if r == nil || r.client == nil {
		return nil, 0, errNotificationClientUnavailable
	}
	if userID == uuid.Nil {
		return []*contracts.UserNotificationWithDelivery{}, 0, nil
	}
	filterClause := ""
	if unreadOnly {
		filterClause = " AND un.read_at IS NULL AND un.is_read = false"
	}

	countQuery := fmt.Sprintf("SELECT COUNT(*) FROM user_notifications un WHERE un.user_id = $1%s", filterClause)
	query := fmt.Sprintf(`
		SELECT un.uuid, un.user_id, COALESCE(un.delivery_id, un.uuid), COALESCE(un.read_at, CASE WHEN un.is_read THEN un.updated_at ELSE NULL END), un.created_at,
		       COALESCE(nd.uuid, un.uuid), COALESCE(nd.event, ''), COALESCE(nd.criticality, 'informational'),
		       COALESCE(NULLIF(nd.title, ''), un.title), COALESCE(NULLIF(nd.body, ''), un.message),
		       COALESCE(nd.cta_url, NULLIF(un.link_url, '')), COALESCE(NULLIF(nd.category, ''), un.category),
		       COALESCE(nd.metadata, '{}'::jsonb), COALESCE(nd.created_at, un.created_at)
		FROM user_notifications un
		LEFT JOIN notification_deliveries nd ON un.delivery_id = nd.uuid
		WHERE un.user_id = $1%s
		ORDER BY un.created_at DESC
		LIMIT $2 OFFSET $3
	`, filterClause)

	var total int
	var list []*contracts.UserNotificationWithDelivery
	err := r.client.ExecWithUser(ctx, userID, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, countQuery, userID).Scan(&total); err != nil {
			return err
		}

		rows, qErr := tx.Query(ctx, query, userID, limit, offset)
		if qErr != nil {
			return qErr
		}
		defer rows.Close()

		for rows.Next() {
			item := &contracts.UserNotificationWithDelivery{}
			var metaBytes []byte
			if err := rows.Scan(
				&item.UUID, &item.UserID, &item.DeliveryID, &item.ReadAt, &item.CreatedAt,
				&item.Delivery.UUID, &item.Delivery.Event, &item.Delivery.Criticality, &item.Delivery.Title,
				&item.Delivery.Body, &item.Delivery.CtaURL, &item.Delivery.Category, &metaBytes, &item.Delivery.CreatedAt,
			); err != nil {
				return err
			}
			if len(metaBytes) > 0 {
				_ = json.Unmarshal(metaBytes, &item.Delivery.Metadata)
			}
			if item.Delivery.CtaURL != nil && strings.TrimSpace(*item.Delivery.CtaURL) == "" {
				item.Delivery.CtaURL = nil
			}
			list = append(list, item)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, 0, err
	}
	return list, total, nil
}

// CountUnread counts unread notifications for a user strictly under user-scoped RLS.
func (r *PostgresUserNotificationRepository) CountUnread(ctx context.Context, userID uuid.UUID) (int, error) {
	if r == nil || r.client == nil {
		return 0, errNotificationClientUnavailable
	}
	if userID == uuid.Nil {
		return 0, nil
	}
	var count int
	err := r.client.ExecWithUser(ctx, userID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, "SELECT COUNT(*) FROM user_notifications WHERE user_id = $1 AND read_at IS NULL AND is_read = false", userID).Scan(&count)
	})
	return count, err
}

// MarkAsRead marks a notification as read strictly under user-scoped RLS.
func (r *PostgresUserNotificationRepository) MarkAsRead(ctx context.Context, notificationID, userID uuid.UUID) error {
	if r == nil || r.client == nil {
		return errNotificationClientUnavailable
	}
	if userID == uuid.Nil {
		return nil
	}
	now := time.Now().UTC()
	return r.client.ExecWithUser(ctx, userID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, "UPDATE user_notifications SET read_at = $1, is_read = true, updated_at = $1 WHERE (uuid = $2 OR id = $2) AND user_id = $3", now, notificationID, userID)
		return err
	})
}

// MarkAllAsRead marks all unread notifications for a user as read strictly under user-scoped RLS.
func (r *PostgresUserNotificationRepository) MarkAllAsRead(ctx context.Context, userID uuid.UUID) (int, error) {
	if r == nil || r.client == nil {
		return 0, errNotificationClientUnavailable
	}
	if userID == uuid.Nil {
		return 0, nil
	}
	now := time.Now().UTC()
	var affected int64
	err := r.client.ExecWithUser(ctx, userID, func(tx pgx.Tx) error {
		tag, execErr := tx.Exec(ctx, "UPDATE user_notifications SET read_at = $1, is_read = true, updated_at = $1 WHERE user_id = $2 AND read_at IS NULL AND is_read = false", now, userID)
		if execErr == nil {
			affected = tag.RowsAffected()
		}
		return execErr
	})
	if err != nil {
		return 0, err
	}
	return int(affected), nil
}

// In-Memory Repository Implementations (For Fast Unit Testing & Staging)

// MemoryDeliveryRepository provides an in-memory delivery store for testing.
type MemoryDeliveryRepository struct {
	mu         sync.RWMutex
	deliveries map[uuid.UUID]*entities.NotificationDelivery
}

func NewMemoryDeliveryRepository() *MemoryDeliveryRepository {
	return &MemoryDeliveryRepository{deliveries: make(map[uuid.UUID]*entities.NotificationDelivery)}
}

func (m *MemoryDeliveryRepository) Create(ctx context.Context, del *entities.NotificationDelivery) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.deliveries[del.UUID] = del
	return nil
}

func (m *MemoryDeliveryRepository) UpdateStatus(ctx context.Context, deliveryID uuid.UUID, status enums.DeliveryStatus, errorMsg *string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	del, ok := m.deliveries[deliveryID]
	if !ok {
		return fmt.Errorf("delivery not found")
	}
	del.DeliveryStatus = status
	del.LastError = errorMsg
	if status == enums.StatusDelivered {
		now := time.Now().UTC()
		del.DeliveredAt = &now
	}
	return nil
}

func (m *MemoryDeliveryRepository) ScheduleRetry(ctx context.Context, deliveryID uuid.UUID, nextAttemptAt time.Time, errorMsg string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	del, ok := m.deliveries[deliveryID]
	if !ok {
		return fmt.Errorf("delivery not found")
	}
	del.Attempts++
	del.NextAttemptAt = &nextAttemptAt
	del.LastError = &errorMsg
	return nil
}

func (m *MemoryDeliveryRepository) ClaimRetryBatch(ctx context.Context, limit int, lockedBy string) ([]*entities.NotificationDelivery, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now().UTC()
	var batch []*entities.NotificationDelivery
	for _, del := range m.deliveries {
		if del.DeliveryStatus == enums.StatusPending && del.Attempts > 0 && del.NextAttemptAt != nil && !del.NextAttemptAt.After(now) {
			del.LockedBy = &lockedBy
			del.LockedAt = &now
			batch = append(batch, del)
			if len(batch) >= limit {
				break
			}
		}
	}
	return batch, nil
}

func (m *MemoryDeliveryRepository) FindByCorrelationID(ctx context.Context, correlationID string) ([]*entities.NotificationDelivery, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var list []*entities.NotificationDelivery
	for _, del := range m.deliveries {
		if del.CorrelationID == correlationID {
			list = append(list, del)
		}
	}
	return list, nil
}

func (m *MemoryDeliveryRepository) FindByID(ctx context.Context, id uuid.UUID) (*entities.NotificationDelivery, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.deliveries[id], nil
}

func (m *MemoryDeliveryRepository) FindByOrganization(ctx context.Context, orgID uuid.UUID, limit, offset int) ([]*entities.NotificationDelivery, int, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var all []*entities.NotificationDelivery
	for _, del := range m.deliveries {
		if del.OrganizationID == orgID {
			all = append(all, del)
		}
	}
	total := len(all)
	if offset >= total {
		return []*entities.NotificationDelivery{}, total, nil
	}
	end := offset + limit
	if end > total {
		end = total
	}
	return all[offset:end], total, nil
}

// MemoryRoutingRuleRepository provides in-memory routing rule storage for tests.
type MemoryRoutingRuleRepository struct {
	mu    sync.RWMutex
	rules map[string]*entities.RoutingRule // key: org:event:role
}

func NewMemoryRoutingRuleRepository() *MemoryRoutingRuleRepository {
	return &MemoryRoutingRuleRepository{rules: make(map[string]*entities.RoutingRule)}
}

func (m *MemoryRoutingRuleRepository) FindByOrganization(ctx context.Context, orgID uuid.UUID) ([]*entities.RoutingRule, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var list []*entities.RoutingRule
	for _, r := range m.rules {
		if r.OrganizationID == orgID {
			list = append(list, r)
		}
	}
	return list, nil
}

func (m *MemoryRoutingRuleRepository) Resolve(ctx context.Context, orgID uuid.UUID, event string, role string) (*entities.RoutingRule, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	specificKey := fmt.Sprintf("%s:%s:%s", orgID, event, role)
	if r, ok := m.rules[specificKey]; ok {
		return r, nil
	}
	wildcardKey := fmt.Sprintf("%s:%s:*", orgID, event)
	return m.rules[wildcardKey], nil
}

func (m *MemoryRoutingRuleRepository) Upsert(ctx context.Context, rule *entities.RoutingRule) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := fmt.Sprintf("%s:%s:%s", rule.OrganizationID, rule.Event, rule.Role)
	m.rules[key] = rule
	return nil
}

func (m *MemoryRoutingRuleRepository) UpsertBatch(ctx context.Context, rules []*entities.RoutingRule) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, rule := range rules {
		key := fmt.Sprintf("%s:%s:%s", rule.OrganizationID, rule.Event, rule.Role)
		m.rules[key] = rule
	}
	return nil
}

func (m *MemoryRoutingRuleRepository) DeleteByOrganization(ctx context.Context, orgID uuid.UUID) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var deleted int64
	for k, r := range m.rules {
		if r.OrganizationID == orgID {
			delete(m.rules, k)
			deleted++
		}
	}
	return deleted, nil
}

func (m *MemoryRoutingRuleRepository) DeleteByOrgEventRole(ctx context.Context, orgID uuid.UUID, event string, role string) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := fmt.Sprintf("%s:%s:%s", orgID, event, role)
	if _, ok := m.rules[key]; ok {
		delete(m.rules, key)
		return 1, nil
	}
	return 0, nil
}

// MemoryUserNotificationRepository provides an in-memory user notification store.
type MemoryUserNotificationRepository struct {
	mu           sync.RWMutex
	notifs       map[uuid.UUID]*entities.UserNotification
	deliveryRepo contracts.NotificationDeliveryRepository
}

func NewMemoryUserNotificationRepository(deliveryRepo contracts.NotificationDeliveryRepository) *MemoryUserNotificationRepository {
	return &MemoryUserNotificationRepository{
		notifs:       make(map[uuid.UUID]*entities.UserNotification),
		deliveryRepo: deliveryRepo,
	}
}

func (m *MemoryUserNotificationRepository) Create(ctx context.Context, un *entities.UserNotification) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, existing := range m.notifs {
		if existing.DeliveryID == un.DeliveryID {
			return nil // idempotent
		}
	}
	m.notifs[un.UUID] = un
	return nil
}

func (m *MemoryUserNotificationRepository) FindByUser(ctx context.Context, userID uuid.UUID, limit, offset int, unreadOnly bool) ([]*contracts.UserNotificationWithDelivery, int, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	var filtered []*entities.UserNotification
	for _, un := range m.notifs {
		if un.UserID == userID {
			if unreadOnly && un.ReadAt != nil {
				continue
			}
			filtered = append(filtered, un)
		}
	}

	total := len(filtered)
	if offset >= total {
		return []*contracts.UserNotificationWithDelivery{}, total, nil
	}
	end := offset + limit
	if end > total {
		end = total
	}

	var results []*contracts.UserNotificationWithDelivery
	for _, un := range filtered[offset:end] {
		item := &contracts.UserNotificationWithDelivery{
			UUID:       un.UUID,
			UserID:     un.UserID,
			DeliveryID: un.DeliveryID,
			ReadAt:     un.ReadAt,
			CreatedAt:  un.CreatedAt,
		}
		if m.deliveryRepo != nil {
			del, _ := m.deliveryRepo.FindByID(ctx, un.DeliveryID)
			if del != nil {
				item.Delivery = contracts.DeliverySummary{
					UUID:        del.UUID,
					Event:       del.Event,
					Criticality: del.Criticality,
					Title:       del.Title,
					Body:        del.Body,
					CtaURL:      del.CtaURL,
					Category:    del.Category,
					Metadata:    del.Metadata,
					CreatedAt:   del.CreatedAt,
				}
			}
		}
		results = append(results, item)
	}

	return results, total, nil
}

func (m *MemoryUserNotificationRepository) CountUnread(ctx context.Context, userID uuid.UUID) (int, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	count := 0
	for _, un := range m.notifs {
		if un.UserID == userID && un.ReadAt == nil {
			count++
		}
	}
	return count, nil
}

func (m *MemoryUserNotificationRepository) MarkAsRead(ctx context.Context, notificationID, userID uuid.UUID) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	un, ok := m.notifs[notificationID]
	if !ok || un.UserID != userID {
		return nil
	}
	now := time.Now().UTC()
	un.ReadAt = &now
	return nil
}

func (m *MemoryUserNotificationRepository) MarkAllAsRead(ctx context.Context, userID uuid.UUID) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now().UTC()
	updated := 0
	for _, un := range m.notifs {
		if un.UserID == userID && un.ReadAt == nil {
			un.ReadAt = &now
			updated++
		}
	}
	return updated, nil
}
