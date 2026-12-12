package database

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	internalauth "github.com/scandrix/backend/internal/auth"
)

var (
	// ErrUserNotFoundInWorkspace is returned when targetUserId does not belong to the caller's workspace.
	ErrUserNotFoundInWorkspace = errors.New("user not found in workspace")
	// ErrEmailAlreadyInUse is returned when updating a user email conflicts with an existing account.
	ErrEmailAlreadyInUse = errors.New("email address is already registered to another user")
	// ErrEmailChangeTokenInvalid is returned when an email-change token is missing, expired, revoked, or mismatched.
	ErrEmailChangeTokenInvalid = errors.New("email change verification token is invalid or expired")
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

// UpdateUserProfile updates a user's display name strictly scoped to wsID.
// Primary email mutations are intentionally prohibited here and must flow through
// CreateEmailChangeToken + ConsumeEmailChangeTokenAndUpdateEmail after out-of-band confirmation.
func (r *Repository) UpdateUserProfile(ctx context.Context, wsID, targetUserID uuid.UUID, updates UserProfileUpdate) (*UpdatedUserProfile, error) {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return nil, errors.New("database repository unavailable")
	}
	if wsID == uuid.Nil || targetUserID == uuid.Nil {
		return nil, errors.New("workspace_id and target_user_id are required")
	}

	displayName := strings.TrimSpace(updates.DisplayName)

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

		if uErr := tx.QueryRow(ctx, `
			UPDATE users
			SET display_name = $1,
			    "updatedAt"  = now()
			WHERE uuid = $2
			RETURNING email, display_name, "updatedAt";
		`, nextName, targetUserID).Scan(&currentEmail, &nextName, &updatedAt); uErr != nil {
			return fmt.Errorf("failed updating user record: %w", uErr)
		}

		if nextName != "" {
			_, _ = tx.Exec(ctx, `
				UPDATE team_members tm
				SET name = $1,
				    updated_at = now()
				FROM teams t
				WHERE tm.team_id = t.id
				  AND t.workspace_id = $2
				  AND (tm.user_id = $3 OR LOWER(tm.email) = LOWER($4));
			`, nextName, wsID, targetUserID, currentEmail)

			_, _ = tx.Exec(ctx, `
				UPDATE account_profiles
				SET display_name = $1,
				    updated_at = now()
				WHERE workspace_id = $2
				  AND LOWER(email) = LOWER($3);
			`, nextName, wsID, currentEmail)
		}

		currentName = nextName
		return nil
	})
	if err != nil {
		return nil, err
	}

	return &UpdatedUserProfile{
		ID:          targetUserID,
		WorkspaceID: wsID,
		Email:       currentEmail,
		DisplayName: currentName,
		Role:        currentRole,
		UpdatedAt:   updatedAt,
	}, nil
}

