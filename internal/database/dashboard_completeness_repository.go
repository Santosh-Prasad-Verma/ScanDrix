package database

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/scandrix/backend/internal/llm/byok"
	"github.com/scandrix/backend/pkg/models"
)

const (
	orgParamRepoSelectionConfig = "repository_selection_config"
	orgParamFixedEgressIPPref   = "fixed_egress_ip_pref"
	orgParamOnboardingFinished  = "onboarding_finished"
)

// UpdateIntegrationConnectionSettings updates mutable connection fields owned by the workspace.
func (r *Repository) UpdateIntegrationConnectionSettings(
	ctx context.Context,
	wsID, connID uuid.UUID,
	name *string,
	reviewEnabled *bool,
) (*models.IntegrationConnection, error) {
	if r == nil || r.client == nil {
		return nil, fmt.Errorf("database client unavailable")
	}
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		cmd, execErr := tx.Exec(ctx, `
			UPDATE integration_connections
			SET
				account_name = CASE WHEN $3::text IS NOT NULL AND TRIM($3::text) <> '' THEN TRIM($3::text) ELSE account_name END,
				review_enabled = COALESCE($4::boolean, review_enabled),
				updated_at = NOW()
			WHERE workspace_id = $1 AND id = $2
		`, wsID, connID, name, reviewEnabled)
		if execErr != nil {
			return execErr
		}
		if cmd.RowsAffected() == 0 {
			return pgx.ErrNoRows
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return r.GetIntegrationConnectionByID(ctx, wsID, connID)
}

// GetIntegrationConnectionAccess returns the workspace user IDs permitted to use a connection.
func (r *Repository) GetIntegrationConnectionAccess(ctx context.Context, wsID, connID uuid.UUID) ([]string, error) {
	if r == nil || r.client == nil {
		return nil, fmt.Errorf("database client unavailable")
	}
	var raw []byte
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT COALESCE(allowed_user_ids, '[]'::jsonb)
			FROM integration_connections
			WHERE workspace_id = $1 AND id = $2
		`, wsID, connID).Scan(&raw)
	})
	if err != nil {
		return nil, err
	}
	var out []string
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &out); err != nil {
			return nil, fmt.Errorf("decode connection access list: %w", err)
		}
	}
	if out == nil {
		out = []string{}
	}
	return out, nil
}

// SetIntegrationConnectionAccess replaces the workspace user IDs allowed for a connection.
func (r *Repository) SetIntegrationConnectionAccess(ctx context.Context, wsID, connID uuid.UUID, userIDs []string) ([]string, error) {
	if r == nil || r.client == nil {
		return nil, fmt.Errorf("database client unavailable")
	}
	cleaned := make([]string, 0, len(userIDs))
	seen := make(map[string]struct{}, len(userIDs))
	for _, raw := range userIDs {
		id := strings.TrimSpace(raw)
		if id == "" {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		cleaned = append(cleaned, id)
	}
	encoded, err := json.Marshal(cleaned)
	if err != nil {
		return nil, err
	}
	err = r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		cmd, execErr := tx.Exec(ctx, `
			UPDATE integration_connections
			SET allowed_user_ids = $3::jsonb, updated_at = NOW()
			WHERE workspace_id = $1 AND id = $2
		`, wsID, connID, encoded)
		if execErr != nil {
			return execErr
		}
		if cmd.RowsAffected() == 0 {
			return pgx.ErrNoRows
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return cleaned, nil
}

// GetConnectionReviewEnabled returns whether automatic reviews are enabled on a connection.
func (r *Repository) GetConnectionReviewEnabled(ctx context.Context, wsID, connID uuid.UUID) (bool, error) {
	if r == nil || r.client == nil {
		return true, fmt.Errorf("database client unavailable")
	}
	var enabled bool
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT COALESCE(review_enabled, TRUE)
			FROM integration_connections
			WHERE workspace_id = $1 AND id = $2
		`, wsID, connID).Scan(&enabled)
	})
	return enabled, err
}

// CloneIntegrationToTeam copies team-level parameters/settings from sourceTeamID to targetTeamID in the same workspace.
func (r *Repository) CloneIntegrationToTeam(ctx context.Context, wsID, sourceTeamID, targetTeamID uuid.UUID, platform, category string) error {
	if r == nil || r.client == nil {
		return fmt.Errorf("database client unavailable")
	}
	return r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		// Verify both teams belong to the same authenticated workspace.
		var cnt int
		if err := tx.QueryRow(ctx, `
			SELECT COUNT(*)::int FROM teams WHERE workspace_id = $1 AND id IN ($2, $3)
		`, wsID, sourceTeamID, targetTeamID).Scan(&cnt); err != nil {
			return err
		}
		if sourceTeamID == targetTeamID {
			if cnt < 1 {
				return pgx.ErrNoRows
			}
			return nil
		}
		if cnt < 2 {
			return pgx.ErrNoRows
		}
		_, err := tx.Exec(ctx, `
			INSERT INTO parameters (workspace_id, team_id, config_key, config_value, description, active, version)
			SELECT workspace_id, $3, config_key, config_value, description, active, version
			FROM parameters
			WHERE workspace_id = $1 AND team_id = $2 AND active = TRUE
			  AND ($4 = '' OR config_key ILIKE '%' || $4 || '%')
			ON CONFLICT (workspace_id, COALESCE(team_id, '00000000-0000-0000-0000-000000000000'::uuid), config_key)
			WHERE active = true
			DO UPDATE SET
				config_value = EXCLUDED.config_value,
				updated_at = NOW()
		`, wsID, sourceTeamID, targetTeamID, strings.TrimSpace(category))
		return err
	})
}

// GetRepositorySelectionConfig returns the persisted repository selection mode and sync metadata.
func (r *Repository) GetRepositorySelectionConfig(ctx context.Context, wsID uuid.UUID) (map[string]any, error) {
	if r == nil || r.client == nil {
		return nil, fmt.Errorf("database client unavailable")
	}
	param, err := r.GetOrganizationParameter(ctx, wsID, orgParamRepoSelectionConfig)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	out := map[string]any{
		"mode":                   "manual",
		"includeForksAndMirrors": false,
		"sync":                   nil,
	}
	if param != nil && len(param.ConfigValue) > 0 {
		var parsed map[string]any
		if json.Unmarshal(param.ConfigValue, &parsed) == nil {
			for k, v := range parsed {
				out[k] = v
			}
		}
	}
	return out, nil
}

