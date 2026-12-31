package database

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/scandrix/backend/internal/enterprise/license"
	"github.com/scandrix/backend/pkg/models"
	"math"
	"strings"
	"time"
)

// ReclaimedSeatRecipient identifies an inactive member downgraded during license seat pruning.
type ReclaimedSeatRecipient struct {
	WorkspaceID   uuid.UUID
	WorkspaceName string
	Email         string
	DisplayName   string
}

// ExpiringLicenseNotice identifies a workspace whose paid license expires soon.
type ExpiringLicenseNotice struct {
	WorkspaceID   uuid.UUID
	WorkspaceName string
	PlanTier      string
	ExpiresAt     time.Time
	DaysRemaining int
	TargetStage   int
	OwnerEmail    string
	OwnerName     string
}

// PruneInactiveLicenseSeats downgrades inactive members to VIEWER to reclaim allocated seats.
func (r *Repository) PruneInactiveLicenseSeats(ctx context.Context, inactivityDays int) (int64, error) {
	reclaimed, err := r.PruneInactiveLicenseSeatsWithDetails(ctx, inactivityDays)
	if err != nil {
		return 0, err
	}
	return int64(len(reclaimed)), nil
}

// PruneInactiveLicenseSeatsWithDetails downgrades inactive members to VIEWER and returns recipient details.
func (r *Repository) PruneInactiveLicenseSeatsWithDetails(ctx context.Context, inactivityDays int) ([]ReclaimedSeatRecipient, error) {
	if r == nil || r.client == nil {
		return nil, nil
	}

	query := `
		WITH updated AS (
			UPDATE account_profiles
			SET role = 'VIEWER', updated_at = NOW()
			WHERE UPPER(role) NOT IN ('OWNER', 'ADMIN', 'VIEWER')
			  AND COALESCE(last_active_at, updated_at) < NOW() - ($1 || ' days')::interval
			RETURNING workspace_id, email, COALESCE(display_name, '') AS display_name
		)
		SELECT u.workspace_id, COALESCE(w.name, 'Your Workspace'), u.email, u.display_name
		FROM updated u
		LEFT JOIN workspaces w ON w.id = u.workspace_id;
	`
	var results []ReclaimedSeatRecipient
	err := r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, query, fmt.Sprintf("%d", inactivityDays))
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var item ReclaimedSeatRecipient
			if scanErr := rows.Scan(&item.WorkspaceID, &item.WorkspaceName, &item.Email, &item.DisplayName); scanErr != nil {
				return scanErr
			}
			results = append(results, item)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, fmt.Errorf("failed pruning inactive license seats: %w", err)
	}
	return results, nil
}

// ListExpiringLicenses lists paid licenses expiring within withinDays for proactive renewal notifications.
func (r *Repository) ListExpiringLicenses(ctx context.Context, withinDays int) ([]ExpiringLicenseNotice, error) {
	if r == nil || r.client == nil || r.client.Pool == nil || withinDays <= 0 {
		return nil, nil
	}
	query := `
		SELECT DISTINCT ON (ol.workspace_id)
			ol.workspace_id,
			COALESCE(w.name, ol.organization_name, 'Your Workspace') AS workspace_name,
			ol.plan_tier,
			ol.expires_at,
			GREATEST(0, CEIL(EXTRACT(EPOCH FROM (ol.expires_at - NOW())) / 86400)::int) AS days_remaining,
			COALESCE(ap.email, ''),
			COALESCE(ap.display_name, '')
		FROM organization_licenses ol
		LEFT JOIN workspaces w ON w.id = ol.workspace_id
		LEFT JOIN LATERAL (
			SELECT email, display_name
			FROM account_profiles
			WHERE workspace_id = ol.workspace_id
			ORDER BY CASE WHEN UPPER(role) = 'OWNER' THEN 1 WHEN UPPER(role) = 'ADMIN' THEN 2 ELSE 3 END, created_at ASC
			LIMIT 1
		) ap ON true
		WHERE UPPER(ol.plan_tier) NOT IN ('FREE', 'COMMUNITY')
		  AND ol.expiring_email_sent_at IS NULL
		  AND ol.expires_at > NOW()
		  AND ol.expires_at <= NOW() + ($1 || ' days')::interval
		ORDER BY ol.workspace_id, ol.activated_at DESC;
	`
	var notices []ExpiringLicenseNotice
	err := r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, query, fmt.Sprintf("%d", withinDays))
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var n ExpiringLicenseNotice
			if scanErr := rows.Scan(&n.WorkspaceID, &n.WorkspaceName, &n.PlanTier, &n.ExpiresAt, &n.DaysRemaining, &n.OwnerEmail, &n.OwnerName); scanErr != nil {
				return scanErr
			}
			n.TargetStage = licenseRenewalStageForDays(n.DaysRemaining)
			notices = append(notices, n)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return notices, nil
}

