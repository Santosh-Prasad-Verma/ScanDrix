// ═══════════════════════════════════════════════════════════════
// ScanDrix AI - Enterprise Database Access Layer
// File: auth_repository.go
// ═══════════════════════════════════════════════════════════════

package database

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	internalauth "github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/cache"
	"github.com/scandrix/backend/pkg/crypto"
	"github.com/scandrix/backend/pkg/models"
)

// ErrDuplicateEmail is returned when a registration or provisioning request
// collides with the PostgreSQL canonical_email/email unique index (SQLSTATE 23505).
var ErrDuplicateEmail = errors.New("account already exists")

func canonicalEmailForDB(email string) string {
	return internalauth.CanonicalizeEmail(email)
}

func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}

// UserRecord mirrors the users entity in the PostgreSQL database.
type UserRecord struct {
	UUID           uuid.UUID
	Email          string
	Password       string
	Role           string
	Status         string
	OrganizationID *uuid.UUID
	CreatedAt      time.Time
	UpdatedAt      time.Time
}

// RefreshTokenRecord is the non-secret metadata for a stored refresh token.
//
// It intentionally exposes no token material. Every consumer needs only the
// owning user and whether the token has already been spent
// (AUDIT_REMEDIATION.md F-12).
type RefreshTokenRecord struct {
	UUID         uuid.UUID
	ExpiryDate   time.Time
	Used         bool
	AuthProvider string
	UserUUID     uuid.UUID
}

// hashRefreshToken returns the hex-encoded SHA-256 digest of a refresh token.
//
// This is the single definition of the stored form. The same encoding is
// applied by migration 039 when backfilling existing rows, so the Go code and
// the database agree on what a stored digest looks like.
//
// The token is 32 bytes of CSPRNG output, so it has no guessable structure and
// a plain digest is appropriate here: the attacker model is a database read,
// and what must not be recoverable from a dump is the token itself.
func hashRefreshToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// GetUserByEmail fetches a user record by canonicalized or case-folded email.
// Runs with system elevation to allow pre-auth authentication under RLS.
func (r *Repository) GetUserByEmail(ctx context.Context, email string) (*UserRecord, error) {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return nil, errors.New("database repository unavailable")
	}

	canon := canonicalEmailForDB(email)
	query := `
		SELECT uuid, email, password, role, status, organization_id, "createdAt", "updatedAt"
		FROM users
		WHERE canonical_email = $1 OR LOWER(email) = LOWER($2)
		ORDER BY (canonical_email = $1) DESC, "createdAt" ASC
		LIMIT 1;
	`
	var u UserRecord
	err := r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, query, canon, email).Scan(
			&u.UUID, &u.Email, &u.Password, &u.Role, &u.Status, &u.OrganizationID, &u.CreatedAt, &u.UpdatedAt,
		)
	})
	if err != nil {
		return nil, err
	}
	return &u, nil
}

// AccountIdentity holds non-secret account validation metadata safe to cache in Redis.
type AccountIdentity struct {
	UUID           uuid.UUID  `json:"uuid"`
	Email          string     `json:"email"`
	Role           string     `json:"role"`
	Status         string     `json:"status"`
	OrganizationID *uuid.UUID `json:"organization_id"`
}

// GetAccountIdentity fetches lightweight user status/role/workspace with short Redis TTL and no password hash.
func (r *Repository) GetAccountIdentity(ctx context.Context, userUUID uuid.UUID) (*AccountIdentity, error) {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return nil, errors.New("database repository unavailable")
	}
	cKey := userCacheKey(userUUID, "identity")
	if cached, ok := cache.GetJSON[AccountIdentity](ctx, r.cache, cKey); ok {
		return &cached, nil
	}
	query := `
		SELECT uuid, email, role, status, organization_id
		FROM users
		WHERE uuid = $1
		LIMIT 1;
	`
	var u AccountIdentity
	err := r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, query, userUUID).Scan(
			&u.UUID, &u.Email, &u.Role, &u.Status, &u.OrganizationID,
		)
	})
	if err != nil {
		return nil, err
	}
	cache.SetJSON(ctx, r.cache, cKey, u, 30*time.Second)
	return &u, nil
}

