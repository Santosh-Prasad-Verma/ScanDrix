package database

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	internalauth "github.com/scandrix/backend/internal/auth"
)

var (
	ErrInvitationNotFound         = errors.New("invitation not found")
	ErrInvitationForbidden        = errors.New("invitation belongs to a different email address")
	ErrInvitationExpired          = errors.New("invitation has expired")
	ErrInvitationAlreadyProcessed = errors.New("invitation has already been declined or finalized")
)

// TeamInvitationRecord represents a persisted invitation to join a workspace team.
type TeamInvitationRecord struct {
	ID               uuid.UUID  `json:"id"`
	WorkspaceID      uuid.UUID  `json:"workspaceId"`
	OrganizationName string     `json:"organizationName"`
	TeamID           uuid.UUID  `json:"teamId"`
	TeamName         string     `json:"teamName"`
	TeamMemberID     *uuid.UUID `json:"teamMemberId,omitempty"`
	Email            string     `json:"email"`
	Role             string     `json:"role"`
	InviterEmail     string     `json:"inviterEmail,omitempty"`
	Status           string     `json:"status"`
	ExpiresAt        time.Time  `json:"expiresAt"`
	RespondedAt      *time.Time `json:"respondedAt,omitempty"`
	CreatedAt        time.Time  `json:"createdAt"`
	UpdatedAt        time.Time  `json:"updatedAt"`
}

