package database

import (
	"context"
	"encoding/hex"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	internalauth "github.com/scandrix/backend/internal/auth"
)

var (
	ErrInvalidRefreshToken      = errors.New("invalid or expired session")
	ErrRefreshTokenReuse        = errors.New("refresh token has already been consumed")
	ErrVerificationTokenInvalid = errors.New("verification link is invalid or has expired")
)

// ValidateAuthSession rechecks the persisted identity and session on every request.
func (r *Repository) ValidateAuthSession(ctx context.Context, userID, workspaceID uuid.UUID, sessionHash string) (*UserRecord, error) {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return nil, ErrRevocationStoreUnavailable
	}
	if decoded, err := hex.DecodeString(sessionHash); err != nil || len(decoded) != 32 {
		return nil, ErrInvalidRefreshToken
	}
	var user UserRecord
	err := r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT u.uuid,u.email,u.password,u.role,u.status,u.organization_id,u."createdAt",u."updatedAt"
			FROM users u JOIN auth a ON a."userUuid"=u.uuid JOIN workspaces w ON w.id=u.organization_id
			WHERE u.uuid=$1 AND u.organization_id=$2 AND a."tokenHash"=$3 AND NOT a.used
			AND a."expiryDate">clock_timestamp() AND u.status='active' AND w.status='ACTIVE'`, userID, workspaceID, sessionHash).
			Scan(&user.UUID, &user.Email, &user.Password, &user.Role, &user.Status, &user.OrganizationID, &user.CreatedAt, &user.UpdatedAt)
	})
	return &user, err
}

func lockSessionUser(ctx context.Context, tx pgx.Tx, userID uuid.UUID) (*UserRecord, error) {
	var user UserRecord
	err := tx.QueryRow(ctx, `SELECT uuid,email,password,role,status,organization_id,"createdAt","updatedAt" FROM users WHERE uuid=$1 FOR UPDATE`, userID).
		Scan(&user.UUID, &user.Email, &user.Password, &user.Role, &user.Status, &user.OrganizationID, &user.CreatedAt, &user.UpdatedAt)
	return &user, err
}

// Hold the workspace status stable until session issuance commits. Revocation
// deliberately does not use this guard: suspended accounts must still log out.
func lockActiveSessionWorkspace(ctx context.Context, tx pgx.Tx, workspaceID uuid.UUID) error {
	var active bool
	err := tx.QueryRow(ctx, `SELECT status='ACTIVE' FROM workspaces WHERE id=$1 FOR SHARE`, workspaceID).Scan(&active)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && !active) {
		return ErrInvalidRefreshToken
	}
	return err
}

func insertRefreshToken(ctx context.Context, tx pgx.Tx, userID uuid.UUID, token string, expiry time.Time) error {
	return insertRefreshTokenInFamily(ctx, tx, userID, uuid.New().String(), token, expiry)
}

func insertRefreshTokenInFamily(ctx context.Context, tx pgx.Tx, userID uuid.UUID, familyID, token string, expiry time.Time) error {
	if token == "" || !expiry.After(time.Now()) {
		return ErrInvalidRefreshToken
	}
	if strings.TrimSpace(familyID) == "" {
		familyID = uuid.New().String()
	}
	_, err := tx.Exec(ctx, `INSERT INTO auth(uuid,"userUuid","tokenHash","expiryDate",used,"authProvider","authDetails") VALUES ($1,$2,$3,$4,false,'credentials',jsonb_build_object('family_id',$5::text))`, uuid.New(), userID, hashRefreshToken(token), expiry, familyID)
	return err
}

func revokeTokenFamily(ctx context.Context, tx pgx.Tx, userID uuid.UUID, familyID string, rowUUID uuid.UUID) error {
	if strings.TrimSpace(familyID) != "" {
		_, err := tx.Exec(ctx, `UPDATE auth SET used=true,"updatedAt"=now() WHERE "userUuid"=$1 AND NOT used AND ("authDetails"->>'family_id'=$2 OR uuid=$3)`, userID, familyID, rowUUID)
		return err
	}
	// Legacy pre-family tokens only revoke un-tagged rows (never wiping newer isolated login families).
	_, err := tx.Exec(ctx, `UPDATE auth SET used=true,"updatedAt"=now() WHERE "userUuid"=$1 AND NOT used AND (uuid=$2 OR ("authDetails"->>'family_id') IS NULL)`, userID, rowUUID)
	return err
}

// PersistAuthSession rejects credentials checked before a concurrent password reset.
func (r *Repository) PersistAuthSession(ctx context.Context, expected *UserRecord, token string, expiry time.Time) error {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return ErrRevocationStoreUnavailable
	}
	if expected == nil || expected.OrganizationID == nil {
		return ErrInvalidRefreshToken
	}
	return r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		user, err := lockSessionUser(ctx, tx, expected.UUID)
		if err != nil {
			return err
		}
		if user.Status != "active" || (expected.Password != "" && user.Password != expected.Password) || (expected.Role != "" && !strings.EqualFold(user.Role, expected.Role)) || user.OrganizationID == nil || *user.OrganizationID != *expected.OrganizationID {
			return ErrInvalidRefreshToken
		}
		if err := lockActiveSessionWorkspace(ctx, tx, *user.OrganizationID); err != nil {
			return err
		}
		return insertRefreshToken(ctx, tx, user.UUID, token, expiry)
	})
}

// RotateRefreshToken serializes rotation, logout and reset by locking the user
// first. Spending the old token and saving the replacement commit together.
func (r *Repository) RotateRefreshToken(ctx context.Context, expected *UserRecord, oldToken, newToken string, expiry time.Time) error {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return ErrRevocationStoreUnavailable
	}
	if expected == nil || expected.OrganizationID == nil {
		return ErrInvalidRefreshToken
	}
	reused := false
	err := r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		user, err := lockSessionUser(ctx, tx, expected.UUID)
		if err != nil {
			return err
		}
		var rowUUID uuid.UUID
		var used bool
		var expires time.Time
		var familyID string
		if err := tx.QueryRow(ctx, `SELECT uuid,used,"expiryDate",COALESCE("authDetails"->>'family_id','') FROM auth WHERE "tokenHash"=$1 AND "userUuid"=$2 FOR UPDATE`, hashRefreshToken(oldToken), user.UUID).Scan(&rowUUID, &used, &expires, &familyID); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrInvalidRefreshToken
			}
			return err
		}
		if used {
			reused = true
			return revokeTokenFamily(ctx, tx, user.UUID, familyID, rowUUID)
		}
		if !expires.After(time.Now()) || user.Status != "active" || (expected.Password != "" && user.Password != expected.Password) || (expected.Role != "" && !strings.EqualFold(user.Role, expected.Role)) || user.OrganizationID == nil || *user.OrganizationID != *expected.OrganizationID {
			return ErrInvalidRefreshToken
		}
		if err := lockActiveSessionWorkspace(ctx, tx, *user.OrganizationID); err != nil {
			return err
		}
		if familyID == "" {
			familyID = rowUUID.String()
		}
		if err := insertRefreshTokenInFamily(ctx, tx, user.UUID, familyID, newToken, expiry); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE auth SET used=true,"updatedAt"=now(),"authDetails"=COALESCE("authDetails",'{}'::jsonb)||jsonb_build_object('family_id',$3::text) WHERE "tokenHash"=$1 AND "userUuid"=$2`, hashRefreshToken(oldToken), user.UUID, familyID)
		return err
	})
	if err == nil && reused {
		return ErrRefreshTokenReuse
	}
	return err
}