// SetRepositorySelectionConfig persists repository auto-selection mode and latest sync status.
func (r *Repository) SetRepositorySelectionConfig(ctx context.Context, wsID uuid.UUID, mode string, includeForks bool, syncStatus map[string]any) (map[string]any, error) {
	if r == nil || r.client == nil {
		return nil, fmt.Errorf("database client unavailable")
	}
	modeClean := "manual"
	if strings.EqualFold(strings.TrimSpace(mode), "all") {
		modeClean = "all"
	}
	payload := map[string]any{
		"mode":                   modeClean,
		"includeForksAndMirrors": includeForks,
		"sync":                   syncStatus,
		"updatedAt":              time.Now().UTC().Format(time.RFC3339),
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	if err := r.SetOrganizationParameter(ctx, wsID, orgParamRepoSelectionConfig, encoded, "Repository selection mode"); err != nil {
		return nil, err
	}
	return payload, nil
}

// UpdateAuthorFilters merges ignoredUsers and allowedUsers either org-wide or scoped to connectionId,
// preserving existing fields (e.g. seededBotIds, connections map) in auto_license_assignment.
func (r *Repository) UpdateAuthorFilters(ctx context.Context, wsID uuid.UUID, connectionID string, ignoredUsers, allowedUsers []string) error {
	if r == nil || r.client == nil {
		return fmt.Errorf("database client unavailable")
	}
	if ignoredUsers == nil {
		ignoredUsers = []string{}
	}
	if allowedUsers == nil {
		allowedUsers = []string{}
	}

	existing := map[string]any{}
	if param, err := r.GetOrganizationParameter(ctx, wsID, models.OrgParamKeyAutoLicenseAssignment); err == nil && param != nil && len(param.ConfigValue) > 0 {
		_ = json.Unmarshal(param.ConfigValue, &existing)
	}
	if existing == nil {
		existing = map[string]any{}
	}

	connID := strings.TrimSpace(connectionID)
	if connID != "" {
		conns, _ := existing["connections"].(map[string]any)
		if conns == nil {
			conns = map[string]any{}
		}
		entry, _ := conns[connID].(map[string]any)
		if entry == nil {
			entry = map[string]any{}
		}
		entry["ignoredUsers"] = ignoredUsers
		entry["allowedUsers"] = allowedUsers
		conns[connID] = entry
		existing["connections"] = conns
	} else {
		existing["ignoredUsers"] = ignoredUsers
		existing["allowedUsers"] = allowedUsers
	}

	raw, err := json.Marshal(existing)
	if err != nil {
		return err
	}
	if err := r.SetOrganizationParameter(ctx, wsID, models.OrgParamKeyAutoLicenseAssignment, raw, "Auto-license author filters"); err != nil {
		return err
	}
	if len(ignoredUsers) > 0 {
		ignoredJSON, _ := json.Marshal(ignoredUsers)
		_ = r.SetOrganizationParameter(ctx, wsID, models.OrgParamKeyAutoLicenseAllowedUsers, ignoredJSON, "Auto-license author filters (allowed)")
	}
	return nil
}

// GetFixedEgressIPPreference returns whether fixed outbound egress was enabled for this workspace.
func (r *Repository) GetFixedEgressIPPreference(ctx context.Context, wsID uuid.UUID) (bool, *time.Time, error) {
	if r == nil || r.client == nil {
		return false, nil, fmt.Errorf("database client unavailable")
	}
	param, err := r.GetOrganizationParameter(ctx, wsID, orgParamFixedEgressIPPref)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil, nil
		}
		return false, nil, err
	}
	if param == nil {
		return false, nil, nil
	}
	var parsed struct {
		Enabled   bool   `json:"enabled"`
		UpdatedAt string `json:"updatedAt"`
	}
	_ = json.Unmarshal(param.ConfigValue, &parsed)
	ts := param.UpdatedAt
	return parsed.Enabled, &ts, nil
}

// SetFixedEgressIPPreference persists the workspace's fixed egress IP toggle preference.
func (r *Repository) SetFixedEgressIPPreference(ctx context.Context, wsID uuid.UUID, enabled bool) (*time.Time, error) {
	if r == nil || r.client == nil {
		return nil, fmt.Errorf("database client unavailable")
	}
	now := time.Now().UTC()
	payload, _ := json.Marshal(map[string]any{
		"enabled":   enabled,
		"turnedOff": !enabled,
		"source":    "manual",
		"updatedAt": now.Format(time.RFC3339),
	})
	if err := r.SetOrganizationParameter(ctx, wsID, orgParamFixedEgressIPPref, payload, "Fixed outbound egress IP preference"); err != nil {
		return nil, err
	}
	return &now, nil
}

// MarkOnboardingFinished records workspace onboarding completion in organization_parameters and checklist dismissal.
func (r *Repository) MarkOnboardingFinished(ctx context.Context, wsID uuid.UUID, actorEmail string) error {
	if r == nil || r.client == nil {
		return fmt.Errorf("database client unavailable")
	}
	payload, _ := json.Marshal(map[string]any{
		"completed":   true,
		"completedBy": actorEmail,
		"completedAt": time.Now().UTC().Format(time.RFC3339),
	})
	if err := r.SetOrganizationParameter(ctx, wsID, orgParamOnboardingFinished, payload, "Workspace onboarding completion"); err != nil {
		return err
	}
	_ = r.SetOrganizationParameter(ctx, wsID, "onboarding_checklist_dismissed", []byte(`true`), "Onboarding checklist dismissed")
	return nil
}

