package database

import (
	"context"
	"fmt"
	"math"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// WorkspaceTrialNotificationTarget holds tenant, owner, and usage metadata for trial lifecycle emails.
type WorkspaceTrialNotificationTarget struct {
	WorkspaceID   uuid.UUID
	PlanTier      string
	StartedAt     time.Time
	EndsAt        time.Time
	DaysRemaining int
	TargetStage   int
	OwnerEmail    string
	OwnerName     string
	OrgName       string
	PRsScanned    int
	IssuesBlocked int
}

// MarkWorkspaceTrialStartedEmailSent atomically claims the one-time "trial started" email send
// for a workspace. Returns true only on the first call when started_email_sent_at was NULL.
func (r *Repository) MarkWorkspaceTrialStartedEmailSent(ctx context.Context, wsID uuid.UUID) (bool, error) {
	if r == nil || r.client == nil || wsID == uuid.Nil {
		return false, nil
	}
	var claimed bool
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
			UPDATE workspace_trials
			SET started_email_sent_at = NOW(), updated_at = NOW()
			WHERE workspace_id = $1 AND started_email_sent_at IS NULL
		`, wsID)
		if err != nil {
			return err
		}
		claimed = tag.RowsAffected() > 0
		return nil
	})
	return claimed, err
}

// MarkWorkspaceTrialConverted marks an active trial as converted when a paid subscription activates.
func (r *Repository) MarkWorkspaceTrialConverted(ctx context.Context, wsID uuid.UUID) error {
	if r == nil || r.client == nil || wsID == uuid.Nil {
		return nil
	}
	return r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			UPDATE workspace_trials
			SET status = 'converted', updated_at = NOW()
			WHERE workspace_id = $1 AND status = 'trial'
		`, wsID)
		return err
	})
}

// MarkWorkspaceTrialExpiringEmailSent records that the expiring-soon reminder email was dispatched.
func (r *Repository) MarkWorkspaceTrialExpiringEmailSent(ctx context.Context, wsID uuid.UUID) error {
	_, err := r.MarkWorkspaceTrialReminderStageSent(ctx, wsID, 3)
	return err
}

func trialReminderStageForDays(daysRemaining int) int {
	if daysRemaining <= 1 {
		return 3
	}
	if daysRemaining <= 3 {
		return 2
	}
	if daysRemaining <= 7 {
		return 1
	}
	return 0
}

// MarkWorkspaceTrialReminderStageSent advances trial_reminder_stage idempotently (1=7d, 2=3d, 3=1d).
func (r *Repository) MarkWorkspaceTrialReminderStageSent(ctx context.Context, wsID uuid.UUID, stage int) (bool, error) {
	if r == nil || r.client == nil || wsID == uuid.Nil || stage <= 0 {
		return false, nil
	}
	var updated bool
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
			UPDATE workspace_trials
			SET trial_reminder_stage = GREATEST(COALESCE(trial_reminder_stage, 0), $2),
			    expiring_email_sent_at = CASE WHEN $2 >= 3 THEN NOW() ELSE expiring_email_sent_at END,
			    updated_at = NOW()
			WHERE workspace_id = $1
			  AND status = 'trial'
			  AND COALESCE(trial_reminder_stage, 0) < $2
		`, wsID, stage)
		if err == nil && tag.RowsAffected() > 0 {
			updated = true
		}
		return err
	})
	return updated, err
}

// MarkWorkspaceTrialEndedEmailSent records that the trial-ended notification email was dispatched.
func (r *Repository) MarkWorkspaceTrialEndedEmailSent(ctx context.Context, wsID uuid.UUID) error {
	if r == nil || r.client == nil || wsID == uuid.Nil {
		return nil
	}
	return r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			UPDATE workspace_trials
			SET ended_email_sent_at = NOW(), updated_at = NOW()
			WHERE workspace_id = $1
		`, wsID)
		return err
	})
}

