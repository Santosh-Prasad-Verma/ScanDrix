// ═══════════════════════════════════════════════════════════════
// ScanDrix AI - Enterprise Database Access Layer
// File: billing_repository.go
// ═══════════════════════════════════════════════════════════════

package database

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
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
		SET total_seats = EXCLUDED.total_seats, expires_at = EXCLUDED.expires_at, features_enabled = EXCLUDED.features_enabled, updated_at = now();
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

	query := `
		INSERT INTO billing_transactions (
			id, workspace_id, provider, order_id, payment_id, signature,
			amount, currency, plan_tier, billing_interval, status, receipt, created_at, updated_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, now(), now())
		ON CONFLICT (id) DO UPDATE SET
			payment_id = EXCLUDED.payment_id,
			signature = EXCLUDED.signature,
			status = EXCLUDED.status,
			updated_at = now();
	`
	return r.client.ExecWithTenant(ctx, tx.WorkspaceID, func(pgTx pgx.Tx) error {
		_, err := pgTx.Exec(ctx, query,
			tx.ID, tx.WorkspaceID, tx.Provider, tx.OrderID, tx.PaymentID, tx.Signature,
			tx.Amount, tx.Currency, tx.PlanTier, interval, tx.Status, tx.Receipt,
		)
		return err
	})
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