// GetOrCreateInvitationTokenForUser fetches or mints a valid pending team_invitations ID for a workspace member.
func (r *Repository) GetOrCreateInvitationTokenForUser(ctx context.Context, wsID, targetUserID uuid.UUID, inviterEmail string) (string, error) {
	if r == nil || r.client == nil {
		return "", fmt.Errorf("database client unavailable")
	}
	var invID string
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		// Look up target user inside this workspace (users or team_members)
		var email, role string
		var teamID, memberID *uuid.UUID

		uErr := tx.QueryRow(ctx, `
			SELECT u.email, COALESCE(u.role::text, 'member')
			FROM users u
			WHERE u.uuid = $1 AND u.organization_id = $2
		`, targetUserID, wsID).Scan(&email, &role)
		if uErr == nil && email != "" {
			_ = tx.QueryRow(ctx, `
				SELECT tm.team_id, tm.id
				FROM team_members tm
				JOIN teams t ON t.id = tm.team_id
				WHERE t.workspace_id = $1 AND (tm.user_id = $2 OR LOWER(tm.email) = LOWER($3))
				ORDER BY tm.created_at ASC
				LIMIT 1
			`, wsID, targetUserID, email).Scan(&teamID, &memberID)
		} else {
			mErr := tx.QueryRow(ctx, `
				SELECT tm.email, LOWER(COALESCE(tm.role, 'member')), tm.team_id, tm.id
				FROM team_members tm
				JOIN teams t ON t.id = tm.team_id
				WHERE t.workspace_id = $1 AND (tm.id = $2 OR tm.user_id = $2)
				LIMIT 1
			`, wsID, targetUserID).Scan(&email, &role, &teamID, &memberID)
			if mErr != nil || strings.TrimSpace(email) == "" {
				return pgx.ErrNoRows
			}
		}

		// Ensure a default team exists in workspace if user wasn't attached to a specific team yet
		if teamID == nil || *teamID == uuid.Nil {
			var fallbackTeam uuid.UUID
			if err := tx.QueryRow(ctx, `
				SELECT id FROM teams WHERE workspace_id = $1 ORDER BY created_at ASC LIMIT 1
			`, wsID).Scan(&fallbackTeam); err == nil {
				teamID = &fallbackTeam
			} else {
				newTeamID := uuid.New()
				if _, err := tx.Exec(ctx, `
					INSERT INTO teams (id, workspace_id, name, description)
					VALUES ($1, $2, 'Default', 'Default workspace team')
					ON CONFLICT DO NOTHING
				`, newTeamID, wsID); err != nil {
					return err
				}
				teamID = &newTeamID
			}
		}

		var existingID uuid.UUID
		findErr := tx.QueryRow(ctx, `
			SELECT id FROM team_invitations
			WHERE workspace_id = $1 AND LOWER(email) = LOWER($2) AND status = 'pending' AND expires_at > NOW()
			ORDER BY created_at DESC LIMIT 1
		`, wsID, email).Scan(&existingID)
		if findErr == nil && existingID != uuid.Nil {
			invID = existingID.String()
			return nil
		}

		newInvID := uuid.New()
		_, insErr := tx.Exec(ctx, `
			INSERT INTO team_invitations (id, workspace_id, team_id, team_member_id, email, role, inviter_email, status, expires_at)
			VALUES ($1, $2, $3, $4, LOWER($5), $6, $7, 'pending', NOW() + INTERVAL '7 days')
			ON CONFLICT (team_id, LOWER(email)) DO UPDATE SET
				id = EXCLUDED.id,
				status = 'pending',
				inviter_email = EXCLUDED.inviter_email,
				expires_at = NOW() + INTERVAL '7 days',
				updated_at = NOW()
		`, newInvID, wsID, *teamID, memberID, email, strings.ToLower(role), inviterEmail)
		if insErr != nil {
			return insErr
		}
		invID = newInvID.String()
		return nil
	})
	return invID, err
}

// ListWorkspacePRAuthors returns distinct PR authors recorded for this workspace as fallback member labels.
func (r *Repository) ListWorkspacePRAuthors(ctx context.Context, wsID uuid.UUID) ([]string, error) {
	if r == nil || r.client == nil {
		return nil, fmt.Errorf("database client unavailable")
	}
	out := make([]string, 0)
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT DISTINCT author_username FROM pull_request_reviews
			WHERE workspace_id = $1 AND COALESCE(TRIM(author_username), '') <> ''
			ORDER BY author_username ASC
			LIMIT 250
		`, wsID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var a string
			if err := rows.Scan(&a); err != nil {
				return err
			}
			out = append(out, a)
		}
		return rows.Err()
	})
	return out, err
}

// --- Billing Credits, Auto Top-Up & Trials ---

// CreditAutoTopUpState represents stored prepaid credit auto top-up configuration and monthly accounting.
type CreditAutoTopUpState struct {
	Enabled             bool     `json:"enabled"`
	ThresholdUsd        *float64 `json:"thresholdUsd"`
	AmountUsd           *float64 `json:"amountUsd"`
	MonthlyLimitUsd     *float64 `json:"monthlyLimitUsd"`
	MonthlyPurchasedUsd float64  `json:"monthlyPurchasedUsd"`
	MonthlyReservedUsd  float64  `json:"monthlyReservedUsd"`
	MonthlyRemainingUsd *float64 `json:"monthlyRemainingUsd"`
	MonthlyLimitReached bool     `json:"monthlyLimitReached"`
	ResetsAt            string   `json:"resetsAt"`
	PaymentMethod       *string  `json:"paymentMethod"`
	LastAt              *string  `json:"lastAt"`
	LastError           *string  `json:"lastError"`
	PendingOrderID      string   `json:"-"`
}

func (r *Repository) getCreditAutoTopUpStateInTx(ctx context.Context, tx pgx.Tx, wsID uuid.UUID) (*CreditAutoTopUpState, error) {
	now := time.Now().UTC()
	monthStart := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	nextMonthStart := monthStart.AddDate(0, 1, 0)

	state := &CreditAutoTopUpState{
		ResetsAt: nextMonthStart.Format(time.RFC3339),
	}

	var lastAt *time.Time
	var pendingOrder *string
	err := tx.QueryRow(ctx, `
		SELECT
			enabled,
			threshold_usd::float8,
			amount_usd::float8,
			monthly_limit_usd::float8,
			payment_method_label,
			pending_order_id,
			last_at,
			last_error
		FROM billing_credit_auto_topup
		WHERE workspace_id = $1
	`, wsID).Scan(
		&state.Enabled,
		&state.ThresholdUsd,
		&state.AmountUsd,
		&state.MonthlyLimitUsd,
		&state.PaymentMethod,
		&pendingOrder,
		&lastAt,
		&state.LastError,
	)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	if lastAt != nil {
		s := lastAt.UTC().Format(time.RFC3339)
		state.LastAt = &s
	}
	if pendingOrder != nil {
		state.PendingOrderID = *pendingOrder
	}

	var monthlyPurchasedCredits int64
	if qErr := tx.QueryRow(ctx, `
		SELECT COALESCE(SUM(delta_credits), 0)::bigint
		FROM org_credit_ledger
		WHERE workspace_id = $1 AND delta_credits > 0 AND created_at >= $2
	`, wsID, monthStart).Scan(&monthlyPurchasedCredits); qErr == nil {
		state.MonthlyPurchasedUsd = float64(monthlyPurchasedCredits) / 100.0
	}

	if state.MonthlyLimitUsd != nil {
		rem := *state.MonthlyLimitUsd - state.MonthlyPurchasedUsd - state.MonthlyReservedUsd
		if rem < 0 {
			rem = 0
		}
		state.MonthlyRemainingUsd = &rem
		amt := 0.0
		if state.AmountUsd != nil {
			amt = *state.AmountUsd
		}
		state.MonthlyLimitReached = amt > 0 && rem < amt
	}

	return state, nil
}

// GetCreditSummaryState returns lifetime stats plus current auto top-up configuration for /credits/balance.
func (r *Repository) GetCreditSummaryState(ctx context.Context, wsID uuid.UUID) (lifetimePurchasedUsd float64, lastPurchaseAt *string, auto *CreditAutoTopUpState, err error) {
	if r == nil || r.client == nil {
		return 0, nil, nil, fmt.Errorf("database client unavailable")
	}
	err = r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		var purchasedCredits int64
		var lastPurch *time.Time
		if qErr := tx.QueryRow(ctx, `
			SELECT COALESCE(SUM(delta_credits), 0)::bigint, MAX(created_at)
			FROM org_credit_ledger
			WHERE workspace_id = $1 AND delta_credits > 0
		`, wsID).Scan(&purchasedCredits, &lastPurch); qErr != nil {
			return qErr
		}
		lifetimePurchasedUsd = float64(purchasedCredits) / 100.0
		if lastPurch != nil {
			s := lastPurch.UTC().Format(time.RFC3339)
			lastPurchaseAt = &s
		}
		st, sErr := r.getCreditAutoTopUpStateInTx(ctx, tx, wsID)
		if sErr != nil {
			return sErr
		}
		auto = st
		return nil
	})
	return lifetimePurchasedUsd, lastPurchaseAt, auto, err
}

var (
	ErrNoPaymentMethodOnFile = errors.New("NO_PAYMENT_METHOD")
	ErrAutoTopUpPending      = errors.New("AUTO_TOP_UP_PENDING")
)

// UpsertCreditAutoTopUp validates and persists credit auto top-up rules in PostgreSQL.
func (r *Repository) UpsertCreditAutoTopUp(
	ctx context.Context,
	wsID uuid.UUID,
	enabled bool,
	thresholdUsd, amountUsd, monthlyLimitUsd *float64,
) (*CreditAutoTopUpState, error) {
	if r == nil || r.client == nil {
		return nil, fmt.Errorf("database client unavailable")
	}
	var out *CreditAutoTopUpState
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		cur, err := r.getCreditAutoTopUpStateInTx(ctx, tx, wsID)
		if err != nil {
			return err
		}
		if cur.PendingOrderID != "" {
			return ErrAutoTopUpPending
		}
		if enabled && (cur.PaymentMethod == nil || strings.TrimSpace(*cur.PaymentMethod) == "") {
			return ErrNoPaymentMethodOnFile
		}
		_, err = tx.Exec(ctx, `
			INSERT INTO billing_credit_auto_topup (
				workspace_id, enabled, threshold_usd, amount_usd, monthly_limit_usd, updated_at
			)
			VALUES ($1, $2, $3, $4, $5, NOW())
			ON CONFLICT (workspace_id) DO UPDATE SET
				enabled = EXCLUDED.enabled,
				threshold_usd = COALESCE(EXCLUDED.threshold_usd, billing_credit_auto_topup.threshold_usd),
				amount_usd = COALESCE(EXCLUDED.amount_usd, billing_credit_auto_topup.amount_usd),
				monthly_limit_usd = EXCLUDED.monthly_limit_usd,
				updated_at = NOW()
		`, wsID, enabled, thresholdUsd, amountUsd, monthlyLimitUsd)
		if err != nil {
			return err
		}
		out, err = r.getCreditAutoTopUpStateInTx(ctx, tx, wsID)
		return err
	})
	return out, err
}

// SaveCreditPaymentMethod stores verified payment-method display metadata for auto top-up.
func (r *Repository) SaveCreditPaymentMethod(ctx context.Context, wsID uuid.UUID, customerID, tokenID, label string) error {
	if r == nil || r.client == nil {
		return fmt.Errorf("database client unavailable")
	}
	return r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO billing_credit_auto_topup (
				workspace_id, payment_method_label, razorpay_customer_id, razorpay_token_id, updated_at
			)
			VALUES ($1, $2, $3, $4, NOW())
			ON CONFLICT (workspace_id) DO UPDATE SET
				payment_method_label = EXCLUDED.payment_method_label,
				razorpay_customer_id = EXCLUDED.razorpay_customer_id,
				razorpay_token_id = EXCLUDED.razorpay_token_id,
				last_error = NULL,
				updated_at = NOW()
		`, wsID, label, customerID, tokenID)
		return err
	})
}