// ListExpiringWorkspaceTrials returns active trials ending within withinDays that have not
// already received a reminder email and have not yet converted to a paid plan.
func (r *Repository) ListExpiringWorkspaceTrials(ctx context.Context, withinDays int) ([]WorkspaceTrialNotificationTarget, error) {
	if r == nil || r.client == nil || r.client.Pool == nil || withinDays <= 0 {
		return nil, nil
	}
	var out []WorkspaceTrialNotificationTarget
	err := r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT
				wt.workspace_id,
				wt.plan_tier,
				wt.started_at,
				wt.ends_at,
				COALESCE(w.name, 'Your Workspace'),
				COALESCE(ap.email, ''),
				COALESCE(ap.display_name, ''),
				COALESCE(prs.cnt, 0)::int,
				COALESCE(iss.cnt, 0)::int
			FROM workspace_trials wt
			LEFT JOIN workspaces w ON w.id = wt.workspace_id
			LEFT JOIN LATERAL (
				SELECT email, display_name
				FROM account_profiles
				WHERE workspace_id = wt.workspace_id
				ORDER BY CASE WHEN UPPER(role) = 'OWNER' THEN 1 WHEN UPPER(role) = 'ADMIN' THEN 2 ELSE 3 END, created_at ASC
				LIMIT 1
			) ap ON TRUE
			LEFT JOIN LATERAL (
				SELECT COUNT(*)::int AS cnt
				FROM pull_request_reviews
				WHERE workspace_id = wt.workspace_id AND created_at >= wt.started_at
			) prs ON TRUE
			LEFT JOIN LATERAL (
				SELECT COUNT(*)::int AS cnt
				FROM code_findings
				WHERE workspace_id = wt.workspace_id AND created_at >= wt.started_at
			) iss ON TRUE
			WHERE wt.status = 'trial'
			  AND wt.ends_at > NOW()
			  AND wt.ends_at <= NOW() + ($1 || ' days')::interval
			  AND wt.expiring_email_sent_at IS NULL
			  AND NOT EXISTS (
				SELECT 1 FROM organization_licenses ol
				WHERE ol.workspace_id = wt.workspace_id
				  AND UPPER(ol.plan_tier) IN ('DEVELOPER', 'TEAM', 'PRO', 'ENTERPRISE')
				  AND ol.expires_at > NOW()
			  )
			ORDER BY wt.ends_at ASC
			LIMIT 200
		`, fmt.Sprintf("%d", withinDays))
		if err != nil {
			return err
		}
		defer rows.Close()
		now := time.Now().UTC()
		for rows.Next() {
			var t WorkspaceTrialNotificationTarget
			if scanErr := rows.Scan(
				&t.WorkspaceID, &t.PlanTier, &t.StartedAt, &t.EndsAt,
				&t.OrgName, &t.OwnerEmail, &t.OwnerName,
				&t.PRsScanned, &t.IssuesBlocked,
			); scanErr != nil {
				return scanErr
			}
			remDays := int(math.Ceil(t.EndsAt.Sub(now).Hours() / 24.0))
			if remDays < 1 {
				remDays = 1
			}
			t.DaysRemaining = remDays
			out = append(out, t)
		}
		return rows.Err()
	})
	return out, err
}

// ListExpiringWorkspaceTrialsByStage returns active unpaid trials due for a 7d (stage 1),
// 3d (stage 2), or 1d (stage 3) ending reminder.
func (r *Repository) ListExpiringWorkspaceTrialsByStage(ctx context.Context, maxDays int) ([]WorkspaceTrialNotificationTarget, error) {
	if r == nil || r.client == nil || r.client.Pool == nil || maxDays <= 0 {
		return nil, nil
	}
	var out []WorkspaceTrialNotificationTarget
	err := r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT
				wt.workspace_id,
				wt.plan_tier,
				wt.started_at,
				wt.ends_at,
				COALESCE(wt.trial_reminder_stage, 0),
				COALESCE(w.name, 'Your Workspace'),
				COALESCE(ap.email, ''),
				COALESCE(ap.display_name, ''),
				COALESCE(prs.cnt, 0)::int,
				COALESCE(iss.cnt, 0)::int
			FROM workspace_trials wt
			LEFT JOIN workspaces w ON w.id = wt.workspace_id
			LEFT JOIN LATERAL (
				SELECT email, display_name
				FROM account_profiles
				WHERE workspace_id = wt.workspace_id
				ORDER BY CASE WHEN UPPER(role) = 'OWNER' THEN 1 WHEN UPPER(role) = 'ADMIN' THEN 2 ELSE 3 END, created_at ASC
				LIMIT 1
			) ap ON TRUE
			LEFT JOIN LATERAL (
				SELECT COUNT(*)::int AS cnt
				FROM pull_request_reviews
				WHERE workspace_id = wt.workspace_id AND created_at >= wt.started_at
			) prs ON TRUE
			LEFT JOIN LATERAL (
				SELECT COUNT(*)::int AS cnt
				FROM code_findings
				WHERE workspace_id = wt.workspace_id AND created_at >= wt.started_at
			) iss ON TRUE
			WHERE wt.status = 'trial'
			  AND wt.ends_at > NOW()
			  AND wt.ends_at <= NOW() + ($1 || ' days')::interval
			  AND NOT EXISTS (
				SELECT 1 FROM organization_licenses ol
				WHERE ol.workspace_id = wt.workspace_id
				  AND UPPER(ol.plan_tier) IN ('DEVELOPER', 'TEAM', 'PRO', 'ENTERPRISE')
				  AND ol.expires_at > NOW()
			  )
			ORDER BY wt.ends_at ASC
			LIMIT 200
		`, fmt.Sprintf("%d", maxDays))
		if err != nil {
			return err
		}
		defer rows.Close()
		now := time.Now().UTC()
		for rows.Next() {
			var t WorkspaceTrialNotificationTarget
			var curStage int
			if scanErr := rows.Scan(
				&t.WorkspaceID, &t.PlanTier, &t.StartedAt, &t.EndsAt, &curStage,
				&t.OrgName, &t.OwnerEmail, &t.OwnerName,
				&t.PRsScanned, &t.IssuesBlocked,
			); scanErr != nil {
				return scanErr
			}
			remDays := int(math.Ceil(t.EndsAt.Sub(now).Hours() / 24.0))
			if remDays < 1 {
				remDays = 1
			}
			t.DaysRemaining = remDays
			target := trialReminderStageForDays(remDays)
			if target > 0 && curStage < target {
				t.TargetStage = target
				out = append(out, t)
			}
		}
		return rows.Err()
	})
	return out, err
}

