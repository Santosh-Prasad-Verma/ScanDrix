package database

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

var (
	// ErrUserNotFoundInWorkspace is returned when targetUserId does not belong to the caller's workspace.
	ErrUserNotFoundInWorkspace = errors.New("user not found in workspace")
	// ErrEmailAlreadyInUse is returned when updating a user email conflicts with an existing account.
	ErrEmailAlreadyInUse = errors.New("email address is already registered to another user")
)

// UserProfileUpdate captures validated fields mutable via PATCH /api/v1/user/{targetUserId}.
type UserProfileUpdate struct {
	DisplayName string
	Email       string
}

// UpdatedUserProfile represents the persisted user state after a profile mutation.
type UpdatedUserProfile struct {
	ID            uuid.UUID `json:"id"`
	WorkspaceID   uuid.UUID `json:"workspaceId"`
	Email         string    `json:"email"`
	PreviousEmail string    `json:"-"`
	DisplayName   string    `json:"displayName"`
	Role          string    `json:"role"`
	UpdatedAt     time.Time `json:"updatedAt"`
}

// SaveMarketingSurvey persists onboarding survey answers for a user inside tenant RLS.
func (r *Repository) SaveMarketingSurvey(ctx context.Context, wsID, userID uuid.UUID, surveyJSON []byte) error {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return errors.New("database repository unavailable")
	}
	if wsID == uuid.Nil || userID == uuid.Nil {
		return errors.New("workspace_id and user_id are required")
	}
	if len(surveyJSON) == 0 {
		return errors.New("survey payload is empty")
	}

	return r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO onboarding_surveys (workspace_id, user_id, survey_json, created_at, updated_at)
			VALUES ($1, $2, $3::jsonb, now(), now())
			ON CONFLICT (workspace_id, user_id) DO UPDATE
			SET survey_json = EXCLUDED.survey_json,
			    updated_at  = now();
		`, wsID, userID, string(surveyJSON))
		return err
	})
}

// UpdateUserProfile updates a user's display name and/or email strictly scoped to wsID.
func (r *Repository) UpdateUserProfile(ctx context.Context, wsID, targetUserID uuid.UUID, updates UserProfileUpdate) (*UpdatedUserProfile, error) {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return nil, errors.New("database repository unavailable")
	}
	if wsID == uuid.Nil || targetUserID == uuid.Nil {
		return nil, errors.New("workspace_id and target_user_id are required")
	}

	displayName := strings.TrimSpace(updates.DisplayName)
	newEmail := strings.ToLower(strings.TrimSpace(updates.Email))

	var (
		currentEmail string
		currentName  string
		currentRole  string
		updatedAt    time.Time
		belongsToWS  bool
	)

	err := r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		var orgID *uuid.UUID
		var dbDisplayName string
		qErr := tx.QueryRow(ctx, `
			SELECT email, COALESCE(display_name, ''), role::text, organization_id
			FROM users
			WHERE uuid = $1
			LIMIT 1;
		`, targetUserID).Scan(&currentEmail, &dbDisplayName, &currentRole, &orgID)
		if qErr != nil {
			if errors.Is(qErr, pgx.ErrNoRows) {
				return ErrUserNotFoundInWorkspace
			}
			return qErr
		}
		currentName = dbDisplayName
		if orgID != nil && *orgID == wsID {
			belongsToWS = true
		} else {
			var memberExists bool
			if mErr := tx.QueryRow(ctx, `
				SELECT EXISTS(
					SELECT 1
					FROM team_members tm
					JOIN teams t ON t.id = tm.team_id
					WHERE t.workspace_id = $1
					  AND (tm.user_id = $2 OR LOWER(tm.email) = LOWER($3))
				) OR EXISTS(
					SELECT 1
					FROM account_profiles
					WHERE workspace_id = $1
					  AND LOWER(email) = LOWER($3)
				);
			`, wsID, targetUserID, currentEmail).Scan(&memberExists); mErr != nil {
				return mErr
			}
			belongsToWS = memberExists
		}
		if !belongsToWS {
			return ErrUserNotFoundInWorkspace
		}

		nextName := currentName
		if displayName != "" {
			nextName = displayName
		}
		nextEmail := currentEmail
		if newEmail != "" {
			nextEmail = newEmail
		}

		if uErr := tx.QueryRow(ctx, `
			UPDATE users
			SET display_name = $1,
			    email        = $2,
			    "updatedAt"  = now()
			WHERE uuid = $3
			RETURNING email, display_name, "updatedAt";
		`, nextName, nextEmail, targetUserID).Scan(&nextEmail, &nextName, &updatedAt); uErr != nil {
			var pgErr *pgconn.PgError
			if errors.As(uErr, &pgErr) && pgErr.Code == "23505" {
				return ErrEmailAlreadyInUse
			}
			return fmt.Errorf("failed updating user record: %w", uErr)
		}

		_, _ = tx.Exec(ctx, `
			UPDATE team_members tm
			SET name = CASE WHEN $1 <> '' THEN $1 ELSE tm.name END,
			    email = $2,
			    updated_at = now()
			FROM teams t
			WHERE tm.team_id = t.id
			  AND t.workspace_id = $3
			  AND (tm.user_id = $4 OR LOWER(tm.email) = LOWER($5));
		`, nextName, nextEmail, wsID, targetUserID, currentEmail)

		_, _ = tx.Exec(ctx, `
			UPDATE account_profiles
			SET display_name = CASE WHEN $1 <> '' THEN $1 ELSE display_name END,
			    email = $2,
			    updated_at = now()
			WHERE workspace_id = $3
			  AND LOWER(email) = LOWER($4);
		`, nextName, nextEmail, wsID, currentEmail)

		currentName = nextName
		if !strings.EqualFold(currentEmail, nextEmail) {
			return nil
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	out := &UpdatedUserProfile{
		ID:          targetUserID,
		WorkspaceID: wsID,
		Email:       firstNonEmptyProfileVal(newEmail, currentEmail),
		DisplayName: currentName,
		Role:        currentRole,
		UpdatedAt:   updatedAt,
	}
	if newEmail != "" && !strings.EqualFold(currentEmail, newEmail) {
		out.PreviousEmail = currentEmail
	}
	return out, nil
}

func firstNonEmptyProfileVal(vals ...string) string {
	for _, v := range vals {
		if t := strings.TrimSpace(v); t != "" {
			return t
		}
	}
	return ""
}
