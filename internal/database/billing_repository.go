package database

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/scandrix/backend/internal/cache"
	"github.com/scandrix/backend/internal/enterprise/license"
	"github.com/scandrix/backend/pkg/models"
)

// RecordTokenUsage logs token consumption for billing and usage caps.
func (r *Repository) RecordTokenUsage(ctx context.Context, wsID uuid.UUID, reviewID *uuid.UUID, promptTokens, completionTokens int64, costUSD float64) error {
	if r == nil || r.client == nil {
		return nil
	}

	query := `
		INSERT INTO token_usage_records (id, workspace_id, review_id, prompt_tokens, completion_tokens, cost_usd, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, now());
	`
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, query, uuid.New(), wsID, reviewID, promptTokens, completionTokens, costUSD)
		return err
	})
	if err == nil {
		r.InvalidateWorkspaceCache(ctx, wsID, "plan_details")
	}
	return err
}

// GetWorkspaceUsage calculates aggregated token usage and cost for a given time window.
func (r *Repository) GetWorkspaceUsage(ctx context.Context, wsID uuid.UUID, since time.Time) (promptTokens, completionTokens int64, costUSD float64, err error) {
	if r == nil || r.client == nil {
		return 0, 0, 0, nil
	}

	query := `
		SELECT COALESCE(SUM(prompt_tokens), 0), COALESCE(SUM(completion_tokens), 0), COALESCE(SUM(cost_usd), 0)
		FROM token_usage_records
		WHERE workspace_id = $1 AND created_at >= $2;
	`
	err = r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, query, wsID, since).Scan(&promptTokens, &completionTokens, &costUSD)
	})
	return promptTokens, completionTokens, costUSD, err
}

// UpdateSpendLimit updates the monthly spend limit for a workspace.
func (r *Repository) UpdateSpendLimit(ctx context.Context, wsID uuid.UUID, limitUSD float64) error {
	if r == nil || r.client == nil {
		return nil
	}

	query := `
		INSERT INTO workspace_spend_limits (workspace_id, monthly_spend_limit_usd, updated_at)
		VALUES ($1, $2, now())
		ON CONFLICT (workspace_id) DO UPDATE
		SET monthly_spend_limit_usd = EXCLUDED.monthly_spend_limit_usd, updated_at = now();
	`
	return r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, query, wsID, limitUSD)
		return err
	})
}

// GetSpendLimit retrieves the configured monthly spend limit.
func (r *Repository) GetSpendLimit(ctx context.Context, wsID uuid.UUID) (float64, error) {
	if r == nil || r.client == nil {
		return 50.00, nil
	}

	query := `SELECT monthly_spend_limit_usd FROM workspace_spend_limits WHERE workspace_id = $1;`
	var limit float64
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, query, wsID).Scan(&limit)
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return 50.00, nil
		}
		return 0, err
	}
	return limit, nil
}

// GetActiveLicense retrieves the active enterprise license for a workspace.
func (r *Repository) GetActiveLicense(ctx context.Context, wsID uuid.UUID) (*models.OrganizationLicense, error) {
	if r == nil || r.client == nil {
		return nil, nil
	}

	cKey := wsCacheKey(wsID, "license")
	if cached, ok := cache.GetJSON[models.OrganizationLicense](ctx, r.cache, cKey); ok {
		return &cached, nil
	}

	query := `
		SELECT id, workspace_id, license_key, organization_name, plan_tier, total_seats, allocated_seats, expires_at, is_air_gapped, features_enabled, activated_at, updated_at
		FROM organization_licenses
		WHERE workspace_id = $1
		ORDER BY activated_at DESC
		LIMIT 1;
	`
	var lic models.OrganizationLicense
	var featuresJSON []byte
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, query, wsID).Scan(
			&lic.ID, &lic.WorkspaceID, &lic.LicenseKey, &lic.OrganizationName,
			&lic.PlanTier, &lic.TotalSeats, &lic.AllocatedSeats, &lic.ExpiresAt,
			&lic.IsAirGapped, &featuresJSON, &lic.ActivatedAt, &lic.UpdatedAt,
		)
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	_ = json.Unmarshal(featuresJSON, &lic.FeaturesEnabled)
	if !lic.IsAirGapped && r.cache != nil {
		// Never store raw signed license tokens in Redis for air-gapped licenses.
		redacted := lic
		redacted.LicenseKey = ""
		cache.SetJSON(ctx, r.cache, cKey, redacted, 45*time.Second)
	}
	return &lic, nil
}

// ActivateLicense stores or updates an enterprise license in PostgreSQL.
func (r *Repository) ActivateLicense(ctx context.Context, wsID uuid.UUID, licenseKey, orgName, planTier string, totalSeats int, expiresAt time.Time, features []string) error {
	if r == nil || r.client == nil {
		return fmt.Errorf("database unavailable")
	}

	featuresJSON, _ := json.Marshal(features)
	query := `
		INSERT INTO organization_licenses (id, workspace_id, license_key, organization_name, plan_tier, total_seats, allocated_seats, expires_at, is_air_gapped, features_enabled, activated_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, 1, $7, false, $8, now(), now())
		ON CONFLICT (license_key) DO UPDATE
		SET plan_tier = EXCLUDED.plan_tier,
		    total_seats = EXCLUDED.total_seats,
		    expires_at = EXCLUDED.expires_at,
		    features_enabled = EXCLUDED.features_enabled,
		    activated_at = EXCLUDED.activated_at,
		    scheduled_plan_tier = NULL,
		    scheduled_effective_at = NULL,
		    cancelled_at = NULL,
		    dunning_state = 'good_standing',
		    dunning_grace_end = NULL,
		    dunning_attempts = 0,
		    updated_at = now();
	`
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, query, uuid.New(), wsID, licenseKey, orgName, planTier, totalSeats, expiresAt, string(featuresJSON))
		return err
	})
	if err == nil {
		r.InvalidateWorkspaceCache(ctx, wsID, "license", "plan_details", "capabilities", "checklist")
	}
	return err
}

// ErrDuplicateOrderIdempotency is returned when an order creation collides
// with an existing non-null (workspace_id, idempotency_key) entry.
var ErrDuplicateOrderIdempotency = errors.New("duplicate checkout order idempotency key")

// RecordBillingTransaction stores a checkout or webhook transaction in PostgreSQL.
func (r *Repository) RecordBillingTransaction(ctx context.Context, tx *models.BillingTransaction) error {
	if r == nil || r.client == nil {
		return nil
	}
	if tx.ID == uuid.Nil {
		tx.ID = uuid.New()
	}

	interval := tx.BillingInterval
	if interval == "" {
		interval = "monthly"
	}
	quantity := tx.Quantity
	if quantity <= 0 {
		quantity = 1
	}

	query := `
		INSERT INTO billing_transactions (
			id, workspace_id, provider, order_id, payment_id, signature,
			amount, currency, plan_tier, billing_interval, quantity, status, receipt, idempotency_key, created_at, updated_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, NULLIF(btrim($14), ''), now(), now())
		ON CONFLICT (id) DO UPDATE SET
			payment_id = EXCLUDED.payment_id,
			signature = EXCLUDED.signature,
			quantity = EXCLUDED.quantity,
			status = EXCLUDED.status,
			updated_at = now();
	`
	err := r.client.ExecWithTenant(ctx, tx.WorkspaceID, func(pgTx pgx.Tx) error {
		_, err := pgTx.Exec(ctx, query,
			tx.ID, tx.WorkspaceID, tx.Provider, tx.OrderID, tx.PaymentID, tx.Signature,
			tx.Amount, tx.Currency, tx.PlanTier, interval, quantity, tx.Status, tx.Receipt, tx.IdempotencyKey,
		)
		return err
	})
	if err != nil && isUniqueViolation(err) {
		return fmt.Errorf("%w: %v", ErrDuplicateOrderIdempotency, err)
	}
	return err
}