// GetUserByID fetches a user record by primary UUID. Runs with system elevation to allow pre-auth lookups under RLS.
func (r *Repository) GetUserByID(ctx context.Context, userUUID uuid.UUID) (*UserRecord, error) {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return nil, errors.New("database repository unavailable")
	}

	query := `
		SELECT uuid, email, password, role, status, organization_id, "createdAt", "updatedAt"
		FROM users
		WHERE uuid = $1
		LIMIT 1;
	`
	var u UserRecord
	err := r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, query, userUUID).Scan(
			&u.UUID, &u.Email, &u.Password, &u.Role, &u.Status, &u.OrganizationID, &u.CreatedAt, &u.UpdatedAt,
		)
	})
	if err != nil {
		return nil, err
	}
	return &u, nil
}

// GetOrganizationByEmailDomain resolves an active organization ID matching an email domain (e.g. "acme.com").
func (r *Repository) GetOrganizationByEmailDomain(ctx context.Context, domain string) (*uuid.UUID, error) {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return nil, errors.New("database repository unavailable")
	}
	cleanDomain := internalauth.NormalizeDomainName(domain)
	if cleanDomain == "" {
		return nil, errors.New("invalid domain parameter")
	}

	query := `
		SELECT organization_id
		FROM users
		WHERE LOWER(SPLIT_PART(canonical_email, '@', 2)) = LOWER($1)
		  AND organization_id IS NOT NULL
		  AND status = 'active'
		LIMIT 1;
	`
	var orgID uuid.UUID
	err := r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, query, cleanDomain).Scan(&orgID)
	})
	if err != nil {
		return nil, err
	}
	return &orgID, nil
}

// CreateUser persists a new user with hashed password and canonical_email into the users table.
func (r *Repository) CreateUser(ctx context.Context, email, passwordHash, role string, orgID *uuid.UUID) (*UserRecord, error) {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return nil, errors.New("database repository unavailable")
	}

	canon := canonicalEmailForDB(email)
	query := `
		INSERT INTO users (uuid, email, canonical_email, password, role, status, organization_id, "createdAt", "updatedAt")
		VALUES ($1, $2, $3, $4, $5::users_role_enum, 'active', $6, now(), now())
		RETURNING uuid, email, password, role, status, organization_id, "createdAt", "updatedAt";
	`
	newID := uuid.New()
	var u UserRecord
	// Identity lookup: no tenant exists yet, so this runs as a system
	// worker. It still filters on an explicit identity predicate.
	err := r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, query, newID, email, canon, passwordHash, role, orgID).Scan(
			&u.UUID, &u.Email, &u.Password, &u.Role, &u.Status, &u.OrganizationID, &u.CreatedAt, &u.UpdatedAt,
		)
	})
	if err != nil {
		if isUniqueViolation(err) {
			return nil, fmt.Errorf("%w: %v", ErrDuplicateEmail, err)
		}
		return nil, err
	}
	return &u, nil
}

// AllocateSeatAndCreateUserTx atomically locks the workspace row, checks active seat
// capacity against seatCap, and inserts the user inside one transaction so concurrent
// SCIM/invite provisioning cannot race past licensed seat quotas.
func (r *Repository) AllocateSeatAndCreateUserTx(ctx context.Context, email, passwordHash, role string, orgID *uuid.UUID, seatCap int) (*UserRecord, error) {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return nil, errors.New("database repository unavailable")
	}
	if orgID == nil || *orgID == uuid.Nil {
		return r.CreateUser(ctx, email, passwordHash, role, orgID)
	}

	wsID := *orgID
	canon := canonicalEmailForDB(email)
	newID := uuid.New()
	var u UserRecord
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		var lockedWS uuid.UUID
		if lockErr := tx.QueryRow(ctx, `SELECT id FROM workspaces WHERE id = $1 FOR UPDATE;`, wsID).Scan(&lockedWS); lockErr != nil {
			return fmt.Errorf("failed locking workspace for user seat allocation: %w", lockErr)
		}
		if seatCap > 0 {
			var used int
			if cntErr := tx.QueryRow(ctx, `
				SELECT COUNT(*)::int
				FROM users
				WHERE organization_id = $1
				  AND status IN ('active', 'pending', 'awaiting_approval', 'pending_email');
			`, wsID).Scan(&used); cntErr != nil {
				return fmt.Errorf("failed counting workspace user seats: %w", cntErr)
			}
			if used+1 > seatCap {
				return fmt.Errorf("%w: %d of %d seats in use", ErrSeatQuotaExceeded, used, seatCap)
			}
		}
		return tx.QueryRow(ctx, `
			INSERT INTO users (uuid, email, canonical_email, password, role, status, organization_id, "createdAt", "updatedAt")
			VALUES ($1, $2, $3, $4, $5::users_role_enum, 'active', $6, now(), now())
			RETURNING uuid, email, password, role, status, organization_id, "createdAt", "updatedAt";
		`, newID, email, canon, passwordHash, role, orgID).Scan(
			&u.UUID, &u.Email, &u.Password, &u.Role, &u.Status, &u.OrganizationID, &u.CreatedAt, &u.UpdatedAt,
		)
	})
	if err != nil {
		if isUniqueViolation(err) {
			return nil, fmt.Errorf("%w: %v", ErrDuplicateEmail, err)
		}
		return nil, err
	}
	r.InvalidateWorkspaceCache(ctx, wsID, "seats", "teams", "checklist")
	return &u, nil
}