// CreateEmailChangeToken revokes any prior pending change tokens for userID and stores
// a new single-use hashed email-change token scoped to wsID.
func (r *Repository) CreateEmailChangeToken(ctx context.Context, wsID, userID uuid.UUID, oldEmail, newEmail, canonicalNewEmail, rawToken string, ttl time.Duration) error {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return errors.New("database repository unavailable")
	}
	if wsID == uuid.Nil || userID == uuid.Nil {
		return errors.New("workspace_id and user_id are required")
	}
	trimmedToken := strings.TrimSpace(rawToken)
	if trimmedToken == "" || ttl <= 0 {
		return ErrEmailChangeTokenInvalid
	}
	cleanNew := strings.TrimSpace(newEmail)
	canonNew := strings.TrimSpace(canonicalNewEmail)
	if canonNew == "" {
		canonNew = internalauth.CanonicalizeEmail(cleanNew)
	}
	if cleanNew == "" || canonNew == "" {
		return ErrEmailChangeTokenInvalid
	}

	tokenHash := hashRefreshToken(trimmedToken)
	expiresAt := time.Now().UTC().Add(ttl)

	return r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		var orgID *uuid.UUID
		var currentEmail string
		if qErr := tx.QueryRow(ctx, `
			SELECT email, organization_id
			FROM users
			WHERE uuid = $1
			FOR UPDATE;
		`, userID).Scan(&currentEmail, &orgID); qErr != nil {
			if errors.Is(qErr, pgx.ErrNoRows) {
				return ErrUserNotFoundInWorkspace
			}
			return qErr
		}
		belongsToWS := orgID != nil && *orgID == wsID
		if !belongsToWS {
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
			`, wsID, userID, currentEmail).Scan(&belongsToWS); mErr != nil {
				return mErr
			}
		}
		if !belongsToWS {
			return ErrUserNotFoundInWorkspace
		}

		var emailTaken bool
		if cErr := tx.QueryRow(ctx, `
			SELECT EXISTS(
				SELECT 1
				FROM users
				WHERE uuid <> $1
				  AND (canonical_email = $2 OR LOWER(email) = LOWER($3))
			);
		`, userID, canonNew, cleanNew).Scan(&emailTaken); cErr != nil {
			return cErr
		}
		if emailTaken {
			return ErrEmailAlreadyInUse
		}

		if _, err := tx.Exec(ctx, `
			UPDATE email_change_tokens
			SET revoked_at = clock_timestamp()
			WHERE user_id = $1 AND consumed_at IS NULL AND revoked_at IS NULL;
		`, userID); err != nil {
			return err
		}

		recordedOld := strings.TrimSpace(oldEmail)
		if recordedOld == "" {
			recordedOld = currentEmail
		}
		_, err := tx.Exec(ctx, `
			INSERT INTO email_change_tokens (
				id, user_id, workspace_id, token_hash, old_email, new_email, canonical_new_email, expires_at
			)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8);
		`, uuid.New(), userID, wsID, tokenHash, recordedOld, cleanNew, canonNew, expiresAt)
		return err
	})
}

// ConsumeEmailChangeTokenAndUpdateEmail atomically consumes rawToken, updates the user's primary
// and canonical email across workspace tables, and revokes all active access and refresh sessions.
func (r *Repository) ConsumeEmailChangeTokenAndUpdateEmail(ctx context.Context, wsID, userID uuid.UUID, rawToken string) (*UpdatedUserProfile, error) {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return nil, errors.New("database repository unavailable")
	}
	trimmed := strings.TrimSpace(rawToken)
	if trimmed == "" {
		return nil, ErrEmailChangeTokenInvalid
	}

	tokenHash := hashRefreshToken(trimmed)
	cutoff := time.Now().Unix()
	var (
		tokUserID   uuid.UUID
		tokWsID     uuid.UUID
		prevEmail   string
		updatedProf UpdatedUserProfile
	)

	err := r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		var (
			tokID      uuid.UUID
			oldEmail   string
			newEmail   string
			canonNew   string
			expiresAt  time.Time
			consumedAt *time.Time
			revokedAt  *time.Time
		)
		if err := tx.QueryRow(ctx, `
			SELECT id, user_id, workspace_id, old_email, new_email, canonical_new_email, expires_at, consumed_at, revoked_at
			FROM email_change_tokens
			WHERE token_hash = $1
			FOR UPDATE;
		`, tokenHash).Scan(&tokID, &tokUserID, &tokWsID, &oldEmail, &newEmail, &canonNew, &expiresAt, &consumedAt, &revokedAt); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrEmailChangeTokenInvalid
			}
			return err
		}

		if consumedAt != nil || revokedAt != nil || !expiresAt.After(time.Now().UTC()) {
			return ErrEmailChangeTokenInvalid
		}
		if userID != uuid.Nil && tokUserID != userID {
			return ErrEmailChangeTokenInvalid
		}
		if wsID != uuid.Nil && tokWsID != wsID {
			return ErrEmailChangeTokenInvalid
		}

		var (
			curEmail    string
			displayName string
			role        string
		)
		if err := tx.QueryRow(ctx, `
			SELECT email, COALESCE(display_name, ''), role::text
			FROM users
			WHERE uuid = $1
			FOR UPDATE;
		`, tokUserID).Scan(&curEmail, &displayName, &role); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrUserNotFoundInWorkspace
			}
			return err
		}
		if internalauth.CanonicalizeEmail(curEmail) != internalauth.CanonicalizeEmail(oldEmail) && !strings.EqualFold(curEmail, oldEmail) {
			return ErrEmailChangeTokenInvalid
		}
		prevEmail = curEmail

		if _, err := tx.Exec(ctx, `
			UPDATE email_change_tokens
			SET consumed_at = clock_timestamp()
			WHERE id = $1;
		`, tokID); err != nil {
			return err
		}

		var (
			nextEmail string
			nextName  string
			updatedAt time.Time
		)
		if uErr := tx.QueryRow(ctx, `
			UPDATE users
			SET email           = $1,
			    canonical_email = $2,
			    "updatedAt"     = now()
			WHERE uuid = $3
			RETURNING email, COALESCE(display_name, ''), "updatedAt";
		`, newEmail, canonNew, tokUserID).Scan(&nextEmail, &nextName, &updatedAt); uErr != nil {
			var pgErr *pgconn.PgError
			if errors.As(uErr, &pgErr) && pgErr.Code == "23505" {
				return ErrEmailAlreadyInUse
			}
			return fmt.Errorf("failed committing verified email change: %w", uErr)
		}

		_, _ = tx.Exec(ctx, `
			UPDATE team_members tm
			SET email = $1,
			    updated_at = now()
			FROM teams t
			WHERE tm.team_id = t.id
			  AND t.workspace_id = $2
			  AND (tm.user_id = $3 OR LOWER(tm.email) = LOWER($4));
		`, nextEmail, tokWsID, tokUserID, curEmail)

		_, _ = tx.Exec(ctx, `
			UPDATE account_profiles
			SET email = $1,
			    updated_at = now()
			WHERE workspace_id = $2
			  AND LOWER(email) = LOWER($3);
		`, nextEmail, tokWsID, curEmail)

		if err := revokeUserSessions(ctx, tx, tokUserID, cutoff); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			UPDATE auth
			SET used = true, "updatedAt" = now()
			WHERE "userUuid" = $1;
		`, tokUserID); err != nil {
			return err
		}

		updatedProf = UpdatedUserProfile{
			ID:            tokUserID,
			WorkspaceID:   tokWsID,
			Email:         nextEmail,
			PreviousEmail: prevEmail,
			DisplayName:   firstNonEmptyProfileVal(nextName, displayName),
			Role:          role,
			UpdatedAt:     updatedAt,
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	if r.cache != nil {
		_ = r.cache.Set(ctx, userCacheKey(tokUserID, "revoked_cutoff"), strconv.FormatInt(cutoff, 10), accessTokenRevocationRetention)
	}

	return &updatedProf, nil
}

func firstNonEmptyProfileVal(vals ...string) string {
	for _, v := range vals {
		if t := strings.TrimSpace(v); t != "" {
			return t
		}
	}
	return ""
}