// ClearCreditPaymentMethod detaches any saved card and disables auto top-up unless a charge is pending.
func (r *Repository) ClearCreditPaymentMethod(ctx context.Context, wsID uuid.UUID) (*CreditAutoTopUpState, error) {
	if r == nil || r.client == nil {
		return nil, fmt.Errorf("database client unavailable")
	}
	var out *CreditAutoTopUpState
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		cur, err := r.getCreditAutoTopUpStateInTx(ctx, tx, wsID)
		if err != nil {
			return err
		}
		if cur.PendingOrderID != "" {
			return ErrAutoTopUpPending
		}
		_, err = tx.Exec(ctx, `
			INSERT INTO billing_credit_auto_topup (workspace_id, enabled, payment_method_label, razorpay_customer_id, razorpay_token_id, updated_at)
			VALUES ($1, FALSE, NULL, NULL, NULL, NOW())
			ON CONFLICT (workspace_id) DO UPDATE SET
				enabled = FALSE,
				payment_method_label = NULL,
				razorpay_customer_id = NULL,
				razorpay_token_id = NULL,
				updated_at = NOW()
		`, wsID)
		if err != nil {
			return err
		}
		out, err = r.getCreditAutoTopUpStateInTx(ctx, tx, wsID)
		return err
	})
	return out, err
}