// CreateRefreshToken records an active refresh token in the auth table.
//
// Only the SHA-256 digest is stored. The plaintext exists only in the caller's
// memory, for the response that hands it to the client. Storing it verbatim
// meant a read-only database compromise yielded live 30-day bearer credentials
// (AUDIT_REMEDIATION.md F-12).
func (r *Repository) CreateRefreshToken(ctx context.Context, userUUID uuid.UUID, refreshToken string, expiry time.Time) error {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return nil
	}
	if strings.TrimSpace(refreshToken) == "" {
		return errors.New("refresh token must not be empty")
	}

	query := `
		INSERT INTO auth (uuid, "userUuid", "tokenHash", "expiryDate", used, "authProvider", "authDetails", "createdAt", "updatedAt")
		VALUES ($1, $2, $3, $4, false, 'credentials', jsonb_build_object('family_id', $5::text), now(), now());
	`
	_, err := r.execSystem(ctx, query, uuid.New(), userUUID, hashRefreshToken(refreshToken), expiry, uuid.New().String())
	return err
}

// GetRefreshToken retrieves a refresh token record by its digest.
//
// The returned record deliberately carries no token material: the only field
// callers need is who the token belongs to and whether it has been spent.
func (r *Repository) GetRefreshToken(ctx context.Context, refreshToken string) (*RefreshTokenRecord, error) {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return nil, errors.New("database repository unavailable")
	}
	if strings.TrimSpace(refreshToken) == "" {
		return nil, errors.New("refresh token is required")
	}

	query := `
		SELECT uuid, "expiryDate", used, "authProvider", "userUuid"
		FROM auth
		WHERE "tokenHash" = $1
		LIMIT 1;
	`
	var t RefreshTokenRecord
	// Identity lookup: no tenant exists yet, so this runs as a system
	// worker. It still filters on an explicit identity predicate.
	err := r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, query, hashRefreshToken(refreshToken)).Scan(
			&t.UUID, &t.ExpiryDate, &t.Used, &t.AuthProvider, &t.UserUUID,
		)
	})
	if err != nil {
		return nil, err
	}
	return &t, nil
}

// MarkRefreshTokenUsed invalidates a refresh token as part of one-time token rotation (Master Rule 5.1).
func (r *Repository) MarkRefreshTokenUsed(ctx context.Context, refreshToken string) error {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return nil
	}
	if strings.TrimSpace(refreshToken) == "" {
		return errors.New("refresh token must not be empty")
	}

	query := `
		UPDATE auth
		SET used = true, "updatedAt" = now()
		WHERE "tokenHash" = $1;
	`
	_, err := r.execSystem(ctx, query, hashRefreshToken(refreshToken))
	return err
}

// CountSeats returns the number of user seats currently consumed in a workspace.
//
// A seat is consumed by any account that is not deactivated or removed:
// active members plus everyone invited but not yet accepted. Accounts with no
// workspace are not counted against any quota.
func (r *Repository) CountSeats(ctx context.Context, workspaceID uuid.UUID) (int, error) {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return 0, errors.New("database repository unavailable")
	}
	if workspaceID == uuid.Nil {
		return 0, nil
	}

	cKey := wsCacheKey(workspaceID, "seats")
	if cached, ok := cache.GetJSON[int](ctx, r.cache, cKey); ok {
		return cached, nil
	}
	query := `
		SELECT COUNT(*)
		FROM users
		WHERE organization_id = $1
		  AND status IN ('active', 'pending', 'awaiting_approval', 'pending_email');
	`
	// Scoped to the workspace: users, tracked_repositories and cli_devices all
	// have RLS, and a bare pool call would return 0 under a runtime role.
	var count int
	err := r.client.ExecWithTenant(ctx, workspaceID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, query, workspaceID).Scan(&count)
	})
	if err == nil {
		cache.SetJSON(ctx, r.cache, cKey, count, 30*time.Second)
	}
	return count, err
}