// CreateRefreshTokenForWorkspace persists a refresh token pinned to a specific authorized workspace and role.
func (r *Repository) CreateRefreshTokenForWorkspace(ctx context.Context, userID, workspaceID uuid.UUID, workspaceRole, refreshToken string, expiry time.Time) error {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return ErrRevocationStoreUnavailable
	}
	if userID == uuid.Nil || workspaceID == uuid.Nil || strings.TrimSpace(refreshToken) == "" || !expiry.After(time.Now()) {
		return ErrInvalidRefreshToken
	}
	return r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		if err := lockActiveSessionWorkspace(ctx, tx, workspaceID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `
			INSERT INTO auth(uuid,"userUuid","tokenHash","expiryDate",used,"authProvider",workspace_id,workspace_role)
			VALUES ($1,$2,$3,$4,false,'ide_pkce',$5,$6)
		`, uuid.New(), userID, hashRefreshToken(refreshToken), expiry, workspaceID, strings.TrimSpace(workspaceRole))
		return err
	})
}

// RotateRefreshTokenSessionWithWorkspace atomically rotates an IDE refresh token while preserving
// its authorized workspace_id and workspace_role across refreshes and re-verifying membership.
func (r *Repository) RotateRefreshTokenSessionWithWorkspace(ctx context.Context, oldToken, newToken string, expiry time.Time) (*UserRecord, uuid.UUID, string, error) {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return nil, uuid.Nil, "", ErrRevocationStoreUnavailable
	}
	if oldToken == "" || newToken == "" || !expiry.After(time.Now()) {
		return nil, uuid.Nil, "", ErrInvalidRefreshToken
	}

	var user UserRecord
	var boundWS uuid.UUID
	var boundRole string
	reused := false
	err := r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		var userUUID uuid.UUID
		var used bool
		var expires time.Time
		var storedWS *uuid.UUID
		var storedRole string
		err := tx.QueryRow(ctx, `
			SELECT "userUuid", used, "expiryDate", workspace_id, COALESCE(workspace_role, '')
			FROM auth
			WHERE "tokenHash"=$1
			FOR UPDATE
		`, hashRefreshToken(oldToken)).Scan(&userUUID, &used, &expires, &storedWS, &storedRole)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrInvalidRefreshToken
			}
			return err
		}
		if used {
			reused = true
			return revokeUserSessions(ctx, tx, userUUID, time.Now().Unix())
		}
		u, err := lockSessionUser(ctx, tx, userUUID)
		if err != nil {
			return err
		}
		user = *u
		if !expires.After(time.Now()) || user.Status != "active" {
			return ErrInvalidRefreshToken
		}

		if storedWS != nil && *storedWS != uuid.Nil {
			boundWS = *storedWS
			boundRole = strings.TrimSpace(storedRole)
			// Re-verify the caller still belongs to the non-primary workspace.
			if user.OrganizationID == nil || *user.OrganizationID != boundWS {
				var verifiedRole string
				mErr := tx.QueryRow(ctx, `
					SELECT role FROM (
						SELECT COALESCE(NULLIF(tm.role, ''), 'MEMBER') AS role, 1 AS prio
						FROM team_members tm
						JOIN teams t ON t.id = tm.team_id
						WHERE t.workspace_id = $1 AND (tm.user_id = $2 OR ($3 <> '' AND LOWER(tm.email) = LOWER($3)))
						UNION ALL
						SELECT COALESCE(NULLIF(ap.role, ''), 'MEMBER') AS role, 2 AS prio
						FROM account_profiles ap
						WHERE ap.workspace_id = $1 AND (ap.id = $2 OR ($3 <> '' AND LOWER(ap.email) = LOWER($3)))
					) m
					ORDER BY prio ASC
					LIMIT 1
				`, boundWS, user.UUID, strings.TrimSpace(user.Email)).Scan(&verifiedRole)
				if mErr != nil {
					return ErrInvalidRefreshToken
				}
				boundRole = verifiedRole
			} else if boundRole == "" {
				boundRole = user.Role
			}
		} else if user.OrganizationID != nil && *user.OrganizationID != uuid.Nil {
			boundWS = *user.OrganizationID
			boundRole = user.Role
		} else {
			return ErrInvalidRefreshToken
		}

		if err := lockActiveSessionWorkspace(ctx, tx, boundWS); err != nil {
			return err
		}
		var persistWS *uuid.UUID
		var persistRole string
		if storedWS != nil && *storedWS != uuid.Nil {
			persistWS = &boundWS
			persistRole = boundRole
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO auth(uuid,"userUuid","tokenHash","expiryDate",used,"authProvider",workspace_id,workspace_role)
			VALUES ($1,$2,$3,$4,false,'ide_pkce',$5,$6)
		`, uuid.New(), user.UUID, hashRefreshToken(newToken), expiry, persistWS, persistRole); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE auth SET used=true,"updatedAt"=now() WHERE "tokenHash"=$1 AND "userUuid"=$2`, hashRefreshToken(oldToken), user.UUID)
		return err
	})
	if err == nil && reused {
		return nil, uuid.Nil, "", ErrRefreshTokenReuse
	}
	if err != nil {
		return nil, uuid.Nil, "", err
	}
	return &user, boundWS, boundRole, nil
}

