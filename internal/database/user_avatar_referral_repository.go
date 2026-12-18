package database

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// UserAvatarRecord stores a sanitized profile image in PostgreSQL.
type UserAvatarRecord struct {
	UserID      uuid.UUID `json:"userId"`
	ContentType string    `json:"contentType"`
	ImageData   []byte    `json:"-"`
	SHA256Hash  string    `json:"sha256Hash"`
	UpdatedAt   time.Time `json:"updatedAt"`
}

// ReferralInviteRecord stores a tracked referral invitation.
type ReferralInviteRecord struct {
	ID           uuid.UUID `json:"id"`
	ReferralCode string    `json:"referralCode"`
	InviteeEmail string    `json:"inviteeEmail"`
	Status       string    `json:"status"`
	CreatedAt    time.Time `json:"createdAt"`
}

func (r *Repository) setUserAvatarMetadata(ctx context.Context, userID uuid.UUID, avatarURL *string) error {
	teamAvatar := ""
	if avatarURL != nil {
		teamAvatar = *avatarURL
	}
	return r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `UPDATE users SET avatar_url = $1, "updatedAt" = now() WHERE uuid = $2;`, avatarURL, userID); err != nil {
			return err
		}
		_, _ = tx.Exec(ctx, `UPDATE team_members SET avatar = $1 WHERE user_id = $2;`, teamAvatar, userID)
		return nil
	})
}

// SaveUserAvatarURL updates users.avatar_url and removes any legacy Postgres BYTEA
// avatar row so Neon Object Storage owns avatar bytes exclusively.
func (r *Repository) SaveUserAvatarURL(ctx context.Context, userID uuid.UUID, avatarURL string) error {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return errors.New("database repository unavailable")
	}
	_ = r.client.ExecWithUser(ctx, userID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `DELETE FROM user_avatars WHERE user_id = $1;`, userID)
		return err
	})
	if err := r.setUserAvatarMetadata(ctx, userID, &avatarURL); err != nil {
		return fmt.Errorf("failed updating user avatar url: %w", err)
	}
	return nil
}

// SaveUserAvatar persists a re-encoded profile image under user-scoped RLS and updates users.avatar_url.
func (r *Repository) SaveUserAvatar(ctx context.Context, userID uuid.UUID, contentType string, data []byte) (string, error) {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return "", errors.New("database repository unavailable")
	}
	sum := sha256.Sum256(data)
	hashHex := hex.EncodeToString(sum[:])
	versionTag := hashHex
	if len(versionTag) > 12 {
		versionTag = versionTag[:12]
	}
	avatarURL := fmt.Sprintf("/api/v1/user/avatar/%s?v=%s", userID.String(), versionTag)

	if err := r.client.ExecWithUser(ctx, userID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO user_avatars (user_id, content_type, image_data, sha256_hash, updated_at)
			VALUES ($1, $2, $3, $4, now())
			ON CONFLICT (user_id) DO UPDATE
			SET content_type = EXCLUDED.content_type,
			    image_data   = EXCLUDED.image_data,
			    sha256_hash  = EXCLUDED.sha256_hash,
			    updated_at   = now();
		`, userID, contentType, data, hashHex)
		return err
	}); err != nil {
		return "", fmt.Errorf("failed saving user avatar: %w", err)
	}
	if err := r.setUserAvatarMetadata(ctx, userID, &avatarURL); err != nil {
		return "", fmt.Errorf("failed updating user avatar url: %w", err)
	}
	return avatarURL, nil
}

// GetUserAvatar fetches the stored sanitized image bytes for a user avatar.
func (r *Repository) GetUserAvatar(ctx context.Context, userID uuid.UUID) (*UserAvatarRecord, error) {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return nil, errors.New("database repository unavailable")
	}
	var rec UserAvatarRecord
	err := r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT user_id, content_type, image_data, sha256_hash, updated_at
			FROM user_avatars
			WHERE user_id = $1
			LIMIT 1;
		`, userID).Scan(&rec.UserID, &rec.ContentType, &rec.ImageData, &rec.SHA256Hash, &rec.UpdatedAt)
	})
	if err != nil {
		return nil, err
	}
	return &rec, nil
}