// ListAndExpireEndedWorkspaceTrials transitions elapsed trials cleanly:
// workspaces with an active paid license become 'converted', while unpaid elapsed
// trials become 'expired' and are returned for Trial Ended notification dispatch.
func (r *Repository) ListAndExpireEndedWorkspaceTrials(ctx context.Context) ([]WorkspaceTrialNotificationTarget, error) {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return nil, nil
	}
	var out []WorkspaceTrialNotificationTarget
	err := r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		// Reconcile any trials that upgraded to a paid license first.
		_, _ = tx.Exec(ctx, `
			UPDATE workspace_trials wt
			SET status = 'converted', updated_at = NOW()
			WHERE wt.status = 'trial'
			  AND EXISTS (
				SELECT 1 FROM organization_licenses ol
				WHERE ol.workspace_id = wt.workspace_id
				  AND UPPER(ol.plan_tier) IN ('DEVELOPER', 'TEAM', 'PRO', 'ENTERPRISE')
				  AND ol.expires_at > NOW()
			  )
		`)

		rows, err := tx.Query(ctx, `
			WITH expired AS (
				UPDATE workspace_trials wt
				SET status = 'expired', updated_at = NOW()
				FROM (
					SELECT workspace_id
					FROM workspace_trials
					WHERE status = 'trial'
					  AND ends_at <= NOW()
					ORDER BY ends_at ASC
					LIMIT 200
					FOR UPDATE SKIP LOCKED
				) target
				WHERE wt.workspace_id = target.workspace_id
				  AND wt.status = 'trial'
				RETURNING wt.workspace_id, wt.plan_tier, wt.started_at, wt.ends_at
			)
			SELECT
				e.workspace_id,
				e.plan_tier,
				e.started_at,
				e.ends_at,
				COALESCE(w.name, 'Your Workspace'),
				COALESCE(ap.email, ''),
				COALESCE(ap.display_name, ''),
				COALESCE(prs.cnt, 0)::int,
				COALESCE(iss.cnt, 0)::int
			FROM expired e
			LEFT JOIN workspaces w ON w.id = e.workspace_id
			LEFT JOIN LATERAL (
				SELECT email, display_name
				FROM account_profiles
				WHERE workspace_id = e.workspace_id
				ORDER BY CASE WHEN UPPER(role) = 'OWNER' THEN 1 WHEN UPPER(role) = 'ADMIN' THEN 2 ELSE 3 END, created_at ASC
				LIMIT 1
			) ap ON TRUE
			LEFT JOIN LATERAL (
				SELECT COUNT(*)::int AS cnt
				FROM pull_request_reviews
				WHERE workspace_id = e.workspace_id AND created_at >= e.started_at
			) prs ON TRUE
			LEFT JOIN LATERAL (
				SELECT COUNT(*)::int AS cnt
				FROM code_findings
				WHERE workspace_id = e.workspace_id AND created_at >= e.started_at
			) iss ON TRUE
			ORDER BY e.ends_at ASC
		`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var t WorkspaceTrialNotificationTarget
			if scanErr := rows.Scan(
				&t.WorkspaceID, &t.PlanTier, &t.StartedAt, &t.EndsAt,
				&t.OrgName, &t.OwnerEmail, &t.OwnerName,
				&t.PRsScanned, &t.IssuesBlocked,
			); scanErr != nil {
				return scanErr
			}
			out = append(out, t)
		}
		return rows.Err()
	})
	return out, err
}