// RotateRefreshTokenSession atomically consumes an old refresh token and issues a replacement.
// If replay of an already-used token is detected, it revokes all sessions and all outstanding
// access tokens for that user (RFC 6819) and returns ErrRefreshTokenReuse.
func (r *Repository) RotateRefreshTokenSession(ctx context.Context, oldToken, newToken string, expiry time.Time) (*UserRecord, error) {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return nil, ErrRevocationStoreUnavailable
	}
	if oldToken == "" || newToken == "" || !expiry.After(time.Now()) {
		return nil, ErrInvalidRefreshToken
	}

	var user UserRecord
	reused := false
	err := r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		var rowUUID uuid.UUID
		var userUUID uuid.UUID
		var used bool
		var expires time.Time
		var familyID string
		// Lock the auth row first to serialize concurrent refresh requests on the same token
		err := tx.QueryRow(ctx, `SELECT uuid, "userUuid", used, "expiryDate", COALESCE("authDetails"->>'family_id','') FROM auth WHERE "tokenHash"=$1 FOR UPDATE`, hashRefreshToken(oldToken)).
			Scan(&rowUUID, &userUUID, &used, &expires, &familyID)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrInvalidRefreshToken
			}
			return err
		}

		if used {
			reused = true
			return revokeTokenFamily(ctx, tx, userUUID, familyID, rowUUID)
		}

		u, err := lockSessionUser(ctx, tx, userUUID)
		if err != nil {
			return err
		}
		user = *u

		if !expires.After(time.Now()) || user.Status != "active" || user.OrganizationID == nil || *user.OrganizationID == uuid.Nil {
			return ErrInvalidRefreshToken
		}

		if err := lockActiveSessionWorkspace(ctx, tx, *user.OrganizationID); err != nil {
			return err
		}

		if familyID == "" {
			familyID = rowUUID.String()
		}
		if err := insertRefreshTokenInFamily(ctx, tx, user.UUID, familyID, newToken, expiry); err != nil {
			return err
		}

		_, err = tx.Exec(ctx, `UPDATE auth SET used=true,"updatedAt"=now(),"authDetails"=COALESCE("authDetails",'{}'::jsonb)||jsonb_build_object('family_id',$3::text) WHERE "tokenHash"=$1 AND "userUuid"=$2`, hashRefreshToken(oldToken), user.UUID, familyID)
		return err
	})
	if err == nil && reused {
		return nil, ErrRefreshTokenReuse
	}
	if err != nil {
		return nil, err
	}
	return &user, nil
}