// UpgradeWorkspacePlanAtomic atomically marks a billing transaction captured and elevates the organization license and seat entitlements within a single tenant transaction.
func (r *Repository) UpgradeWorkspacePlanAtomic(ctx context.Context, wsID uuid.UUID, orderID, paymentID, signature, planTier string, maxSeats int, expiresAt time.Time, features []string) error {
	if r == nil || r.client == nil {
		return nil
	}

	featuresJSON, _ := json.Marshal(features)
	licenseKey := fmt.Sprintf("SUB-%s-%s", strings.ToUpper(planTier), wsID.String())

	queryTx := `
		UPDATE billing_transactions
		SET payment_id = COALESCE(NULLIF($1, ''), payment_id),
		    signature = COALESCE(NULLIF($2, ''), signature),
		    status = 'captured',
		    updated_at = now()
		WHERE workspace_id = $3 AND order_id = $4;
	`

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
			updated_at = now();
	`

	err := r.client.ExecWithTenant(ctx, wsID, func(pgTx pgx.Tx) error {
		if orderID != "" {
			tag, err := pgTx.Exec(ctx, queryTx, paymentID, signature, wsID, orderID)
			if err != nil {
				return fmt.Errorf("failed updating billing_transactions status to captured: %w", err)
			}
			if tag.RowsAffected() == 0 {
				slog.Warn("Atomic plan upgrade could not find existing billing transaction for order", "workspace_id", wsID, "order_id", orderID)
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

		return nil
	})
	if err == nil {
		r.InvalidateWorkspaceCache(ctx, wsID, "license", "plan_details", "capabilities", "checklist")
	}
	return err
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
		SELECT tier, display_name, amount_inr, amount_usd, monthly_tokens,
		       burst_limit_per_min, max_seats, max_repositories, max_concurrent_reviews,
		       byok_allowed, allocated_models, features_enabled, created_at, updated_at
		FROM plan_configurations
		WHERE tier = $1;
	`
	var plan models.PlanConfiguration
	var modelsJSON, featuresJSON []byte

	err := r.client.Pool.QueryRow(ctx, query, normTier).Scan(
		&plan.Tier, &plan.DisplayName, &plan.AmountINR, &plan.AmountUSD,
		&plan.MonthlyTokens, &plan.BurstLimitPerMin, &plan.MaxSeats,
		&plan.MaxRepositories, &plan.MaxConcurrentReviews, &plan.BYOKAllowed,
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
	orgName := "Community Workspace"
	totalSeats := 5
	allocatedSeats := 1
	var expiresAt time.Time
	features := []string{"automated_reviews", "custom_rules"}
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
		WHERE UPPER(ol.plan_tier) <> 'FREE'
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
			notices = append(notices, n)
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
		       amount, currency, plan_tier, COALESCE(billing_interval, 'monthly'), status, COALESCE(receipt, ''), created_at, updated_at
		FROM billing_transactions
		WHERE workspace_id = $1 AND order_id = $2
		LIMIT 1;
	`
	var tx models.BillingTransaction
	err := r.client.ExecWithTenant(ctx, wsID, func(pgTx pgx.Tx) error {
		return pgTx.QueryRow(ctx, query, wsID, orderID).Scan(
			&tx.ID, &tx.WorkspaceID, &tx.Provider, &tx.OrderID, &tx.PaymentID, &tx.Signature,
			&tx.Amount, &tx.Currency, &tx.PlanTier, &tx.BillingInterval, &tx.Status, &tx.Receipt, &tx.CreatedAt, &tx.UpdatedAt,
		)
	})
	if err != nil {
		return nil, err
	}
	return &tx, nil
}

// LookupBillingTransactionByOrderID retrieves a billing transaction by order ID across all tenants (system background lookup).
func (r *Repository) LookupBillingTransactionByOrderID(ctx context.Context, orderID string) (*models.BillingTransaction, error) {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return nil, nil
	}
	query := `
		SELECT id, workspace_id, provider, order_id, COALESCE(payment_id, ''), COALESCE(signature, ''),
		       amount, currency, plan_tier, COALESCE(billing_interval, 'monthly'), status, COALESCE(receipt, ''), created_at, updated_at
		FROM billing_transactions
		WHERE order_id = $1
		LIMIT 1;
	`
	var tx models.BillingTransaction
	err := r.client.ExecAsSystem(ctx, func(pgTx pgx.Tx) error {
		return pgTx.QueryRow(ctx, query, orderID).Scan(
			&tx.ID, &tx.WorkspaceID, &tx.Provider, &tx.OrderID, &tx.PaymentID, &tx.Signature,
			&tx.Amount, &tx.Currency, &tx.PlanTier, &tx.BillingInterval, &tx.Status, &tx.Receipt, &tx.CreatedAt, &tx.UpdatedAt,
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
		       amount, currency, plan_tier, COALESCE(billing_interval, 'monthly'), status, COALESCE(receipt, ''), created_at, updated_at
		FROM billing_transactions
		WHERE payment_id = $1
		LIMIT 1;
	`
	var tx models.BillingTransaction
	err := r.client.ExecAsSystem(ctx, func(pgTx pgx.Tx) error {
		return pgTx.QueryRow(ctx, query, paymentID).Scan(
			&tx.ID, &tx.WorkspaceID, &tx.Provider, &tx.OrderID, &tx.PaymentID, &tx.Signature,
			&tx.Amount, &tx.Currency, &tx.PlanTier, &tx.BillingInterval, &tx.Status, &tx.Receipt, &tx.CreatedAt, &tx.UpdatedAt,
		)
	})
	if err != nil {
		return nil, err
	}
	return &tx, nil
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
		       amount, currency, plan_tier, status, COALESCE(receipt, ''), created_at, updated_at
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
				&t.Amount, &t.Currency, &t.PlanTier, &t.Status, &t.Receipt, &t.CreatedAt, &t.UpdatedAt,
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
	return r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, query, reconciledStatus, paymentID, wsID, orderID); err != nil {
			return err
		}
		if reconciledStatus == "captured" {
			var planTier string
			_ = tx.QueryRow(ctx, `SELECT plan_tier FROM billing_transactions WHERE workspace_id = $1 AND order_id = $2`, wsID, orderID).Scan(&planTier)
			if planTier == "" {
				planTier = "TEAM"
			}
			licenseKey := fmt.Sprintf("SUB-%s-%s", strings.ToUpper(planTier), wsID.String())
			expiresAt := time.Now().UTC().AddDate(0, 1, 0)
			featuresJSON, _ := json.Marshal([]string{"saml_sso", "scim_provisioning", "custom_rules", "priority_ai_router", "audit_log_cef", "dora_metrics"})
			queryLicense := `
				INSERT INTO organization_licenses (
					id, workspace_id, license_key, organization_name, plan_tier,
					total_seats, allocated_seats, expires_at, is_air_gapped, features_enabled,
					activated_at, updated_at
				) VALUES ($1, $2, $3, $4, $5, 5, 1, $6, false, $7, now(), now())
				ON CONFLICT (license_key) DO UPDATE SET
					plan_tier = EXCLUDED.plan_tier,
					total_seats = EXCLUDED.total_seats,
					expires_at = EXCLUDED.expires_at,
					updated_at = now();
			`
			_, _ = tx.Exec(ctx, queryLicense, uuid.New(), wsID, licenseKey, planTier+" Plan", planTier, expiresAt, string(featuresJSON))
			_ = upsertBillingSeats(ctx, tx, wsID, planTier, 5, expiresAt)
			if paymentID != "" {
				queryLedger := `
					INSERT INTO org_credit_ledger (workspace_id, order_id, payment_id, delta_credits, reason)
					VALUES ($1, $2, $3, 1000, 'RAZORPAY_RECONCILIATION_CAPTURE')
					ON CONFLICT (payment_id) DO NOTHING;
				`
				_, _ = tx.Exec(ctx, queryLedger, wsID, orderID, paymentID)
			}
		}
		payload := fmt.Sprintf(`{"actor_name":"Ledger Reconciliation Engine","order_id":"%s","status":"%s","notes":"%s"}`, orderID, reconciledStatus, notes)
		_, err := tx.Exec(ctx, auditQuery, uuid.New(), wsID, orderID, payload)
		return err
	})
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