// CreateCreditCheckoutOrder records a newly created Razorpay credit purchase order or payment link.
func (r *Repository) CreateCreditCheckoutOrder(
	ctx context.Context,
	wsID uuid.UUID,
	orderID string,
	creditUsd, chargeUsd, markupPct float64,
	currency, paymentLinkID, checkoutURL string,
) error {
	if r == nil || r.client == nil {
		return fmt.Errorf("database client unavailable")
	}
	return r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO billing_credit_checkout_orders (
				order_id, workspace_id, credit_usd, charge_usd, markup_pct, currency, status, payment_link_id, checkout_url
			)
			VALUES ($1, $2, $3, $4, $5, $6, 'created', NULLIF($7, ''), NULLIF($8, ''))
		`, orderID, wsID, creditUsd, chargeUsd, markupPct, currency, paymentLinkID, checkoutURL)
		return err
	})
}

// CompleteCreditCheckoutOrder atomically credits org_credit_ledger once for a paid Razorpay credit order.
func (r *Repository) CompleteCreditCheckoutOrder(ctx context.Context, wsID uuid.UUID, orderID, paymentID string) (float64, error) {
	creditedUsd, _, err := r.CompleteCreditCheckoutOrderWithClaim(ctx, wsID, orderID, paymentID)
	return creditedUsd, err
}

// CompleteCreditCheckoutOrderWithClaim atomically credits org_credit_ledger once and reports claimed=true only for the winning transition.
func (r *Repository) CompleteCreditCheckoutOrderWithClaim(ctx context.Context, wsID uuid.UUID, orderID, paymentID string) (float64, bool, error) {
	if r == nil || r.client == nil {
		return 0, false, fmt.Errorf("database client unavailable")
	}
	var creditedUsd float64
	var claimed bool
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		var status string
		err := tx.QueryRow(ctx, `
			SELECT credit_usd::float8, status
			FROM billing_credit_checkout_orders
			WHERE workspace_id = $1 AND order_id = $2
			FOR UPDATE
		`, wsID, orderID).Scan(&creditedUsd, &status)
		if err != nil {
			return err
		}
		if status == "paid" {
			return nil
		}
		if creditedUsd <= 0 {
			return errors.New("order is not a prepaid credit purchase")
		}
		deltaCredits := int(creditedUsd*100 + 0.5)
		_, err = tx.Exec(ctx, `
			INSERT INTO org_credit_ledger (workspace_id, order_id, payment_id, delta_credits, reason)
			VALUES ($1, $2, $3, $4, 'Prepaid AI credit purchase')
			ON CONFLICT (payment_id) DO NOTHING
		`, wsID, orderID, paymentID, deltaCredits)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `
			UPDATE billing_credit_checkout_orders
			SET status = 'paid', payment_id = $3, completed_at = NOW()
			WHERE workspace_id = $1 AND order_id = $2
		`, wsID, orderID, paymentID)
		if err == nil {
			claimed = true
		}
		return err
	})
	return creditedUsd, claimed, err
}

// TrialUnlockRecord mirrors TrialUnlock expected by the subscription status page.
type TrialUnlockRecord struct {
	Key           string  `json:"key"`
	Status        string  `json:"status"`
	RewardCredits float64 `json:"rewardCredits,omitempty"`
	Title         string  `json:"title,omitempty"`
	Description   string  `json:"description,omitempty"`
	CompletedAt   string  `json:"completedAt,omitempty"`
}

// WorkspaceTrialState mirrors OrganizationLicenseTrial for billing endpoints.
type WorkspaceTrialState struct {
	Valid                       bool                `json:"valid"`
	SubscriptionStatus          string              `json:"subscriptionStatus"`
	PlanType                    string              `json:"planType,omitempty"`
	TrialStart                  string              `json:"trialStart,omitempty"`
	TrialEnd                    string              `json:"trialEnd"`
	BYOK                        bool                `json:"byok"`
	TrialReviewCreditsTotal     float64             `json:"trialReviewCreditsTotal"`
	TrialReviewCreditsUsed      float64             `json:"trialReviewCreditsUsed"`
	TrialReviewCreditsRemaining float64             `json:"trialReviewCreditsRemaining"`
	TrialCreditTier             string              `json:"trialCreditTier"`
	TrialUnlocks                []TrialUnlockRecord `json:"trialUnlocks"`
}

func buildTrialUnlocks(companyEmailVerified bool, wsMembersCount, codeHostMembersCount int, byok bool, existing []TrialUnlockRecord) ([]TrialUnlockRecord, float64) {
	now := time.Now().UTC().Format(time.RFC3339)
	prevCompletedAt := make(map[string]string, len(existing))
	for _, u := range existing {
		if u.CompletedAt != "" {
			prevCompletedAt[u.Key] = u.CompletedAt
		}
	}
	resolveAt := func(key string, done bool) string {
		if !done {
			return ""
		}
		if prevCompletedAt[key] != "" {
			return prevCompletedAt[key]
		}
		return now
	}
	status := func(done bool) string {
		if done {
			return "completed"
		}
		return "locked"
	}

	unlocks := []TrialUnlockRecord{
		{
			Key:           "company_email",
			Status:        status(companyEmailVerified),
			RewardCredits: 5,
			Title:         "Sign up with a work email",
			Description:   "Unlocks +5 bonus trial PR reviews.",
			CompletedAt:   resolveAt("company_email", companyEmailVerified),
		},
		{
			Key:           "team_setup",
			Status:        status(wsMembersCount >= 2),
			RewardCredits: 5,
			Title:         "Invite a teammate",
			Description:   "Add at least 2 workspace members to unlock +5 PR reviews.",
			CompletedAt:   resolveAt("team_setup", wsMembersCount >= 2),
		},
		{
			Key:           "code_org_10_plus",
			Status:        status(codeHostMembersCount >= 10),
			RewardCredits: 20,
			Title:         "Connect a 10+ member code host org",
			Description:   "Unlocks +20 bonus PR reviews for qualifying engineering teams.",
			CompletedAt:   resolveAt("code_org_10_plus", codeHostMembersCount >= 10),
		},
		{
			Key:           "byok",
			Status:        status(byok),
			RewardCredits: 0,
			Title:         "Configure BYOK provider",
			Description:   "Run unlimited PR reviews on your own AI provider keys.",
			CompletedAt:   resolveAt("byok", byok),
		},
	}

	bonus := 0.0
	for _, u := range unlocks {
		if u.Status == "completed" || u.Status == "claimed" {
			bonus += u.RewardCredits
		}
	}
	return unlocks, bonus
}

// StartWorkspaceTrial starts (or returns existing active) workspace trial in PostgreSQL.
func (r *Repository) StartWorkspaceTrial(ctx context.Context, wsID uuid.UUID, planTier string, trialDays int, baseCredits float64, byok bool) (*WorkspaceTrialState, error) {
	if r == nil || r.client == nil {
		return nil, fmt.Errorf("database client unavailable")
	}
	if trialDays <= 0 {
		trialDays = 14
	}
	if baseCredits <= 0 {
		baseCredits = 5
	}
	if strings.TrimSpace(planTier) == "" {
		planTier = "teams_managed"
	}

	var out *WorkspaceTrialState
	err := r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		cur, curErr := r.readWorkspaceTrialInTx(ctx, tx, wsID)
		if curErr == nil && cur != nil {
			if cur.SubscriptionStatus == "trial" || cur.SubscriptionStatus == "converted" || cur.SubscriptionStatus == "ineligible" {
				out = cur
				return nil
			}
		}

		conflict, cErr := hasWorkspaceConflictInClaimLedgerTx(ctx, tx, wsID)
		if cErr == nil && conflict {
			if mErr := markWorkspaceTrialIneligibleTx(ctx, tx, wsID); mErr != nil {
				return mErr
			}
			out, curErr = r.readWorkspaceTrialInTx(ctx, tx, wsID)
			return curErr
		}

		now := time.Now().UTC()
		ends := now.Add(time.Duration(trialDays) * 24 * time.Hour)
		unlocks, _ := buildTrialUnlocks(false, 1, 0, byok, nil)
		unlocksJSON, _ := json.Marshal(unlocks)

		_, err := tx.Exec(ctx, `
			INSERT INTO workspace_trials (
				workspace_id, plan_tier, started_at, ends_at,
				trial_review_credits_total, trial_review_credits_used,
				trial_credit_tier, unlocks, byok, updated_at
			)
			VALUES ($1, $2, $3, $4, $5, 0, 'base', $6::jsonb, $7, NOW())
			ON CONFLICT (workspace_id) DO NOTHING
		`, wsID, planTier, now, ends, baseCredits, string(unlocksJSON), byok)
		if err != nil {
			return err
		}
		out, err = r.readWorkspaceTrialInTx(ctx, tx, wsID)
		return err
	})
	return out, err
}

func (r *Repository) readWorkspaceTrialInTx(ctx context.Context, tx pgx.Tx, wsID uuid.UUID) (*WorkspaceTrialState, error) {
	var planTier, tier, trialStatus string
	var startedAt, endsAt time.Time
	var total, used float64
	var unlocksRaw []byte
	var byok bool
	err := tx.QueryRow(ctx, `
		SELECT plan_tier, started_at, ends_at,
			trial_review_credits_total::float8,
			trial_review_credits_used::float8,
			trial_credit_tier,
			COALESCE(unlocks, '[]'::jsonb),
			byok,
			COALESCE(status, 'trial')
		FROM workspace_trials
		WHERE workspace_id = $1
	`, wsID).Scan(&planTier, &startedAt, &endsAt, &total, &used, &tier, &unlocksRaw, &byok, &trialStatus)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	var unlocks []TrialUnlockRecord
	if len(unlocksRaw) > 0 {
		_ = json.Unmarshal(unlocksRaw, &unlocks)
	}
	if unlocks == nil {
		unlocks = []TrialUnlockRecord{}
	}
	rem := total - used
	if rem < 0 {
		rem = 0
	}
	now := time.Now().UTC()
	isActive := (trialStatus == "" || strings.EqualFold(trialStatus, "trial")) && (endsAt.IsZero() || now.Before(endsAt))
	statusOut := "trial"
	if !isActive {
		if strings.EqualFold(trialStatus, "converted") {
			statusOut = "converted"
		} else if strings.EqualFold(trialStatus, "ineligible") {
			statusOut = "ineligible"
		} else {
			statusOut = "expired"
		}
	}
	return &WorkspaceTrialState{
		Valid:                       isActive,
		SubscriptionStatus:          statusOut,
		PlanType:                    planTier,
		TrialStart:                  startedAt.UTC().Format(time.RFC3339),
		TrialEnd:                    endsAt.UTC().Format(time.RFC3339),
		BYOK:                        byok,
		TrialReviewCreditsTotal:     total,
		TrialReviewCreditsUsed:      used,
		TrialReviewCreditsRemaining: rem,
		TrialCreditTier:             tier,
		TrialUnlocks:                unlocks,
	}, nil
}

// GetWorkspaceTrialState reads the current workspace trial state if one exists.
func (r *Repository) GetWorkspaceTrialState(ctx context.Context, wsID uuid.UUID) (*WorkspaceTrialState, error) {
	if r == nil || r.client == nil || wsID == uuid.Nil {
		return nil, nil
	}
	var out *WorkspaceTrialState
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		var err error
		out, err = r.readWorkspaceTrialInTx(ctx, tx, wsID)
		return err
	})
	return out, err
}

// HasActiveWorkspaceTrial reports whether the workspace currently has a live non-expired trial.
func (r *Repository) HasActiveWorkspaceTrial(ctx context.Context, wsID uuid.UUID) (bool, error) {
	st, err := r.GetWorkspaceTrialState(ctx, wsID)
	if err != nil || st == nil {
		return false, err
	}
	return st.Valid && st.SubscriptionStatus == "trial", nil
}

// ConsumeTrialReviewCredit idempotently consumes 1 complimentary PR review during an active trial.
// Repeated calls with the same usageKey do not double-charge.
func (r *Repository) ConsumeTrialReviewCredit(ctx context.Context, wsID uuid.UUID, usageKey string) (allowed bool, reason string, remaining float64, err error) {
	if r == nil || r.client == nil || wsID == uuid.Nil {
		return false, "TRIAL_UNAVAILABLE", 0, fmt.Errorf("database client unavailable")
	}
	cleanKey := strings.TrimSpace(usageKey)
	if cleanKey == "" {
		return false, "INVALID_USAGE_KEY", 0, fmt.Errorf("usageKey is required")
	}
	err = r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		var endsAt time.Time
		var total, used float64
		var byok bool
		var status string
		qErr := tx.QueryRow(ctx, `
			SELECT ends_at, trial_review_credits_total::float8, trial_review_credits_used::float8, byok, COALESCE(status, 'trial')
			FROM workspace_trials
			WHERE workspace_id = $1
			FOR UPDATE
		`, wsID).Scan(&endsAt, &total, &used, &byok, &status)
		if qErr != nil {
			if errors.Is(qErr, pgx.ErrNoRows) {
				allowed = false
				reason = "NO_ACTIVE_TRIAL"
				return nil
			}
			return qErr
		}
		if status == "converted" {
			allowed = true
			remaining = total - used
			if remaining < 0 {
				remaining = 0
			}
			return nil
		}
		if strings.EqualFold(status, "ineligible") {
			allowed = false
			reason = "TRIAL_INELIGIBLE"
			return nil
		}
		if status != "" && !strings.EqualFold(status, "trial") {
			allowed = false
			reason = "TRIAL_EXPIRED"
			return nil
		}
		if !endsAt.IsZero() && !time.Now().UTC().Before(endsAt) {
			allowed = false
			reason = "TRIAL_EXPIRED"
			return nil
		}
		// Always verify live DB BYOK state during trial so even a trial workspace whose
		// unlocks column hasn't recalculated yet never burns complimentary credits on BYOK reviews.
		if verifiedBYOK, bErr := hasVerifiedBYOKInTx(ctx, tx, wsID); bErr == nil && verifiedBYOK {
			if !byok {
				_, _ = tx.Exec(ctx, `UPDATE workspace_trials SET byok = true, updated_at = NOW() WHERE workspace_id = $1`, wsID)
			}
			allowed = true
			remaining = total - used
			if remaining < 0 {
				remaining = 0
			}
			return nil
		} else if byok && bErr == nil && !verifiedBYOK {
			// Do not grant unlimited free trial bypass without a verified active BYOK key in DB.
			_, _ = tx.Exec(ctx, `UPDATE workspace_trials SET byok = false, updated_at = NOW() WHERE workspace_id = $1`, wsID)
		}

		// Idempotency check before decrementing complimentary review allowance.
		var insertedKey string
		insErr := tx.QueryRow(ctx, `
			INSERT INTO workspace_trial_review_consumptions (workspace_id, usage_key)
			VALUES ($1, $2)
			ON CONFLICT (workspace_id, usage_key) DO NOTHING
			RETURNING usage_key
		`, wsID, cleanKey).Scan(&insertedKey)
		if insErr != nil && !errors.Is(insErr, pgx.ErrNoRows) {
			return insErr
		}
		if insertedKey == "" {
			// Already consumed for this usageKey.
			allowed = true
			remaining = total - used
			if remaining < 0 {
				remaining = 0
			}
			return nil
		}

		if used+1 > total {
			_, _ = tx.Exec(ctx, `
				DELETE FROM workspace_trial_review_consumptions
				WHERE workspace_id = $1 AND usage_key = $2
			`, wsID, cleanKey)
			allowed = false
			reason = "TRIAL_REVIEW_CREDITS_EXHAUSTED"
			remaining = 0
			return nil
		}

		newUsed := used + 1
		if _, uErr := tx.Exec(ctx, `
			UPDATE workspace_trials
			SET trial_review_credits_used = $2, updated_at = NOW()
			WHERE workspace_id = $1
		`, wsID, newUsed); uErr != nil {
			return uErr
		}
		allowed = true
		remaining = total - newUsed
		if remaining < 0 {
			remaining = 0
		}
		return nil
	})
	return allowed, reason, remaining, err
}

// RecalculateWorkspaceTrialUnlocks evaluates milestone signals and updates trial bonus credits if a trial exists.
func (r *Repository) RecalculateWorkspaceTrialUnlocks(
	ctx context.Context,
	wsID uuid.UUID,
	companyEmailVerified bool,
	wsMembersCount, codeHostMembersCount int,
	byok bool,
) (*WorkspaceTrialState, error) {
	if r == nil || r.client == nil {
		return nil, fmt.Errorf("database client unavailable")
	}
	var out *WorkspaceTrialState
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		cur, err := r.readWorkspaceTrialInTx(ctx, tx, wsID)
		if err != nil || cur == nil {
			return err
		}
		if cur.SubscriptionStatus != "trial" {
			out = cur
			return nil
		}
		unlocks, bonus := buildTrialUnlocks(companyEmailVerified, wsMembersCount, codeHostMembersCount, byok, cur.TrialUnlocks)
		newTotal := 5.0 + bonus
		tier := "base"
		if wsMembersCount >= 2 || codeHostMembersCount >= 10 {
			tier = "qualified"
		}
		unlocksJSON, _ := json.Marshal(unlocks)
		_, err = tx.Exec(ctx, `
			UPDATE workspace_trials
			SET unlocks = $2::jsonb,
				trial_review_credits_total = $3,
				trial_credit_tier = $4,
				byok = $5,
				updated_at = NOW()
			WHERE workspace_id = $1
		`, wsID, string(unlocksJSON), newTotal, tier, byok)
		if err != nil {
			return err
		}
		out, err = r.readWorkspaceTrialInTx(ctx, tx, wsID)
		return err
	})
	return out, err
}

var consumerEmailDomains = map[string]bool{
	"gmail.com": true, "googlemail.com": true, "yahoo.com": true, "yahoo.co.in": true,
	"outlook.com": true, "hotmail.com": true, "live.com": true, "msn.com": true,
	"icloud.com": true, "me.com": true, "mac.com": true, "proton.me": true,
	"protonmail.com": true, "aol.com": true, "zoho.com": true, "gmx.com": true,
	"mail.com": true, "yandex.com": true,
}

func isWorkEmailDomain(email string) bool {
	parts := strings.Split(strings.ToLower(strings.TrimSpace(email)), "@")
	if len(parts) != 2 || parts[0] == "" || !strings.Contains(parts[1], ".") {
		return false
	}
	return !consumerEmailDomains[parts[1]]
}

func hasProviderSettingsSecret(settings map[string]any) bool {
	for _, k := range []string{"apiKey", "awsAccessKeyId", "awsSecretAccessKey", "awsSessionToken", "awsBearerToken", "serviceAccountJson"} {
		if v, ok := settings[k].(string); ok && strings.TrimSpace(v) != "" {
			return true
		}
	}
	return false
}

func hasVerifiedBYOKInTx(ctx context.Context, tx pgx.Tx, wsID uuid.UUID) (bool, error) {
	var rawConfig []byte
	err := tx.QueryRow(ctx, `
		SELECT config_value
		FROM organization_parameters
		WHERE workspace_id = $1 AND config_key = 'byok_config' AND is_active = true
		LIMIT 1
	`, wsID).Scan(&rawConfig)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	cfg, mErr := byok.MigrateLegacyToV2(rawConfig)
	if mErr != nil || cfg == nil {
		return false, nil
	}
	for _, cred := range cfg.Credentials {
		if cred.IsManaged {
			continue
		}
		if strings.TrimSpace(cred.APIKey) != "" || hasProviderSettingsSecret(cred.Settings) {
			return true, nil
		}
	}
	return false, nil
}

// SyncWorkspaceTrialBYOK updates persisted trial milestone/BYOK state after BYOK mutations.
func (r *Repository) SyncWorkspaceTrialBYOK(ctx context.Context, wsID uuid.UUID) error {
	_, err := r.RecalculateWorkspaceTrialUnlocksFromDB(ctx, wsID)
	return err
}

// HasWorkspaceVerifiedBYOK reports whether the workspace currently stores an active non-managed BYOK credential in DB.
func (r *Repository) HasWorkspaceVerifiedBYOK(ctx context.Context, wsID uuid.UUID) (bool, error) {
	if r == nil || r.client == nil || wsID == uuid.Nil {
		return false, nil
	}
	var verified bool
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		v, err := hasVerifiedBYOKInTx(ctx, tx, wsID)
		verified = v
		return err
	})
	return verified, err
}

// RecalculateWorkspaceTrialUnlocksFromDB computes trial milestones and BYOK state strictly from persisted database records.
func (r *Repository) RecalculateWorkspaceTrialUnlocksFromDB(ctx context.Context, wsID uuid.UUID) (*WorkspaceTrialState, error) {
	if r == nil || r.client == nil || wsID == uuid.Nil {
		return nil, fmt.Errorf("database client unavailable")
	}

	var companyEmailVerified bool
	var wsMembersCount int
	var codeHostMembersCount int
	var hasBYOK bool

	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		emailRows, err := tx.Query(ctx, `
			SELECT email FROM "users" WHERE organization_id = $1 AND status = 'active'
			UNION
			SELECT email FROM account_profiles WHERE workspace_id = $1
		`, wsID)
		if err != nil {
			return err
		}
		for emailRows.Next() {
			var em string
			if scanErr := emailRows.Scan(&em); scanErr != nil {
				emailRows.Close()
				return scanErr
			}
			if isWorkEmailDomain(em) {
				companyEmailVerified = true
			}
		}
		if rowsErr := emailRows.Err(); rowsErr != nil {
			emailRows.Close()
			return rowsErr
		}
		emailRows.Close()

		if err := tx.QueryRow(ctx, `
			SELECT COUNT(DISTINCT member_key) FROM (
				SELECT tm.user_id::text AS member_key
				FROM team_members tm
				JOIN teams t ON t.id = tm.team_id
				WHERE t.workspace_id = $1
				UNION
				SELECT LOWER(email) AS member_key
				FROM account_profiles
				WHERE workspace_id = $1 AND TRIM(email) <> ''
			) members
		`, wsID).Scan(&wsMembersCount); err != nil {
			return err
		}

		if err := tx.QueryRow(ctx, `
			SELECT GREATEST(
				COALESCE((SELECT COUNT(DISTINCT LOWER(git_id)) FROM license_seat_assignments WHERE workspace_id = $1 AND license_status = 'active'), 0),
				COALESCE((SELECT MAX(allocated_seats) FROM organization_billing_seats WHERE workspace_id = $1), 0)
			)
		`, wsID).Scan(&codeHostMembersCount); err != nil {
			return err
		}

		b, err := hasVerifiedBYOKInTx(ctx, tx, wsID)
		if err != nil {
			return err
		}
		hasBYOK = b
		return nil
	})
	if err != nil {
		return nil, err
	}

	return r.RecalculateWorkspaceTrialUnlocks(ctx, wsID, companyEmailVerified, wsMembersCount, codeHostMembersCount, hasBYOK)
}

// RefundTrialReviewCredit idempotently refunds 1 consumed trial review credit if the usageKey was previously recorded.
func (r *Repository) RefundTrialReviewCredit(ctx context.Context, wsID uuid.UUID, usageKey string) error {
	if r == nil || r.client == nil || wsID == uuid.Nil {
		return nil
	}
	cleanKey := strings.TrimSpace(usageKey)
	if cleanKey == "" {
		return nil
	}
	return r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		var deletedKey string
		err := tx.QueryRow(ctx, `
			DELETE FROM workspace_trial_review_consumptions
			WHERE workspace_id = $1 AND usage_key = $2
			RETURNING usage_key
		`, wsID, cleanKey).Scan(&deletedKey)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			return err
		}
		if deletedKey != "" {
			_, err = tx.Exec(ctx, `
				UPDATE workspace_trials
				SET trial_review_credits_used = GREATEST(0, trial_review_credits_used - 1),
				    updated_at = NOW()
				WHERE workspace_id = $1
			`, wsID)
			return err
		}
		return nil
	})
}

// LookupCreditCheckoutWorkspaceByOrderOrLink resolves the workspace and amounts for a
// recorded credit top-up or card verification checkout row using system privileges.
func (r *Repository) LookupCreditCheckoutWorkspaceByOrderOrLink(
	ctx context.Context,
	orderOrRefID, paymentLinkID string,
) (wsID uuid.UUID, creditUsd, chargeUsd float64, err error) {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return uuid.Nil, 0, 0, nil
	}
	orderKey := strings.TrimSpace(orderOrRefID)
	linkKey := strings.TrimSpace(paymentLinkID)
	if orderKey == "" && linkKey == "" {
		return uuid.Nil, 0, 0, nil
	}
	err = r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT workspace_id, credit_usd::float8, charge_usd::float8
			FROM billing_credit_checkout_orders
			WHERE ($1 <> '' AND order_id = $1)
			   OR ($2 <> '' AND payment_link_id = $2)
			ORDER BY created_at DESC
			LIMIT 1
		`, orderKey, linkKey).Scan(&wsID, &creditUsd, &chargeUsd)
	})
	if err != nil {
		return uuid.Nil, 0, 0, err
	}
	return wsID, creditUsd, chargeUsd, nil
}

