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
	"github.com/scandrix/backend/pkg/models"
)

var (
	ErrIDEOAuthCodeInvalid = errors.New("authorization code is invalid, expired, or already used")
	ErrIDEReviewNotFound   = errors.New("IDE review not found")
	ErrIDEFindingNotFound  = errors.New("IDE finding not found")
)

// IDEOAuthCodeRecord stores a short-lived PKCE authorization code bound to a workspace user.
type IDEOAuthCodeRecord struct {
	CodeHash      string
	UserID        uuid.UUID
	WorkspaceID   uuid.UUID
	UserEmail     string
	UserRole      string
	CodeChallenge string
	RedirectURI   string
	ExpiresAt     time.Time
}

// IDEReviewRecord represents one local IDE diff review execution.
type IDEReviewRecord struct {
	ID            uuid.UUID
	WorkspaceID   uuid.UUID
	UserID        uuid.UUID
	UserEmail     string
	RepoRemote    string
	Branch        string
	BaseRef       string
	BaseSHA       string
	HeadSHA       string
	Scope         string
	State         string
	FilesCount    int
	FindingsCount int
	NitpicksCount int
	ErrorMessage  string
	CreatedAt     time.Time
	CompletedAt   *time.Time
}

// IDEFindingRecord represents one finding or nitpick generated for an IDE review.
type IDEFindingRecord struct {
	ID            uuid.UUID
	ReviewID      uuid.UUID
	WorkspaceID   uuid.UUID
	FilePath      string
	StartLine     int
	EndLine       int
	Severity      string
	Category      string
	IsNitpick     bool
	Title         string
	BodyMarkdown  string
	FixPrompt     string
	SuggestedDiff string
	BeforeHash    string
	BeforeText    string
	AfterText     string
	Status        string
	CreatedAt     time.Time
}

// HashIDEAuthCode computes the SHA-256 hex digest of a raw PKCE authorization code.
func HashIDEAuthCode(rawCode string) string {
	sum := sha256.Sum256([]byte(rawCode))
	return hex.EncodeToString(sum[:])
}

// CreateIDEOAuthCode stores a hashed PKCE authorization code inside the caller's tenant RLS scope.
func (r *Repository) CreateIDEOAuthCode(ctx context.Context, rec IDEOAuthCodeRecord) error {
	if r == nil || r.client == nil {
		return errors.New("database client unavailable")
	}
	if rec.CodeHash == "" || rec.WorkspaceID == uuid.Nil || rec.UserID == uuid.Nil {
		return errors.New("invalid IDE OAuth code record")
	}
	return r.client.ExecWithTenant(ctx, rec.WorkspaceID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO ide_oauth_codes (
				code_hash, user_id, workspace_id, user_email, user_role, code_challenge, redirect_uri, expires_at
			) VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		`, rec.CodeHash, rec.UserID, rec.WorkspaceID, rec.UserEmail, rec.UserRole, rec.CodeChallenge, rec.RedirectURI, rec.ExpiresAt)
		return err
	})
}

// ConsumeIDEOAuthCode atomically consumes a valid, unexpired PKCE authorization code.
// Runs under system context because the IDE client does not yet hold a workspace JWT during exchange.
func (r *Repository) ConsumeIDEOAuthCode(ctx context.Context, rawCode string) (*IDEOAuthCodeRecord, error) {
	if r == nil || r.client == nil {
		return nil, errors.New("database client unavailable")
	}
	codeHash := HashIDEAuthCode(rawCode)
	var out IDEOAuthCodeRecord
	err := r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			UPDATE ide_oauth_codes
			SET consumed_at = now()
			WHERE code_hash = $1
			  AND consumed_at IS NULL
			  AND expires_at > clock_timestamp()
			RETURNING code_hash, user_id, workspace_id, user_email, user_role, code_challenge, redirect_uri, expires_at
		`, codeHash).Scan(
			&out.CodeHash, &out.UserID, &out.WorkspaceID, &out.UserEmail,
			&out.UserRole, &out.CodeChallenge, &out.RedirectURI, &out.ExpiresAt,
		)
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrIDEOAuthCodeInvalid
		}
		return nil, err
	}
	return &out, nil
}