func licenseRenewalStageForDays(daysRemaining int) int {
	if daysRemaining <= 1 {
		return 2
	}
	if daysRemaining <= 7 {
		return 1
	}
	return 0
}

// ListExpiringLicensesByStage returns paid licenses due for a 7-day (stage 1) or 1-day (stage 2)
// pre-renewal/expiring reminder without repeating already-sent stages in the current billing cycle.
func (r *Repository) ListExpiringLicensesByStage(ctx context.Context, maxDays int) ([]ExpiringLicenseNotice, error) {
	if r == nil || r.client == nil || r.client.Pool == nil || maxDays <= 0 {
		return nil, nil
	}
	query := `
		SELECT DISTINCT ON (ol.workspace_id)
			ol.workspace_id,
			COALESCE(w.name, ol.organization_name, 'Your Workspace') AS workspace_name,
			ol.plan_tier,
			ol.expires_at,
			GREATEST(0, CEIL(EXTRACT(EPOCH FROM (ol.expires_at - NOW())) / 86400)::int) AS days_remaining,
			COALESCE(ol.renewal_reminder_stage, 0) AS current_stage,
			COALESCE(ap.email, ''),
			COALESCE(ap.display_name, '')
		FROM organization_licenses ol
		LEFT JOIN workspaces w ON w.id = ol.workspace_id
		LEFT JOIN LATERAL (
			SELECT email, display_name
			FROM account_profiles
			WHERE workspace_id = ol.workspace_id
			ORDER BY CASE WHEN UPPER(role) = 'OWNER' THEN 1 WHEN UPPER(role) = 'ADMIN' THEN 2 ELSE 3 END, created_at ASC
			LIMIT 1
		) ap ON true
		WHERE UPPER(ol.plan_tier) NOT IN ('FREE', 'COMMUNITY')
		  AND ol.expires_at > NOW()
		  AND ol.expires_at <= NOW() + ($1 || ' days')::interval
		ORDER BY ol.workspace_id, ol.activated_at DESC;
	`
	var notices []ExpiringLicenseNotice
	err := r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, query, fmt.Sprintf("%d", maxDays))
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var n ExpiringLicenseNotice
			var curStage int
			if scanErr := rows.Scan(&n.WorkspaceID, &n.WorkspaceName, &n.PlanTier, &n.ExpiresAt, &n.DaysRemaining, &curStage, &n.OwnerEmail, &n.OwnerName); scanErr != nil {
				return scanErr
			}
			target := licenseRenewalStageForDays(n.DaysRemaining)
			if target > 0 && curStage < target {
				n.TargetStage = target
				notices = append(notices, n)
			}
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return notices, nil
}

// GetBillingTransaction retrieves a billing transaction record by workspace and order ID.
func (r *Repository) GetBillingTransaction(ctx context.Context, wsID uuid.UUID, orderID string) (*models.BillingTransaction, error) {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return nil, nil
	}
	query := `
		SELECT id, workspace_id, provider, order_id, COALESCE(payment_id, ''), COALESCE(signature, ''),
		       amount, currency, plan_tier, COALESCE(billing_interval, 'monthly'), COALESCE(quantity, 1), status, COALESCE(receipt, ''), created_at, updated_at
		FROM billing_transactions
		WHERE workspace_id = $1 AND order_id = $2
		LIMIT 1;
	`
	var tx models.BillingTransaction
	err := r.client.ExecWithTenant(ctx, wsID, func(pgTx pgx.Tx) error {
		return pgTx.QueryRow(ctx, query, wsID, orderID).Scan(
			&tx.ID, &tx.WorkspaceID, &tx.Provider, &tx.OrderID, &tx.PaymentID, &tx.Signature,
			&tx.Amount, &tx.Currency, &tx.PlanTier, &tx.BillingInterval, &tx.Quantity, &tx.Status, &tx.Receipt, &tx.CreatedAt, &tx.UpdatedAt,
		)
	})
	if err != nil {
		return nil, err
	}
	return &tx, nil
}