// CountRepositories returns the number of active tracked repositories in a workspace.
func (r *Repository) CountRepositories(ctx context.Context, workspaceID uuid.UUID) (int, error) {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return 0, errors.New("database repository unavailable")
	}
	if workspaceID == uuid.Nil {
		return 0, nil
	}

	cKey := wsCacheKey(workspaceID, "repo_count")
	if cached, ok := cache.GetJSON[int](ctx, r.cache, cKey); ok {
		return cached, nil
	}
	query := `
		SELECT COUNT(*)
		FROM tracked_repositories
		WHERE workspace_id = $1 AND is_active = TRUE;
	`
	// Scoped to the workspace: users, tracked_repositories and cli_devices all
	// have RLS, and a bare pool call would return 0 under a runtime role.
	var count int
	err := r.client.ExecWithTenant(ctx, workspaceID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, query, workspaceID).Scan(&count)
	})
	if err == nil {
		cache.SetJSON(ctx, r.cache, cKey, count, 30*time.Second)
	}
	return count, err
}

// UpdateUserPassword updates the password hash for a user matched by canonical_email or email.
func (r *Repository) UpdateUserPassword(ctx context.Context, email, passwordHash string) error {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return nil
	}

	canon := canonicalEmailForDB(email)
	query := `
		UPDATE users
		SET password = $1, "updatedAt" = now()
		WHERE canonical_email = $2 OR LOWER(email) = LOWER($3)
		RETURNING uuid;
	`
	var updated []uuid.UUID
	err := r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		rows, qErr := tx.Query(ctx, query, passwordHash, canon, email)
		if qErr != nil {
			return qErr
		}
		defer rows.Close()
		for rows.Next() {
			var uid uuid.UUID
			if scanErr := rows.Scan(&uid); scanErr == nil {
				updated = append(updated, uid)
			}
		}
		return rows.Err()
	})
	if err == nil {
		for _, uid := range updated {
			r.InvalidateUserCache(ctx, uid, "identity")
		}
	}
	return err
}

// InvalidateAllUserRefreshTokens revokes all active refresh tokens for a user upon password reset.
func (r *Repository) InvalidateAllUserRefreshTokens(ctx context.Context, userUUID uuid.UUID) error {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return nil
	}

	query := `
		UPDATE auth
		SET used = true, "updatedAt" = now()
		WHERE "userUuid" = $1;
	`
	_, err := r.execSystem(ctx, query, userUUID)
	return err
}

// UpdateUserStatus changes a user's status (e.g. "active", "inactive", "removed", "pending_email") for lifecycle/SCIM management.
func (r *Repository) UpdateUserStatus(ctx context.Context, userUUID uuid.UUID, status string) error {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return nil
	}

	query := `
		UPDATE users
		SET status = $1, "updatedAt" = now()
		WHERE uuid = $2;
	`
	tag, err := r.execSystem(ctx, query, status, userUUID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		// Distinguish "no such user" from "updated", so a caller deprovisioning
		// someone can tell a real miss from a success. This previously returned
		// nil on zero rows, which made a failed suspension look successful.
		return fmt.Errorf("no user with uuid %s", userUUID)
	}
	r.InvalidateUserCache(ctx, userUUID, "identity")
	return nil
}

// TouchAccountActivity updates last_active_at for an account profile within a tenant boundary.
func (r *Repository) TouchAccountActivity(ctx context.Context, wsID uuid.UUID, email string) error {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return nil
	}
	query := `UPDATE account_profiles SET last_active_at = NOW() WHERE workspace_id = $1 AND email = $2;`
	return r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, query, wsID, email)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			// Profile may not exist yet in account_profiles, upsert it
			upsertQuery := `
				INSERT INTO account_profiles (id, workspace_id, email, display_name, role, last_active_at, created_at, updated_at)
				VALUES (gen_random_uuid(), $1, $2, $2, 'MEMBER', NOW(), NOW(), NOW())
				ON CONFLICT (workspace_id, email) DO UPDATE SET last_active_at = NOW(), updated_at = NOW();
			`
			_, err = tx.Exec(ctx, upsertQuery, wsID, email)
			return err
		}
		return nil
	})
}