// CreateIDEReviewWithOutboxTx atomically creates the ide_reviews row and outbox_events job in one tenant transaction.
func (r *Repository) CreateIDEReviewWithOutboxTx(ctx context.Context, rev IDEReviewRecord, outbox *models.OutboxRecord) error {
	if r == nil || r.client == nil {
		return errors.New("database client unavailable")
	}
	if rev.ID == uuid.Nil || rev.WorkspaceID == uuid.Nil || rev.UserID == uuid.Nil {
		return errors.New("invalid IDE review record")
	}
	if rev.CreatedAt.IsZero() {
		rev.CreatedAt = time.Now().UTC()
	}
	return r.client.ExecWithTenant(ctx, rev.WorkspaceID, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			INSERT INTO ide_reviews (
				id, workspace_id, user_id, user_email, repo_remote, branch, base_ref, base_sha, head_sha,
				scope, state, files_count, findings_count, nitpicks_count, error_message, created_at
			) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, 0, 0, '', $13)
		`, rev.ID, rev.WorkspaceID, rev.UserID, rev.UserEmail, rev.RepoRemote, rev.Branch, rev.BaseRef, rev.BaseSHA, rev.HeadSHA, rev.Scope, rev.State, rev.FilesCount, rev.CreatedAt); err != nil {
			return fmt.Errorf("failed inserting ide_reviews: %w", err)
		}
		if outbox != nil {
			if outbox.ID == uuid.Nil {
				outbox.ID = rev.ID
			}
			if outbox.CreatedAt.IsZero() {
				outbox.CreatedAt = rev.CreatedAt
			}
			if _, err := tx.Exec(ctx, `
				INSERT INTO outbox_events (id, workspace_id, event_type, payload, status, retry_count, created_at)
				VALUES ($1, $2, $3, $4, $5, 0, $6)
				ON CONFLICT (id) DO NOTHING
			`, outbox.ID, rev.WorkspaceID, outbox.EventType, outbox.Payload, models.OutboxPending, outbox.CreatedAt); err != nil {
				return fmt.Errorf("failed inserting ide outbox event: %w", err)
			}
		}
		return nil
	})
}

// VerifyIDEReviewOwnership checks whether reviewID belongs to (workspaceID, userID).
func (r *Repository) VerifyIDEReviewOwnership(ctx context.Context, workspaceID, userID, reviewID uuid.UUID) (bool, error) {
	if r == nil || r.client == nil {
		return false, errors.New("database client unavailable")
	}
	var exists bool
	err := r.client.ExecWithTenant(ctx, workspaceID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT EXISTS(
				SELECT 1 FROM ide_reviews WHERE id = $1 AND workspace_id = $2 AND user_id = $3
			)
		`, reviewID, workspaceID, userID).Scan(&exists)
	})
	return exists, err
}

// GetIDEReview fetches a tenant-scoped IDE review record.
func (r *Repository) GetIDEReview(ctx context.Context, workspaceID, reviewID uuid.UUID) (*IDEReviewRecord, error) {
	if r == nil || r.client == nil {
		return nil, errors.New("database client unavailable")
	}
	var out IDEReviewRecord
	err := r.client.ExecWithTenant(ctx, workspaceID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT id, workspace_id, user_id, user_email, repo_remote, branch, base_ref, base_sha, head_sha,
			       scope, state, files_count, findings_count, nitpicks_count, error_message, created_at, completed_at
			FROM ide_reviews
			WHERE id = $1 AND workspace_id = $2
		`, reviewID, workspaceID).Scan(
			&out.ID, &out.WorkspaceID, &out.UserID, &out.UserEmail, &out.RepoRemote,
			&out.Branch, &out.BaseRef, &out.BaseSHA, &out.HeadSHA, &out.Scope, &out.State,
			&out.FilesCount, &out.FindingsCount, &out.NitpicksCount, &out.ErrorMessage, &out.CreatedAt, &out.CompletedAt,
		)
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrIDEReviewNotFound
		}
		return nil, err
	}
	return &out, nil
}

// UpdateIDEReviewState updates the lifecycle state and counts for an IDE review.
func (r *Repository) UpdateIDEReviewState(ctx context.Context, workspaceID, reviewID uuid.UUID, state string, findingsCount, nitpicksCount int, errMsg string) error {
	if r == nil || r.client == nil {
		return nil
	}
	return r.client.ExecWithTenant(ctx, workspaceID, func(tx pgx.Tx) error {
		var completedAt *time.Time
		if state == "COMPLETED" || state == "PARTIAL" || state == "FAILED" || state == "CANCELLED" {
			now := time.Now().UTC()
			completedAt = &now
		}
		_, err := tx.Exec(ctx, `
			UPDATE ide_reviews
			SET state = $3,
			    findings_count = $4,
			    nitpicks_count = $5,
			    error_message = $6,
			    completed_at = COALESCE($7, completed_at)
			WHERE id = $1 AND workspace_id = $2 AND state <> 'CANCELLED'
		`, reviewID, workspaceID, state, findingsCount, nitpicksCount, errMsg, completedAt)
		return err
	})
}

// MarkIDEReviewCancelled transitions an active review owned by the caller to CANCELLED.
func (r *Repository) MarkIDEReviewCancelled(ctx context.Context, workspaceID, userID, reviewID uuid.UUID) (bool, error) {
	if r == nil || r.client == nil {
		return false, errors.New("database client unavailable")
	}
	var updated bool
	err := r.client.ExecWithTenant(ctx, workspaceID, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
			UPDATE ide_reviews
			SET state = 'CANCELLED', completed_at = COALESCE(completed_at, now())
			WHERE id = $1 AND workspace_id = $2 AND user_id = $3 AND state IN ('QUEUED', 'PROCESSING')
		`, reviewID, workspaceID, userID)
		if err != nil {
			return err
		}
		updated = tag.RowsAffected() > 0
		return nil
	})
	return updated, err
}