// MarkBillingTransactionCancelledAndClaimNotice atomically marks a pending/failed checkout
// order as cancelled (never overwriting captured/paid orders) and claims at most one
// abandonment reminder email slot for the workspace+order.
func (r *Repository) MarkBillingTransactionCancelledAndClaimNotice(
	ctx context.Context,
	wsID uuid.UUID,
	orderID string,
	reason string,
) (tx *models.BillingTransaction, claimed bool, found bool, err error) {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return nil, false, false, nil
	}

	query := `
		WITH existing AS (
			SELECT id, status, cancelled_notified_at
			FROM billing_transactions
			WHERE workspace_id = $1 AND order_id = $2
			FOR UPDATE
		),
		updated AS (
			UPDATE billing_transactions bt
			SET status = CASE
					WHEN bt.status IN ('created', 'attempted', 'pending', 'failed') THEN 'cancelled'
					ELSE bt.status
				END,
				cancelled_at = COALESCE(bt.cancelled_at, now()),
				cancelled_reason = COALESCE(NULLIF($3, ''), bt.cancelled_reason),
				cancelled_notified_at = CASE
					WHEN bt.status NOT IN ('captured', 'paid', 'refunded') AND bt.cancelled_notified_at IS NULL THEN now()
					ELSE bt.cancelled_notified_at
				END,
				updated_at = now()
			FROM existing e
			WHERE bt.id = e.id
			RETURNING bt.id, bt.workspace_id, bt.provider, bt.order_id,
					  COALESCE(bt.payment_id, '') AS payment_id,
					  COALESCE(bt.signature, '') AS signature,
					  bt.amount, bt.currency, bt.plan_tier,
					  COALESCE(bt.billing_interval, 'monthly') AS billing_interval,
					  COALESCE(bt.quantity, 1) AS quantity,
					  bt.status, COALESCE(bt.receipt, '') AS receipt,
					  bt.created_at, bt.updated_at,
					  (e.status NOT IN ('captured', 'paid', 'refunded') AND e.cancelled_notified_at IS NULL) AS claimed_notice
		)
		SELECT id, workspace_id, provider, order_id, payment_id, signature,
		       amount, currency, plan_tier, billing_interval, quantity,
		       status, receipt, created_at, updated_at, claimed_notice
		FROM updated;
	`
	var rec models.BillingTransaction
	err = r.client.ExecWithTenant(ctx, wsID, func(pgTx pgx.Tx) error {
		return pgTx.QueryRow(ctx, query, wsID, orderID, strings.TrimSpace(reason)).Scan(
			&rec.ID, &rec.WorkspaceID, &rec.Provider, &rec.OrderID, &rec.PaymentID, &rec.Signature,
			&rec.Amount, &rec.Currency, &rec.PlanTier, &rec.BillingInterval, &rec.Quantity, &rec.Status, &rec.Receipt,
			&rec.CreatedAt, &rec.UpdatedAt, &claimed,
		)
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, false, false, nil
		}
		return nil, false, false, err
	}
	return &rec, claimed, true, nil
}

// LookupBillingTransactionByOrderID retrieves a billing transaction by order ID across all tenants (system background lookup).
func (r *Repository) LookupBillingTransactionByOrderID(ctx context.Context, orderID string) (*models.BillingTransaction, error) {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return nil, nil
	}
	query := `
		SELECT id, workspace_id, provider, order_id, COALESCE(payment_id, ''), COALESCE(signature, ''),
		       amount, currency, plan_tier, COALESCE(billing_interval, 'monthly'), COALESCE(quantity, 1), status, COALESCE(receipt, ''), created_at, updated_at
		FROM billing_transactions
		WHERE order_id = $1
		LIMIT 1;
	`
	var tx models.BillingTransaction
	err := r.client.ExecAsSystem(ctx, func(pgTx pgx.Tx) error {
		return pgTx.QueryRow(ctx, query, orderID).Scan(
			&tx.ID, &tx.WorkspaceID, &tx.Provider, &tx.OrderID, &tx.PaymentID, &tx.Signature,
			&tx.Amount, &tx.Currency, &tx.PlanTier, &tx.BillingInterval, &tx.Quantity, &tx.Status, &tx.Receipt, &tx.CreatedAt, &tx.UpdatedAt,
		)
	})
	if err != nil {
		return nil, err
	}
	return &tx, nil
}

// LookupBillingTransactionByPaymentID retrieves a billing transaction by payment ID across all tenants (system background lookup).
func (r *Repository) LookupBillingTransactionByPaymentID(ctx context.Context, paymentID string) (*models.BillingTransaction, error) {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return nil, nil
	}
	query := `
		SELECT id, workspace_id, provider, order_id, COALESCE(payment_id, ''), COALESCE(signature, ''),
		       amount, currency, plan_tier, COALESCE(billing_interval, 'monthly'), COALESCE(quantity, 1), status, COALESCE(receipt, ''), created_at, updated_at
		FROM billing_transactions
		WHERE payment_id = $1
		LIMIT 1;
	`
	var tx models.BillingTransaction
	err := r.client.ExecAsSystem(ctx, func(pgTx pgx.Tx) error {
		return pgTx.QueryRow(ctx, query, paymentID).Scan(
			&tx.ID, &tx.WorkspaceID, &tx.Provider, &tx.OrderID, &tx.PaymentID, &tx.Signature,
			&tx.Amount, &tx.Currency, &tx.PlanTier, &tx.BillingInterval, &tx.Quantity, &tx.Status, &tx.Receipt, &tx.CreatedAt, &tx.UpdatedAt,
		)
	})
	if err != nil {
		return nil, err
	}
	return &tx, nil
}