// GetBillingTransactionByIdempotencyKey fetches a stored checkout order matching a client Idempotency-Key.
func (r *Repository) GetBillingTransactionByIdempotencyKey(ctx context.Context, wsID uuid.UUID, idempotencyKey string) (*models.BillingTransaction, error) {
	if r == nil || r.client == nil || wsID == uuid.Nil {
		return nil, nil
	}
	trimmed := strings.TrimSpace(idempotencyKey)
	if trimmed == "" {
		return nil, nil
	}
	query := `
		SELECT id, workspace_id, provider, order_id, COALESCE(payment_id, ''), COALESCE(signature, ''),
		       amount, currency, plan_tier, COALESCE(billing_interval, 'monthly'), COALESCE(quantity, 1),
		       status, COALESCE(receipt, ''), COALESCE(idempotency_key, ''), created_at, updated_at
		FROM billing_transactions
		WHERE workspace_id = $1 AND idempotency_key = $2
		LIMIT 1;
	`
	var t models.BillingTransaction
	err := r.client.ExecWithTenant(ctx, wsID, func(pgTx pgx.Tx) error {
		return pgTx.QueryRow(ctx, query, wsID, trimmed).Scan(
			&t.ID, &t.WorkspaceID, &t.Provider, &t.OrderID, &t.PaymentID, &t.Signature,
			&t.Amount, &t.Currency, &t.PlanTier, &t.BillingInterval, &t.Quantity,
			&t.Status, &t.Receipt, &t.IdempotencyKey, &t.CreatedAt, &t.UpdatedAt,
		)
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	return &t, nil
}

// UpdateBillingTransactionStatus updates the status and payment ID of an order.
func (r *Repository) UpdateBillingTransactionStatus(ctx context.Context, wsID uuid.UUID, orderID, paymentID, signature, status string) error {
	if r == nil || r.client == nil {
		return nil
	}

	query := `
		UPDATE billing_transactions
		SET payment_id = COALESCE(NULLIF($1, ''), payment_id),
		    signature = COALESCE(NULLIF($2, ''), signature),
		    status = CASE WHEN status = 'captured' THEN status ELSE $3 END,
		    updated_at = now()
		WHERE workspace_id = $4 AND order_id = $5;
	`
	return r.client.ExecWithTenant(ctx, wsID, func(pgTx pgx.Tx) error {
		_, err := pgTx.Exec(ctx, query, paymentID, signature, status, wsID, orderID)
		return err
	})
}

// UpgradeWorkspacePlan updates the active organization license and seat table to reflect a purchased plan.
func (r *Repository) UpgradeWorkspacePlan(ctx context.Context, wsID uuid.UUID, planTier string, maxSeats int, expiresAt time.Time, features []string) error {
	if r == nil || r.client == nil {
		return nil
	}

	featuresJSON, _ := json.Marshal(features)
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
			activated_at = EXCLUDED.activated_at,
			scheduled_plan_tier = NULL,
			scheduled_effective_at = NULL,
			cancelled_at = NULL,
			expiring_email_sent_at = NULL,
			renewal_reminder_stage = 0,
			dunning_state = 'good_standing',
			dunning_grace_end = NULL,
			dunning_attempts = 0,
			updated_at = now();
	`

	err := r.client.ExecWithTenant(ctx, wsID, func(pgTx pgx.Tx) error {
		if _, err := pgTx.Exec(ctx, queryLicense, uuid.New(), wsID, licenseKey, planTier+" Plan", planTier, maxSeats, expiresAt, string(featuresJSON)); err != nil {
			return err
		}
		return upsertBillingSeats(ctx, pgTx, wsID, planTier, maxSeats, expiresAt)
	})
	if err == nil {
		r.InvalidateWorkspaceCache(ctx, wsID, "license", "plan_details", "capabilities", "checklist")
	}
	return err
}

// ScheduleWorkspaceDowngrade schedules a plan downgrade to take effect at the end of the current paid period.
func (r *Repository) ScheduleWorkspaceDowngrade(ctx context.Context, wsID uuid.UUID, targetTier string, effectiveAt time.Time) error {
	if r == nil || r.client == nil {
		return nil
	}
	err := r.client.ExecWithTenant(ctx, wsID, func(pgTx pgx.Tx) error {
		var targetLicenseID uuid.UUID
		if qErr := pgTx.QueryRow(ctx, `
			SELECT id FROM organization_licenses
			WHERE workspace_id = $1
			ORDER BY activated_at DESC
			LIMIT 1
			FOR UPDATE;
		`, wsID).Scan(&targetLicenseID); qErr != nil {
			if errors.Is(qErr, pgx.ErrNoRows) {
				return nil
			}
			return qErr
		}
		_, uErr := pgTx.Exec(ctx, `
			UPDATE organization_licenses
			SET scheduled_plan_tier = $2,
			    scheduled_effective_at = $3,
			    updated_at = now()
			WHERE id = $1;
		`, targetLicenseID, strings.ToUpper(strings.TrimSpace(targetTier)), effectiveAt)
		return uErr
	})
	if err == nil {
		r.InvalidateWorkspaceCache(ctx, wsID, "license", "plan_details", "capabilities", "checklist")
	}
	return err
}

// DowngradeWorkspacePlanWithCredit atomically downgrades the license and posts proration credits to org_credit_ledger.
func (r *Repository) DowngradeWorkspacePlanWithCredit(ctx context.Context, wsID uuid.UUID, planTier string, maxSeats int, expiresAt time.Time, features []string, orderID, paymentID string, deltaCreditsUSD int, reason string) error {
	if r == nil || r.client == nil {
		return nil
	}
	featuresJSON, _ := json.Marshal(features)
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
			activated_at = EXCLUDED.activated_at,
			scheduled_plan_tier = NULL,
			scheduled_effective_at = NULL,
			updated_at = now();
	`
	queryLedger := `
		INSERT INTO org_credit_ledger (workspace_id, order_id, payment_id, delta_credits, reason, created_at)
		VALUES ($1, $2, $3, $4, $5, NOW())
		ON CONFLICT (payment_id) DO NOTHING;
	`
	err := r.client.ExecWithTenant(ctx, wsID, func(pgTx pgx.Tx) error {
		var lockedWS uuid.UUID
		if lockErr := pgTx.QueryRow(ctx, `SELECT id FROM workspaces WHERE id = $1 FOR UPDATE;`, wsID).Scan(&lockedWS); lockErr != nil {
			return fmt.Errorf("failed locking workspace for plan downgrade: %w", lockErr)
		}
		if _, err := pgTx.Exec(ctx, queryLicense, uuid.New(), wsID, licenseKey, planTier+" Plan", planTier, maxSeats, expiresAt, string(featuresJSON)); err != nil {
			return fmt.Errorf("failed upserting downgraded license: %w", err)
		}
		if err := upsertBillingSeats(ctx, pgTx, wsID, planTier, maxSeats, expiresAt); err != nil {
			return fmt.Errorf("failed updating downgraded seats: %w", err)
		}
		if deltaCreditsUSD > 0 {
			if _, err := pgTx.Exec(ctx, queryLedger, wsID, orderID, paymentID, deltaCreditsUSD, reason); err != nil {
				return fmt.Errorf("failed posting proration credit ledger entry: %w", err)
			}
		}
		return nil
	})
	if err == nil {
		r.InvalidateWorkspaceCache(ctx, wsID, "license", "plan_details", "capabilities", "checklist")
	}
	return err
}

// UpgradeWorkspacePlanAtomic atomically marks a billing transaction captured and elevates the organization license and seat entitlements within a single tenant transaction.
func (r *Repository) UpgradeWorkspacePlanAtomic(ctx context.Context, wsID uuid.UUID, orderID, paymentID, signature, planTier string, maxSeats int, expiresAt time.Time, features []string) error {
	_, err := r.UpgradeWorkspacePlanAtomicWithClaim(ctx, wsID, orderID, paymentID, signature, planTier, maxSeats, expiresAt, features)
	return err
}

// UpgradeWorkspacePlanAtomicWithClaim atomically locks the workspace and billing transaction
// row FOR UPDATE, transitions the order from non-captured -> 'captured', upserts the
// organization license + billing seats + credit ledger + upgrade audit log in ONE transaction,
// and returns upgraded=true strictly once across concurrent webhook /verify deliveries.
func (r *Repository) UpgradeWorkspacePlanAtomicWithClaim(ctx context.Context, wsID uuid.UUID, orderID, paymentID, signature, planTier string, maxSeats int, expiresAt time.Time, features []string) (bool, error) {
	if r == nil || r.client == nil {
		return false, nil
	}

	featuresJSON, _ := json.Marshal(features)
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
			activated_at = EXCLUDED.activated_at,
			scheduled_plan_tier = NULL,
			scheduled_effective_at = NULL,
			cancelled_at = NULL,
			expiring_email_sent_at = NULL,
			renewal_reminder_stage = 0,
			dunning_state = 'good_standing',
			dunning_grace_end = NULL,
			dunning_attempts = 0,
			updated_at = now();
	`

	upgraded := false
	err := r.client.ExecWithTenant(ctx, wsID, func(pgTx pgx.Tx) error {
		var lockedWS uuid.UUID
		if lockErr := pgTx.QueryRow(ctx, `SELECT id FROM workspaces WHERE id = $1 FOR UPDATE;`, wsID).Scan(&lockedWS); lockErr != nil {
			return fmt.Errorf("failed locking workspace for plan upgrade: %w", lockErr)
		}

		if orderID != "" {
			var currentStatus string
			rowErr := pgTx.QueryRow(ctx, `
				SELECT status
				FROM billing_transactions
				WHERE workspace_id = $1 AND order_id = $2
				FOR UPDATE;
			`, wsID, orderID).Scan(&currentStatus)
			if rowErr == nil {
				if currentStatus == "captured" {
					upgraded = false
					return nil
				}
				if _, err := pgTx.Exec(ctx, `
					UPDATE billing_transactions
					SET payment_id = COALESCE(NULLIF($1, ''), payment_id),
					    signature = COALESCE(NULLIF($2, ''), signature),
					    status = 'captured',
					    updated_at = now()
					WHERE workspace_id = $3 AND order_id = $4;
				`, paymentID, signature, wsID, orderID); err != nil {
					return fmt.Errorf("failed updating billing_transactions status to captured: %w", err)
				}
			} else if errors.Is(rowErr, pgx.ErrNoRows) {
				slog.Warn("Atomic plan upgrade could not find existing billing transaction for order", "workspace_id", wsID, "order_id", orderID)
			} else {
				return fmt.Errorf("failed locking billing_transactions row: %w", rowErr)
			}
		}

		if _, err := pgTx.Exec(ctx, queryLicense, uuid.New(), wsID, licenseKey, planTier+" Plan", planTier, maxSeats, expiresAt, string(featuresJSON)); err != nil {
			return fmt.Errorf("failed upserting organization_licenses: %w", err)
		}

		if err := upsertBillingSeats(ctx, pgTx, wsID, planTier, maxSeats, expiresAt); err != nil {
			return fmt.Errorf("failed upserting organization_billing_seats: %w", err)
		}

		if paymentID != "" {
			queryLedger := `
				INSERT INTO org_credit_ledger (workspace_id, order_id, payment_id, delta_credits, reason)
				VALUES ($1, $2, $3, 1000, 'RAZORPAY_CAPTURE')
				ON CONFLICT (payment_id) DO NOTHING;
			`
			if _, err := pgTx.Exec(ctx, queryLedger, wsID, orderID, paymentID); err != nil {
				return fmt.Errorf("failed recording credit ledger entry: %w", err)
			}
		}

		if orderID != "" {
			meta := fmt.Appendf(nil, `{"plan":"%s","order_id":"%s","payment_id":"%s"}`, planTier, orderID, paymentID)
			_, _ = pgTx.Exec(ctx, `
				INSERT INTO audit_logs (id, workspace_id, actor_id, actor_email, ip_address, action, target_type, target_id, metadata, created_at)
				VALUES ($1, $2, 'system:billing', '', '', 'workspace.plan_upgrade', 'workspace', $3, $4::jsonb, now());
			`, uuid.New(), wsID, wsID.String(), string(meta))
		}
		upgraded = true
		return nil
	})
	if err == nil && upgraded {
		r.InvalidateWorkspaceCache(ctx, wsID, "license", "plan_details", "capabilities", "checklist")
	}
	return upgraded, err
}

// Seat allocation is one row per workspace.
//
// The original statement used ON CONFLICT (id) DO NOTHING with a freshly
// generated uuid, so the conflict could never fire and every checkout retry or
// duplicate webhook inserted another row for the same workspace.
//
// This is deliberately UPDATE-then-INSERT rather than
// ON CONFLICT (workspace_id) DO UPDATE: an ON CONFLICT clause naming a column
// requires a unique index on it, which migration 046 adds. That couples the
// deploy order -- code before migration fails with SQLSTATE 42P10 (no matching
// unique or exclusion constraint), and migration before code fails on the very
// duplicate it introduces. These two statements behave identically whether or
// not the index is present, so either can ship first.
//
// byok_enabled is read from plan_configurations rather than hardcoded true.
// LiveQuotaStatus.BYOKEnabled is sourced from this column, and
// usage_controller computes isExhausted as
// !quota.BYOKEnabled && limit > 0 && used >= limit -- a literal true made
// isExhausted permanently false, so a workspace past its token ceiling was
// never reported as exhausted. COALESCE(..., false) fails closed when a tier
// has no configuration row.
const (
	updateSeats = `
		UPDATE organization_billing_seats
		SET tier = $2::varchar,
		    max_seats = $3,
		    allocated_seats = GREATEST(allocated_seats, 1),
		    byok_enabled = COALESCE((SELECT byok_allowed FROM plan_configurations WHERE tier = $2::varchar), false),
		    dora_enabled = COALESCE((SELECT byok_allowed FROM plan_configurations WHERE tier = $2::varchar), false),
		    active_until = $4,
		    updated_at = now()
		WHERE workspace_id = $1;
	`

	insertSeats = `
		INSERT INTO organization_billing_seats (
			id, workspace_id, tier, max_seats, allocated_seats, byok_enabled, dora_enabled, active_until, created_at, updated_at
		) VALUES (
			$1, $2, $3, $4, 1,
			COALESCE((SELECT byok_allowed FROM plan_configurations WHERE tier = $3::varchar), false),
			COALESCE((SELECT byok_allowed FROM plan_configurations WHERE tier = $3::varchar), false),
			$5, now(), now()
		);
	`
)

// upsertBillingSeats writes the workspace seat allocation inside an existing
// tenant transaction. See the updateSeats/insertSeats definitions for why this
// is UPDATE-then-INSERT instead of a single ON CONFLICT statement.
func upsertBillingSeats(ctx context.Context, pgTx pgx.Tx, wsID uuid.UUID, planTier string, maxSeats int, expiresAt time.Time) error {
	tag, err := pgTx.Exec(ctx, updateSeats, wsID, planTier, maxSeats, expiresAt)
	if err != nil {
		return fmt.Errorf("failed updating organization_billing_seats: %w", err)
	}
	if tag.RowsAffected() > 0 {
		return nil
	}
	if _, err := pgTx.Exec(ctx, insertSeats, uuid.New(), wsID, planTier, maxSeats, expiresAt); err != nil {
		return fmt.Errorf("failed inserting organization_billing_seats: %w", err)
	}
	return nil
}

// GetPlanConfiguration fetches dynamic plan pricing and quotas from PostgreSQL.
func (r *Repository) GetPlanConfiguration(ctx context.Context, tier string) (*models.PlanConfiguration, error) {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return nil, nil
	}

	normTier := string(license.NormalizeTier(license.LicenseTier(tier)))
	if cachedPlans, ok := cache.GetJSON[[]models.PlanConfiguration](ctx, r.cache, "scandrix:v1:global:billing:plans"); ok {
		for i := range cachedPlans {
			if cachedPlans[i].Tier == normTier {
				copyPlan := cachedPlans[i]
				return &copyPlan, nil
			}
		}
	}
	if cachedPlan, ok := cache.GetJSON[models.PlanConfiguration](ctx, r.cache, "scandrix:v1:global:billing:plan:"+normTier); ok {
		return &cachedPlan, nil
	}

	query := `
		SELECT tier, display_name, amount_inr, amount_usd,
		       annual_amount_inr, annual_amount_usd,
		       monthly_tokens, burst_limit_per_min, max_seats, max_repositories, max_concurrent_reviews,
		       byok_allowed, sort_order, self_serve, allocated_models, features_enabled,
		       created_at, updated_at
		FROM plan_configurations
		WHERE tier = $1;
	`
	var plan models.PlanConfiguration
	var modelsJSON, featuresJSON []byte

	err := r.client.Pool.QueryRow(ctx, query, normTier).Scan(
		&plan.Tier, &plan.DisplayName, &plan.AmountINR, &plan.AmountUSD,
		&plan.AnnualAmountINR, &plan.AnnualAmountUSD,
		&plan.MonthlyTokens, &plan.BurstLimitPerMin, &plan.MaxSeats,
		&plan.MaxRepositories, &plan.MaxConcurrentReviews, &plan.BYOKAllowed,
		&plan.SortOrder, &plan.SelfServe,
		&modelsJSON, &featuresJSON, &plan.CreatedAt, &plan.UpdatedAt,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}

	_ = json.Unmarshal(modelsJSON, &plan.AllocatedModels)
	_ = json.Unmarshal(featuresJSON, &plan.FeaturesEnabled)
	cache.SetJSON(ctx, r.cache, "scandrix:v1:global:billing:plan:"+normTier, plan, 10*time.Minute)
	return &plan, nil
}

// ListPlanConfigurations returns all active subscription plans from PostgreSQL.
func (r *Repository) ListPlanConfigurations(ctx context.Context) ([]models.PlanConfiguration, error) {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return nil, nil
	}

	if cached, ok := cache.GetJSON[[]models.PlanConfiguration](ctx, r.cache, "scandrix:v1:global:billing:plans"); ok && len(cached) > 0 {
		return cached, nil
	}

	// Ordered by the explicit sort_order column (migration 030), not by
	// amount_inr. Deriving presentation order from price meant a discount or a
	// currency re-denomination silently reordered the public pricing table —
	// which is how ENTERPRISE (seeded at ₹9,999) came to render above SCALE
	// (₹24,990). tier is the tiebreaker so the order is total and stable.
	query := `
		SELECT tier, display_name, amount_inr, amount_usd,
		       annual_amount_inr, annual_amount_usd,
		       monthly_tokens,
		       burst_limit_per_min, max_seats, max_repositories, max_concurrent_reviews,
		       byok_allowed, sort_order, self_serve, allocated_models, features_enabled,
		       created_at, updated_at
		FROM plan_configurations
		ORDER BY sort_order ASC, tier ASC;
	`
	rows, err := r.client.Pool.Query(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var plans []models.PlanConfiguration
	for rows.Next() {
		var plan models.PlanConfiguration
		var modelsJSON, featuresJSON []byte
		if err := rows.Scan(
			&plan.Tier, &plan.DisplayName, &plan.AmountINR, &plan.AmountUSD,
			&plan.AnnualAmountINR, &plan.AnnualAmountUSD,
			&plan.MonthlyTokens, &plan.BurstLimitPerMin, &plan.MaxSeats,
			&plan.MaxRepositories, &plan.MaxConcurrentReviews, &plan.BYOKAllowed,
			&plan.SortOrder, &plan.SelfServe,
			&modelsJSON, &featuresJSON, &plan.CreatedAt, &plan.UpdatedAt,
		); err != nil {
			return nil, err
		}
		_ = json.Unmarshal(modelsJSON, &plan.AllocatedModels)
		_ = json.Unmarshal(featuresJSON, &plan.FeaturesEnabled)
		plans = append(plans, plan)
	}
	if len(plans) > 0 {
		cache.SetJSON(ctx, r.cache, "scandrix:v1:global:billing:plans", plans, 10*time.Minute)
	}
	return plans, nil
}

// GetWorkspacePlanDetails queries the real license, database-configured quotas, and aggregated token consumption.
func (r *Repository) GetWorkspacePlanDetails(ctx context.Context, wsID uuid.UUID) (*models.WorkspacePlanDetails, error) {
	if r == nil || r.client == nil {
		return nil, nil
	}

	cKey := wsCacheKey(wsID, "plan_details")
	if cached, ok := cache.GetJSON[models.WorkspacePlanDetails](ctx, r.cache, cKey); ok {
		return &cached, nil
	}

	// 1. Fetch active license
	lic, err := r.GetActiveLicense(ctx, wsID)
	if err != nil {
		return nil, err
	}

	activeTier := "COMMUNITY"
	orgName := "Free Workspace"
	totalSeats := license.QuotaCommunity.MaxSeats
	allocatedSeats := 1
	var expiresAt time.Time
	features := []string{
		"automated_reviews", "custom_rules_10", "plugins_3",
		"unlimited_repos", "unlimited_users", "byok_encryption",
		"unconditional_auto_approve", "issues_tracker",
	}
	subscriptionStatus := "ACTIVE"
	isExpired := false

	if lic != nil {
		// NormalizeTier is the single tier mapping, shared with
		// GetPlanConfiguration. The local switch this replaced omitted DEVELOPER, so
		// every workspace on the DEVELOPER plan fell through to COMMUNITY and was
		// served the free tier's quotas, models and entitlements. It also disagreed
		// with NormalizeTier on STARTER.
		rawTier := string(license.NormalizeTier(license.LicenseTier(lic.PlanTier)))

		orgName = lic.OrganizationName
		totalSeats = lic.TotalSeats
		allocatedSeats = lic.AllocatedSeats
		expiresAt = lic.ExpiresAt
		features = lic.FeaturesEnabled

		now := time.Now().UTC()
		if rawTier != "COMMUNITY" && !lic.ExpiresAt.IsZero() && now.After(lic.ExpiresAt) {
			isExpired = true
			if now.Before(lic.ExpiresAt.Add(license.LicenseGracePeriod)) {
				// Within the shared grace period: keep tier features active, but flag grace period in UI
				subscriptionStatus = "GRACE_PERIOD"
				activeTier = rawTier
			} else {
				// Grace period exceeded: automatically downgrade to COMMUNITY tier quotas
				subscriptionStatus = "EXPIRED"
				activeTier = "COMMUNITY"
			}
		} else {
			activeTier = rawTier
		}
	}

	// 2. Fetch database plan configuration (DB as Single Source of Truth)
	planConfig, _ := r.GetPlanConfiguration(ctx, activeTier)
	defaultQuota := license.GetPlanQuota(license.LicenseTier(activeTier))
	monthlyLimit := defaultQuota.MonthlyTokens
	burstLimit := defaultQuota.BurstLimitPerMin
	maxConcurrent := defaultQuota.MaxConcurrentReviews
	allocatedModels := license.GetAllocatedModelsList(license.LicenseTier(activeTier))
	// Defaults apply when the tier has no configuration row; a present row is
	// authoritative.
	byokAllowed := true

	if planConfig != nil {
		monthlyLimit = planConfig.MonthlyTokens
		burstLimit = planConfig.BurstLimitPerMin
		allocatedModels = planConfig.AllocatedModels
		maxConcurrent = planConfig.MaxConcurrentReviews
		byokAllowed = planConfig.BYOKAllowed
		if len(planConfig.FeaturesEnabled) > 0 {
			features = planConfig.FeaturesEnabled
		}
	}

	// 3. Query real token consumption from PostgreSQL token_usage_records table in one round-trip
	startOfMonth := time.Date(time.Now().Year(), time.Now().Month(), 1, 0, 0, 0, 0, time.UTC)
	startOfMinute := time.Now().Add(-1 * time.Minute)

	var monthlyTokensUsed, burstTokensUsed int64
	_ = r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT
				COALESCE(SUM(prompt_tokens + completion_tokens), 0),
				COALESCE(SUM(prompt_tokens + completion_tokens) FILTER (WHERE created_at >= $3), 0)
			FROM token_usage_records
			WHERE workspace_id = $1 AND created_at >= $2;
		`, wsID, startOfMonth, startOfMinute).Scan(&monthlyTokensUsed, &burstTokensUsed)
	})

	details := &models.WorkspacePlanDetails{
		WorkspaceID:          wsID,
		PlanTier:             activeTier,
		OrganizationName:     orgName,
		TotalSeats:           totalSeats,
		AllocatedSeats:       allocatedSeats,
		ExpiresAt:            expiresAt,
		MonthlyTokenLimit:    monthlyLimit,
		MonthlyTokensUsed:    monthlyTokensUsed,
		BurstLimitPerMin:     burstLimit,
		BurstTokensUsed:      burstTokensUsed,
		AllocatedModels:      allocatedModels,
		FeaturesEnabled:      features,
		MaxConcurrentReviews: maxConcurrent,
		// Sourced from plan_configurations rather than hardcoded true. This value
		// gates BYOK entitlement, so reporting true unconditionally permitted
		// BYOK on tiers whose configuration disallows it.
		BYOKAllowed:        byokAllowed,
		SubscriptionStatus: subscriptionStatus,
		IsExpired:          isExpired,
	}
	cache.SetJSON(ctx, r.cache, cKey, details, 30*time.Second)
	return details, nil
}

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
				status           = EXCLUDED.status,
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
		WHERE workspace_id = $3 AND order_id = $4;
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
		if _, err := tx.Exec(ctx, query, reconciledStatus, paymentID, wsID, orderID); err != nil {
			return err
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
		_, err := tx.Exec(ctx, auditQuery, uuid.New(), wsID, orderID, string(payload))
		return err
	})
	if err == nil {
		r.InvalidateWorkspaceCache(ctx, wsID, "license", "plan_details", "capabilities", "checklist")
	}
	return err
}