// CreateOrRefreshTeamInvitation persists or refreshes an invitation row inside tenant RLS.
func (r *Repository) CreateOrRefreshTeamInvitation(ctx context.Context, inv TeamInvitationRecord) error {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return nil
	}
	if inv.WorkspaceID == uuid.Nil || inv.TeamID == uuid.Nil || strings.TrimSpace(inv.Email) == "" {
		return errors.New("workspace_id, team_id, and email are required for invitation")
	}
	if inv.ID == uuid.Nil {
		inv.ID = uuid.New()
	}
	role := strings.ToLower(strings.TrimSpace(inv.Role))
	if role == "" {
		role = "member"
	}
	expiresAt := inv.ExpiresAt
	if expiresAt.IsZero() {
		expiresAt = time.Now().UTC().Add(7 * 24 * time.Hour)
	}
	return r.client.ExecWithTenant(ctx, inv.WorkspaceID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO team_invitations (
				id, workspace_id, team_id, team_member_id, email, role, inviter_email, status, expires_at, created_at, updated_at
			)
			VALUES ($1, $2, $3, $4, LOWER($5), $6, $7, 'pending', $8, now(), now())
			ON CONFLICT (team_id, LOWER(email)) DO UPDATE SET
				id             = EXCLUDED.id,
				team_member_id = COALESCE(EXCLUDED.team_member_id, team_invitations.team_member_id),
				role           = EXCLUDED.role,
				inviter_email  = COALESCE(NULLIF(EXCLUDED.inviter_email, ''), team_invitations.inviter_email),
				status         = 'pending',
				expires_at     = EXCLUDED.expires_at,
				responded_at   = NULL,
				updated_at     = now();
		`, inv.ID, inv.WorkspaceID, inv.TeamID, inv.TeamMemberID, strings.TrimSpace(inv.Email), role, strings.TrimSpace(inv.InviterEmail), expiresAt)
		return err
	})
}

// GetTeamInvitation resolves an invitation across tenants by UUID via ExecAsSystem.
// Callers must enforce that the authenticated caller email matches rec.Email before exposing data.
func (r *Repository) GetTeamInvitation(ctx context.Context, invID uuid.UUID) (*TeamInvitationRecord, error) {
	if r == nil || r.client == nil || r.client.Pool == nil || invID == uuid.Nil {
		return nil, ErrInvitationNotFound
	}
	var rec TeamInvitationRecord
	err := r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT ti.id, ti.workspace_id, COALESCE(w.name, 'Workspace'),
			       ti.team_id, COALESCE(t.name, 'Engineering'), ti.team_member_id,
			       ti.email, LOWER(ti.role), COALESCE(ti.inviter_email, ''),
			       ti.status, ti.expires_at, ti.responded_at, ti.created_at, ti.updated_at
			FROM team_invitations ti
			JOIN teams t ON t.id = ti.team_id
			JOIN workspaces w ON w.id = ti.workspace_id
			WHERE ti.id = $1
			LIMIT 1;
		`, invID).Scan(
			&rec.ID, &rec.WorkspaceID, &rec.OrganizationName,
			&rec.TeamID, &rec.TeamName, &rec.TeamMemberID,
			&rec.Email, &rec.Role, &rec.InviterEmail,
			&rec.Status, &rec.ExpiresAt, &rec.RespondedAt, &rec.CreatedAt, &rec.UpdatedAt,
		)
	})
	if err == nil {
		if rec.Status == "pending" && !rec.ExpiresAt.IsZero() && time.Now().UTC().After(rec.ExpiresAt) {
			rec.Status = "expired"
		}
		return &rec, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}

	// Fallback for invites created directly via team_members prior to migration 062.
	var active bool
	err = r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT tm.id, t.workspace_id, COALESCE(w.name, 'Workspace'),
			       tm.team_id, COALESCE(t.name, 'Engineering'), tm.email, LOWER(tm.role),
			       COALESCE(tm.status, false), tm.created_at
			FROM team_members tm
			JOIN teams t ON t.id = tm.team_id
			JOIN workspaces w ON w.id = t.workspace_id
			WHERE tm.id = $1 AND tm.email <> ''
			LIMIT 1;
		`, invID).Scan(
			&rec.ID, &rec.WorkspaceID, &rec.OrganizationName,
			&rec.TeamID, &rec.TeamName, &rec.Email, &rec.Role,
			&active, &rec.CreatedAt,
		)
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrInvitationNotFound
		}
		return nil, err
	}
	memberID := rec.ID
	rec.TeamMemberID = &memberID
	rec.UpdatedAt = rec.CreatedAt
	rec.ExpiresAt = rec.CreatedAt.Add(7 * 24 * time.Hour)
	rec.Status = "pending"
	if active {
		// Wait: legacy team_members default active=true before acceptance tracking.
		// Report pending only until explicitly responded if no team_invitations row exists,
		// unless already expired.
		if time.Now().UTC().After(rec.ExpiresAt) {
			rec.Status = "expired"
		}
	}
	return &rec, nil
}

// AcceptTeamInvitation activates team membership inside ExecWithTenant and binds caller workspace access.
func (r *Repository) AcceptTeamInvitation(ctx context.Context, invID, callerUserID uuid.UUID, callerEmail string) (*TeamInvitationRecord, error) {
	inv, err := r.GetTeamInvitation(ctx, invID)
	if err != nil {
		return nil, err
	}
	if internalauth.CanonicalizeEmail(callerEmail) != internalauth.CanonicalizeEmail(inv.Email) {
		return nil, ErrInvitationForbidden
	}
	if inv.Status == "expired" || (!inv.ExpiresAt.IsZero() && time.Now().UTC().After(inv.ExpiresAt)) {
		return nil, ErrInvitationExpired
	}
	if inv.Status == "declined" {
		return nil, ErrInvitationAlreadyProcessed
	}

	targetRole := strings.ToUpper(strings.TrimSpace(inv.Role))
	if targetRole == "" {
		targetRole = "MEMBER"
	}

	err = r.client.ExecWithTenant(ctx, inv.WorkspaceID, func(tx pgx.Tx) error {
		var lockedWS uuid.UUID
		if lockErr := tx.QueryRow(ctx, `SELECT id FROM workspaces WHERE id = $1 FOR UPDATE;`, inv.WorkspaceID).Scan(&lockedWS); lockErr != nil {
			return fmt.Errorf("failed locking workspace for invitation acceptance: %w", lockErr)
		}

		// Re-check invitation row inside locked workspace transaction.
		var curStatus string
		_ = tx.QueryRow(ctx, `
			SELECT status FROM team_invitations
			WHERE id = $1 OR (team_id = $2 AND LOWER(email) = LOWER($3))
			LIMIT 1
			FOR UPDATE;
		`, inv.ID, inv.TeamID, inv.Email).Scan(&curStatus)
		if curStatus == "declined" || curStatus == "expired" {
			return ErrInvitationAlreadyProcessed
		}

		// Verify seat cap strictly when activating a member who doesn't already occupy a seat.
		limited, maxSeats, capErr := ResolveLockedWorkspaceSeatCapTx(ctx, tx, inv.WorkspaceID)
		if capErr != nil {
			return fmt.Errorf("failed checking seat cap during invitation accept: %w", capErr)
		}
		if limited && callerUserID != uuid.Nil {
			var alreadyActiveInTeamOrWS bool
			_ = tx.QueryRow(ctx, `
				SELECT EXISTS (
					SELECT 1 FROM team_members tm JOIN teams t ON t.id = tm.team_id
					WHERE t.workspace_id = $1
					  AND (tm.user_id = $2 OR LOWER(tm.email) = LOWER($3))
					  AND COALESCE(tm.status, false) = true
				);
			`, inv.WorkspaceID, callerUserID, inv.Email).Scan(&alreadyActiveInTeamOrWS)
			if !alreadyActiveInTeamOrWS {
				var used int
				if cntErr := tx.QueryRow(ctx, `
					SELECT COUNT(DISTINCT COALESCE(NULLIF(tm.user_id::text, ''), LOWER(tm.email)))::int
					FROM team_members tm JOIN teams t ON t.id = tm.team_id
					WHERE t.workspace_id = $1 AND COALESCE(tm.status, false) = true;
				`, inv.WorkspaceID).Scan(&used); cntErr != nil {
					return cntErr
				}
				if used+1 > maxSeats {
					return fmt.Errorf("%w: %d of %d seats used", ErrSeatQuotaExceeded, used, maxSeats)
				}
			}
		}

		if _, err := tx.Exec(ctx, `
			INSERT INTO team_invitations (
				id, workspace_id, team_id, team_member_id, email, role, inviter_email, status, expires_at, responded_at, created_at, updated_at
			)
			VALUES ($1, $2, $3, $4, LOWER($5), $6, $7, 'accepted', $8, now(), now(), now())
			ON CONFLICT (team_id, LOWER(email)) DO UPDATE SET
				status = 'accepted',
				responded_at = now(),
				updated_at = now();
		`, inv.ID, inv.WorkspaceID, inv.TeamID, inv.TeamMemberID, inv.Email, strings.ToLower(inv.Role), inv.InviterEmail, inv.ExpiresAt); err != nil {
			return fmt.Errorf("failed updating invitation status: %w", err)
		}

		if callerUserID != uuid.Nil {
			if _, err := tx.Exec(ctx, `
				UPDATE team_members
				SET status = true,
				    user_id = $1
				WHERE (id = $2 OR (team_id = $3 AND LOWER(email) = LOWER($4)));
			`, callerUserID, inv.ID, inv.TeamID, inv.Email); err != nil {
				return fmt.Errorf("failed activating team member row: %w", err)
			}
			_, _ = tx.Exec(ctx, `
				INSERT INTO account_profiles (id, workspace_id, email, display_name, role, created_at, updated_at)
				VALUES ($1, $2, LOWER($3), split_part(LOWER($3), '@', 1), $4, now(), now())
				ON CONFLICT (workspace_id, email) DO UPDATE SET
					updated_at = now();
			`, uuid.New(), inv.WorkspaceID, inv.Email, targetRole)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	if callerUserID != uuid.Nil {
		_ = r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
			_, _ = tx.Exec(ctx, `
				UPDATE users
				SET organization_id = COALESCE(organization_id, $1),
				    status = 'active'::public.users_status_enum,
				    "updatedAt" = now()
				WHERE uuid = $2 OR LOWER(email) = LOWER($3);
			`, inv.WorkspaceID, callerUserID, inv.Email)
			_, _ = tx.Exec(ctx, `
				UPDATE team_members tm
				SET avatar = COALESCE(u.avatar_url, tm.avatar)
				FROM users u
				WHERE tm.user_id = $1 AND u.uuid = $1 AND COALESCE(u.avatar_url, '') <> '';
			`, callerUserID)
			return nil
		})
	}

	r.InvalidateWorkspaceCache(ctx, inv.WorkspaceID, "teams", "teams_list", "seats", "checklist")
	if callerUserID != uuid.Nil {
		r.InvalidateUserCache(ctx, callerUserID, "identity")
	}

	now := time.Now().UTC()
	inv.Status = "accepted"
	inv.RespondedAt = &now
	inv.UpdatedAt = now
	return inv, nil
}

// DeclineTeamInvitation marks an invitation declined and deactivates pending team membership inside ExecWithTenant.
func (r *Repository) DeclineTeamInvitation(ctx context.Context, invID uuid.UUID, callerEmail string) (*TeamInvitationRecord, error) {
	inv, err := r.GetTeamInvitation(ctx, invID)
	if err != nil {
		return nil, err
	}
	if internalauth.CanonicalizeEmail(callerEmail) != internalauth.CanonicalizeEmail(inv.Email) {
		return nil, ErrInvitationForbidden
	}
	if inv.Status == "accepted" {
		return nil, ErrInvitationAlreadyProcessed
	}

	err = r.client.ExecWithTenant(ctx, inv.WorkspaceID, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			INSERT INTO team_invitations (
				id, workspace_id, team_id, team_member_id, email, role, inviter_email, status, expires_at, responded_at, created_at, updated_at
			)
			VALUES ($1, $2, $3, $4, LOWER($5), $6, $7, 'declined', $8, now(), now(), now())
			ON CONFLICT (team_id, LOWER(email)) DO UPDATE SET
				status = 'declined',
				responded_at = now(),
				updated_at = now();
		`, inv.ID, inv.WorkspaceID, inv.TeamID, inv.TeamMemberID, inv.Email, strings.ToLower(inv.Role), inv.InviterEmail, inv.ExpiresAt); err != nil {
			return err
		}
		_, _ = tx.Exec(ctx, `
			UPDATE team_members
			SET status = false
			WHERE id = $1 OR (team_id = $2 AND LOWER(email) = LOWER($3));
		`, inv.ID, inv.TeamID, inv.Email)
		return nil
	})
	if err != nil {
		return nil, err
	}
	r.InvalidateWorkspaceCache(ctx, inv.WorkspaceID, "teams", "teams_list", "seats", "checklist")

	now := time.Now().UTC()
	inv.Status = "declined"
	inv.RespondedAt = &now
	inv.UpdatedAt = now
	return inv, nil
}