// BillingSubscriptionRecord tracks a Razorpay recurring subscription bound to a workspace.
type BillingSubscriptionRecord struct {
	ID              uuid.UUID
	WorkspaceID     uuid.UUID
	SubscriptionID  string
	PlanID          string
	PlanTier        string
	BillingInterval string
	SeatCount       int
	Status          string
	CurrentStart    *time.Time
	CurrentEnd      *time.Time
	CancelledAt     *time.Time
	CreatedAt       time.Time
	UpdatedAt       time.Time
}

func normalizeSubscriptionInterval(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "annual", "yearly":
		return "annual"
	default:
		return "monthly"
	}
}

func defaultFeaturesForTier(planTier string) []string {
	switch license.NormalizeTier(license.LicenseTier(planTier)) {
	case license.TierCommunity:
		return []string{
			"automated_reviews", "custom_rules_10", "plugins_3", "unlimited_repos",
			"unlimited_users", "byok_encryption", "unconditional_auto_approve", "issues_tracker",
		}
	case license.TierEnterprise:
		return []string{
			"automated_reviews", "custom_rules", "global_rule_sources", "plugins_unlimited",
			"unlimited_repos", "unlimited_users", "byok_encryption", "scandrix_credits",
			"conditional_approval", "risk_assessment", "custom_agents", "business_logic_validation",
			"heavy_mode", "ultra_review", "linked_repositories", "fixed_egress_ip",
			"cockpit", "dora_metrics", "code_hotspots", "priority_ai_router",
			"saml_sso", "scim_provisioning", "rbac_guards", "audit_log_cef",
			"data_warehouse_exports", "soc2_controls", "air_gapped", "self_hosted",
			"dedicated_sla", "managed_llm_agreement",
		}
	default:
		return []string{
			"automated_reviews", "custom_rules", "global_rule_sources", "plugins_unlimited",
			"unlimited_repos", "unlimited_users", "byok_encryption", "scandrix_credits",
			"conditional_approval", "risk_assessment", "custom_agents", "business_logic_validation",
			"heavy_mode", "ultra_review", "linked_repositories", "fixed_egress_ip",
			"cockpit", "dora_metrics", "code_hotspots", "priority_ai_router",
		}
	}
}

// UpsertBillingSubscription atomically records or updates a workspace's recurring Razorpay subscription.
func (r *Repository) UpsertBillingSubscription(ctx context.Context, sub *BillingSubscriptionRecord) error {
	if r == nil || r.client == nil || sub == nil || sub.WorkspaceID == uuid.Nil {
		return nil
	}
	subID := strings.TrimSpace(sub.SubscriptionID)
	if subID == "" {
		return fmt.Errorf("subscription_id is required")
	}
	if sub.ID == uuid.Nil {
		sub.ID = uuid.New()
	}
	planTier := string(license.NormalizeTier(license.LicenseTier(sub.PlanTier)))
	interval := normalizeSubscriptionInterval(sub.BillingInterval)
	seatCount := sub.SeatCount
	if seatCount < 1 {
		seatCount = 1
	}
	status := strings.ToLower(strings.TrimSpace(sub.Status))
	if status == "" {
		status = "created"
	}

	err := r.client.ExecWithTenant(ctx, sub.WorkspaceID, func(pgTx pgx.Tx) error {
		tag, execErr := pgTx.Exec(ctx, `
			INSERT INTO billing_subscriptions (
				id, workspace_id, subscription_id, plan_id, plan_tier,
				billing_interval, seat_count, status, current_start, current_end, cancelled_at,
				created_at, updated_at
			) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, now(), now())
			ON CONFLICT (subscription_id) DO UPDATE SET
				plan_id          = CASE WHEN EXCLUDED.plan_id <> '' THEN EXCLUDED.plan_id ELSE billing_subscriptions.plan_id END,
				plan_tier        = CASE WHEN EXCLUDED.plan_tier <> '' THEN EXCLUDED.plan_tier ELSE billing_subscriptions.plan_tier END,
				billing_interval = CASE WHEN EXCLUDED.billing_interval <> '' THEN EXCLUDED.billing_interval ELSE billing_subscriptions.billing_interval END,
				seat_count       = GREATEST(EXCLUDED.seat_count, 1),
				status           = CASE
					WHEN billing_subscriptions.status IN ('cancelled', 'completed', 'expired') THEN billing_subscriptions.status
					WHEN billing_subscriptions.status IN ('halted', 'paused') AND EXCLUDED.status IN ('created', 'authenticated') THEN billing_subscriptions.status
					WHEN billing_subscriptions.status = 'active' AND EXCLUDED.status = 'created' THEN billing_subscriptions.status
					ELSE EXCLUDED.status
				END,
				current_start    = COALESCE(EXCLUDED.current_start, billing_subscriptions.current_start),
				current_end      = COALESCE(EXCLUDED.current_end, billing_subscriptions.current_end),
				cancelled_at     = COALESCE(EXCLUDED.cancelled_at, billing_subscriptions.cancelled_at),
				updated_at       = now()
			WHERE billing_subscriptions.workspace_id = EXCLUDED.workspace_id;
		`, sub.ID, sub.WorkspaceID, subID, strings.TrimSpace(sub.PlanID), planTier, interval, seatCount, status, sub.CurrentStart, sub.CurrentEnd, sub.CancelledAt)
		if execErr != nil {
			return execErr
		}
		if tag.RowsAffected() == 0 {
			return fmt.Errorf("subscription %s belongs to a different workspace", subID)
		}
		return nil
	})
	if err == nil {
		r.InvalidateWorkspaceCache(ctx, sub.WorkspaceID, "license", "plan_details", "capabilities", "checklist")
	}
	return err
}