// SpendLimitEvaluation holds monthly usage and configured spend limit for a workspace.
type SpendLimitEvaluation struct {
	WorkspaceID       uuid.UUID `json:"workspace_id"`
	OrganizationName  string    `json:"organization_name"`
	MonthlySpendLimit float64   `json:"monthly_spend_limit"`
	CurrentSpendUSD   float64   `json:"current_spend_usd"`
	UsagePercentage   float64   `json:"usage_percentage"`
	TotalTokensUsed   int64     `json:"total_tokens_used"`
	OwnerEmail        string    `json:"owner_email"`
}

const defaultSpendEvalPageSize = 200

type billingSystemTxRunner interface {
	ExecAsSystem(ctx context.Context, fn func(tx pgx.Tx) error) error
}

// GetWorkspacesSpendEvaluation evaluates current month spend against limits across all active workspaces
// using bounded cursor pagination (LIMIT 200) and pre-filtered indexed monthly token aggregation.
func (r *Repository) GetWorkspacesSpendEvaluation(ctx context.Context) ([]SpendLimitEvaluation, error) {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return []SpendLimitEvaluation{}, nil
	}
	return getWorkspacesSpendEvaluationPaged(ctx, r.client, defaultSpendEvalPageSize)
}

func getWorkspacesSpendEvaluationPaged(ctx context.Context, runner billingSystemTxRunner, pageSize int) ([]SpendLimitEvaluation, error) {
	if runner == nil {
		return []SpendLimitEvaluation{}, nil
	}
	if pageSize <= 0 {
		pageSize = defaultSpendEvalPageSize
	}

	nowUTC := time.Now().UTC()
	startOfMonth := time.Date(nowUTC.Year(), nowUTC.Month(), 1, 0, 0, 0, 0, time.UTC)

	var evaluations []SpendLimitEvaluation
	var cursor *uuid.UUID

	for {
		type wsRow struct {
			id   uuid.UUID
			name string
		}
		var page []wsRow

		err := runner.ExecAsSystem(ctx, func(tx pgx.Tx) error {
			rows, qErr := tx.Query(ctx, `
				SELECT id, name
				FROM workspaces
				WHERE status = 'ACTIVE'
				  AND ($1::uuid IS NULL OR id > $1)
				ORDER BY id ASC
				LIMIT $2;
			`, cursor, pageSize)
			if qErr != nil {
				return fmt.Errorf("failed querying paginated workspaces for spend evaluation: %w", qErr)
			}
			defer rows.Close()

			for rows.Next() {
				var row wsRow
				if scanErr := rows.Scan(&row.id, &row.name); scanErr != nil {
					return scanErr
				}
				page = append(page, row)
			}
			if rowsErr := rows.Err(); rowsErr != nil {
				return rowsErr
			}
			if len(page) == 0 {
				return nil
			}

			wsIDs := make([]string, 0, len(page))
			for _, w := range page {
				wsIDs = append(wsIDs, w.id.String())
			}

			spendByWS := make(map[uuid.UUID]float64, len(page))
			tokensByWS := make(map[uuid.UUID]int64, len(page))
			usageRows, uErr := tx.Query(ctx, `
				SELECT
					workspace_id,
					COALESCE(SUM(cost_usd), 0.0)::float8,
					COALESCE(SUM(prompt_tokens + completion_tokens), 0)::bigint
				FROM token_usage_records
				WHERE workspace_id = ANY($1::uuid[])
				  AND created_at >= $2
				GROUP BY workspace_id;
			`, wsIDs, startOfMonth)
			if uErr != nil {
				return fmt.Errorf("failed aggregating monthly token_usage_records batch: %w", uErr)
			}
			for usageRows.Next() {
				var wID uuid.UUID
				var spend float64
				var toks int64
				if scanErr := usageRows.Scan(&wID, &spend, &toks); scanErr != nil {
					usageRows.Close()
					return scanErr
				}
				spendByWS[wID] = spend
				tokensByWS[wID] = toks
			}
			if usageErr := usageRows.Err(); usageErr != nil {
				usageRows.Close()
				return usageErr
			}
			usageRows.Close()

			limitsByWS := make(map[uuid.UUID]float64, len(page))
			limitRows, lErr := tx.Query(ctx, `
				SELECT workspace_id, monthly_spend_limit_usd::float8
				FROM workspace_spend_limits
				WHERE workspace_id = ANY($1::uuid[]);
			`, wsIDs)
			if lErr != nil {
				return fmt.Errorf("failed querying workspace_spend_limits batch: %w", lErr)
			}
			for limitRows.Next() {
				var wID uuid.UUID
				var lim float64
				if scanErr := limitRows.Scan(&wID, &lim); scanErr != nil {
					limitRows.Close()
					return scanErr
				}
				limitsByWS[wID] = lim
			}
			if limErr := limitRows.Err(); limErr != nil {
				limitRows.Close()
				return limErr
			}
			limitRows.Close()

			ownerByWS := make(map[uuid.UUID]string, len(page))
			ownerRows, oErr := tx.Query(ctx, `
				SELECT DISTINCT ON (workspace_id)
					workspace_id,
					email
				FROM account_profiles
				WHERE workspace_id = ANY($1::uuid[])
				ORDER BY workspace_id,
					CASE WHEN UPPER(role) = 'OWNER' THEN 1 WHEN UPPER(role) = 'ADMIN' THEN 2 ELSE 3 END;
			`, wsIDs)
			if oErr != nil {
				return fmt.Errorf("failed querying workspace owner emails batch: %w", oErr)
			}
			for ownerRows.Next() {
				var wID uuid.UUID
				var email string
				if scanErr := ownerRows.Scan(&wID, &email); scanErr != nil {
					ownerRows.Close()
					return scanErr
				}
				ownerByWS[wID] = email
			}
			if ownErr := ownerRows.Err(); ownErr != nil {
				ownerRows.Close()
				return ownErr
			}
			ownerRows.Close()

			for _, w := range page {
				limit := 50.0
				if configuredLim, ok := limitsByWS[w.id]; ok {
					limit = configuredLim
				}
				spend := spendByWS[w.id]
				pct := 0.0
				if limit > 0 {
					pct = (spend / limit) * 100.0
				}
				evaluations = append(evaluations, SpendLimitEvaluation{
					WorkspaceID:       w.id,
					OrganizationName:  w.name,
					MonthlySpendLimit: limit,
					CurrentSpendUSD:   spend,
					UsagePercentage:   pct,
					TotalTokensUsed:   tokensByWS[w.id],
					OwnerEmail:        ownerByWS[w.id],
				})
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
		if len(page) < pageSize {
			break
		}
		lastID := page[len(page)-1].id
		cursor = &lastID
	}

	return evaluations, nil
}

// LiveQuotaStatus represents multi-tenant token consumption and quota thresholds.
type LiveQuotaStatus struct {
	WorkspaceID         uuid.UUID `json:"workspace_id"`
	Tier                string    `json:"tier"`
	BYOKEnabled         bool      `json:"byok_enabled"`
	MonthlyTokenLimit   int64     `json:"monthly_token_limit"`
	TokensUsedThisMonth int64     `json:"tokens_used_this_month"`
	TokensRemaining     int64     `json:"tokens_remaining"`
	PercentUsed         float64   `json:"percent_used"`
	EstimatedCostUSD    float64   `json:"estimated_cost_usd"`
	BurstLimitPerMin    int64     `json:"burst_limit_per_min"`
	BillingPeriodStart  time.Time `json:"billing_period_start"`
	BillingPeriodEnd    time.Time `json:"billing_period_end"`
}

// GetLiveTokenQuota evaluates real-time token usage against active plan allocation and spend caps.
func (r *Repository) GetLiveTokenQuota(ctx context.Context, wsID uuid.UUID) (*LiveQuotaStatus, error) {
	now := time.Now().UTC()
	startOfMonth := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	endOfMonth := startOfMonth.AddDate(0, 1, 0)

	if r == nil || r.client == nil {
		return &LiveQuotaStatus{
			WorkspaceID:         wsID,
			Tier:                "Free",
			BYOKEnabled:         false,
			MonthlyTokenLimit:   500_000,
			TokensUsedThisMonth: 0,
			TokensRemaining:     500_000,
			PercentUsed:         0,
			EstimatedCostUSD:    0,
			BurstLimitPerMin:    50_000,
			BillingPeriodStart:  startOfMonth,
			BillingPeriodEnd:    endOfMonth,
		}, nil
	}

	promptTokens, compTokens, costUSD, err := r.GetWorkspaceUsage(ctx, wsID, startOfMonth)
	if err != nil {
		return nil, err
	}
	totalUsed := promptTokens + compTokens

	// Query allocation and BYOK flag
	var tier string
	var byokEnabled bool
	allocQuery := `SELECT tier, byok_enabled FROM organization_billing_seats WHERE workspace_id = $1 LIMIT 1;`
	_ = r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, allocQuery, wsID).Scan(&tier, &byokEnabled)
	})

	if tier == "" {
		tier = "Free"
	}

	var monthlyLimit int64
	var burstLimit int64

	plan, err := r.GetPlanConfiguration(ctx, tier)
	if err == nil && plan != nil {
		monthlyLimit = plan.MonthlyTokens
		burstLimit = plan.BurstLimitPerMin
	} else {
		fallbackQuota := license.GetPlanQuota(license.LicenseTier(tier))
		monthlyLimit = fallbackQuota.MonthlyTokens
		burstLimit = fallbackQuota.BurstLimitPerMin
	}

	remaining := monthlyLimit - totalUsed
	if remaining < 0 {
		remaining = 0
	}

	pctUsed := 0.0
	if monthlyLimit > 0 {
		pctUsed = (float64(totalUsed) / float64(monthlyLimit)) * 100.0
	}

	return &LiveQuotaStatus{
		WorkspaceID:         wsID,
		Tier:                tier,
		BYOKEnabled:         byokEnabled,
		MonthlyTokenLimit:   monthlyLimit,
		TokensUsedThisMonth: totalUsed,
		TokensRemaining:     remaining,
		PercentUsed:         pctUsed,
		EstimatedCostUSD:    costUSD,
		BurstLimitPerMin:    burstLimit,
		BillingPeriodStart:  startOfMonth,
		BillingPeriodEnd:    endOfMonth,
	}, nil
}