// SaveRepositoryAssignment stores or replaces the explicit per-user repository restrictions for a workspace member.
func (r *Repository) SaveRepositoryAssignment(ctx context.Context, assignment *models.UserRepositoryAssignment) error {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return errors.New("database repository unavailable")
	}
	if assignment == nil {
		return errors.New("assignment cannot be nil")
	}

	if assignment.ID == uuid.Nil {
		assignment.ID = uuid.New()
	}

	query := `
		INSERT INTO user_repository_assignments (uuid, workspace_id, user_id, repository_ids, assigned_by, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, now(), now())
		ON CONFLICT (workspace_id, user_id) DO UPDATE SET
			repository_ids = EXCLUDED.repository_ids,
			assigned_by = EXCLUDED.assigned_by,
			updated_at = now();
	`
	_, err := r.execSystem(ctx, query, assignment.ID, assignment.WorkspaceID, assignment.UserID, assignment.RepositoryIDs, assignment.AssignedBy)
	return err
}

// GetRepositoryAssignment retrieves explicit per-user repository restrictions for a user in a workspace.
func (r *Repository) GetRepositoryAssignment(ctx context.Context, wsID, userID uuid.UUID) (*models.UserRepositoryAssignment, error) {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return nil, errors.New("database repository unavailable")
	}

	query := `
		SELECT uuid, workspace_id, user_id, repository_ids, COALESCE(assigned_by, ''), created_at, updated_at
		FROM user_repository_assignments
		WHERE workspace_id = $1 AND user_id = $2
		LIMIT 1;
	`
	var a models.UserRepositoryAssignment
	// Identity lookup: no tenant exists yet, so this runs as a system
	// worker. It still filters on an explicit identity predicate.
	err := r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, query, wsID, userID).Scan(
			&a.ID,
			&a.WorkspaceID,
			&a.UserID,
			&a.RepositoryIDs,
			&a.AssignedBy,
			&a.CreatedAt,
			&a.UpdatedAt,
		)
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	return &a, nil
}

// DeleteRepositoryAssignment removes explicit per-user repository restrictions, reverting the user to default open workspace scope.
func (r *Repository) DeleteRepositoryAssignment(ctx context.Context, wsID, userID uuid.UUID) error {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return errors.New("database repository unavailable")
	}

	query := `
		DELETE FROM user_repository_assignments
		WHERE workspace_id = $1 AND user_id = $2;
	`
	_, err := r.execSystem(ctx, query, wsID, userID)
	return err
}

// ═════════════════════════════════════════════════════════════════════════════
// RLS CONTEXT
//
// Queries here used to go straight to client.Pool. Under a non-superuser
// runtime role a bare pool call silently matches zero rows against any
// RLS-protected table, so the trap for anyone adding a method is: it compiles,
// the unit tests pass, and the write quietly disappears.
//
// Every Exec and Query call now declares its context:
//
//   execTenant / queryTenant - the caller has a workspace; RLS scopes to it.
//   execSystem / querySystem - identity resolution that happens BEFORE a tenant
//     is known (login by email, refresh tokens, CLI keys by hash, device
//     codes). These are system-elevated by necessity, and each still filters on
//     an explicit identity predicate, so elevation does not widen the result.
//
// All 29 call sites are converted: 7 tenant-scoped, 13 system-elevated, plus the
// Exec/Query helpers above. `r.client.Pool` no longer appears as a CALL anywhere
// in this file, only in the nil guards, so a new method cannot copy the bypass by
// accident.
//
// The trap when converting these: a pgx.Row cannot outlive its transaction, so a
// row returned from the closure and scanned afterwards fails with "conn busy".
// Scan inside the transaction, which is why every site above does.

// execSystem runs a write with the system-worker RLS context set.
func (r *Repository) execSystem(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	var tag pgconn.CommandTag
	err := r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		var e error
		tag, e = tx.Exec(ctx, sql, args...)
		return e
	})
	return tag, err
}

