package database

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/scandrix/backend/internal/cache"
	"github.com/scandrix/backend/internal/enterprise/license"
	"github.com/scandrix/backend/pkg/models"
	"log/slog"
	"strings"
	"time"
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
		// Remove superseded self-serve subscription licenses (e.g. SUB-TEAM-*) so the
		// downgraded tier remains the sole active SUB-* license row for this workspace.
		if _, err := pgTx.Exec(ctx, `
			DELETE FROM organization_licenses
			WHERE workspace_id = $1
			  AND license_key <> $2
			  AND is_air_gapped = false
			  AND license_key LIKE 'SUB-%';
		`, wsID, licenseKey); err != nil {
			return fmt.Errorf("failed removing superseded subscription licenses: %w", err)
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

		if orderID == "" {
			return fmt.Errorf("order_id is required for atomic plan upgrade")
		}
		var currentStatus string
		rowErr := pgTx.QueryRow(ctx, `
			SELECT status
			FROM billing_transactions
			WHERE workspace_id = $1 AND order_id = $2
			FOR UPDATE;
		`, wsID, orderID).Scan(&currentStatus)
		if rowErr != nil {
			if errors.Is(rowErr, pgx.ErrNoRows) {
				slog.Warn("Atomic plan upgrade rejected: billing transaction row missing", "workspace_id", wsID, "order_id", orderID)
				return fmt.Errorf("billing transaction not found for workspace %s and order %s: %w", wsID, orderID, rowErr)
			}
			return fmt.Errorf("failed locking billing_transactions row: %w", rowErr)
		}
		switch strings.ToLower(strings.TrimSpace(currentStatus)) {
		case "captured":
			upgraded = false
			return nil
		case "created", "authorized", "processing_upgrade":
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
		default:
			return fmt.Errorf("cannot capture billing transaction %s in status %q", orderID, currentStatus)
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

// CreditCheckoutOrder captures a persisted prepaid credit checkout order or card setup link.
type CreditCheckoutOrder struct {
	OrderID       string
	WorkspaceID   uuid.UUID
	CreditUSD     float64
	ChargeUSD     float64
	Currency      string
	Status        string
	PaymentID     string
	PaymentLinkID string
}

// GetCreditCheckoutOrder loads a workspace-scoped credit checkout order by order_id or payment_link_id.
func (r *Repository) GetCreditCheckoutOrder(ctx context.Context, wsID uuid.UUID, orderOrRefID, paymentLinkID string) (*CreditCheckoutOrder, error) {
	if r == nil || r.client == nil || wsID == uuid.Nil {
		return nil, fmt.Errorf("database client unavailable")
	}
	orderKey := strings.TrimSpace(orderOrRefID)
	linkKey := strings.TrimSpace(paymentLinkID)
	if orderKey == "" && linkKey == "" {
		return nil, pgx.ErrNoRows
	}
	var out CreditCheckoutOrder
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT order_id, workspace_id, credit_usd::float8, charge_usd::float8,
			       COALESCE(currency, 'USD'), COALESCE(status, ''),
			       COALESCE(payment_id, ''), COALESCE(payment_link_id, '')
			FROM billing_credit_checkout_orders
			WHERE workspace_id = $1
			  AND (($2 <> '' AND order_id = $2) OR ($3 <> '' AND payment_link_id = $3))
			ORDER BY created_at DESC
			LIMIT 1
		`, wsID, orderKey, linkKey).Scan(
			&out.OrderID, &out.WorkspaceID, &out.CreditUSD, &out.ChargeUSD,
			&out.Currency, &out.Status, &out.PaymentID, &out.PaymentLinkID,
		)
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// LookupCreditCheckoutOrderByPaymentID resolves a credit checkout order across tenants by provider payment_id.
func (r *Repository) LookupCreditCheckoutOrderByPaymentID(ctx context.Context, paymentID string) (*CreditCheckoutOrder, error) {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return nil, nil
	}
	payKey := strings.TrimSpace(paymentID)
	if payKey == "" {
		return nil, pgx.ErrNoRows
	}
	var out CreditCheckoutOrder
	err := r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT order_id, workspace_id, credit_usd::float8, charge_usd::float8,
			       COALESCE(currency, 'USD'), COALESCE(status, ''),
			       COALESCE(payment_id, ''), COALESCE(payment_link_id, '')
			FROM billing_credit_checkout_orders
			WHERE payment_id = $1
			ORDER BY created_at DESC
			LIMIT 1
		`, payKey).Scan(
			&out.OrderID, &out.WorkspaceID, &out.CreditUSD, &out.ChargeUSD,
			&out.Currency, &out.Status, &out.PaymentID, &out.PaymentLinkID,
		)
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// UpdateCreditCheckoutOrderStatus transitions a workspace-scoped credit checkout order
// to a terminal reconciliation status ('refunded', 'disputed', 'failed', or 'expired').
func (r *Repository) UpdateCreditCheckoutOrderStatus(ctx context.Context, wsID uuid.UUID, orderID, status string) error {
	if r == nil || r.client == nil || wsID == uuid.Nil {
		return fmt.Errorf("database client unavailable")
	}
	trimmedOrderID := strings.TrimSpace(orderID)
	if trimmedOrderID == "" {
		return fmt.Errorf("order_id is required")
	}
	normStatus := strings.ToLower(strings.TrimSpace(status))
	switch normStatus {
	case "refunded", "disputed", "failed", "expired":
	default:
		return fmt.Errorf("unsupported credit checkout order status %q", status)
	}
	return r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
			UPDATE billing_credit_checkout_orders
			SET status = $3
			WHERE workspace_id = $1 AND order_id = $2
		`, wsID, trimmedOrderID, normStatus)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return pgx.ErrNoRows
		}
		return nil
	})
}

// GetLatestCapturedSubscriptionTransaction returns the most recent subscription billing
// transaction for downgrade proration checks (including refunded/disputed rows so callers reject them)
// plus whether any negative ledger clawback exists for that order.
func (r *Repository) GetLatestCapturedSubscriptionTransaction(ctx context.Context, wsID uuid.UUID) (*models.BillingTransaction, bool, error) {
	if r == nil || r.client == nil || r.client.Pool == nil || wsID == uuid.Nil {
		return nil, false, nil
	}
	var tx models.BillingTransaction
	var hasClawback bool
	err := r.client.ExecWithTenant(ctx, wsID, func(pgTx pgx.Tx) error {
		scanErr := pgTx.QueryRow(ctx, `
			SELECT id, workspace_id, provider, order_id, COALESCE(payment_id, ''), COALESCE(signature, ''),
			       amount, currency, plan_tier, COALESCE(billing_interval, 'monthly'), COALESCE(quantity, 1),
			       status, COALESCE(receipt, ''), created_at, updated_at
			FROM billing_transactions
			WHERE workspace_id = $1
			  AND LOWER(status) IN ('captured', 'paid', 'refunded', 'disputed')
			  AND UPPER(COALESCE(plan_tier, '')) NOT IN ('', 'COMMUNITY', 'FREE', 'CREDITS', 'CREDIT_PACK', 'TOPUP')
			ORDER BY created_at DESC
			LIMIT 1
		`, wsID).Scan(
			&tx.ID, &tx.WorkspaceID, &tx.Provider, &tx.OrderID, &tx.PaymentID, &tx.Signature,
			&tx.Amount, &tx.Currency, &tx.PlanTier, &tx.BillingInterval, &tx.Quantity,
			&tx.Status, &tx.Receipt, &tx.CreatedAt, &tx.UpdatedAt,
		)
		if scanErr != nil {
			return scanErr
		}
		if tx.OrderID != "" {
			_ = pgTx.QueryRow(ctx, `
				SELECT EXISTS(
					SELECT 1 FROM org_credit_ledger
					WHERE workspace_id = $1 AND order_id = $2 AND delta_credits < 0
				)
			`, wsID, tx.OrderID).Scan(&hasClawback)
		}
		return nil
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, false, nil
		}
		return nil, false, err
	}
	return &tx, hasClawback, nil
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