// DailyUsageSummary holds daily token metrics for usage graphs.
type DailyUsageSummary struct {
	Date             string  `json:"date"`
	PromptTokens     int64   `json:"prompt_tokens"`
	CompletionTokens int64   `json:"completion_tokens"`
	TotalTokens      int64   `json:"total_tokens"`
	CostUSD          float64 `json:"cost_usd"`
}

// GetWorkspaceDailyUsageHistory aggregates daily token metrics for a lookback window.
func (r *Repository) GetWorkspaceDailyUsageHistory(ctx context.Context, wsID uuid.UUID, days int) ([]DailyUsageSummary, error) {
	if r == nil || r.client == nil {
		return []DailyUsageSummary{}, nil
	}
	if days <= 0 || days > 90 {
		days = 30
	}

	since := time.Now().UTC().AddDate(0, 0, -days)
	query := `
		SELECT 
			TO_CHAR(created_at, 'YYYY-MM-DD') AS day,
			COALESCE(SUM(prompt_tokens), 0) AS p_tokens,
			COALESCE(SUM(completion_tokens), 0) AS c_tokens,
			COALESCE(SUM(cost_usd), 0.0) AS daily_cost
		FROM token_usage_records
		WHERE workspace_id = $1 AND created_at >= $2
		GROUP BY TO_CHAR(created_at, 'YYYY-MM-DD')
		ORDER BY day ASC;
	`

	var summaries []DailyUsageSummary
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, query, wsID, since)
		if err != nil {
			return err
		}
		defer rows.Close()

		for rows.Next() {
			var s DailyUsageSummary
			if err := rows.Scan(&s.Date, &s.PromptTokens, &s.CompletionTokens, &s.CostUSD); err != nil {
				return err
			}
			s.TotalTokens = s.PromptTokens + s.CompletionTokens
			summaries = append(summaries, s)
		}
		return rows.Err()
	})
	return summaries, err
}

