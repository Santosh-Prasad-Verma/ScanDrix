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
	"strings"
	"time"
)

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

// RevokePaymentCredits records a clawback in the double-entry ledger, marks matching
// transactions and prepaid credit checkout orders refunded/disputed, and downgrades
// the workspace license on full refund or dispute.
func (r *Repository) RevokePaymentCredits(ctx context.Context, wsID uuid.UUID, orderID, paymentID, reason string, deltaCredits int) error {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return nil
	}
	lowerReason := strings.ToLower(strings.TrimSpace(reason))
	isDispute := strings.Contains(lowerReason, "dispute")
	queryLedger := `
		INSERT INTO org_credit_ledger (workspace_id, order_id, payment_id, delta_credits, reason, created_at)
		VALUES ($1, $2, $3, $4, $5, NOW())
		ON CONFLICT (payment_id) DO NOTHING;
	`
	queryTx := `
		UPDATE billing_transactions
		SET status = CASE WHEN $4 THEN 'disputed' ELSE 'refunded' END,
		    updated_at = NOW()
		WHERE workspace_id = $1 AND (payment_id = $2 OR order_id = $3);
	`
	queryCreditOrder := `
		UPDATE billing_credit_checkout_orders
		SET status = CASE WHEN $4 THEN 'disputed' ELSE 'refunded' END
		WHERE workspace_id = $1 AND (payment_id = $2 OR order_id = $3)
		  AND status IN ('created', 'paid');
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
		trimmedPayment := strings.TrimSpace(paymentID)
		trimmedReason := strings.TrimSpace(reason)
		refundPaymentID := fmt.Sprintf("refund_%s_%s", trimmedPayment, trimmedReason)
		if strings.Contains(lowerReason, "partial") || strings.Contains(lowerReason, "credit_refund") {
			refundPaymentID = fmt.Sprintf("refund_%s_%s_%d", trimmedPayment, trimmedReason, deltaCredits)
		}
		if _, err := pgTx.Exec(ctx, queryLedger, wsID, orderID, refundPaymentID, -deltaCredits, reason); err != nil {
			return err
		}
		if _, err := pgTx.Exec(ctx, queryTx, wsID, paymentID, orderID, isDispute); err != nil {
			return err
		}
		if _, err := pgTx.Exec(ctx, queryCreditOrder, wsID, paymentID, orderID, isDispute); err != nil {
			return err
		}
		if reason == "FULL_REFUND" || (isDispute && reason != "CREDIT_REFUND") {
			if _, err := pgTx.Exec(ctx, queryLicense, wsID); err != nil {
				return err
			}
			if _, err := pgTx.Exec(ctx, querySeats, wsID); err != nil {
				return err
			}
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

	err := r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		if _, sErr := tx.Exec(ctx, `SELECT set_config('app.current_tenant_id', $1, true)`, wsID.String()); sErr != nil {
			return sErr
		}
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
		if lockErr := tx.QueryRow(ctx, `SELECT code FROM billing_coupons WHERE code = $1 FOR UPDATE`, normCode).Scan(&dummy); lockErr != nil && !errors.Is(lockErr, pgx.ErrNoRows) {
			return lockErr
		}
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
