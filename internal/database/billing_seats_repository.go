package database

import (
	"context"
	"errors"
	"fmt"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/scandrix/backend/internal/enterprise/license"
	"github.com/scandrix/backend/pkg/models"
	"strings"
	"time"
)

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
		  AND LOWER(status) IN ('paid', 'captured', 'refunded')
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