// CreditLedgerEntry represents an entry in the double-entry credit ledger.
type CreditLedgerEntry struct {
	ID           uuid.UUID `json:"id"`
	WorkspaceID  uuid.UUID `json:"workspace_id"`
	OrderID      string    `json:"order_id"`
	PaymentID    string    `json:"payment_id"`
	DeltaCredits int       `json:"delta_credits"`
	Reason       string    `json:"reason"`
	CreatedAt    time.Time `json:"created_at"`
}

// RecordCreditLedgerEntry inserts a record into org_credit_ledger idempotently based on payment_id.
func (r *Repository) RecordCreditLedgerEntry(ctx context.Context, wsID uuid.UUID, orderID, paymentID, reason string, deltaCredits int) (bool, error) {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return true, nil
	}
	query := `
		INSERT INTO org_credit_ledger (workspace_id, order_id, payment_id, delta_credits, reason, created_at)
		VALUES ($1, $2, $3, $4, $5, NOW())
		ON CONFLICT (payment_id) DO NOTHING;
	`
	var inserted bool
	err := r.client.ExecWithTenant(ctx, wsID, func(pgTx pgx.Tx) error {
		tag, err := pgTx.Exec(ctx, query, wsID, orderID, paymentID, deltaCredits, reason)
		if err == nil && tag.RowsAffected() > 0 {
			inserted = true
		}
		return err
	})
	return inserted, err
}

// GetCreditLedgerEntries retrieves all ledger entries for a workspace.
func (r *Repository) GetCreditLedgerEntries(ctx context.Context, wsID uuid.UUID) ([]CreditLedgerEntry, error) {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return nil, nil
	}
	query := `
		SELECT id, workspace_id, order_id, COALESCE(payment_id, ''), delta_credits, reason, created_at
		FROM org_credit_ledger
		WHERE workspace_id = $1
		ORDER BY created_at ASC;
	`
	var entries []CreditLedgerEntry
	err := r.client.ExecWithTenant(ctx, wsID, func(pgTx pgx.Tx) error {
		rows, err := pgTx.Query(ctx, query, wsID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var e CreditLedgerEntry
			if err := rows.Scan(&e.ID, &e.WorkspaceID, &e.OrderID, &e.PaymentID, &e.DeltaCredits, &e.Reason, &e.CreatedAt); err != nil {
				return err
			}
			entries = append(entries, e)
		}
		return rows.Err()
	})
	return entries, err
}

// RecordWebhookEvent records an incoming webhook event by event_id for idempotency.
func (r *Repository) RecordWebhookEvent(ctx context.Context, eventID, paymentID, eventType string) (bool, error) {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return true, nil
	}
	if eventID == "" {
		return true, nil
	}
	query := `
		INSERT INTO razorpay_webhook_events (event_id, payment_id, event_type, received_at)
		VALUES ($1, $2, $3, NOW())
		ON CONFLICT (event_id) DO NOTHING;
	`
	var inserted bool
	err := r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, query, eventID, paymentID, eventType)
		if err == nil && tag.RowsAffected() > 0 {
			inserted = true
		}
		return err
	})
	return inserted, err
}

// DeleteWebhookEvent removes a deduplication marker when a non-atomic decorated
// repository fails to persist its compensating outbox record.
func (r *Repository) DeleteWebhookEvent(ctx context.Context, eventID string) error {
	if r == nil || r.client == nil || r.client.Pool == nil || strings.TrimSpace(eventID) == "" {
		return nil
	}
	return r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `DELETE FROM razorpay_webhook_events WHERE event_id = $1;`, eventID)
		return err
	})
}

// EnqueueVerifiedWebhookTx atomically records event_id idempotency and enqueues the
// outbox event inside one system transaction so webhook dedup + outbox enqueue are all-or-nothing.
func (r *Repository) EnqueueVerifiedWebhookTx(ctx context.Context, eventID, paymentID, eventType string, event *models.OutboxRecord) (bool, error) {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return true, nil
	}
	if strings.TrimSpace(eventID) == "" {
		return false, errors.New("webhook event_id is required")
	}
	inserted := false
	err := r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
			INSERT INTO razorpay_webhook_events (event_id, payment_id, event_type, received_at)
			VALUES ($1, $2, $3, NOW())
			ON CONFLICT (event_id) DO NOTHING;
		`, eventID, paymentID, eventType)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			inserted = false
			return nil
		}
		inserted = true
		if event != nil && event.WorkspaceID != uuid.Nil {
			if event.ID == uuid.Nil {
				event.ID = uuid.New()
			}
			_, err = tx.Exec(ctx, `
				INSERT INTO outbox_events (id, workspace_id, event_type, payload, status, retry_count, created_at)
				VALUES ($1, $2, $3, $4, $5, 0, now())
				ON CONFLICT (id) DO NOTHING;
			`, event.ID, event.WorkspaceID, event.EventType, event.Payload, models.OutboxPending)
			if err != nil {
				return err
			}
		}
		return nil
	})
	return inserted, err
}

// RevokePaymentCredits records a clawback in the double-entry ledger and halts or downgrades the tenant.
func (r *Repository) RevokePaymentCredits(ctx context.Context, wsID uuid.UUID, orderID, paymentID, reason string, deltaCredits int) error {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return nil
	}
	queryLedger := `
		INSERT INTO org_credit_ledger (workspace_id, order_id, payment_id, delta_credits, reason, created_at)
		VALUES ($1, $2, $3, $4, $5, NOW())
		ON CONFLICT (payment_id) DO NOTHING;
	`
	queryTx := `
		UPDATE billing_transactions
		SET status = CASE WHEN $4 LIKE '%dispute%' THEN 'disputed' ELSE 'refunded' END,
		    updated_at = NOW()
		WHERE workspace_id = $1 AND (payment_id = $2 OR order_id = $3);
	`
	queryLicense := `
		UPDATE organization_licenses
		SET plan_tier = 'COMMUNITY',
		    total_seats = 0,
		    scheduled_plan_tier = NULL,
		    scheduled_effective_at = NULL,
		    updated_at = NOW()
		WHERE workspace_id = $1;
	`
	querySeats := `
		UPDATE organization_billing_seats
		SET tier = 'COMMUNITY',
		    max_seats = 0,
		    updated_at = NOW()
		WHERE workspace_id = $1;
	`
	err := r.client.ExecWithTenant(ctx, wsID, func(pgTx pgx.Tx) error {
		refundPaymentID := fmt.Sprintf("refund_%s_%s", strings.TrimSpace(paymentID), strings.TrimSpace(reason))
		if _, err := pgTx.Exec(ctx, queryLedger, wsID, orderID, refundPaymentID, -deltaCredits, reason); err != nil {
			return err
		}
		if _, err := pgTx.Exec(ctx, queryTx, wsID, paymentID, orderID, reason); err != nil {
			return err
		}
		if reason == "FULL_REFUND" || strings.Contains(strings.ToLower(reason), "dispute") {
			_, _ = pgTx.Exec(ctx, queryLicense, wsID)
			_, _ = pgTx.Exec(ctx, querySeats, wsID)
		}
		return nil
	})
	if err == nil {
		r.InvalidateWorkspaceCache(ctx, wsID, "license", "plan_details", "capabilities", "checklist")
	}
	return err
}

// MarkLicenseExpiringEmailSent records idempotently that the expiring-license renewal notice was sent.
func (r *Repository) MarkLicenseExpiringEmailSent(ctx context.Context, wsID uuid.UUID) (bool, error) {
	return r.MarkLicenseRenewalStageSent(ctx, wsID, 2)
}

// MarkLicenseRenewalStageSent idempotently advances renewal_reminder_stage to stage (1 = 7d, 2 = 1d).
func (r *Repository) MarkLicenseRenewalStageSent(ctx context.Context, wsID uuid.UUID, stage int) (bool, error) {
	if r == nil || r.client == nil || wsID == uuid.Nil || stage <= 0 {
		return false, nil
	}
	var updated bool
	err := r.client.ExecWithTenant(ctx, wsID, func(pgTx pgx.Tx) error {
		tag, err := pgTx.Exec(ctx, `
			UPDATE organization_licenses
			SET renewal_reminder_stage = GREATEST(COALESCE(renewal_reminder_stage, 0), $2),
			    expiring_email_sent_at = CASE WHEN $2 >= 2 THEN NOW() ELSE expiring_email_sent_at END,
			    updated_at = NOW()
			WHERE workspace_id = $1
			  AND UPPER(plan_tier) NOT IN ('FREE', 'COMMUNITY')
			  AND COALESCE(renewal_reminder_stage, 0) < $2
		`, wsID, stage)
		if err == nil && tag.RowsAffected() > 0 {
			updated = true
		}
		return err
	})
	return updated, err
}

// RecordWorkspacePaymentFailureDunning increments dunning attempts and sets a bounded grace window.
func (r *Repository) RecordWorkspacePaymentFailureDunning(ctx context.Context, wsID uuid.UUID, graceDays int) (int, time.Time, error) {
	if r == nil || r.client == nil || wsID == uuid.Nil {
		return 0, time.Time{}, nil
	}
	if graceDays <= 0 {
		graceDays = 7
	}
	var attempts int
	var graceEnd time.Time
	err := r.client.ExecWithTenant(ctx, wsID, func(pgTx pgx.Tx) error {
		return pgTx.QueryRow(ctx, `
			UPDATE organization_licenses
			SET dunning_attempts = dunning_attempts + 1,
			    dunning_state = CASE WHEN dunning_attempts + 1 >= 3 THEN 'restricted' ELSE 'past_due' END,
			    dunning_grace_end = COALESCE(dunning_grace_end, NOW() + ($2 || ' days')::interval),
			    updated_at = NOW()
			WHERE id = (
				SELECT id FROM organization_licenses
				WHERE workspace_id = $1
				ORDER BY activated_at DESC
				LIMIT 1
			)
			RETURNING dunning_attempts, COALESCE(dunning_grace_end, NOW())
		`, wsID, fmt.Sprintf("%d", graceDays)).Scan(&attempts, &graceEnd)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, time.Time{}, nil
	}
	if err == nil {
		r.InvalidateWorkspaceCache(ctx, wsID, "license", "plan_details", "capabilities", "checklist")
	}
	return attempts, graceEnd, err
}

// MarkWorkspaceSubscriptionCancelled marks cancellation while preserving paid entitlements until current period end.
func (r *Repository) MarkWorkspaceSubscriptionCancelled(ctx context.Context, wsID uuid.UUID, periodEnd *time.Time) (time.Time, error) {
	now := time.Now().UTC()
	if r == nil || r.client == nil || wsID == uuid.Nil {
		return now, nil
	}
	var effectiveAt time.Time
	err := r.client.ExecWithTenant(ctx, wsID, func(pgTx pgx.Tx) error {
		var curExpiry time.Time
		qErr := pgTx.QueryRow(ctx, `
			SELECT expires_at
			FROM organization_licenses
			WHERE workspace_id = $1
			ORDER BY activated_at DESC
			LIMIT 1
			FOR UPDATE
		`, wsID).Scan(&curExpiry)
		if errors.Is(qErr, pgx.ErrNoRows) {
			effectiveAt = now
			return nil
		}
		if qErr != nil {
			return qErr
		}
		if periodEnd != nil && periodEnd.After(now) {
			curExpiry = *periodEnd
		}
		if curExpiry.After(now) {
			effectiveAt = curExpiry
			if _, uErr := pgTx.Exec(ctx, `
				UPDATE organization_licenses
				SET cancelled_at = COALESCE(cancelled_at, NOW()),
				    scheduled_plan_tier = 'COMMUNITY',
				    scheduled_effective_at = $2,
				    dunning_state = 'cancelled',
				    updated_at = NOW()
				WHERE workspace_id = $1
			`, wsID, curExpiry); uErr != nil {
				return uErr
			}
			_, uErr := pgTx.Exec(ctx, `
				UPDATE billing_subscriptions
				SET status = 'cancelled',
				    cancelled_at = COALESCE(cancelled_at, NOW()),
				    current_end = COALESCE($2, current_end),
				    updated_at = NOW()
				WHERE workspace_id = $1 AND LOWER(status) <> 'halted';
			`, wsID, curExpiry)
			return uErr
		}
		effectiveAt = now
		if _, uErr := pgTx.Exec(ctx, `
			UPDATE organization_licenses
			SET plan_tier = 'COMMUNITY',
			    total_seats = 0,
			    cancelled_at = COALESCE(cancelled_at, NOW()),
			    scheduled_plan_tier = NULL,
			    scheduled_effective_at = NULL,
			    dunning_state = 'cancelled',
			    updated_at = NOW()
			WHERE workspace_id = $1
		`, wsID); uErr != nil {
			return uErr
		}
		_, _ = pgTx.Exec(ctx, `
			UPDATE billing_subscriptions
			SET status = 'cancelled',
			    cancelled_at = COALESCE(cancelled_at, NOW()),
			    updated_at = NOW()
			WHERE workspace_id = $1 AND LOWER(status) <> 'halted';
		`, wsID)
		_, uErr := pgTx.Exec(ctx, `
			UPDATE organization_billing_seats
			SET tier = 'COMMUNITY', max_seats = 0, updated_at = NOW()
			WHERE workspace_id = $1
		`, wsID)
		return uErr
	})
	if err == nil {
		r.InvalidateWorkspaceCache(ctx, wsID, "license", "plan_details", "capabilities", "checklist")
	}
	return effectiveAt, err
}

// ExecuteScheduledDowngradesAndDunning finalizes period-end scheduled downgrades and expired dunning grace windows.
func (r *Repository) ExecuteScheduledDowngradesAndDunning(ctx context.Context) (int, error) {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return 0, nil
	}
	type dueRow struct {
		wsID       uuid.UUID
		targetTier string
		reason     string
	}
	var due []dueRow
	err := r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT DISTINCT ON (workspace_id)
				workspace_id,
				COALESCE(NULLIF(UPPER(TRIM(scheduled_plan_tier)), ''), 'COMMUNITY') AS target_tier,
				CASE WHEN dunning_grace_end IS NOT NULL AND dunning_grace_end <= NOW() AND dunning_state IN ('past_due', 'restricted')
					THEN 'grace_expired' ELSE 'scheduled' END AS reason
			FROM organization_licenses
			WHERE (scheduled_plan_tier IS NOT NULL AND scheduled_effective_at IS NOT NULL AND scheduled_effective_at <= NOW())
			   OR (dunning_grace_end IS NOT NULL AND dunning_grace_end <= NOW() AND dunning_state IN ('past_due', 'restricted') AND UPPER(plan_tier) NOT IN ('FREE', 'COMMUNITY'))
			ORDER BY workspace_id, activated_at DESC
			LIMIT 100
		`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var item dueRow
			if sErr := rows.Scan(&item.wsID, &item.targetTier, &item.reason); sErr != nil {
				return sErr
			}
			due = append(due, item)
		}
		return rows.Err()
	})
	if err != nil {
		return 0, err
	}
	processed := 0
	for _, item := range due {
		normTier := string(license.NormalizeTier(license.LicenseTier(item.targetTier)))
		dunningStatus := "good_standing"
		if item.reason == "grace_expired" {
			dunningStatus = "grace_expired"
			normTier = "COMMUNITY"
		}
		features := []string{"automated_reviews", "custom_rules_10", "plugins_3", "unlimited_repos", "unlimited_users", "byok_encryption"}
		featuresJSON, _ := json.Marshal(features)
		tErr := r.client.ExecWithTenant(ctx, item.wsID, func(pgTx pgx.Tx) error {
			if _, e := pgTx.Exec(ctx, `
				UPDATE organization_licenses
				SET plan_tier = $2,
				    total_seats = 0,
				    features_enabled = $3::jsonb,
				    scheduled_plan_tier = NULL,
				    scheduled_effective_at = NULL,
				    dunning_state = $4,
				    updated_at = NOW()
				WHERE workspace_id = $1
			`, item.wsID, normTier, string(featuresJSON), dunningStatus); e != nil {
				return e
			}
			_, e := pgTx.Exec(ctx, `
				UPDATE organization_billing_seats
				SET tier = $2, max_seats = 0, updated_at = NOW()
				WHERE workspace_id = $1
			`, item.wsID, normTier)
			return e
		})
		if tErr == nil {
			processed++
			r.InvalidateWorkspaceCache(ctx, item.wsID, "license", "plan_details", "capabilities", "checklist")
		}
	}
	return processed, nil
}