// ClaimTrialPaymentFingerprint atomically claims a payment instrument fingerprint for a
// workspace using its SHA-256 digest. It returns true when the fingerprint is newly
// bound to wsID or already belongs to wsID, and false when owned by a different workspace.
func (r *Repository) ClaimTrialPaymentFingerprint(
	ctx context.Context,
	wsID uuid.UUID,
	provider, rawFingerprint string,
) (bool, error) {
	if r == nil || r.client == nil || wsID == uuid.Nil {
		return false, fmt.Errorf("database client unavailable")
	}
	cleanProvider := strings.ToLower(strings.TrimSpace(provider))
	if cleanProvider == "" {
		cleanProvider = "razorpay"
	}
	cleanFP := strings.ToLower(strings.TrimSpace(rawFingerprint))
	if cleanFP == "" {
		return false, fmt.Errorf("payment fingerprint is required")
	}
	sum := sha256.Sum256([]byte(cleanProvider + ":" + cleanFP))
	fpHash := hex.EncodeToString(sum[:])

	var allowed bool
	err := r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		var ownerWS uuid.UUID
		insErr := tx.QueryRow(ctx, `
			INSERT INTO trial_payment_fingerprints (provider, fingerprint_hash, workspace_id)
			VALUES ($1, $2, $3)
			ON CONFLICT (provider, fingerprint_hash) DO NOTHING
			RETURNING workspace_id
		`, cleanProvider, fpHash, wsID).Scan(&ownerWS)
		if insErr == nil {
			allowed = (ownerWS == wsID)
			return nil
		}
		if !errors.Is(insErr, pgx.ErrNoRows) {
			return insErr
		}
		if selErr := tx.QueryRow(ctx, `
			SELECT workspace_id
			FROM trial_payment_fingerprints
			WHERE provider = $1 AND fingerprint_hash = $2
			LIMIT 1
		`, cleanProvider, fpHash).Scan(&ownerWS); selErr != nil {
			return selErr
		}
		allowed = (ownerWS == wsID)
		return nil
	})
	return allowed, err
}