func revokeUserSessions(ctx context.Context, tx pgx.Tx, userID uuid.UUID, cutoff int64) error {
	if _, err := tx.Exec(ctx, `UPDATE auth SET used=true,"updatedAt"=now() WHERE "userUuid"=$1`, userID); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `INSERT INTO revoked_access_tokens(user_id,issued_at,expires_at) VALUES($1,$2,$3)
		ON CONFLICT(user_id,issued_at) DO UPDATE SET expires_at=GREATEST(revoked_access_tokens.expires_at,EXCLUDED.expires_at)`, userID, cutoff, time.Unix(cutoff, 0).Add(accessTokenRevocationRetention))
	return err
}

func (r *Repository) RevokeUserSessions(ctx context.Context, userID uuid.UUID, cutoff int64) error {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return ErrRevocationStoreUnavailable
	}
	if userID == uuid.Nil || cutoff <= 0 {
		return ErrInvalidRefreshToken
	}
	err := r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		if _, err := lockSessionUser(ctx, tx, userID); err != nil {
			return err
		}
		return revokeUserSessions(ctx, tx, userID, cutoff)
	})
	if err == nil {
		if r.cache != nil {
			_ = r.cache.Set(ctx, userCacheKey(userID, "revoked_cutoff"), strconv.FormatInt(cutoff, 10), accessTokenRevocationRetention)
		}
		r.InvalidateUserCache(ctx, userID, "identity")
	}
	return err
}