// BillingCoupon describes a validated commercial discount coupon.
type BillingCoupon struct {
	Code            string   `json:"code"`
	DiscountType    string   `json:"discount_type"`
	DiscountValue   int64    `json:"discount_value"`
	Currency        string   `json:"currency"`
	ApplicableTiers []string `json:"applicable_tiers"`
	MaxRedemptions  int      `json:"max_redemptions"`
	TimesRedeemed   int      `json:"times_redeemed"`
	MaxPerWorkspace int      `json:"max_per_workspace"`
}

// computeCouponDiscountMinor computes a bounded minor-unit discount without integer underflow.
func computeCouponDiscountMinor(c BillingCoupon, subtotalMinor int64) int64 {
	if subtotalMinor <= 0 || c.DiscountValue <= 0 {
		return 0
	}
	var discount int64
	if strings.EqualFold(c.DiscountType, "percent") {
		pct := c.DiscountValue
		if pct > 100 {
			pct = 100
		}
		discount = (subtotalMinor * pct) / 100
	} else {
		discount = c.DiscountValue
	}
	if discount > subtotalMinor {
		discount = subtotalMinor
	}
	if discount < 0 {
		discount = 0
	}
	return discount
}

// ValidateAndComputeCouponDiscount validates coupon eligibility (expiry, global cap, per-workspace cap, tier/currency)
// and computes the exact discount in minor units for the provided order subtotal.
func (r *Repository) ValidateAndComputeCouponDiscount(ctx context.Context, wsID uuid.UUID, code, tier, currency string, subtotalMinor int64) (int64, *BillingCoupon, error) {
	if r == nil || r.client == nil || wsID == uuid.Nil {
		return 0, nil, fmt.Errorf("billing coupon store unavailable")
	}
	normCode := strings.ToUpper(strings.TrimSpace(code))
	if normCode == "" {
		return 0, nil, fmt.Errorf("coupon_code is required")
	}
	normTier := string(license.NormalizeTier(license.LicenseTier(tier)))
	normCurr := strings.ToUpper(strings.TrimSpace(currency))

	var coupon BillingCoupon
	var tiersJSON []byte
	var active bool
	var validFrom time.Time
	var expiresAt *time.Time
	var wsRedemptions int

	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		if qErr := tx.QueryRow(ctx, `
			SELECT code, discount_type, discount_value, currency, COALESCE(applicable_tiers, '[]'::jsonb),
			       max_redemptions, times_redeemed, max_per_workspace, valid_from, expires_at, active
			FROM billing_coupons
			WHERE code = $1
		`, normCode).Scan(
			&coupon.Code, &coupon.DiscountType, &coupon.DiscountValue, &coupon.Currency, &tiersJSON,
			&coupon.MaxRedemptions, &coupon.TimesRedeemed, &coupon.MaxPerWorkspace, &validFrom, &expiresAt, &active,
		); qErr != nil {
			if errors.Is(qErr, pgx.ErrNoRows) {
				return fmt.Errorf("coupon code not found")
			}
			return qErr
		}
		return tx.QueryRow(ctx, `
			SELECT COUNT(*)::int
			FROM billing_coupon_redemptions r
			LEFT JOIN billing_transactions bt
			  ON bt.workspace_id = r.workspace_id AND bt.order_id = r.order_id
			WHERE r.workspace_id = $1 AND r.coupon_code = $2
			  AND (bt.status IS NULL OR bt.status NOT IN ('cancelled', 'failed', 'expired'))
		`, wsID, normCode).Scan(&wsRedemptions)
	})
	if err != nil {
		return 0, nil, err
	}

	now := time.Now().UTC()
	if !active || validFrom.After(now) || (expiresAt != nil && !expiresAt.After(now)) {
		return 0, nil, fmt.Errorf("coupon code is inactive or expired")
	}
	if coupon.MaxRedemptions > 0 && coupon.TimesRedeemed >= coupon.MaxRedemptions {
		return 0, nil, fmt.Errorf("coupon redemption limit reached")
	}
	if coupon.MaxPerWorkspace > 0 && wsRedemptions >= coupon.MaxPerWorkspace {
		return 0, nil, fmt.Errorf("coupon already redeemed for this workspace")
	}
	if coupon.Currency != "" && !strings.EqualFold(coupon.Currency, normCurr) {
		return 0, nil, fmt.Errorf("coupon only valid for currency %s", coupon.Currency)
	}
	if len(tiersJSON) > 0 {
		_ = json.Unmarshal(tiersJSON, &coupon.ApplicableTiers)
	}
	if len(coupon.ApplicableTiers) > 0 {
		matched := false
		for _, t := range coupon.ApplicableTiers {
			if string(license.NormalizeTier(license.LicenseTier(t))) == normTier {
				matched = true
				break
			}
		}
		if !matched {
			return 0, nil, fmt.Errorf("coupon is not applicable to %s plan", normTier)
		}
	}

	discount := computeCouponDiscountMinor(coupon, subtotalMinor)
	return discount, &coupon, nil
}