// querySystemRow runs a single-row query with the system-worker RLS context
// set and hands the row to scan inside the transaction.
//
// It exists so a guarded `UPDATE ... RETURNING` can be read in the same
// statement, and therefore the same snapshot, as the write that produced it.
// The alternative -- exec then read -- re-reads outside the transaction and
// can observe another caller's claim.
func (r *Repository) querySystemRow(ctx context.Context, sql string, scan func(pgx.Row) error, args ...any) error {
	return r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		return scan(tx.QueryRow(ctx, sql, args...))
	})
}

// execTenant runs a write scoped to one workspace.
func (r *Repository) execTenant(ctx context.Context, wsID uuid.UUID, sql string, args ...any) (pgconn.CommandTag, error) {
	var tag pgconn.CommandTag
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		var e error
		tag, e = tx.Exec(ctx, sql, args...)
		return e
	})
	return tag, err
}

// querySystem iterates rows inside a system-worker transaction. The rows are
// consumed before commit: a pgx.Rows returned from the closure and iterated
// afterwards fails with "conn busy".
func (r *Repository) querySystem(ctx context.Context, sql string, args []any, fn func(pgx.Rows) error) error {
	return r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, sql, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		return fn(rows)
	})
}

// queryTenant is querySystem scoped to one workspace.
func (r *Repository) queryTenant(ctx context.Context, wsID uuid.UUID, sql string, args []any, fn func(pgx.Rows) error) error {
	return r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, sql, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		return fn(rows)
	})
}

// GetUserEmailPreferences returns the list of unsubscribed email categories for a user.
func (r *Repository) GetUserEmailPreferences(ctx context.Context, userID uuid.UUID) ([]string, error) {
	if r == nil || r.client == nil || r.client.Pool == nil || userID == uuid.Nil {
		return []string{}, nil
	}
	var raw []byte
	err := r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT COALESCE(email_unsubscribed_categories, '[]'::jsonb)
			FROM users WHERE uuid = $1;
		`, userID).Scan(&raw)
	})
	if err != nil {
		return []string{}, err
	}
	var out []string
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &out)
	}
	if out == nil {
		out = []string{}
	}
	return out, nil
}

// SetUserEmailPreferences replaces the user's unsubscribed email categories cleanly.
func (r *Repository) SetUserEmailPreferences(ctx context.Context, userID uuid.UUID, unsubscribedCategories []string) error {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return errors.New("database repository unavailable")
	}
	if userID == uuid.Nil {
		return errors.New("user ID is required")
	}
	normalized := make([]string, 0, len(unsubscribedCategories))
	seen := make(map[string]bool)
	for _, c := range unsubscribedCategories {
		clean := strings.ToLower(strings.TrimSpace(c))
		if clean == "" || seen[clean] {
			continue
		}
		seen[clean] = true
		normalized = append(normalized, clean)
	}
	encoded, _ := json.Marshal(normalized)
	_, err := r.execSystem(ctx, `
		UPDATE users
		SET email_unsubscribed_categories = $2::jsonb,
		    marketing_opt_in = NOT ($2::jsonb ? 'marketing'),
		    marketing_opt_in_at = CASE
		        WHEN ($2::jsonb ? 'marketing') THEN NULL
		        ELSE COALESCE(marketing_opt_in_at, NOW())
		    END,
		    "updatedAt" = NOW()
		WHERE uuid = $1;
	`, userID, string(encoded))
	return err
}

// UnsubscribeEmailCategory appends category to email_unsubscribed_categories idempotently for email.
func (r *Repository) UnsubscribeEmailCategory(ctx context.Context, email, category string) error {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return errors.New("database repository unavailable")
	}
	cleanEmail := strings.ToLower(strings.TrimSpace(email))
	cleanCat := strings.ToLower(strings.TrimSpace(category))
	if cleanEmail == "" || cleanCat == "" {
		return errors.New("email and category are required")
	}
	_, err := r.execSystem(ctx, `
		UPDATE users
		SET email_unsubscribed_categories = CASE
				WHEN COALESCE(email_unsubscribed_categories, '[]'::jsonb) ? $2 THEN COALESCE(email_unsubscribed_categories, '[]'::jsonb)
				ELSE COALESCE(email_unsubscribed_categories, '[]'::jsonb) || to_jsonb($2::text)
			END,
			"updatedAt" = NOW()
		WHERE LOWER(email) = LOWER($1);
	`, cleanEmail, cleanCat)
	return err
}

// IsEmailCategoryUnsubscribed checks whether recipient has opted out of category or 'all'.
func (r *Repository) IsEmailCategoryUnsubscribed(ctx context.Context, email, category string) (bool, error) {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return false, nil
	}
	cleanEmail := strings.ToLower(strings.TrimSpace(email))
	cleanCat := strings.ToLower(strings.TrimSpace(category))
	if cleanEmail == "" || cleanCat == "" {
		return false, nil
	}
	var optedOut bool
	err := r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT COALESCE(bool_or(
				COALESCE(email_unsubscribed_categories, '[]'::jsonb) ? $2
				OR COALESCE(email_unsubscribed_categories, '[]'::jsonb) ? 'all'
			), false)
			FROM users
			WHERE LOWER(email) = LOWER($1);
		`, cleanEmail, cleanCat).Scan(&optedOut)
	})
	if err != nil {
		if strings.Contains(err.Error(), "email_unsubscribed_categories") {
			// Migration not yet applied on older unit test DB; do not crash mail delivery.
			return false, nil
		}
		return false, err
	}
	return optedOut, nil
}