// GetWorkspacesSpendEvaluation evaluates current month spend against limits across all workspaces.
func (r *Repository) GetWorkspacesSpendEvaluation(ctx context.Context) ([]SpendLimitEvaluation, error) {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return []SpendLimitEvaluation{}, nil
	}

	startOfMonth := time.Date(time.Now().Year(), time.Now().Month(), 1, 0, 0, 0, 0, time.UTC)

	query := `
		SELECT 
			w.id AS workspace_id,
			w.name AS organization_name,
			COALESCE(sl.monthly_spend_limit_usd, 50.0) AS spend_limit,
			COALESCE(SUM(t.cost_usd), 0.0) AS current_spend,
			COALESCE(SUM(t.prompt_tokens + t.completion_tokens), 0) AS total_tokens,
			COALESCE((
				SELECT email FROM account_profiles 
				WHERE workspace_id = w.id 
				ORDER BY CASE WHEN UPPER(role) = 'OWNER' THEN 1 WHEN UPPER(role) = 'ADMIN' THEN 2 ELSE 3 END 
				LIMIT 1
			), '') AS owner_email
		FROM workspaces w
		LEFT JOIN workspace_spend_limits sl ON sl.workspace_id = w.id
		LEFT JOIN token_usage_records t ON t.workspace_id = w.id AND t.created_at >= $1
		WHERE w.status = 'ACTIVE'
		GROUP BY w.id, w.name, sl.monthly_spend_limit_usd;
	`

	rows, err := r.client.Pool.Query(ctx, query, startOfMonth)
	if err != nil {
		return nil, fmt.Errorf("failed querying workspaces spend evaluation: %w", err)
	}
	defer rows.Close()

	var evaluations []SpendLimitEvaluation
	for rows.Next() {
		var e SpendLimitEvaluation
		if err := rows.Scan(
			&e.WorkspaceID, &e.OrganizationName, &e.MonthlySpendLimit,
			&e.CurrentSpendUSD, &e.TotalTokensUsed, &e.OwnerEmail,
		); err != nil {
			return nil, err
		}
		if e.MonthlySpendLimit > 0 {
			e.UsagePercentage = (e.CurrentSpendUSD / e.MonthlySpendLimit) * 100.0
		} else {
			e.UsagePercentage = 0
		}
		evaluations = append(evaluations, e)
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

// RevokePaymentCredits records a clawback in the double-entry ledger and halts or downgrades the tenant.
func (r *Repository) RevokePaymentCredits(ctx context.Context, wsID uuid.UUID, orderID, paymentID, reason string, deltaCredits int) error {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return nil
	}
	queryLedger := `
		INSERT INTO org_credit_ledger (workspace_id, order_id, payment_id, delta_credits, reason, created_at)
		VALUES ($1, $2, $3, $4, $5, NOW());
	`
	queryTx := `
		UPDATE billing_transactions
		SET status = CASE WHEN $4 LIKE '%dispute%' THEN 'disputed' ELSE 'refunded' END,
		    updated_at = NOW()
		WHERE workspace_id = $1 AND (payment_id = $2 OR order_id = $3);
	`
	queryLicense := `
		UPDATE organization_licenses
		SET plan_tier = 'FREE',
		    total_seats = 1,
		    updated_at = NOW()
		WHERE workspace_id = $1;
	`
	querySeats := `
		UPDATE organization_billing_seats
		SET tier = 'FREE',
		    max_seats = 1,
		    updated_at = NOW()
		WHERE workspace_id = $1;
	`
	return r.client.ExecWithTenant(ctx, wsID, func(pgTx pgx.Tx) error {
		refundPaymentID := fmt.Sprintf("%s_%s_%d", paymentID, reason, time.Now().UnixNano())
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
}

// UpdateSeatCapacity updates the seat limit for a workspace while enforcing that the seat cap cannot be downgraded below the active committer count.
func (r *Repository) UpdateSeatCapacity(ctx context.Context, wsID uuid.UUID, newSeats int) error {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return nil
	}
	return r.client.ExecWithTenant(ctx, wsID, func(pgTx pgx.Tx) error {
		var allocated int
		err := pgTx.QueryRow(ctx, `SELECT allocated_seats FROM organization_billing_seats WHERE workspace_id = $1`, wsID).Scan(&allocated)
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
		       amount, currency, plan_tier, COALESCE(billing_interval, 'monthly'), status, COALESCE(receipt, ''),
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
				&tx.Amount, &tx.Currency, &tx.PlanTier, &tx.BillingInterval, &tx.Status, &tx.Receipt,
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
		       amount, currency, plan_tier, COALESCE(billing_interval, 'monthly'), status, COALESCE(receipt, ''),
		       created_at, updated_at
		FROM billing_transactions
		WHERE workspace_id = $1 AND (id::text = $2 OR order_id = $2)
		LIMIT 1;
	`
	var tx models.BillingTransaction
	err := r.client.ExecWithTenant(ctx, wsID, func(pgTx pgx.Tx) error {
		return pgTx.QueryRow(ctx, query, wsID, trimmed).Scan(
			&tx.ID, &tx.WorkspaceID, &tx.Provider, &tx.OrderID, &tx.PaymentID, &tx.Signature,
			&tx.Amount, &tx.Currency, &tx.PlanTier, &tx.BillingInterval, &tx.Status, &tx.Receipt,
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