// SetLicenseSubscriptionID associates the canonical Razorpay subscription_id with a workspace's license row.
func (r *Repository) SetLicenseSubscriptionID(ctx context.Context, wsID uuid.UUID, subID string) error {
	if r == nil || r.client == nil || wsID == uuid.Nil || strings.TrimSpace(subID) == "" {
		return nil
	}
	return r.client.ExecWithTenant(ctx, wsID, func(pgTx pgx.Tx) error {
		_, err := pgTx.Exec(ctx, `
			UPDATE organization_licenses
			SET subscription_id = $2, updated_at = NOW()
			WHERE workspace_id = $1;
		`, wsID, strings.TrimSpace(subID))
		return err
	})
}

// LookupWorkspaceBySubscriptionID resolves the owning workspace and stored subscription metadata for a Razorpay subscription_id.
func (r *Repository) LookupWorkspaceBySubscriptionID(ctx context.Context, subID string) (*BillingSubscriptionRecord, error) {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return nil, nil
	}
	cleanSubID := strings.TrimSpace(subID)
	if cleanSubID == "" {
		return nil, nil
	}

	var rec BillingSubscriptionRecord
	var found bool
	err := r.client.ExecAsSystem(ctx, func(pgTx pgx.Tx) error {
		scanErr := pgTx.QueryRow(ctx, `
			SELECT id, workspace_id, subscription_id, COALESCE(plan_id, ''), COALESCE(plan_tier, 'TEAM'),
			       COALESCE(billing_interval, 'monthly'), GREATEST(COALESCE(seat_count, 1), 1),
			       COALESCE(status, 'created'), current_start, current_end, cancelled_at, created_at, updated_at
			FROM billing_subscriptions
			WHERE subscription_id = $1
			LIMIT 1;
		`, cleanSubID).Scan(
			&rec.ID, &rec.WorkspaceID, &rec.SubscriptionID, &rec.PlanID, &rec.PlanTier,
			&rec.BillingInterval, &rec.SeatCount, &rec.Status, &rec.CurrentStart, &rec.CurrentEnd,
			&rec.CancelledAt, &rec.CreatedAt, &rec.UpdatedAt,
		)
		if scanErr == nil {
			found = true
			return nil
		}
		if !errors.Is(scanErr, pgx.ErrNoRows) {
			return scanErr
		}

		// Fallback 1: organization_licenses.subscription_id
		var licWS uuid.UUID
		var licTier string
		var licSeats int
		var licExp time.Time
		licErr := pgTx.QueryRow(ctx, `
			SELECT workspace_id, COALESCE(plan_tier, 'TEAM'), GREATEST(COALESCE(total_seats, 1), 1), expires_at
			FROM organization_licenses
			WHERE subscription_id = $1
			ORDER BY activated_at DESC
			LIMIT 1;
		`, cleanSubID).Scan(&licWS, &licTier, &licSeats, &licExp)
		if licErr == nil && licWS != uuid.Nil {
			rec = BillingSubscriptionRecord{
				WorkspaceID:     licWS,
				SubscriptionID:  cleanSubID,
				PlanTier:        licTier,
				BillingInterval: "monthly",
				SeatCount:       licSeats,
				CurrentEnd:      &licExp,
			}
			found = true
			return nil
		}
		if licErr != nil && !errors.Is(licErr, pgx.ErrNoRows) {
			return licErr
		}

		// Fallback 2: billing_transactions with synthetic sub_order_<subID>
		var txWS uuid.UUID
		var txTier, txInterval string
		var txQty int
		txErr := pgTx.QueryRow(ctx, `
			SELECT workspace_id, COALESCE(plan_tier, 'TEAM'), COALESCE(billing_interval, 'monthly'), GREATEST(COALESCE(quantity, 1), 1)
			FROM billing_transactions
			WHERE order_id = $1
			ORDER BY created_at DESC
			LIMIT 1;
		`, "sub_order_"+cleanSubID).Scan(&txWS, &txTier, &txInterval, &txQty)
		if txErr == nil && txWS != uuid.Nil {
			rec = BillingSubscriptionRecord{
				WorkspaceID:     txWS,
				SubscriptionID:  cleanSubID,
				PlanTier:        txTier,
				BillingInterval: normalizeSubscriptionInterval(txInterval),
				SeatCount:       txQty,
			}
			found = true
			return nil
		}
		if txErr != nil && !errors.Is(txErr, pgx.ErrNoRows) {
			return txErr
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if !found || rec.WorkspaceID == uuid.Nil {
		return nil, nil
	}
	return &rec, nil
}

// GetActiveBillingSubscription returns the latest non-terminal recurring subscription for a workspace.
func (r *Repository) GetActiveBillingSubscription(ctx context.Context, wsID uuid.UUID) (*BillingSubscriptionRecord, error) {
	if r == nil || r.client == nil || wsID == uuid.Nil {
		return nil, nil
	}
	var rec BillingSubscriptionRecord
	var found bool
	err := r.client.ExecWithTenant(ctx, wsID, func(pgTx pgx.Tx) error {
		scanErr := pgTx.QueryRow(ctx, `
			SELECT id, workspace_id, subscription_id, COALESCE(plan_id, ''), COALESCE(plan_tier, 'TEAM'),
			       COALESCE(billing_interval, 'monthly'), GREATEST(COALESCE(seat_count, 1), 1),
			       COALESCE(status, 'created'), current_start, current_end, cancelled_at, created_at, updated_at
			FROM billing_subscriptions
			WHERE workspace_id = $1
			  AND LOWER(status) IN ('created', 'authenticated', 'active', 'pending')
			ORDER BY updated_at DESC
			LIMIT 1;
		`, wsID).Scan(
			&rec.ID, &rec.WorkspaceID, &rec.SubscriptionID, &rec.PlanID, &rec.PlanTier,
			&rec.BillingInterval, &rec.SeatCount, &rec.Status, &rec.CurrentStart, &rec.CurrentEnd,
			&rec.CancelledAt, &rec.CreatedAt, &rec.UpdatedAt,
		)
		if scanErr == nil {
			found = true
			return nil
		}
		if errors.Is(scanErr, pgx.ErrNoRows) {
			return nil
		}
		return scanErr
	})
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, nil
	}
	return &rec, nil
}

// ClaimBillingUpgrade atomically claims an order for upgrade processing, preventing duplicate webhook/checkout races.
func (r *Repository) ClaimBillingUpgrade(ctx context.Context, wsID uuid.UUID, orderID string) (bool, error) {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return true, nil
	}
	query := `
		UPDATE billing_transactions
		SET status = 'processing_upgrade', updated_at = NOW()
		WHERE workspace_id = $1 AND order_id = $2 AND status != 'captured' AND status != 'processing_upgrade';
	`
	var rowsAffected int64
	err := r.client.ExecWithTenant(ctx, wsID, func(pgTx pgx.Tx) error {
		tag, err := pgTx.Exec(ctx, query, wsID, orderID)
		if err == nil {
			rowsAffected = tag.RowsAffected()
		}
		return err
	})
	return rowsAffected > 0, err
}