// UserMFAState holds a user's TOTP configuration and SHA-256 backup recovery digests.
type UserMFAState struct {
	Enabled          bool       `json:"enabled"`
	Secret           string     `json:"-"`
	BackupCodeHashes []string   `json:"-"`
	EnrolledAt       *time.Time `json:"enrolledAt,omitempty"`
}

func deriveUserMFAKey(userID uuid.UUID) ([]byte, error) {
	masterKey, err := resolveMasterIntegrationKey(true)
	if err != nil {
		return nil, err
	}
	mac := hmac.New(sha256.New, masterKey[:])
	mac.Write([]byte("scandrix_mfa_kdf_v1:" + userID.String()))
	return mac.Sum(nil), nil
}

func encryptMFASecretForUser(userID uuid.UUID, plainSecret string) (string, error) {
	key, err := deriveUserMFAKey(userID)
	if err != nil {
		return "", err
	}
	return crypto.EncryptStringAESGCM(key, plainSecret)
}

func decryptMFASecretForUser(userID uuid.UUID, cipherText string) (string, error) {
	if strings.TrimSpace(cipherText) == "" {
		return "", nil
	}
	key, err := deriveUserMFAKey(userID)
	if err != nil {
		return "", err
	}
	return crypto.DecryptStringAESGCM(key, cipherText)
}

// GetUserMFAState retrieves a user's TOTP secret (decrypted in memory only) and backup hashes.
func (r *Repository) GetUserMFAState(ctx context.Context, userID uuid.UUID) (*UserMFAState, error) {
	if r == nil || r.client == nil || userID == uuid.Nil {
		return nil, errors.New("invalid repository or user id")
	}
	var enabled bool
	var encSecret string
	var backupJSON []byte
	var enrolledAt *time.Time

	err := r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT COALESCE(mfa_enabled, false),
			       COALESCE(mfa_secret, ''),
			       COALESCE(mfa_backup_codes, '[]'::jsonb),
			       mfa_enrolled_at
			FROM users
			WHERE uuid = $1;
		`, userID).Scan(&enabled, &encSecret, &backupJSON, &enrolledAt)
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return &UserMFAState{}, nil
		}
		return nil, err
	}

	var secret string
	if encSecret != "" {
		dec, decErr := decryptMFASecretForUser(userID, encSecret)
		if decErr != nil {
			return nil, fmt.Errorf("failed decrypting user MFA secret: %w", decErr)
		}
		secret = dec
	}

	var hashes []string
	if len(backupJSON) > 0 {
		_ = json.Unmarshal(backupJSON, &hashes)
	}
	return &UserMFAState{
		Enabled:          enabled,
		Secret:           secret,
		BackupCodeHashes: hashes,
		EnrolledAt:       enrolledAt,
	}, nil
}

// SetPendingMFASetup persists an AES-256-GCM encrypted pending TOTP secret and hashed backup codes
// before verification promotes mfa_enabled to true.
func (r *Repository) SetPendingMFASetup(ctx context.Context, userID uuid.UUID, plainSecret string, backupHashes []string) error {
	if r == nil || r.client == nil || userID == uuid.Nil {
		return errors.New("invalid repository or user id")
	}
	encSecret, err := encryptMFASecretForUser(userID, plainSecret)
	if err != nil {
		return fmt.Errorf("failed encrypting MFA secret: %w", err)
	}
	if backupHashes == nil {
		backupHashes = []string{}
	}
	raw, err := json.Marshal(backupHashes)
	if err != nil {
		return err
	}
	return r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			UPDATE users
			SET mfa_secret = $2,
			    mfa_backup_codes = $3::jsonb,
			    mfa_enabled = false,
			    mfa_enrolled_at = NULL,
			    "updatedAt" = NOW()
			WHERE uuid = $1;
		`, userID, encSecret, string(raw))
		return err
	})
}