// RedeemCoupon atomically locks the coupon row FOR UPDATE, enforces both global
// max_redemptions AND per-workspace max_per_workspace limits, increments times_redeemed,
// RedeemCoupon atomically locks the coupon row FOR UPDATE, enforces both global
// max_redemptions AND per-workspace max_per_workspace limits, increments times_redeemed,
// and records a billing_coupon_redemptions entry inside one transaction.
// Uses ExecAsSystem so billing_coupons_system_write RLS permits updating the global
// times_redeemed counter while binding app.current_tenant_id for tenant-scoped joins.
func (r *Repository) RedeemCoupon(ctx context.Context, wsID uuid.UUID, couponCode, orderID string, discountAmount int64, currency string) error {
	if r == nil || r.client == nil || wsID == uuid.Nil {
		return nil
	}
	normCode := strings.ToUpper(strings.TrimSpace(couponCode))
	if normCode == "" {
		return nil
	}
	return r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT set_config('app.current_tenant_id', $1, true)`, wsID.String()); err != nil {
			return err
		}
		var active bool
		var validFrom time.Time
		var expiresAt *time.Time
		var maxRedemptions, timesRedeemed, maxPerWS int
		qErr := tx.QueryRow(ctx, `
			SELECT active, valid_from, expires_at, max_redemptions, times_redeemed, max_per_workspace
			FROM billing_coupons
			WHERE code = $1
			FOR UPDATE
		`, normCode).Scan(&active, &validFrom, &expiresAt, &maxRedemptions, &timesRedeemed, &maxPerWS)
		if qErr != nil {
			if errors.Is(qErr, pgx.ErrNoRows) {
				return fmt.Errorf("coupon is no longer redeemable")
			}
			return qErr
		}
		now := time.Now().UTC()
		if !active || validFrom.After(now) || (expiresAt != nil && !expiresAt.After(now)) {
			return fmt.Errorf("coupon is no longer redeemable")
		}
		if maxRedemptions > 0 && timesRedeemed >= maxRedemptions {
			return fmt.Errorf("coupon redemption limit reached")
		}
		if maxPerWS > 0 {
			var wsRedemptions int
			if cntErr := tx.QueryRow(ctx, `
				SELECT COUNT(*)::int
				FROM billing_coupon_redemptions r
				LEFT JOIN billing_transactions bt
				  ON bt.workspace_id = r.workspace_id AND bt.order_id = r.order_id
				WHERE r.workspace_id = $1 AND r.coupon_code = $2
				  AND (bt.status IS NULL OR bt.status NOT IN ('cancelled', 'failed', 'expired'))
			`, wsID, normCode).Scan(&wsRedemptions); cntErr != nil {
				return cntErr
			}
			if wsRedemptions >= maxPerWS {
				return fmt.Errorf("coupon already redeemed for this workspace")
			}
		}

		if _, uErr := tx.Exec(ctx, `
			UPDATE billing_coupons
			SET times_redeemed = times_redeemed + 1, updated_at = NOW()
			WHERE code = $1
		`, normCode); uErr != nil {
			return uErr
		}
		_, insErr := tx.Exec(ctx, `
			INSERT INTO billing_coupon_redemptions (coupon_code, workspace_id, order_id, discount_amount, currency, redeemed_at)
			VALUES ($1, $2, $3, $4, $5, NOW())
		`, normCode, wsID, orderID, discountAmount, strings.ToUpper(strings.TrimSpace(currency)))
		return insErr
	})
}

// FinalizeCouponOrderID swaps a pre-order coupon reservation key for the provider's real order_id.
func (r *Repository) FinalizeCouponOrderID(ctx context.Context, wsID uuid.UUID, couponCode, tempOrderID, realOrderID string) error {
	if r == nil || r.client == nil || wsID == uuid.Nil {
		return nil
	}
	normCode := strings.ToUpper(strings.TrimSpace(couponCode))
	if normCode == "" || strings.TrimSpace(tempOrderID) == "" || strings.TrimSpace(realOrderID) == "" {
		return nil
	}
	return r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			UPDATE billing_coupon_redemptions
			SET order_id = $4
			WHERE workspace_id = $1 AND coupon_code = $2 AND order_id = $3
		`, wsID, normCode, tempOrderID, realOrderID)
		return err
	})
}

// ReleaseCouponRedemption atomically releases a reserved/failed coupon redemption slot and decrements times_redeemed.
// Uses ExecAsSystem so billing_coupons_system_write RLS permits decrementing times_redeemed.
func (r *Repository) ReleaseCouponRedemption(ctx context.Context, wsID uuid.UUID, couponCode, orderID string) error {
	if r == nil || r.client == nil || wsID == uuid.Nil {
		return nil
	}
	normCode := strings.ToUpper(strings.TrimSpace(couponCode))
	if normCode == "" || strings.TrimSpace(orderID) == "" {
		return nil
	}
	return r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT set_config('app.current_tenant_id', $1, true)`, wsID.String()); err != nil {
			return err
		}
		var dummy string
		_ = tx.QueryRow(ctx, `SELECT code FROM billing_coupons WHERE code = $1 FOR UPDATE`, normCode).Scan(&dummy)
		tag, err := tx.Exec(ctx, `
			DELETE FROM billing_coupon_redemptions
			WHERE workspace_id = $1 AND coupon_code = $2 AND order_id = $3
		`, wsID, normCode, orderID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() > 0 {
			_, err = tx.Exec(ctx, `
				UPDATE billing_coupons
				SET times_redeemed = GREATEST(times_redeemed - $2, 0), updated_at = NOW()
				WHERE code = $1
			`, normCode, int(tag.RowsAffected()))
			return err
		}
		return nil
	})
}

// UpdateSeatCapacity updates the seat limit for a workspace while enforcing that the seat cap cannot be downgraded below the active committer count.
func (r *Repository) UpdateSeatCapacity(ctx context.Context, wsID uuid.UUID, newSeats int) error {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return nil
	}
	return r.client.ExecWithTenant(ctx, wsID, func(pgTx pgx.Tx) error {
		var lockedWS uuid.UUID
		if lockErr := pgTx.QueryRow(ctx, `SELECT id FROM workspaces WHERE id = $1 FOR UPDATE;`, wsID).Scan(&lockedWS); lockErr != nil {
			return lockErr
		}
		var allocated int
		err := pgTx.QueryRow(ctx, `SELECT allocated_seats FROM organization_billing_seats WHERE workspace_id = $1 FOR UPDATE`, wsID).Scan(&allocated)
		if err != nil {
			allocated = 1
		}
		if newSeats < allocated {
			return fmt.Errorf("cannot downgrade seat capacity to %d: %d active committers are currently allocated", newSeats, allocated)
		}
		_, err = pgTx.Exec(ctx, `
			UPDATE organization_billing_seats
			SET max_seats = $2, updated_at = NOW()
			WHERE workspace_id = $1;
		`, wsID, newSeats)
		if err != nil {
			return err
		}
		_, err = pgTx.Exec(ctx, `
			UPDATE organization_licenses
			SET total_seats = $2, updated_at = NOW()
			WHERE workspace_id = $1;
		`, wsID, newSeats)
		return err
	})
}

// ListBillingInvoices returns persisted billing transactions for a workspace ordered newest first.
func (r *Repository) ListBillingInvoices(ctx context.Context, wsID uuid.UUID) ([]models.BillingTransaction, error) {
	if r == nil || r.client == nil || r.client.Pool == nil || wsID == uuid.Nil {
		return []models.BillingTransaction{}, nil
	}
	query := `
		SELECT id, workspace_id, provider, order_id, COALESCE(payment_id, ''), COALESCE(signature, ''),
		       amount, currency, plan_tier, COALESCE(billing_interval, 'monthly'), COALESCE(quantity, 1), status, COALESCE(receipt, ''),
		       created_at, updated_at
		FROM billing_transactions
		WHERE workspace_id = $1
		ORDER BY created_at DESC
		LIMIT 100;
	`
	out := []models.BillingTransaction{}
	err := r.client.ExecWithTenant(ctx, wsID, func(pgTx pgx.Tx) error {
		rows, err := pgTx.Query(ctx, query, wsID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var tx models.BillingTransaction
			if scanErr := rows.Scan(
				&tx.ID, &tx.WorkspaceID, &tx.Provider, &tx.OrderID, &tx.PaymentID, &tx.Signature,
				&tx.Amount, &tx.Currency, &tx.PlanTier, &tx.BillingInterval, &tx.Quantity, &tx.Status, &tx.Receipt,
				&tx.CreatedAt, &tx.UpdatedAt,
			); scanErr != nil {
				return scanErr
			}
			out = append(out, tx)
		}
		return rows.Err()
	})
	return out, err
}

// GetBillingInvoice resolves a single workspace-scoped billing transaction by UUID or order_id.
func (r *Repository) GetBillingInvoice(ctx context.Context, wsID uuid.UUID, idOrOrder string) (*models.BillingTransaction, error) {
	if r == nil || r.client == nil || r.client.Pool == nil || wsID == uuid.Nil {
		return nil, nil
	}
	trimmed := strings.TrimSpace(idOrOrder)
	if trimmed == "" {
		return nil, nil
	}
	query := `
		SELECT id, workspace_id, provider, order_id, COALESCE(payment_id, ''), COALESCE(signature, ''),
		       amount, currency, plan_tier, COALESCE(billing_interval, 'monthly'), COALESCE(quantity, 1), status, COALESCE(receipt, ''),
		       created_at, updated_at
		FROM billing_transactions
		WHERE workspace_id = $1 AND (id::text = $2 OR order_id = $2)
		LIMIT 1;
	`
	var tx models.BillingTransaction
	err := r.client.ExecWithTenant(ctx, wsID, func(pgTx pgx.Tx) error {
		return pgTx.QueryRow(ctx, query, wsID, trimmed).Scan(
			&tx.ID, &tx.WorkspaceID, &tx.Provider, &tx.OrderID, &tx.PaymentID, &tx.Signature,
			&tx.Amount, &tx.Currency, &tx.PlanTier, &tx.BillingInterval, &tx.Quantity, &tx.Status, &tx.Receipt,
			&tx.CreatedAt, &tx.UpdatedAt,
		)
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	return &tx, nil
}

// ListLicenseSeatAssignments returns normalized developer Git ID seat assignments for a workspace.
func (r *Repository) ListLicenseSeatAssignments(ctx context.Context, wsID uuid.UUID) ([]models.LicenseSeatAssignment, error) {
	if r == nil || r.client == nil || r.client.Pool == nil || wsID == uuid.Nil {
		return []models.LicenseSeatAssignment{}, nil
	}
	query := `
		SELECT id, workspace_id, git_id, git_tool, license_status, auto_retain, assigned_at, last_activity_at, created_at, updated_at
		FROM license_seat_assignments
		WHERE workspace_id = $1
		ORDER BY assigned_at DESC;
	`
	out := []models.LicenseSeatAssignment{}
	err := r.client.ExecWithTenant(ctx, wsID, func(pgTx pgx.Tx) error {
		rows, err := pgTx.Query(ctx, query, wsID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var s models.LicenseSeatAssignment
			if scanErr := rows.Scan(
				&s.ID, &s.WorkspaceID, &s.GitID, &s.GitTool, &s.LicenseStatus, &s.AutoRetain,
				&s.AssignedAt, &s.LastActivityAt, &s.CreatedAt, &s.UpdatedAt,
			); scanErr != nil {
				return scanErr
			}
			out = append(out, s)
		}
		return rows.Err()
	})
	return out, err
}

// UpsertLicenseSeatAssignment persists a normalized developer seat assignment and updates workspace allocated seat count.
// ResolveLockedWorkspaceSeatCapTx resolves the true active seat limit inside a workspace-locked
// transaction (SELECT ... FOR UPDATE on organization_licenses). Failing closed on expired paid
// licenses (past grace window without active trial), suspended/halted/restricted dunning states,
// cancelled licenses, or downgraded zero-seat COMMUNITY/TEAM rows (total_seats <= 0 is unlimited
// ONLY for an active non-expired ENTERPRISE license).
func ResolveLockedWorkspaceSeatCapTx(ctx context.Context, pgTx pgx.Tx, wsID uuid.UUID) (limited bool, seatCap int, err error) {
	if pgTx == nil || wsID == uuid.Nil {
		return false, 0, nil
	}

	var planTier, dunningState string
	var totalSeats int
	var expiresAt *time.Time
	var cancelled bool

	qErr := pgTx.QueryRow(ctx, `
		SELECT UPPER(COALESCE(plan_tier, 'COMMUNITY')),
		       COALESCE(total_seats, 0),
		       expires_at,
		       LOWER(COALESCE(dunning_state, 'good_standing')),
		       (cancelled_at IS NOT NULL)
		FROM organization_licenses
		WHERE workspace_id = $1
		ORDER BY activated_at DESC
		LIMIT 1
		FOR UPDATE;
	`, wsID).Scan(&planTier, &totalSeats, &expiresAt, &dunningState, &cancelled)

	var trialActive bool
	var hasTrialsTable bool
	if regErr := pgTx.QueryRow(ctx, `SELECT to_regclass('workspace_trials') IS NOT NULL`).Scan(&hasTrialsTable); regErr == nil && hasTrialsTable {
		_ = pgTx.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM workspace_trials
				WHERE workspace_id = $1 AND status = 'trial' AND ends_at > NOW()
			);
		`, wsID).Scan(&trialActive)
	}

	if errors.Is(qErr, pgx.ErrNoRows) {
		if trialActive || license.QuotaCommunity.MaxSeats <= 0 {
			return false, 0, nil
		}
		return true, license.QuotaCommunity.MaxSeats, nil
	}
	if qErr != nil {
		return true, 0, qErr
	}

	switch dunningState {
	case "suspended", "restricted", "grace_expired", "halted":
		return true, 0, nil
	}

	now := time.Now().UTC()
	expiredPastGrace := expiresAt != nil && !expiresAt.IsZero() && now.After(expiresAt.Add(license.LicenseGracePeriod))
	if expiredPastGrace {
		return true, 0, nil
	}

	if cancelled && expiresAt != nil && !expiresAt.IsZero() && !expiresAt.After(now) {
		return true, 0, nil
	}

	if totalSeats <= 0 {
		if license.NormalizeTier(license.LicenseTier(planTier)) == license.TierEnterprise && !cancelled {
			return false, 0, nil
		}
		// Explicit zero-seat, revoked, refunded, cancelled, or downgraded license fails closed.
		return true, 0, nil
	}

	return true, totalSeats, nil
}