// ListPendingReconciliationTransactions retrieves billing transactions stuck in 'created' or 'processing_upgrade' older than the specified duration for automated ledger reconciliation.
func (r *Repository) ListPendingReconciliationTransactions(ctx context.Context, olderThan time.Duration, limit int) ([]models.BillingTransaction, error) {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return nil, nil
	}
	if limit <= 0 {
		limit = 50
	}
	cutoff := time.Now().UTC().Add(-olderThan)
	query := `
		SELECT id, workspace_id, provider, order_id, COALESCE(payment_id, ''), COALESCE(signature, ''),
		       amount, currency, plan_tier, COALESCE(billing_interval, 'monthly'), COALESCE(quantity, 1), status, COALESCE(receipt, ''), created_at, updated_at
		FROM billing_transactions
		WHERE (status = 'created' OR status = 'processing_upgrade')
		  AND created_at <= $1
		ORDER BY created_at ASC
		LIMIT $2;
	`
	var transactions []models.BillingTransaction
	err := r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, query, cutoff, limit)
		if err != nil {
			return err
		}
		defer rows.Close()

		for rows.Next() {
			var t models.BillingTransaction
			if err := rows.Scan(
				&t.ID, &t.WorkspaceID, &t.Provider, &t.OrderID, &t.PaymentID, &t.Signature,
				&t.Amount, &t.Currency, &t.PlanTier, &t.BillingInterval, &t.Quantity, &t.Status, &t.Receipt, &t.CreatedAt, &t.UpdatedAt,
			); err != nil {
				return err
			}
			transactions = append(transactions, t)
		}
		return rows.Err()
	})
	return transactions, err
}