// InsertIDEFindings persists a batch of IDE review findings inside the tenant transaction.
func (r *Repository) InsertIDEFindings(ctx context.Context, workspaceID uuid.UUID, findings []IDEFindingRecord) error {
	if r == nil || r.client == nil || len(findings) == 0 {
		return nil
	}
	return r.client.ExecWithTenant(ctx, workspaceID, func(tx pgx.Tx) error {
		for _, f := range findings {
			id := f.ID
			if id == uuid.Nil {
				id = uuid.New()
			}
			status := f.Status
			if status == "" {
				status = "OPEN"
			}
			if _, err := tx.Exec(ctx, `
				INSERT INTO ide_findings (
					id, review_id, workspace_id, file_path, start_line, end_line, severity, category,
					is_nitpick, title, body_markdown, fix_prompt, suggested_diff, before_hash,
					before_text, after_text, status
				) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17)
				ON CONFLICT (id) DO NOTHING
			`, id, f.ReviewID, workspaceID, f.FilePath, f.StartLine, f.EndLine, f.Severity, f.Category,
				f.IsNitpick, f.Title, f.BodyMarkdown, f.FixPrompt, f.SuggestedDiff, f.BeforeHash,
				f.BeforeText, f.AfterText, status); err != nil {
				return fmt.Errorf("failed inserting ide_finding: %w", err)
			}
		}
		return nil
	})
}

// RecordIDEFindingFeedback stores categorized developer feedback for an IDE finding inside the tenant boundary.
func (r *Repository) RecordIDEFindingFeedback(ctx context.Context, workspaceID, userID, findingID uuid.UUID, reason, comment string) (uuid.UUID, error) {
	if r == nil || r.client == nil {
		return uuid.Nil, errors.New("database client unavailable")
	}
	feedbackID := uuid.New()
	err := r.client.ExecWithTenant(ctx, workspaceID, func(tx pgx.Tx) error {
		var exists bool
		if err := tx.QueryRow(ctx, `
			SELECT EXISTS(
				SELECT 1
				FROM ide_findings f
				JOIN ide_reviews r ON r.id = f.review_id
				WHERE f.id = $1 AND f.workspace_id = $2 AND r.workspace_id = $2 AND r.user_id = $3
			)
		`, findingID, workspaceID, userID).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			return ErrIDEFindingNotFound
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO ide_finding_feedback (id, workspace_id, finding_id, user_id, reason, comment)
			VALUES ($1, $2, $3, $4, $5, $6)
		`, feedbackID, workspaceID, findingID, userID, reason, comment); err != nil {
			return err
		}
		if reason == "incorrect" {
			_, _ = tx.Exec(ctx, `UPDATE ide_findings SET status = 'DISMISSED' WHERE id = $1 AND workspace_id = $2`, findingID, workspaceID)
		}
		return nil
	})
	if err != nil {
		return uuid.Nil, err
	}
	return feedbackID, nil
}

// UserWorkspaceOption describes one active workspace that an authenticated user may authorize for IDE access.
type UserWorkspaceOption struct {
	ID   uuid.UUID `json:"id"`
	Name string    `json:"name"`
	Role string    `json:"role"`
}

// ListUserWorkspaces returns every active workspace the caller belongs to via primary org, team membership, or account profile.
func (r *Repository) ListUserWorkspaces(ctx context.Context, userID uuid.UUID, email string) ([]UserWorkspaceOption, error) {
	if r == nil || r.client == nil {
		return nil, errors.New("database client unavailable")
	}
	if userID == uuid.Nil && strings.TrimSpace(email) == "" {
		return nil, errors.New("caller identity required")
	}
	var out []UserWorkspaceOption
	err := r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT DISTINCT ON (w.id) w.id, w.name, role_src.role
			FROM (
				SELECT u.organization_id AS ws_id, COALESCE(NULLIF(u.role, ''), 'MEMBER') AS role, 1 AS prio
				FROM users u
				WHERE u.uuid = $1 AND u.organization_id IS NOT NULL AND u.status = 'active'
				UNION ALL
				SELECT t.workspace_id AS ws_id, COALESCE(NULLIF(tm.role, ''), 'MEMBER') AS role, 2 AS prio
				FROM team_members tm
				JOIN teams t ON t.id = tm.team_id
				WHERE (tm.user_id = $1 OR ($2 <> '' AND LOWER(tm.email) = LOWER($2)))
				UNION ALL
				SELECT ap.workspace_id AS ws_id, COALESCE(NULLIF(ap.role, ''), 'MEMBER') AS role, 3 AS prio
				FROM account_profiles ap
				WHERE (ap.id = $1 OR ($2 <> '' AND LOWER(ap.email) = LOWER($2)))
			) role_src
			JOIN workspaces w ON w.id = role_src.ws_id AND w.status = 'ACTIVE'
			ORDER BY w.id, role_src.prio ASC
		`, userID, strings.TrimSpace(email))
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var opt UserWorkspaceOption
			if scanErr := rows.Scan(&opt.ID, &opt.Name, &opt.Role); scanErr != nil {
				return scanErr
			}
			out = append(out, opt)
		}
		return rows.Err()
	})
	return out, err
}