// RecordTrialExtensionRequestWithCooldown atomically checks whether the workspace submitted
// a trial extension request within cooldown and, if allowed, persists the new request row.
func (r *Repository) RecordTrialExtensionRequestWithCooldown(
	ctx context.Context,
	wsID, requestedBy uuid.UUID,
	teamID string,
	teamSize int,
	message string,
	cooldown time.Duration,
) (bool, time.Duration, error) {
	if r == nil || r.client == nil || wsID == uuid.Nil {
		return false, 0, fmt.Errorf("database client unavailable")
	}
	var allowed bool
	var retryAfter time.Duration
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		// Serialize concurrent extension requests per workspace to close check-then-insert races.
		if _, lockErr := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('trial_ext:' || $1::text))`, wsID.String()); lockErr != nil {
			return lockErr
		}
		if cooldown > 0 {
			var lastCreated time.Time
			selErr := tx.QueryRow(ctx, `
				SELECT created_at
				FROM trial_extension_requests
				WHERE workspace_id = $1
				ORDER BY created_at DESC
				LIMIT 1
			`, wsID).Scan(&lastCreated)
			if selErr != nil && !errors.Is(selErr, pgx.ErrNoRows) {
				return selErr
			}
			if selErr == nil {
				if rem := cooldown - time.Since(lastCreated); rem > 0 {
					retryAfter = rem
					allowed = false
					return nil
				}
			}
		}
		var reqBy *uuid.UUID
		if requestedBy != uuid.Nil {
			reqBy = &requestedBy
		}
		_, insErr := tx.Exec(ctx, `
			INSERT INTO trial_extension_requests (workspace_id, requested_by, team_id, team_size, message)
			VALUES ($1, $2, $3, $4, $5)
		`, wsID, reqBy, teamID, teamSize, message)
		if insErr != nil {
			return insErr
		}
		allowed = true
		return nil
	})
	return allowed, retryAfter, err
}