// ReconcileTransactionLedger records an automated reconciliation audit entry and updates the transaction status in the ledger.
func (r *Repository) ReconcileTransactionLedger(ctx context.Context, wsID uuid.UUID, orderID, paymentID, reconciledStatus, notes string) error {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return nil
	}
	query := `
		UPDATE billing_transactions
		SET status = $1, payment_id = CASE WHEN $2 != '' THEN $2 ELSE payment_id END, updated_at = NOW()
		WHERE workspace_id = $3 AND order_id = $4
		  AND status NOT IN ('refunded', 'disputed', 'chargeback', 'amount_mismatch_fraud', 'currency_mismatch_fraud', 'cancelled');
	`
	// audit_logs columns are: id, workspace_id, actor_id, actor_email,
	// ip_address, action, target_type, target_id, metadata, created_at.
	//
	// This statement previously named `actor_name` and `payload`, neither of
	// which has ever existed on the table, so the billing reconciliation audit
	// write failed at runtime. The actor is already identified by actor_email
	// ('system:reconciliation'), so the display name is preserved inside the
	// metadata document rather than in a column that does not exist.
	auditQuery := `
		INSERT INTO audit_logs (id, workspace_id, actor_email, action, target_type, target_id, metadata, created_at)
		VALUES ($1, $2, 'system:reconciliation', 'billing.reconcile', 'billing_transaction', $3, $4::jsonb, NOW());
	`
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, query, reconciledStatus, paymentID, wsID, orderID)
		if err != nil {
			return err
		}
		if reconciledStatus == "captured" && tag.RowsAffected() == 0 {
			var existingStatus string
			if sErr := tx.QueryRow(ctx, `SELECT status FROM billing_transactions WHERE workspace_id = $1 AND order_id = $2 LIMIT 1`, wsID, orderID).Scan(&existingStatus); sErr == nil && existingStatus != "captured" {
				return fmt.Errorf("refusing to reconcile terminal/flagged transaction %s (status=%s) to captured", orderID, existingStatus)
			}
		}
		if reconciledStatus == "captured" {
			var creditUSD float64
			var creditStatus string
			isCreditOrder := false
			if cErr := tx.QueryRow(ctx, `
				SELECT COALESCE(credit_usd::float8, 0), COALESCE(status, '')
				FROM billing_credit_checkout_orders
				WHERE workspace_id = $1 AND order_id = $2 AND credit_usd > 0
				FOR UPDATE;
			`, wsID, orderID).Scan(&creditUSD, &creditStatus); cErr == nil && creditUSD > 0 {
				isCreditOrder = true
			} else if cErr != nil && !errors.Is(cErr, pgx.ErrNoRows) {
				return fmt.Errorf("failed locking billing_credit_checkout_orders for reconciliation: %w", cErr)
			}

			if isCreditOrder {
				if creditStatus != "paid" && paymentID != "" {
					creditCents := int(math.Round(creditUSD * 100.0))
					if creditCents > 0 {
						queryLedger := `
							INSERT INTO org_credit_ledger (workspace_id, order_id, payment_id, delta_credits, reason)
							VALUES ($1, $2, $3, $4, 'RAZORPAY_RECONCILIATION_CAPTURE')
							ON CONFLICT (payment_id) DO NOTHING;
						`
						if _, err := tx.Exec(ctx, queryLedger, wsID, orderID, paymentID, creditCents); err != nil {
							return fmt.Errorf("failed recording reconciled credit ledger entry: %w", err)
						}
					}
					if _, err := tx.Exec(ctx, `
						UPDATE billing_credit_checkout_orders
						SET status = 'paid', payment_id = $3, completed_at = NOW()
						WHERE workspace_id = $1 AND order_id = $2;
					`, wsID, orderID, paymentID); err != nil {
						return fmt.Errorf("failed marking reconciled credit checkout order paid: %w", err)
					}
				}
			} else {
				var rawTier, billingInterval string
				var txQty int
				txErr := tx.QueryRow(ctx, `
					SELECT COALESCE(NULLIF(TRIM(plan_tier), ''), 'TEAM'),
					       COALESCE(NULLIF(TRIM(billing_interval), ''), 'monthly'),
					       GREATEST(COALESCE(quantity, 1), 1)
					FROM billing_transactions
					WHERE workspace_id = $1 AND order_id = $2
					FOR UPDATE;
				`, wsID, orderID).Scan(&rawTier, &billingInterval, &txQty)
				if txErr != nil && !errors.Is(txErr, pgx.ErrNoRows) {
					return fmt.Errorf("failed locking billing_transactions for reconciliation: %w", txErr)
				}
				if rawTier == "" {
					rawTier = "TEAM"
				}
				if txQty < 1 {
					txQty = 1
				}

				var subEnd *time.Time
				if strings.HasPrefix(orderID, "sub_order_") {
					subID := strings.TrimPrefix(orderID, "sub_order_")
					var subTier, subInterval string
					var subSeats int
					var currentEnd *time.Time
					if sErr := tx.QueryRow(ctx, `
						SELECT COALESCE(NULLIF(TRIM(plan_tier), ''), ''),
						       COALESCE(NULLIF(TRIM(billing_interval), ''), ''),
						       COALESCE(seat_count, 0),
						       current_end
						FROM billing_subscriptions
						WHERE workspace_id = $1 AND subscription_id = $2
						LIMIT 1;
					`, wsID, subID).Scan(&subTier, &subInterval, &subSeats, &currentEnd); sErr == nil {
						if subTier != "" {
							rawTier = subTier
						}
						if subInterval != "" {
							billingInterval = subInterval
						}
						if subSeats > txQty {
							txQty = subSeats
						}
						if currentEnd != nil && currentEnd.After(time.Now().UTC()) {
							subEnd = currentEnd
						}
					}
				}

				planTier := string(license.NormalizeTier(license.LicenseTier(rawTier)))
				billingInterval = normalizeSubscriptionInterval(billingInterval)

				var dbMaxSeats int
				var dbFeaturesJSON []byte
				cfgErr := tx.QueryRow(ctx, `
					SELECT max_seats, features_enabled
					FROM plan_configurations
					WHERE tier = $1
					LIMIT 1;
				`, planTier).Scan(&dbMaxSeats, &dbFeaturesJSON)

				totalSeats := txQty
				var featuresJSON []byte
				if cfgErr == nil {
					if planTier == string(license.TierTeam) {
						if dbMaxSeats > 0 {
							totalSeats = dbMaxSeats * txQty
						} else {
							totalSeats = txQty
						}
					} else if dbMaxSeats > totalSeats {
						totalSeats = dbMaxSeats
					}
					if len(dbFeaturesJSON) > 0 && string(dbFeaturesJSON) != "null" {
						featuresJSON = dbFeaturesJSON
					}
				}
				if len(featuresJSON) == 0 {
					featuresJSON, _ = json.Marshal(defaultFeaturesForTier(planTier))
				}

				now := time.Now().UTC()
				expiresAt := now.AddDate(0, 1, 0)
				if billingInterval == "annual" {
					expiresAt = now.AddDate(1, 0, 0)
				}
				if subEnd != nil && subEnd.After(expiresAt) {
					expiresAt = *subEnd
				}

				licenseKey := fmt.Sprintf("SUB-%s-%s", strings.ToUpper(planTier), wsID.String())
				queryLicense := `
					INSERT INTO organization_licenses (
						id, workspace_id, license_key, organization_name, plan_tier,
						total_seats, allocated_seats, expires_at, is_air_gapped, features_enabled,
						activated_at, updated_at
					) VALUES ($1, $2, $3, $4, $5, $6, 1, $7, false, $8, now(), now())
					ON CONFLICT (license_key) DO UPDATE SET
						plan_tier = EXCLUDED.plan_tier,
						total_seats = EXCLUDED.total_seats,
						expires_at = EXCLUDED.expires_at,
						features_enabled = EXCLUDED.features_enabled,
						dunning_state = 'good_standing',
						dunning_grace_end = NULL,
						updated_at = now();
				`
				if _, err := tx.Exec(ctx, queryLicense, uuid.New(), wsID, licenseKey, planTier+" Plan", planTier, totalSeats, expiresAt, string(featuresJSON)); err != nil {
					return fmt.Errorf("failed upserting reconciled organization license: %w", err)
				}
				if err := upsertBillingSeats(ctx, tx, wsID, planTier, totalSeats, expiresAt); err != nil {
					return fmt.Errorf("failed upserting reconciled billing seats: %w", err)
				}
			}
		}
		payload, _ := json.Marshal(map[string]any{
			"actor_name": "Ledger Reconciliation Engine",
			"order_id":   orderID,
			"status":     reconciledStatus,
			"notes":      notes,
		})
		_, err = tx.Exec(ctx, auditQuery, uuid.New(), wsID, orderID, string(payload))
		return err
	})
	if err == nil {
		r.InvalidateWorkspaceCache(ctx, wsID, "license", "plan_details", "capabilities", "checklist")
	}
	return err
}