// EnableUserMFA marks TOTP MFA active after a valid verification code check.
func (r *Repository) EnableUserMFA(ctx context.Context, userID uuid.UUID) error {
	if r == nil || r.client == nil || userID == uuid.Nil {
		return errors.New("invalid repository or user id")
	}
	return r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
			UPDATE users
			SET mfa_enabled = true,
			    mfa_enrolled_at = COALESCE(mfa_enrolled_at, NOW()),
			    "updatedAt" = NOW()
			WHERE uuid = $1 AND COALESCE(mfa_secret, '') <> '';
		`, userID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return errors.New("MFA setup has not been initialized")
		}
		return nil
	})
}

// UpdateMFABackupCodes persists the remaining single-use backup code SHA-256 digests.
func (r *Repository) UpdateMFABackupCodes(ctx context.Context, userID uuid.UUID, hashes []string) error {
	if r == nil || r.client == nil || userID == uuid.Nil {
		return errors.New("invalid repository or user id")
	}
	if hashes == nil {
		hashes = []string{}
	}
	raw, err := json.Marshal(hashes)
	if err != nil {
		return err
	}
	return r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			UPDATE users
			SET mfa_backup_codes = $2::jsonb,
			    "updatedAt" = NOW()
			WHERE uuid = $1;
		`, userID, string(raw))
		return err
	})
}

// DisableUserMFA wipes the user's TOTP secret, backup codes, and activation flag.
func (r *Repository) DisableUserMFA(ctx context.Context, userID uuid.UUID) error {
	if r == nil || r.client == nil || userID == uuid.Nil {
		return errors.New("invalid repository or user id")
	}
	return r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			UPDATE users
			SET mfa_enabled = false,
			    mfa_secret = NULL,
			    mfa_backup_codes = '[]'::jsonb,
			    mfa_enrolled_at = NULL,
			    "updatedAt" = NOW()
			WHERE uuid = $1;
		`, userID)
		return err
	})
}

// VerifyAndConsumeMFABackupCode atomically locks the user row, validates a single-use
// backup recovery code against mfa_backup_codes, removes the matched digest, and commits
// inside one transaction so concurrent replays of the same code cannot both succeed.
func (r *Repository) VerifyAndConsumeMFABackupCode(ctx context.Context, userID uuid.UUID, rawCode string) (bool, error) {
	if r == nil || r.client == nil || r.client.Pool == nil || userID == uuid.Nil {
		return false, errors.New("invalid repository or user id")
	}
	if strings.TrimSpace(rawCode) == "" {
		return false, nil
	}
	matched := false
	err := r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		var enabled bool
		var rawCodes []byte
		if err := tx.QueryRow(ctx, `
			SELECT COALESCE(mfa_enabled, false), COALESCE(mfa_backup_codes, '[]'::jsonb)
			FROM users
			WHERE uuid = $1
			FOR UPDATE;
		`, userID).Scan(&enabled, &rawCodes); err != nil {
			return err
		}
		if !enabled {
			return nil
		}
		var stored []string
		if len(rawCodes) > 0 {
			_ = json.Unmarshal(rawCodes, &stored)
		}
		remaining, ok := internalauth.VerifyAndConsumeBackupCode(rawCode, stored)
		if !ok {
			return nil
		}
		if remaining == nil {
			remaining = []string{}
		}
		encoded, err := json.Marshal(remaining)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			UPDATE users
			SET mfa_backup_codes = $2::jsonb,
			    "updatedAt" = NOW()
			WHERE uuid = $1;
		`, userID, string(encoded)); err != nil {
			return err
		}
		matched = true
		return nil
	})
	if err != nil {
		return false, err
	}
	return matched, nil
}