// DeleteUserAvatar removes any stored avatar image under user-scoped RLS and resets users.avatar_url.
func (r *Repository) DeleteUserAvatar(ctx context.Context, userID uuid.UUID) error {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return errors.New("database repository unavailable")
	}
	if err := r.client.ExecWithUser(ctx, userID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `DELETE FROM user_avatars WHERE user_id = $1;`, userID)
		return err
	}); err != nil {
		return err
	}
	return r.setUserAvatarMetadata(ctx, userID, nil)
}

// GetUserAvatarURL returns the user's configured avatar_url if set.
func (r *Repository) GetUserAvatarURL(ctx context.Context, userID uuid.UUID) string {
	if r == nil || r.client == nil || r.client.Pool == nil || userID == uuid.Nil {
		return ""
	}
	var url string
	_ = r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT COALESCE(avatar_url, '') FROM users WHERE uuid = $1 LIMIT 1;`, userID).Scan(&url)
	})
	return strings.TrimSpace(url)
}

// RecordReferralInvite stores or updates a referral invitation sent by a user under user-scoped RLS.
func (r *Repository) RecordReferralInvite(ctx context.Context, referrerID uuid.UUID, wsID *uuid.UUID, code, inviteeEmail string) (*ReferralInviteRecord, error) {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return nil, errors.New("database repository unavailable")
	}
	var rec ReferralInviteRecord
	err := r.client.ExecWithUser(ctx, referrerID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			INSERT INTO user_referrals (id, referrer_user_id, workspace_id, referral_code, invitee_email, status, created_at)
			VALUES ($1, $2, $3, $4, LOWER($5), 'sent', now())
			ON CONFLICT (referrer_user_id, invitee_email) DO UPDATE
			SET status = 'sent', created_at = now()
			RETURNING id, referral_code, invitee_email, status, created_at;
		`, uuid.New(), referrerID, wsID, code, strings.TrimSpace(inviteeEmail)).Scan(
			&rec.ID, &rec.ReferralCode, &rec.InviteeEmail, &rec.Status, &rec.CreatedAt,
		)
	})
	if err != nil {
		return nil, fmt.Errorf("failed recording referral invite: %w", err)
	}
	return &rec, nil
}

// ListUserReferrals lists tracked referral invites dispatched by the user under user-scoped RLS.
func (r *Repository) ListUserReferrals(ctx context.Context, referrerID uuid.UUID) ([]ReferralInviteRecord, error) {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return nil, errors.New("database repository unavailable")
	}
	var out []ReferralInviteRecord
	err := r.client.ExecWithUser(ctx, referrerID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT id, referral_code, invitee_email, status, created_at
			FROM user_referrals
			WHERE referrer_user_id = $1
			ORDER BY created_at DESC
			LIMIT 50;
		`, referrerID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var rec ReferralInviteRecord
			if err := rows.Scan(&rec.ID, &rec.ReferralCode, &rec.InviteeEmail, &rec.Status, &rec.CreatedAt); err != nil {
				return err
			}
			out = append(out, rec)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, fmt.Errorf("failed listing user referrals: %w", err)
	}
	if out == nil {
		out = []ReferralInviteRecord{}
	}
	return out, nil
}

// CountRecentReferrals counts how many referral invites the user sent within window under user-scoped RLS.
func (r *Repository) CountRecentReferrals(ctx context.Context, referrerID uuid.UUID, window time.Duration) (int, error) {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return 0, errors.New("database repository unavailable")
	}
	since := time.Now().UTC().Add(-window)
	var count int
	err := r.client.ExecWithUser(ctx, referrerID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT COUNT(*)::int FROM user_referrals
			WHERE referrer_user_id = $1 AND created_at >= $2;
		`, referrerID, since).Scan(&count)
	})
	return count, err
}