// UpsertLicenseSeatAssignment assigns or updates a developer Git ID license seat inside tenant RLS.
func (r *Repository) UpsertLicenseSeatAssignment(ctx context.Context, wsID uuid.UUID, a models.LicenseSeatAssignment) error {
	if r == nil || r.client == nil || r.client.Pool == nil || wsID == uuid.Nil {
		return nil
	}
	id := a.ID
	if id == uuid.Nil {
		id = uuid.New()
	}
	tool := strings.ToLower(strings.TrimSpace(a.GitTool))
	if tool == "" {
		tool = "github"
	}
	status := strings.ToLower(strings.TrimSpace(a.LicenseStatus))
	if status != "inactive" {
		status = "active"
	}
	assignedAt := a.AssignedAt
	if assignedAt.IsZero() {
		assignedAt = time.Now().UTC()
	}

	return r.client.ExecWithTenant(ctx, wsID, func(pgTx pgx.Tx) error {
		// Serialize concurrent seat allocations for the workspace.
		var lockedWS uuid.UUID
		if lockErr := pgTx.QueryRow(ctx, `SELECT id FROM workspaces WHERE id = $1 FOR UPDATE;`, wsID).Scan(&lockedWS); lockErr != nil {
			return fmt.Errorf("failed locking workspace for seat assignment: %w", lockErr)
		}

		if status == "active" {
			limited, maxSeats, capErr := ResolveLockedWorkspaceSeatCapTx(ctx, pgTx, wsID)
			if capErr != nil {
				return fmt.Errorf("failed checking workspace license seat cap: %w", capErr)
			}
			if limited {
				var existingStatus string
				rowErr := pgTx.QueryRow(ctx, `
					SELECT license_status
					FROM license_seat_assignments
					WHERE workspace_id = $1 AND git_tool = $2 AND git_id = $3
					FOR UPDATE;
				`, wsID, tool, strings.TrimSpace(a.GitID)).Scan(&existingStatus)
				alreadyActive := rowErr == nil && existingStatus == "active"
				if !alreadyActive {
					var activeCount int
					if cntErr := pgTx.QueryRow(ctx, `
						SELECT COUNT(*)::int FROM license_seat_assignments
						WHERE workspace_id = $1 AND license_status = 'active';
					`, wsID).Scan(&activeCount); cntErr != nil {
						return cntErr
					}
					if activeCount+1 > maxSeats {
						return fmt.Errorf("%w: %d of %d license seats active", ErrSeatQuotaExceeded, activeCount, maxSeats)
					}
				}
			}
		}

		_, err := pgTx.Exec(ctx, `
			INSERT INTO license_seat_assignments (
				id, workspace_id, git_id, git_tool, license_status, auto_retain, assigned_at, last_activity_at, created_at, updated_at
			)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, now(), now())
			ON CONFLICT (workspace_id, git_tool, git_id) DO UPDATE SET
				license_status = EXCLUDED.license_status,
				auto_retain = EXCLUDED.auto_retain,
				last_activity_at = COALESCE(EXCLUDED.last_activity_at, license_seat_assignments.last_activity_at),
				updated_at = now();
		`, id, wsID, strings.TrimSpace(a.GitID), tool, status, a.AutoRetain, assignedAt, a.LastActivityAt)
		if err != nil {
			return err
		}
		return syncAllocatedSeatsCountTx(ctx, pgTx, wsID)
	})
}

// AssignLicenseSeatsBatchAtomic processes a batch of license seat updates/assignments
// inside a single workspace-locked transaction, ensuring concurrent /license/assign calls
// cannot exceed total_seats. Returns assigned items and quota-rejected items separately.
func (r *Repository) AssignLicenseSeatsBatchAtomic(ctx context.Context, wsID uuid.UUID, items []models.LicenseSeatAssignment) (assigned []models.LicenseSeatAssignment, quotaRejected []models.LicenseSeatAssignment, err error) {
	if r == nil || r.client == nil || r.client.Pool == nil || wsID == uuid.Nil {
		return nil, nil, nil
	}
	err = r.client.ExecWithTenant(ctx, wsID, func(pgTx pgx.Tx) error {
		var lockedWS uuid.UUID
		if lockErr := pgTx.QueryRow(ctx, `SELECT id FROM workspaces WHERE id = $1 FOR UPDATE;`, wsID).Scan(&lockedWS); lockErr != nil {
			return fmt.Errorf("failed locking workspace for batch seat assignment: %w", lockErr)
		}

		limited, maxSeats, capErr := ResolveLockedWorkspaceSeatCapTx(ctx, pgTx, wsID)
		if capErr != nil {
			return fmt.Errorf("failed checking workspace license seat cap: %w", capErr)
		}

		type seatState struct {
			status string
		}
		existing := make(map[string]seatState)
		rows, qErr := pgTx.Query(ctx, `
			SELECT git_tool, git_id, license_status
			FROM license_seat_assignments
			WHERE workspace_id = $1
			FOR UPDATE;
		`, wsID)
		if qErr != nil {
			return qErr
		}
		activeCount := 0
		for rows.Next() {
			var t, g, st string
			if sErr := rows.Scan(&t, &g, &st); sErr != nil {
				rows.Close()
				return sErr
			}
			k := strings.ToLower(strings.TrimSpace(t)) + ":" + strings.ToLower(strings.TrimSpace(g))
			existing[k] = seatState{status: st}
			if st == "active" {
				activeCount++
			}
		}
		rows.Close()
		if rErr := rows.Err(); rErr != nil {
			return rErr
		}

		now := time.Now().UTC()
		for _, a := range items {
			gitID := strings.TrimSpace(a.GitID)
			if gitID == "" {
				continue
			}
			tool := strings.ToLower(strings.TrimSpace(a.GitTool))
			if tool == "" {
				tool = "github"
			}
			status := strings.ToLower(strings.TrimSpace(a.LicenseStatus))
			if status == "" {
				status = "active"
			}
			key := tool + ":" + strings.ToLower(gitID)
			prev, hasPrev := existing[key]
			wasActive := hasPrev && prev.status == "active"

			if status == "active" && !wasActive {
				if limited && activeCount+1 > maxSeats {
					a.GitID = gitID
					a.GitTool = tool
					a.LicenseStatus = "seat_limit_reached"
					quotaRejected = append(quotaRejected, a)
					continue
				}
				activeCount++
			} else if status != "active" && wasActive {
				activeCount--
			}

			existing[key] = seatState{status: status}
			id := a.ID
			if id == uuid.Nil {
				id = uuid.New()
			}
			assignedAt := a.AssignedAt
			if assignedAt.IsZero() {
				assignedAt = now
			}
			if _, execErr := pgTx.Exec(ctx, `
				INSERT INTO license_seat_assignments (
					id, workspace_id, git_id, git_tool, license_status, auto_retain, assigned_at, last_activity_at, created_at, updated_at
				)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, now(), now())
				ON CONFLICT (workspace_id, git_tool, git_id) DO UPDATE SET
					license_status = EXCLUDED.license_status,
					auto_retain = EXCLUDED.auto_retain,
					last_activity_at = COALESCE(EXCLUDED.last_activity_at, license_seat_assignments.last_activity_at),
					updated_at = now();
			`, id, wsID, gitID, tool, status, a.AutoRetain, assignedAt, a.LastActivityAt); execErr != nil {
				return execErr
			}
			a.ID = id
			a.WorkspaceID = wsID
			a.GitID = gitID
			a.GitTool = tool
			a.LicenseStatus = status
			assigned = append(assigned, a)
		}

		if len(assigned) > 0 {
			return syncAllocatedSeatsCountTx(ctx, pgTx, wsID)
		}
		return nil
	})
	return assigned, quotaRejected, err
}

// RevokeLicenseSeatAssignment removes a normalized developer seat assignment by ID or git_id inside tenant RLS.
func (r *Repository) RevokeLicenseSeatAssignment(ctx context.Context, wsID uuid.UUID, idOrGitID string) (bool, error) {
	if r == nil || r.client == nil || r.client.Pool == nil || wsID == uuid.Nil {
		return false, nil
	}
	target := strings.TrimSpace(idOrGitID)
	if target == "" {
		return false, nil
	}
	var removed bool
	err := r.client.ExecWithTenant(ctx, wsID, func(pgTx pgx.Tx) error {
		tag, err := pgTx.Exec(ctx, `
			DELETE FROM license_seat_assignments
			WHERE workspace_id = $1 AND (id::text = $2 OR LOWER(git_id) = LOWER($2));
		`, wsID, target)
		if err != nil {
			return err
		}
		removed = tag.RowsAffected() > 0
		if removed {
			return syncAllocatedSeatsCountTx(ctx, pgTx, wsID)
		}
		return nil
	})
	return removed, err
}

func syncAllocatedSeatsCountTx(ctx context.Context, pgTx pgx.Tx, wsID uuid.UUID) error {
	var count int
	if err := pgTx.QueryRow(ctx, `
		SELECT COUNT(*)::int FROM license_seat_assignments
		WHERE workspace_id = $1 AND license_status = 'active';
	`, wsID).Scan(&count); err != nil {
		return err
	}
	_, _ = pgTx.Exec(ctx, `UPDATE organization_licenses SET allocated_seats = $2, updated_at = NOW() WHERE workspace_id = $1;`, wsID, count)
	_, _ = pgTx.Exec(ctx, `UPDATE organization_billing_seats SET allocated_seats = $2, updated_at = NOW() WHERE workspace_id = $1;`, wsID, count)
	return nil
}