// ResetUserPassword consumes the current-hash-bound proof with the password
// change and revocation. Concurrent reuse cannot reset twice.
func (r *Repository) ResetUserPassword(ctx context.Context, userID uuid.UUID, expectedHash, newHash string) error {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return ErrRevocationStoreUnavailable
	}
	cutoff := time.Now().UTC().Unix()
	err := r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		user, err := lockSessionUser(ctx, tx, userID)
		if err != nil {
			return err
		}
		if user.Password != expectedHash || user.Status != "active" || newHash == "" {
			return ErrInvalidRefreshToken
		}
		if _, err := tx.Exec(ctx, `UPDATE users SET password=$1,"updatedAt"=now() WHERE uuid=$2`, newHash, userID); err != nil {
			return err
		}
		return revokeUserSessions(ctx, tx, userID, cutoff)
	})
	if err == nil {
		if r.cache != nil {
			_ = r.cache.Set(ctx, userCacheKey(userID, "revoked_cutoff"), strconv.FormatInt(cutoff, 10), accessTokenRevocationRetention)
		}
		r.InvalidateUserCache(ctx, userID, "identity")
	}
	return err
}

// CreateEmailVerificationToken revokes prior unconsumed tokens for userID and
// stores a new SHA-256 verification token digest with explicit expiry.
func (r *Repository) CreateEmailVerificationToken(ctx context.Context, userID uuid.UUID, email, rawToken string, ttl time.Duration) error {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return ErrRevocationStoreUnavailable
	}
	if userID == uuid.Nil || strings.TrimSpace(rawToken) == "" {
		return ErrVerificationTokenInvalid
	}
	if ttl <= 0 {
		ttl = 24 * time.Hour
	}
	canon := internalauth.CanonicalizeEmail(email)
	tokenHash := hashRefreshToken(rawToken)
	expiresAt := time.Now().UTC().Add(ttl)

	return r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		if _, err := lockSessionUser(ctx, tx, userID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			UPDATE email_verification_tokens
			SET revoked_at = clock_timestamp()
			WHERE user_id = $1 AND consumed_at IS NULL AND revoked_at IS NULL
		`, userID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `
			INSERT INTO email_verification_tokens (user_id, token_hash, canonical_email, expires_at)
			VALUES ($1, $2, $3, $4)
		`, userID, tokenHash, canon, expiresAt)
		return err
	})
}

// ConsumeEmailVerificationTokenAndConfirm atomically validates, burns (consumed_at),
// and activates a pending_email account inside one locked PostgreSQL transaction.
func (r *Repository) ConsumeEmailVerificationTokenAndConfirm(ctx context.Context, rawToken string) (*UserRecord, error) {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return nil, ErrRevocationStoreUnavailable
	}
	trimmed := strings.TrimSpace(rawToken)
	if trimmed == "" {
		return nil, ErrVerificationTokenInvalid
	}
	tokenHash := hashRefreshToken(trimmed)

	var verified *UserRecord
	err := r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		var tokID, userID uuid.UUID
		var tokCanonEmail string
		var expiresAt time.Time
		var consumedAt, revokedAt *time.Time
		if err := tx.QueryRow(ctx, `
			SELECT id, user_id, canonical_email, expires_at, consumed_at, revoked_at
			FROM email_verification_tokens
			WHERE token_hash = $1
			FOR UPDATE
		`, tokenHash).Scan(&tokID, &userID, &tokCanonEmail, &expiresAt, &consumedAt, &revokedAt); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrVerificationTokenInvalid
			}
			return err
		}
		if consumedAt != nil || revokedAt != nil || !expiresAt.After(time.Now().UTC()) {
			return ErrVerificationTokenInvalid
		}

		user, err := lockSessionUser(ctx, tx, userID)
		if err != nil {
			return err
		}
		if internalauth.CanonicalizeEmail(user.Email) != tokCanonEmail {
			return ErrVerificationTokenInvalid
		}
		if user.Status != "pending_email" {
			return ErrVerificationTokenInvalid
		}

		if _, err := tx.Exec(ctx, `
			UPDATE email_verification_tokens
			SET consumed_at = clock_timestamp()
			WHERE id = $1
		`, tokID); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `
			UPDATE users
			SET status = 'active', "updatedAt" = now()
			WHERE uuid = $1 AND status::text = 'pending_email'
		`, userID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return ErrVerificationTokenInvalid
		}
		user.Status = "active"
		verified = user
		return nil
	})
	if err != nil {
		return nil, err
	}
	if verified != nil {
		r.InvalidateUserCache(ctx, verified.UUID, "identity")
	}
	return verified, nil
}

func (r *Repository) ConfirmUserEmail(ctx context.Context, userID uuid.UUID, email string) error {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return ErrRevocationStoreUnavailable
	}
	canon := internalauth.CanonicalizeEmail(email)
	tag, err := r.execSystem(ctx, `UPDATE users SET status='active',"updatedAt"=now() WHERE uuid=$1 AND (canonical_email=$2 OR LOWER(email)=LOWER($3)) AND status::text='pending_email'`, userID, canon, email)
	if err == nil && tag.RowsAffected() == 0 {
		return ErrInvalidRefreshToken
	}
	if err == nil {
		r.InvalidateUserCache(ctx, userID, "identity")
	}
	return err
}

// ActivatePendingOAuthUser atomically promotes a pending_email account upon verified
// OAuth login while rotating any pre-registered password hash and revoking prior pending
// email verification tokens to prevent pre-account takeover attacks.
func (r *Repository) ActivatePendingOAuthUser(ctx context.Context, userID uuid.UUID, email, replacementPasswordHash string) error {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return ErrRevocationStoreUnavailable
	}
	if userID == uuid.Nil || strings.TrimSpace(replacementPasswordHash) == "" {
		return ErrInvalidRefreshToken
	}
	canon := internalauth.CanonicalizeEmail(email)
	err := r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
			UPDATE users
			SET status = 'active',
			    password = $4,
			    "updatedAt" = now()
			WHERE uuid = $1
			  AND (canonical_email = $2 OR LOWER(email) = LOWER($3))
			  AND status::text = 'pending_email'
		`, userID, canon, email, replacementPasswordHash)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return ErrInvalidRefreshToken
		}
		_, _ = tx.Exec(ctx, `
			UPDATE email_verification_tokens
			SET revoked_at = COALESCE(revoked_at, clock_timestamp())
			WHERE user_id = $1 AND consumed_at IS NULL AND revoked_at IS NULL
		`, userID)
		return nil
	})
	if err == nil {
		r.InvalidateUserCache(ctx, userID, "identity")
	}
	return err
}
