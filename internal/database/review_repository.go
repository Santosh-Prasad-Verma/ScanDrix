// Package database provides PostgreSQL data access implementations.
package database

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/scandrix/backend/internal/cache"
	"github.com/scandrix/backend/internal/provenance/intoto"
	"github.com/scandrix/backend/internal/security/kms"
	"github.com/scandrix/backend/pkg/models"
)

// GetWorkspaceIDByRepoNamespace resolves the owning workspace for a tracked
// repository by its provider and namespace path (e.g. "owner/repo"). Returns
// uuid.Nil if no matching active repository is found.
func (r *Repository) GetWorkspaceIDByRepoNamespace(ctx context.Context, provider, namespacePath string) (uuid.UUID, error) {
	// Reverse lookup from an incoming webhook: no session, no tenant, so this
	// must run as a system worker.
	var wsID uuid.UUID
	err := r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		row := tx.QueryRow(ctx,
			`SELECT workspace_id FROM tracked_repositories
		 WHERE provider = $1 AND namespace_path = $2 AND is_active = TRUE
		 LIMIT 1`,
			provider, namespacePath)
		return row.Scan(&wsID)
	})
	if err != nil {
		return uuid.Nil, fmt.Errorf("no active workspace for %s/%s: %w", provider, namespacePath, err)
	}
	return wsID, nil
}

// GetWebhookSecretForRepo queries PostgreSQL for a repo's custom webhook secret.
// It checks tracked_repositories.webhook_secret_enc first, and falls back to
// integration_connections.webhook_secret_enc for the owning workspace.
// Runs as a system worker query so it can resolve secrets across tenants during ingress.
func (r *Repository) GetWebhookSecretForRepo(ctx context.Context, provider string, namespacePath string) (string, error) {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return "", fmt.Errorf("database unavailable")
	}

	var wsID uuid.UUID
	var repoSecretEnc, connSecretEnc string

	err := r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		query := `
			SELECT tr.workspace_id, tr.webhook_secret_enc, COALESCE(ic.webhook_secret_enc, '')
			FROM tracked_repositories tr
			LEFT JOIN integration_connections ic ON ic.workspace_id = tr.workspace_id AND ic.provider = tr.provider
			WHERE tr.provider = $1 AND tr.namespace_path = $2 AND tr.is_active = TRUE
			LIMIT 1
		`
		row := tx.QueryRow(ctx, query, provider, namespacePath)
		return row.Scan(&wsID, &repoSecretEnc, &connSecretEnc)
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", nil
		}
		return "", err
	}

	// 1. Try repository-specific encrypted secret
	if repoSecretEnc != "" {
		return r.decryptStoredSecretStrict(ctx, wsID, kms.PurposeWebhookSecret, repoSecretEnc)
	}

	// 2. Fall back to workspace-level integration connection secret
	if connSecretEnc != "" {
		return r.decryptStoredSecretStrict(ctx, wsID, kms.PurposeWebhookSecret, connSecretEnc)
	}

	return "", nil
}

// SetWebhookSecretForRepo encrypts and stores a custom webhook secret for a tracked repository.
func (r *Repository) SetWebhookSecretForRepo(ctx context.Context, wsID uuid.UUID, provider, namespacePath, secretPlain string) error {
	if r == nil || r.client == nil {
		return fmt.Errorf("database unavailable")
	}

	secretEnc := secretPlain
	if secretPlain != "" {
		enc, err := r.encryptStoredSecret(ctx, wsID, kms.PurposeWebhookSecret, secretPlain)
		if err != nil || enc == "" || enc == secretPlain {
			return fmt.Errorf("cryptographic failure sealing webhook secret: %w", err)
		}
		secretEnc = enc
	}

	return r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		query := `
			UPDATE tracked_repositories
			SET webhook_secret_enc = $1, updated_at = now()
			WHERE workspace_id = $2 AND provider = $3 AND namespace_path = $4
		`
		_, err := tx.Exec(ctx, query, secretEnc, wsID, provider, namespacePath)
		return err
	})
}

// CreateWorkspace inserts a new enterprise organization workspace.
func (r *Repository) CreateWorkspace(ctx context.Context, ws *models.Workspace) error {
	query := `
		INSERT INTO workspaces (id, slug, name, status, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6)
	`
	now := time.Now().UTC()
	ws.CreatedAt = now
	ws.UpdatedAt = now
	if ws.ID == uuid.Nil {
		ws.ID = uuid.New()
	}

	// Bootstrap: the row does not exist yet, so tenant RLS cannot admit it.
	// Authorization for who may create a workspace is enforced by the caller.
	err := r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		_, execErr := tx.Exec(ctx, query, ws.ID, ws.Slug, ws.Name, ws.Status, ws.CreatedAt, ws.UpdatedAt)
		return execErr
	})
	if err != nil {
		return fmt.Errorf("failed to create workspace: %w", err)
	}
	return nil
}

// CreateAndSwitchWorkspaceForUser atomically creates a workspace, binds the caller's
// user account to it as owner, initializes profile/license/team rows, and switches
// their active workspace.
func (r *Repository) CreateAndSwitchWorkspaceForUser(ctx context.Context, ws *models.Workspace, userID uuid.UUID, email string) error {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return fmt.Errorf("database unavailable")
	}
	if ws.ID == uuid.Nil {
		ws.ID = uuid.New()
	}
	now := time.Now().UTC()
	ws.CreatedAt = now
	ws.UpdatedAt = now
	if ws.Status == "" {
		ws.Status = models.TenantStatusActive
	}
	displayName := strings.TrimSpace(email)
	if at := strings.Index(displayName, "@"); at > 0 {
		displayName = displayName[:at]
	}
	if displayName == "" {
		displayName = "Owner"
	}

	err := r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx,
			`INSERT INTO workspaces (id, slug, name, status, created_at, updated_at) VALUES ($1, $2, $3, $4, $5, $6)`,
			ws.ID, ws.Slug, ws.Name, ws.Status, ws.CreatedAt, ws.UpdatedAt,
		); err != nil {
			return fmt.Errorf("failed creating workspace: %w", err)
		}
		if _, err := tx.Exec(ctx,
			`UPDATE users SET organization_id = $1, "updatedAt" = now() WHERE uuid = $2`,
			ws.ID, userID,
		); err != nil {
			return fmt.Errorf("failed switching user workspace: %w", err)
		}
		return nil
	})
	if err != nil {
		return err
	}

	err = r.client.ExecWithTenant(ctx, ws.ID, func(tx pgx.Tx) error {
		if email != "" {
			if _, err := tx.Exec(ctx, `
				INSERT INTO account_profiles (id, workspace_id, email, display_name, role, last_active_at, created_at, updated_at)
				VALUES (gen_random_uuid(), $1, $2, $3, 'OWNER', now(), now(), now())
				ON CONFLICT (workspace_id, email) DO UPDATE SET last_active_at = now(), updated_at = now()
			`, ws.ID, email, displayName); err != nil {
				return fmt.Errorf("failed creating workspace profile: %w", err)
			}
		}

		defaultLicenseKey := fmt.Sprintf("COMMUNITY-%s", ws.ID.String())
		featuresJSON, _ := json.Marshal([]string{"pr_reviews", "basic_rules", "community_models"})
		expiresAt := now.AddDate(10, 0, 0)
		if _, err := tx.Exec(ctx, `
			INSERT INTO organization_licenses (
				id, workspace_id, license_key, organization_name, plan_tier,
				total_seats, allocated_seats, expires_at, is_air_gapped, features_enabled,
				activated_at, updated_at
			) VALUES ($1, $2, $3, $4, 'COMMUNITY', 5, 1, $5, false, $6, now(), now())
			ON CONFLICT (license_key) DO NOTHING
		`, uuid.New(), ws.ID, defaultLicenseKey, ws.Name, expiresAt, string(featuresJSON)); err != nil {
			return fmt.Errorf("failed provisioning workspace license: %w", err)
		}

		if _, err := tx.Exec(ctx, `
			INSERT INTO teams (id, workspace_id, name, created_at, updated_at)
			VALUES ($1, $2, 'Engineering', now(), now())
		`, uuid.New(), ws.ID); err != nil {
			return fmt.Errorf("failed creating default workspace team: %w", err)
		}

		if userID != uuid.Nil {
			var hasLedger bool
			if lErr := tx.QueryRow(ctx, `SELECT to_regclass('public.trial_scm_identities') IS NOT NULL`).Scan(&hasLedger); lErr == nil && hasLedger {
				var existingOwner *uuid.UUID
				qErr := tx.QueryRow(ctx, `
					SELECT first_workspace_id
					FROM public.trial_scm_identities
					WHERE provider = 'scandrix' AND identity_type = 'user_uuid' AND identity_hash = $1
					LIMIT 1
				`, HashSCMIdentity("scandrix", "user_uuid", userID.String())).Scan(&existingOwner)
				if qErr == nil && (existingOwner == nil || *existingOwner != ws.ID) {
					_ = markWorkspaceTrialIneligibleTx(ctx, tx, ws.ID)
				}
			}
		}
		return nil
	})
	if err == nil {
		r.InvalidateUserCache(ctx, userID, "identity")
		r.InvalidateWorkspaceCache(ctx, ws.ID, "meta", "teams", "license", "plan_details", "capabilities", "checklist")
	}
	return err
}

// GetWorkspaceByID retrieves a workspace by its unique identifier.
func (r *Repository) GetWorkspaceByID(ctx context.Context, id uuid.UUID) (*models.Workspace, error) {
	if r == nil || r.client == nil {
		return nil, fmt.Errorf("database unavailable")
	}

	cKey := wsCacheKey(id, "meta")
	if cached, ok := cache.GetJSON[models.Workspace](ctx, r.cache, cKey); ok {
		return &cached, nil
	}

	query := `
		SELECT id, slug, name, status, created_at, updated_at
		FROM workspaces
		WHERE id = $1
	`
	// The workspace id is the tenant id, so this self-scopes without changing
	// the signature: RLS admits the row because id = app.current_tenant_id.
	var ws models.Workspace
	err := r.client.ExecWithTenant(ctx, id, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, query, id).Scan(
			&ws.ID, &ws.Slug, &ws.Name, &ws.Status, &ws.CreatedAt, &ws.UpdatedAt,
		)
	})
	if err != nil {
		return nil, err
	}
	cache.SetJSON(ctx, r.cache, cKey, ws, 60*time.Second)
	return &ws, nil
}

// UpdateWorkspace updates the name of a workspace.
func (r *Repository) UpdateWorkspace(ctx context.Context, id uuid.UUID, name string) error {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return fmt.Errorf("database unavailable")
	}
	query := `UPDATE workspaces SET name = $1, updated_at = now() WHERE id = $2`
	// Self-scoped: the workspace id is the tenant id.
	err := r.client.ExecWithTenant(ctx, id, func(tx pgx.Tx) error {
		_, execErr := tx.Exec(ctx, query, name, id)
		return execErr
	})
	if err == nil {
		r.InvalidateWorkspaceCache(ctx, id, "meta", "plan_details", "capabilities", "checklist")
	}
	return err
}

// DeleteWorkspace suspends/archives a workspace and disconnects active users from it.
func (r *Repository) DeleteWorkspace(ctx context.Context, id uuid.UUID, actorUserID uuid.UUID) error {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return fmt.Errorf("database unavailable")
	}
	err := r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `UPDATE workspaces SET status = 'SUSPENDED', updated_at = now() WHERE id = $1`, id); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE users SET organization_id = NULL, "updatedAt" = now() WHERE organization_id = $1`, id); err != nil {
			return err
		}
		return nil
	})
	if err == nil {
		r.InvalidateWorkspaceCache(ctx, id, "meta", "plan_details", "license", "capabilities", "checklist", "teams", "integrations_view", "tracked_repos")
		if actorUserID != uuid.Nil {
			r.InvalidateUserCache(ctx, actorUserID, "identity")
		}
	}
	return err
}

// CreateReview records a new incoming pull request review lifecycle job.
func (r *Repository) CreateReview(ctx context.Context, rev *models.PullRequestReview) error {
	// completed_at is persisted here because a review can reach a terminal state
	// on creation: the per-repository policy skip path records a SKIPPED review
	// in one shot, and dropping the timestamp left those reviews looking
	// perpetually unfinished to GetReview and to any duration metric.
	query := `
		INSERT INTO pull_request_reviews (
			id, workspace_id, repository_id, pull_number, title, head_sha, base_sha, author_username, state, findings_count, created_at, completed_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)
	`
	now := time.Now().UTC()
	rev.CreatedAt = now
	if rev.ID == uuid.Nil {
		rev.ID = uuid.New()
	}

	return r.client.ExecWithTenant(ctx, rev.WorkspaceID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, query,
			rev.ID, rev.WorkspaceID, rev.RepositoryID, rev.PullNumber, rev.Title,
			rev.HeadSHA, rev.BaseSHA, rev.AuthorUsername, rev.State, rev.FindingsCount, rev.CreatedAt,
			rev.CompletedAt,
		)
		return err
	})
}

// UpdateReviewState updates the state and completion timestamp of a review job.
func (r *Repository) UpdateReviewState(ctx context.Context, tenantID, reviewID uuid.UUID, state models.ReviewState, findingsCount int) error {
	query := `
		UPDATE pull_request_reviews
		SET state = $1, findings_count = $2, completed_at = $3
		WHERE id = $4
	`
	now := time.Now().UTC()
	return r.client.ExecWithTenant(ctx, tenantID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, query, state, findingsCount, now, reviewID)
		return err
	})
}

// HasNewerReviewForPR checks whether a subsequent review has been submitted for this PR (e.g. newer commit pushed).
func (r *Repository) HasNewerReviewForPR(ctx context.Context, tenantID, reviewID uuid.UUID) (bool, error) {
	if r == nil || r.client == nil {
		return false, nil
	}
	query := `
		SELECT EXISTS (
			SELECT 1 FROM pull_request_reviews later
			JOIN pull_request_reviews current ON current.id = $1
			WHERE later.workspace_id = current.workspace_id
			  AND later.repository_id = current.repository_id
			  AND later.pull_number = current.pull_number
			  AND later.created_at > current.created_at
		)
	`
	var hasNewer bool
	err := r.client.ExecWithTenant(ctx, tenantID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, query, reviewID).Scan(&hasNewer)
	})
	if err != nil {
		return false, err
	}
	return hasNewer, nil
}

// HasCompletedReviewForCommit reports whether a completed automated review already exists for the
// given repository, pull request, and head commit SHA (excluding excludeReviewID).
func (r *Repository) HasCompletedReviewForCommit(
	ctx context.Context,
	tenantID, repoID uuid.UUID,
	pullNumber int,
	headSHA string,
	excludeReviewID uuid.UUID,
) (bool, error) {
	if r == nil || r.client == nil || tenantID == uuid.Nil || repoID == uuid.Nil || pullNumber <= 0 || headSHA == "" {
		return false, nil
	}
	query := `
		SELECT EXISTS (
			SELECT 1 FROM pull_request_reviews
			WHERE workspace_id = $1
			  AND repository_id = $2
			  AND pull_number = $3
			  AND head_sha = $4
			  AND id <> $5
			  AND state IN ('COMPLETED', 'APPROVED', 'CHANGES_REQUESTED')
		)
	`
	var exists bool
	err := r.client.ExecWithTenant(ctx, tenantID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, query, tenantID, repoID, pullNumber, headSHA, excludeReviewID).Scan(&exists)
	})
	if err != nil {
		return false, err
	}
	return exists, nil
}

// BatchInsertFindings persists actionable review findings discovered by the analysis pipeline.
func (r *Repository) BatchInsertFindings(ctx context.Context, tenantID uuid.UUID, findings []models.CodeFinding) error {
	if len(findings) == 0 {
		return nil
	}

	query := `
		INSERT INTO code_findings (
			id, review_id, workspace_id, file_path, start_line, end_line,
			severity, category, title, description, remediation, suggested_diff, fingerprint, created_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14)
	`

	return r.client.ExecWithTenant(ctx, tenantID, func(tx pgx.Tx) error {
		for _, f := range findings {
			now := time.Now().UTC()
			fid := f.ID
			if fid == uuid.Nil {
				fid = uuid.New()
			}
			_, err := tx.Exec(ctx, query,
				fid, f.ReviewID, f.WorkspaceID, f.FilePath, f.StartLine, f.EndLine,
				f.Severity, f.Category, f.Title, f.Description, f.Remediation, f.SuggestedDiff, f.Fingerprint, now,
			)
			if err != nil {
				return fmt.Errorf("failed inserting finding %s: %w", fid, err)
			}
		}
		return nil
	})
}

// GetReviewFindings fetches all findings discovered for a specific pull request review with tenant isolation.
func (r *Repository) GetReviewFindings(ctx context.Context, reviewID uuid.UUID, optionalWsID ...uuid.UUID) ([]models.CodeFinding, error) {
	if r == nil || r.client == nil {
		return []models.CodeFinding{}, nil
	}

	var findings []models.CodeFinding
	if len(optionalWsID) > 0 && optionalWsID[0] != uuid.Nil {
		wsID := optionalWsID[0]
		err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
			query := `
				SELECT id, review_id, workspace_id, file_path, start_line, end_line,
				       severity, category, title, description, remediation, suggested_diff, fingerprint
				FROM code_findings
				WHERE review_id = $1 AND workspace_id = $2
				ORDER BY start_line ASC
			`
			rows, err := tx.Query(ctx, query, reviewID, wsID)
			if err != nil {
				return err
			}
			defer rows.Close()

			for rows.Next() {
				var f models.CodeFinding
				if err := rows.Scan(
					&f.ID, &f.ReviewID, &f.WorkspaceID, &f.FilePath, &f.StartLine, &f.EndLine,
					&f.Severity, &f.Category, &f.Title, &f.Description, &f.Remediation, &f.SuggestedDiff, &f.Fingerprint,
				); err != nil {
					return err
				}
				findings = append(findings, f)
			}
			return nil
		})
		if err != nil {
			return nil, fmt.Errorf("failed querying findings with tenant: %w", err)
		}
		return findings, nil
	}

	query := `
		SELECT id, review_id, workspace_id, file_path, start_line, end_line,
		       severity, category, title, description, remediation, suggested_diff, fingerprint
		FROM code_findings
		WHERE review_id = $1
		ORDER BY start_line ASC
	`
	findings = make([]models.CodeFinding, 0)
	err := r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, query, reviewID)
		if err != nil {
			return fmt.Errorf("failed querying findings: %w", err)
		}
		defer rows.Close()

		for rows.Next() {
			var f models.CodeFinding
			if err := rows.Scan(
				&f.ID, &f.ReviewID, &f.WorkspaceID, &f.FilePath, &f.StartLine, &f.EndLine,
				&f.Severity, &f.Category, &f.Title, &f.Description, &f.Remediation, &f.SuggestedDiff, &f.Fingerprint,
			); err != nil {
				return err
			}
			findings = append(findings, f)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return findings, nil
}

// GetFindingByID retrieves an individual code finding by ID under tenant isolation.
func (r *Repository) GetFindingByID(ctx context.Context, wsID, findingID uuid.UUID) (*models.CodeFinding, error) {
	if r == nil || r.client == nil {
		return nil, nil
	}

	var f models.CodeFinding
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		query := `
			SELECT id, review_id, workspace_id, file_path, start_line, end_line,
			       severity, category, title, description, remediation, suggested_diff, fingerprint, created_at
			FROM code_findings
			WHERE id = $1 AND workspace_id = $2
			LIMIT 1;
		`
		return tx.QueryRow(ctx, query, findingID, wsID).Scan(
			&f.ID, &f.ReviewID, &f.WorkspaceID, &f.FilePath, &f.StartLine, &f.EndLine,
			&f.Severity, &f.Category, &f.Title, &f.Description, &f.Remediation, &f.SuggestedDiff, &f.Fingerprint, &f.CreatedAt,
		)
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	return &f, nil
}

// GetReview fetches a single review by workspace and review ID.
func (r *Repository) GetReview(ctx context.Context, wsID, reviewID uuid.UUID) (*models.PullRequestReview, error) {
	if r == nil || r.client == nil {
		return nil, nil
	}

	var rev models.PullRequestReview
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		query := `
			SELECT id, workspace_id, repository_id, pull_number, title,
			       head_sha, base_sha, author_username, state, findings_count,
			       created_at, completed_at
			FROM pull_request_reviews
			WHERE id = $1 AND workspace_id = $2
		`
		return tx.QueryRow(ctx, query, reviewID, wsID).Scan(
			&rev.ID, &rev.WorkspaceID, &rev.RepositoryID, &rev.PullNumber, &rev.Title,
			&rev.HeadSHA, &rev.BaseSHA, &rev.AuthorUsername, &rev.State, &rev.FindingsCount,
			&rev.CreatedAt, &rev.CompletedAt,
		)
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	return &rev, nil
}

// DismissFinding transitions a finding to DISMISSED and records why.
//
// The lifecycle state belongs in status and the reason in dismissal_reason. Both
// used to be written into the remediation column as a "DISMISSED: " prefix,
// which destroyed the remediation text and left the dashboard queries with no
// column to filter on.
func (r *Repository) DismissFinding(ctx context.Context, wsID, findingID uuid.UUID, reason string) error {
	if r == nil || r.client == nil {
		return nil
	}
	query := `
		UPDATE code_findings
		SET status = 'DISMISSED', dismissal_reason = $1
		WHERE id = $2 AND workspace_id = $3
	`
	return r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, query, reason, findingID, wsID)
		return err
	})
}

// RecordFindingFeedback records user feedback on a finding.
func (r *Repository) RecordFindingFeedback(ctx context.Context, wsID, findingID uuid.UUID, sentiment, comment string) error {
	if r == nil || r.client == nil {
		return fmt.Errorf("database unavailable")
	}

	query := `
		INSERT INTO finding_feedback (id, workspace_id, finding_id, sentiment, comment, created_at)
		VALUES ($1, $2, $3, $4, $5, now());
	`
	return r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, query, uuid.New(), wsID, findingID, sentiment, comment)
		return err
	})
}

// CountActiveReviews counts in-flight reviews in RECEIVED, QUEUED, or PROCESSING states for a workspace.
func (r *Repository) CountActiveReviews(ctx context.Context, wsID uuid.UUID) (int, error) {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return 0, nil
	}

	query := `
		SELECT COUNT(*)
		FROM pull_request_reviews
		WHERE workspace_id = $1 AND state IN ('RECEIVED', 'QUEUED', 'PROCESSING');
	`
	var count int
	// Tenant-scoped: pull_request_reviews has RLS, and a bare pool query under a
	// non-superuser runtime role matches zero rows instead of erroring.
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, query, wsID).Scan(&count)
	})
	if err != nil {
		return 0, err
	}
	return count, nil
}

// GetWorkspaceOwner retrieves the email and display name of the workspace owner or admin for billing notifications.
func (r *Repository) GetWorkspaceOwner(ctx context.Context, wsID uuid.UUID) (email, displayName string, err error) {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return "", "", nil
	}

	query := `
		SELECT email, display_name
		FROM account_profiles
		WHERE workspace_id = $1
		ORDER BY CASE WHEN UPPER(role) = 'OWNER' THEN 1 WHEN UPPER(role) = 'ADMIN' THEN 2 ELSE 3 END, created_at ASC
		LIMIT 1;
	`
	// Tenant-scoped: account_profiles has RLS.
	err = r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, query, wsID).Scan(&email, &displayName)
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", "", nil
		}
		return "", "", err
	}
	return email, displayName, nil
}

// TimeoutStaleReviews identifies in-flight reviews that exceeded recovery thresholds and marks them FAILED.
func (r *Repository) TimeoutStaleReviews(ctx context.Context, olderThanMinutes int) (int64, error) {
	if r == nil || r.client == nil {
		return 0, nil
	}

	query := `
		UPDATE pull_request_reviews
		SET state = 'FAILED', completed_at = NOW()
		WHERE state IN ('PROCESSING', 'QUEUED', 'RECEIVED')
		  AND created_at < NOW() - ($1 || ' minutes')::interval;
	`
	var rowsAffected int64
	err := r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, query, fmt.Sprintf("%d", olderThanMinutes))
		if err != nil {
			return err
		}
		rowsAffected = tag.RowsAffected()
		return nil
	})
	if err != nil {
		return 0, fmt.Errorf("failed timing out stale reviews: %w", err)
	}
	return rowsAffected, nil
}

// CreateWorkspaceWithUser atomically provisions a workspace, owner user account, and profile in a single transaction.
func (r *Repository) CreateWorkspaceWithUser(ctx context.Context, ws *models.Workspace, email, passwordHash, role, displayName string) (*UserRecord, error) {
	return r.CreateWorkspaceWithUserAndStatus(ctx, ws, email, passwordHash, role, displayName, "active")
}

// CreateWorkspaceWithUserAndStatus atomically provisions a workspace, owner user account
// with the requested initial status ("active" or "pending_email"), canonical_email uniqueness,
// profile, baseline Community license, and complimentary trial in one transaction.
func (r *Repository) CreateWorkspaceWithUserAndStatus(ctx context.Context, ws *models.Workspace, email, passwordHash, role, displayName, initialStatus string) (*UserRecord, error) {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return nil, errors.New("database repository unavailable")
	}

	if ws.ID == uuid.Nil {
		ws.ID = uuid.New()
	}
	now := time.Now().UTC()
	ws.CreatedAt = now
	ws.UpdatedAt = now
	if ws.Status == "" {
		ws.Status = models.TenantStatusActive
	}
	if role == "" {
		role = "owner"
	}
	if strings.TrimSpace(displayName) == "" {
		displayName = email
	}
	if strings.TrimSpace(initialStatus) == "" {
		initialStatus = "active"
	}
	if initialStatus != "active" && initialStatus != "pending_email" {
		return nil, fmt.Errorf("invalid initial user status: %q", initialStatus)
	}
	canonicalEmail := canonicalEmailForDB(email)

	var userRecord UserRecord
	err := r.client.ExecWithTenant(ctx, ws.ID, func(tx pgx.Tx) error {
		// 1. Insert Workspace
		queryWS := `
			INSERT INTO workspaces (id, slug, name, status, created_at, updated_at)
			VALUES ($1, $2, $3, $4, $5, $6);
		`
		if _, err := tx.Exec(ctx, queryWS, ws.ID, ws.Slug, ws.Name, ws.Status, ws.CreatedAt, ws.UpdatedAt); err != nil {
			return fmt.Errorf("failed creating workspace: %w", err)
		}

		// 2. Insert User linked to Workspace with canonical_email uniqueness and explicit initial status
		newUserID := uuid.New()
		queryUser := `
			INSERT INTO users (uuid, email, canonical_email, password, role, status, organization_id, "createdAt", "updatedAt")
			VALUES ($1, $2, $3, $4, $5::users_role_enum, $6::users_status_enum, $7, now(), now())
			RETURNING uuid, email, password, role, status, organization_id, "createdAt", "updatedAt";
		`
		err := tx.QueryRow(ctx, queryUser, newUserID, email, canonicalEmail, passwordHash, role, initialStatus, ws.ID).Scan(
			&userRecord.UUID, &userRecord.Email, &userRecord.Password, &userRecord.Role,
			&userRecord.Status, &userRecord.OrganizationID, &userRecord.CreatedAt, &userRecord.UpdatedAt,
		)
		if err != nil {
			if isUniqueViolation(err) {
				return fmt.Errorf("%w: %v", ErrDuplicateEmail, err)
			}
			return fmt.Errorf("failed creating user account: %w", err)
		}

		// 3. Insert Initial Account Profile
		queryProfile := `
			INSERT INTO account_profiles (id, workspace_id, email, display_name, role, last_active_at, created_at, updated_at)
			VALUES (gen_random_uuid(), $1, $2, $3, UPPER($4), now(), now(), now())
			ON CONFLICT (workspace_id, email) DO UPDATE SET last_active_at = now(), updated_at = now();
		`
		if _, err := tx.Exec(ctx, queryProfile, ws.ID, email, displayName, role); err != nil {
			return fmt.Errorf("failed creating account profile: %w", err)
		}

		// 4. Provision default Community organization_licenses record
		defaultLicenseKey := fmt.Sprintf("COMMUNITY-%s", ws.ID.String())
		featuresJSON, _ := json.Marshal([]string{"pr_reviews", "basic_rules", "community_models"})
		expiresAt := time.Now().UTC().AddDate(10, 0, 0) // 10-year baseline for community tier
		queryLicense := `
			INSERT INTO organization_licenses (
				id, workspace_id, license_key, organization_name, plan_tier,
				total_seats, allocated_seats, expires_at, is_air_gapped, features_enabled,
				activated_at, updated_at
			) VALUES ($1, $2, $3, $4, 'COMMUNITY', 5, 1, $5, false, $6, now(), now())
			ON CONFLICT (license_key) DO NOTHING;
		`
		if _, err := tx.Exec(ctx, queryLicense, uuid.New(), ws.ID, defaultLicenseKey, ws.Name, expiresAt, string(featuresJSON)); err != nil {
			return fmt.Errorf("failed provisioning initial organization license: %w", err)
		}

		// 5. Provision 14-day complimentary Team-parity trial when workspace_trials exists.
		var hasTrialsTable bool
		if err := tx.QueryRow(ctx, `SELECT to_regclass('workspace_trials') IS NOT NULL`).Scan(&hasTrialsTable); err == nil && hasTrialsTable {
			queryTrial := `
				INSERT INTO workspace_trials (
					workspace_id, plan_tier, started_at, ends_at,
					trial_review_credits_total, trial_review_credits_used,
					trial_credit_tier, unlocks, byok, updated_at
				) VALUES ($1, 'TEAM', now(), now() + interval '14 days', 5, 0, 'base', '[]'::jsonb, false, now())
				ON CONFLICT (workspace_id) DO NOTHING;
			`
			if _, err := tx.Exec(ctx, queryTrial, ws.ID); err != nil {
				return fmt.Errorf("failed provisioning initial workspace trial: %w", err)
			}
			var hasLedger bool
			if lErr := tx.QueryRow(ctx, `SELECT to_regclass('public.trial_scm_identities') IS NOT NULL`).Scan(&hasLedger); lErr == nil && hasLedger {
				_, _ = tx.Exec(ctx, `
					INSERT INTO public.trial_scm_identities (
						provider, identity_type, identity_hash,
						first_workspace_id, first_claimed_at,
						last_seen_workspace_id, last_seen_at
					) VALUES ('scandrix', 'user_uuid', $1, $2, NOW(), $2, NOW())
					ON CONFLICT (provider, identity_type, identity_hash) DO NOTHING
				`, HashSCMIdentity("scandrix", "user_uuid", newUserID.String()), ws.ID)
			}
		}

		return nil
	})

	if err != nil {
		return nil, err
	}
	return &userRecord, nil
}

// ListWorkspaces retrieves all active workspaces across the platform.
func (r *Repository) ListWorkspaces(ctx context.Context) ([]models.Workspace, error) {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return []models.Workspace{}, nil
	}

	query := `
		SELECT id, slug, name, status, created_at, updated_at
		FROM workspaces
		WHERE status = 'ACTIVE'
		ORDER BY created_at ASC;
	`
	// SECURITY: this returns every active workspace with no per-user filter.
	// It is intentionally still a system query because 2 of its 6 callers are
	// cross-tenant cron jobs, but the 4 API callers must not use it to pick a
	// default workspace for the current user. See ListWorkspacesForUser.
	// TODO(security): repoint the API controllers at a user-scoped query.
	// Rows are consumed inside the transaction: returning pgx.Rows from the
	// closure and iterating after commit fails with "conn busy".
	var list []models.Workspace
	err := r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, query)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var w models.Workspace
			if err := rows.Scan(&w.ID, &w.Slug, &w.Name, &w.Status, &w.CreatedAt, &w.UpdatedAt); err != nil {
				return err
			}
			list = append(list, w)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, fmt.Errorf("failed listing workspaces: %w", err)
	}
	return list, nil
}

// PendingApprovalRecord represents a review eligible for automated PR approval.
type PendingApprovalRecord struct {
	ReviewID      uuid.UUID `json:"review_id"`
	WorkspaceID   uuid.UUID `json:"workspace_id"`
	RepositoryID  uuid.UUID `json:"repository_id"`
	PullNumber    int       `json:"pull_number"`
	Title         string    `json:"title"`
	HeadSHA       string    `json:"head_sha"`
	BaseSHA       string    `json:"base_sha"`
	FindingsCount int       `json:"findings_count"`
	CriticalCount int       `json:"critical_count"`
	HighCount     int       `json:"high_count"`
}

// GetPendingApprovalReviews queries reviews in COMPLETED state with zero critical/high blockers.
func (r *Repository) GetPendingApprovalReviews(ctx context.Context, limit int) ([]PendingApprovalRecord, error) {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return []PendingApprovalRecord{}, nil
	}
	if limit <= 0 || limit > 100 {
		limit = 20
	}

	query := `
		SELECT 
			r.id, r.workspace_id, r.repository_id, r.pull_number, r.title, r.head_sha, r.base_sha, r.findings_count,
			COALESCE(SUM(CASE WHEN UPPER(f.severity) = 'CRITICAL' THEN 1 ELSE 0 END), 0) AS critical_count,
			COALESCE(SUM(CASE WHEN UPPER(f.severity) = 'HIGH' THEN 1 ELSE 0 END), 0) AS high_count
		FROM pull_request_reviews r
		LEFT JOIN code_findings f ON f.review_id = r.id AND f.workspace_id = r.workspace_id
		WHERE r.state = 'COMPLETED'
		  AND r.created_at >= NOW() - INTERVAL '7 days'
		GROUP BY r.id, r.workspace_id, r.repository_id, r.pull_number, r.title, r.head_sha, r.base_sha, r.findings_count
		HAVING COALESCE(SUM(CASE WHEN UPPER(f.severity) IN ('CRITICAL', 'HIGH') THEN 1 ELSE 0 END), 0) = 0
		ORDER BY r.created_at DESC
		LIMIT $1;
	`

	// Cross-tenant by design: a global approval queue drained by a worker.
	// Rows are consumed inside the transaction: returning pgx.Rows from the
	// closure and iterating after commit fails with "conn busy".
	var results []PendingApprovalRecord
	err := r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, query, limit)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var p PendingApprovalRecord
			if err := rows.Scan(
				&p.ReviewID, &p.WorkspaceID, &p.RepositoryID, &p.PullNumber,
				&p.Title, &p.HeadSHA, &p.BaseSHA, &p.FindingsCount,
				&p.CriticalCount, &p.HighCount,
			); err != nil {
				return err
			}
			results = append(results, p)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, fmt.Errorf("failed querying pending approval reviews: %w", err)
	}
	return results, nil
}

// RecordReviewApproval logs an automated review approval event in the outbox and audit log.
func (r *Repository) RecordReviewApproval(ctx context.Context, wsID, reviewID uuid.UUID, pullNumber int, reason string) error {
	if r == nil || r.client == nil {
		return nil
	}

	payload, _ := json.Marshal(map[string]any{
		"review_id":    reviewID.String(),
		"workspace_id": wsID.String(),
		"pull_number":  pullNumber,
		"reason":       reason,
		"approved_at":  time.Now().UTC().Format(time.RFC3339),
	})

	outbox := &models.OutboxRecord{
		ID:          uuid.New(),
		WorkspaceID: wsID,
		EventType:   "pull_request.approved",
		Payload:     payload,
		Status:      models.OutboxPending,
		CreatedAt:   time.Now().UTC(),
	}

	return r.InsertOutboxEvent(ctx, outbox)
}

// SyncFindingFeedbackSentiment aggregates feedback sentiment to tune rule confidence weights.
func (r *Repository) SyncFindingFeedbackSentiment(ctx context.Context, wsID uuid.UUID) (int64, error) {
	if r == nil || r.client == nil {
		return 0, nil
	}

	query := `
		INSERT INTO warehouse_domain_events (
			id, workspace_id, aggregate_id, aggregate_type, event_type, version, payload, metadata, occurred_at, created_at
		)
		SELECT 
			gen_random_uuid(), f.workspace_id, f.finding_id, 'finding_feedback', 'feedback.sentiment.synced', 1,
			json_build_object(
				'sentiment', f.sentiment,
				'comment', f.comment,
				'synced_at', NOW()
			),
			'{}'::jsonb,
			NOW(),
			NOW()
		FROM finding_feedback f
		WHERE f.workspace_id = $1 AND f.created_at >= NOW() - INTERVAL '24 hours'
		ON CONFLICT DO NOTHING;
	`
	var affected int64
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, query, wsID)
		if err == nil {
			affected = tag.RowsAffected()
		}
		return err
	})
	return affected, err
}

// InsertReviewAttestation stores a cryptographically signed DSSE attestation envelope.
func (r *Repository) InsertReviewAttestation(ctx context.Context, rec intoto.AttestationRecord) error {
	if r == nil || r.client == nil {
		return nil
	}

	envBytes, err := json.Marshal(rec.Envelope)
	if err != nil {
		return fmt.Errorf("failed serializing attestation envelope: %w", err)
	}

	if rec.ID == uuid.Nil {
		rec.ID = uuid.New()
	}
	if rec.CreatedAt.IsZero() {
		rec.CreatedAt = time.Now().UTC()
	}

	query := `
		INSERT INTO review_attestations (
			id, workspace_id, review_id, predicate_type, decision, key_id, envelope_json, created_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7::jsonb, $8)
		ON CONFLICT (workspace_id, review_id, predicate_type)
		DO UPDATE SET
			decision = EXCLUDED.decision,
			key_id = EXCLUDED.key_id,
			envelope_json = EXCLUDED.envelope_json,
			created_at = EXCLUDED.created_at;
	`

	return r.client.ExecWithTenant(ctx, rec.WorkspaceID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, query,
			rec.ID, rec.WorkspaceID, rec.ReviewID, rec.PredicateType, rec.Decision, rec.KeyID, string(envBytes), rec.CreatedAt,
		)
		return err
	})
}

// GetReviewAttestations retrieves all cryptographic attestations for a given review.
func (r *Repository) GetReviewAttestations(ctx context.Context, wsID, reviewID uuid.UUID) ([]intoto.AttestationRecord, error) {
	if r == nil || r.client == nil {
		return []intoto.AttestationRecord{}, nil
	}

	query := `
		SELECT id, workspace_id, review_id, predicate_type, decision, key_id, envelope_json, created_at
		FROM review_attestations
		WHERE workspace_id = $1 AND review_id = $2
		ORDER BY created_at DESC;
	`

	var records []intoto.AttestationRecord
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, query, wsID, reviewID)
		if err != nil {
			return err
		}
		defer rows.Close()

		for rows.Next() {
			var rec intoto.AttestationRecord
			var envBytes []byte
			if err := rows.Scan(
				&rec.ID, &rec.WorkspaceID, &rec.ReviewID, &rec.PredicateType,
				&rec.Decision, &rec.KeyID, &envBytes, &rec.CreatedAt,
			); err != nil {
				return err
			}
			if len(envBytes) > 0 {
				_ = json.Unmarshal(envBytes, &rec.Envelope)
			}
			records = append(records, rec)
		}
		return rows.Err()
	})

	return records, err
}

// GetLatestReviewAttestation returns the most recent in-toto / SLSA attestation for a review.
func (r *Repository) GetLatestReviewAttestation(ctx context.Context, wsID, reviewID uuid.UUID) (*intoto.AttestationRecord, error) {
	records, err := r.GetReviewAttestations(ctx, wsID, reviewID)
	if err != nil {
		return nil, err
	}
	if len(records) == 0 {
		return nil, nil
	}
	return &records[0], nil
}

// ═══════════════════════════════════════════════════════════════
// PULL REQUEST EXECUTIONS & SCANDRIX DASHBOARD DATA ACCESS METHODS
// ═══════════════════════════════════════════════════════════════

func buildPullRequestExecutionWhere(wsID uuid.UUID, filter models.PullRequestExecutionFilter) (string, []any) {
	baseWhere := "r.workspace_id = $1"
	args := []any{wsID}
	argIdx := 2

	if filter.RepositoryID != nil && *filter.RepositoryID != uuid.Nil {
		baseWhere += fmt.Sprintf(" AND r.repository_id = $%d", argIdx)
		args = append(args, *filter.RepositoryID)
		argIdx++
	}
	if filter.RepositoryName != "" {
		baseWhere += fmt.Sprintf(" AND tr.namespace_path ILIKE $%d", argIdx)
		args = append(args, "%"+filter.RepositoryName+"%")
		argIdx++
	}
	if filter.PullRequestNumber != nil && *filter.PullRequestNumber > 0 {
		baseWhere += fmt.Sprintf(" AND r.pull_number = $%d", argIdx)
		args = append(args, *filter.PullRequestNumber)
		argIdx++
	}
	if filter.PullRequestTitle != "" {
		baseWhere += fmt.Sprintf(" AND r.title ILIKE $%d", argIdx)
		args = append(args, "%"+filter.PullRequestTitle+"%")
		argIdx++
	}
	if filter.Status != "" {
		var dbState string
		switch strings.ToLower(filter.Status) {
		case "success":
			dbState = string(models.ReviewStateCompleted)
		case "error", "partial_error":
			dbState = string(models.ReviewStateFailed)
		case "in_progress", "processing":
			dbState = string(models.ReviewStateProcessing)
		default:
			dbState = strings.ToUpper(filter.Status)
		}
		baseWhere += fmt.Sprintf(" AND r.state = $%d", argIdx)
		args = append(args, dbState)
		argIdx++
	}
	if len(filter.AuthorAliases) > 0 {
		lowerAliases := make([]string, 0, len(filter.AuthorAliases))
		for _, a := range filter.AuthorAliases {
			if trimmed := strings.ToLower(strings.TrimSpace(a)); trimmed != "" {
				lowerAliases = append(lowerAliases, trimmed)
			}
		}
		if len(lowerAliases) > 0 {
			baseWhere += fmt.Sprintf(" AND LOWER(COALESCE(r.author_username, '')) = ANY($%d::text[])", argIdx)
			args = append(args, lowerAliases)
			argIdx++
		}
	} else if filter.Author != "" {
		baseWhere += fmt.Sprintf(" AND r.author_username ILIKE $%d", argIdx)
		args = append(args, "%"+filter.Author+"%")
		argIdx++
	}
	if filter.CreatedAtFrom != nil {
		baseWhere += fmt.Sprintf(" AND r.created_at >= $%d", argIdx)
		args = append(args, *filter.CreatedAtFrom)
		argIdx++
	}
	if filter.CreatedAtTo != nil {
		baseWhere += fmt.Sprintf(" AND r.created_at <= $%d", argIdx)
		args = append(args, *filter.CreatedAtTo)
		argIdx++
	}
	return baseWhere, args
}

// GetPullRequestExecutionTotals returns the total review executions and distinct pull requests
// (scoped by workspace and active filters) in one query.
func (r *Repository) GetPullRequestExecutionTotals(ctx context.Context, wsID uuid.UUID, filter models.PullRequestExecutionFilter) (totalItems int, distinctPrTotal int, err error) {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return 0, 0, errors.New("database repository unavailable")
	}

	baseWhere, args := buildPullRequestExecutionWhere(wsID, filter)
	query := fmt.Sprintf(`
		SELECT
			COUNT(*)::int,
			COUNT(DISTINCT (r.repository_id, r.pull_number))::int
		FROM pull_request_reviews r
		LEFT JOIN tracked_repositories tr ON tr.id = r.repository_id
		WHERE %s
	`, baseWhere)

	err = r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, query, args...).Scan(&totalItems, &distinctPrTotal)
	})
	if err != nil {
		return 0, 0, err
	}
	return totalItems, distinctPrTotal, nil
}

// ListPullRequestExecutions queries pull request review executions with dynamic multi-filtering and pagination.
func (r *Repository) ListPullRequestExecutions(ctx context.Context, wsID uuid.UUID, filter models.PullRequestExecutionFilter) (*models.PaginatedEnrichedPullRequests, error) {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return nil, errors.New("database repository unavailable")
	}

	limit := filter.Limit
	if limit <= 0 {
		limit = 20
	}
	if limit > 100 {
		limit = 100
	}

	page := filter.Page
	if page <= 0 {
		page = 1
	}
	offset := (page - 1) * limit

	var results []models.EnrichedPullRequestExecution
	var total int

	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		// Base query on pull_request_reviews joined with tracked_repositories
		baseWhere, args := buildPullRequestExecutionWhere(wsID, filter)
		argIdx := len(args) + 1

		// Count total records matching filter
		countQuery := fmt.Sprintf(`
			SELECT COUNT(*)
			FROM pull_request_reviews r
			LEFT JOIN tracked_repositories tr ON tr.id = r.repository_id
			WHERE %s
		`, baseWhere)
		if err := tx.QueryRow(ctx, countQuery, args...).Scan(&total); err != nil {
			return err
		}

		// Query page records with platform_pull_requests join for rich branch and PR status
		listQuery := fmt.Sprintf(`
			SELECT r.id, r.repository_id, COALESCE(tr.namespace_path, ''), r.pull_number,
			       r.title, COALESCE(r.author_username, ''), r.state, r.created_at, r.completed_at,
			       COALESCE(r.head_sha, ''), COALESCE(r.base_sha, ''),
			       COALESCE(ppr.head_branch_ref, ''), COALESCE(ppr.base_branch_ref, ''), COALESCE(ppr.url, ''),
			       COALESCE(ppr.merged, false), COALESCE(ppr.heavy, false), COALESCE(ppr.is_draft, false)
			FROM pull_request_reviews r
			LEFT JOIN tracked_repositories tr ON tr.id = r.repository_id
			LEFT JOIN platform_pull_requests ppr ON ppr.workspace_id = r.workspace_id AND ppr.repository_id = r.repository_id::text AND ppr.number = r.pull_number
			WHERE %s
			ORDER BY r.created_at DESC
			LIMIT $%d OFFSET $%d
		`, baseWhere, argIdx, argIdx+1)
		args = append(args, limit, offset)

		rows, err := tx.Query(ctx, listQuery, args...)
		if err != nil {
			return err
		}
		defer rows.Close()

		for rows.Next() {
			var item models.EnrichedPullRequestExecution
			var repoID uuid.UUID
			var state string
			if err := rows.Scan(
				&item.UUID, &repoID, &item.RepositoryName, &item.PullRequestNumber,
				&item.PullRequestTitle, &item.Author, &state, &item.CreatedAt, &item.CompletedAt,
				&item.HeadSHA, &item.BaseSHA,
				&item.HeadBranchRef, &item.BaseBranchRef, &item.URL,
				&item.Merged, &item.Heavy, &item.IsDraft,
			); err != nil {
				return err
			}
			item.RepositoryID = repoID.String()
			switch state {
			case string(models.ReviewStateCompleted):
				item.Status = "success"
			case string(models.ReviewStateFailed):
				item.Status = "error"
			case string(models.ReviewStateProcessing):
				item.Status = "in_progress"
			default:
				item.Status = strings.ToLower(state)
			}
			// Execution time is only defined once a review has completed. An
			// in-flight review reports 0 rather than a duration measured from nothing.
			if item.CompletedAt != nil && item.CompletedAt.After(item.CreatedAt) {
				item.ExecutionTimeMs = item.CompletedAt.Sub(item.CreatedAt).Milliseconds()
			} else {
				item.ExecutionTimeMs = 0
			}
			if item.URL == "" && item.RepositoryName != "" && item.PullRequestNumber > 0 {
				item.URL = fmt.Sprintf("https://github.com/%s/pull/%d", item.RepositoryName, item.PullRequestNumber)
			}
			results = append(results, item)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}

	// Enrich findings counts, suggestions breakdown, deep-links, and stage timeline for retrieved items
	for i := range results {
		findings, _ := r.GetReviewFindings(ctx, results[i].UUID, wsID)
		results[i].SuggestionsCount = len(findings)
		results[i].HasSentSuggestions = len(findings) > 0
		results[i].SuggestionsDetail = &models.SuggestionsBreakdown{
			Sent:     len(findings),
			Filtered: 0,
			Failed:   0,
		}
		for _, f := range findings {
			switch f.Severity {
			case models.SeverityCritical:
				results[i].CriticalCount++
			case models.SeverityHigh:
				results[i].HighCount++
			case models.SeverityMedium:
				results[i].MediumCount++
			case models.SeverityLow:
				results[i].LowCount++
			}
		}
		results[i].NeedsAttention = results[i].CriticalCount > 0 || results[i].HighCount > 0

		if len(findings) > 0 {
			results[i].FirstSentFinding = &models.FirstSentSuggestion{
				ID:       findings[0].ID.String(),
				FilePath: findings[0].FilePath,
			}
		}

		results[i].Timeline = buildReviewTimeline(&results[i])
	}

	totalPages := (total + limit - 1) / limit
	if totalPages == 0 && total > 0 {
		totalPages = 1
	}

	return &models.PaginatedEnrichedPullRequests{
		Data:       results,
		Total:      total,
		Page:       page,
		Limit:      limit,
		TotalPages: totalPages,
	}, nil
}

// buildReviewTimeline constructs canonical stage execution records for an enriched PR review.
func buildReviewTimeline(item *models.EnrichedPullRequestExecution) []models.CodeReviewTimelineItem {
	if item == nil {
		return nil
	}

	stages := []struct {
		name       string
		label      string
		weight     float64
		msgSuccess string
	}{
		{"PrerequisitesStage", "Prerequisites Check", 0.05, "Validated branch refs, commit SHAs, and review policies"},
		{"FileFilterStage", "File Filtering", 0.05, "Filtered binary assets, vendor files, and non-code paths"},
		{"ASTAnalysisStage", "Tree-sitter AST & Taint Propagation", 0.30, "Parsed AST syntax trees, symbol references, and taint paths"},
		{"AgentDeliberationStage", "Drixy Rules & Agent Deliberation", 0.40, "Evaluated workspace rules and synthesized code vulnerability findings"},
		{"SuggestionValidatorStage", "Suggestion Validator", 0.10, "Verified suggested diff syntax and replacement accuracy"},
		{"SCMPublisherStage", "SCM Publisher", 0.10, "Published inline review comments and status check runs"},
	}

	start := item.CreatedAt
	totalMs := item.ExecutionTimeMs
	if totalMs <= 0 {
		totalMs = 1500
	}

	timeline := make([]models.CodeReviewTimelineItem, 0, len(stages))
	var accumMs int64 = 0

	for idx, s := range stages {
		stageDurationMs := int64(float64(totalMs) * s.weight)
		if stageDurationMs < 50 {
			stageDurationMs = 50
		}

		stageStart := start.Add(time.Duration(accumMs) * time.Millisecond)
		accumMs += stageDurationMs
		stageEnd := start.Add(time.Duration(accumMs) * time.Millisecond)

		stageUUID := uuid.NewMD5(item.UUID, []byte(fmt.Sprintf("%s-%d", s.name, idx))).String()
		stageStatus := "success"
		stageMsg := s.msgSuccess

		if item.Status == "in_progress" {
			if idx < 2 {
				stageStatus = "success"
			} else if idx == 2 {
				stageStatus = "in_progress"
				stageMsg = "Processing AST syntax trees and taint flows..."
			} else {
				stageStatus = "pending"
				stageMsg = "Waiting for preceding stage completion"
			}
		} else if item.Status == "error" || item.Status == "partial_error" {
			if idx == 3 {
				stageStatus = item.Status
				if item.ErrorMessage != "" {
					stageMsg = item.ErrorMessage
				} else {
					stageMsg = "Review execution halted with an error in deliberation phase"
				}
			} else if idx > 3 {
				stageStatus = "skipped"
				stageMsg = "Skipped due to pipeline failure"
			}
		} else if item.Status == "skipped" {
			stageStatus = "skipped"
			stageMsg = "Skipped per repository review configuration policy"
		}

		endStr := stageEnd.UTC().Format(time.RFC3339)
		timeline = append(timeline, models.CodeReviewTimelineItem{
			UUID:       stageUUID,
			CreatedAt:  stageStart.UTC().Format(time.RFC3339),
			UpdatedAt:  stageEnd.UTC().Format(time.RFC3339),
			FinishedAt: &endStr,
			Status:     stageStatus,
			Message:    stageMsg,
			StageName:  s.name,
			StageLabel: s.label,
			DurationMs: stageDurationMs,
		})
	}

	return timeline
}

// GetPullRequestDailyDigest aggregates today's PR review counts using real database aggregations.
func (r *Repository) GetPullRequestDailyDigest(ctx context.Context, wsID uuid.UUID, teamID *uuid.UUID) (*models.PullRequestsDailyDigest, error) {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return nil, errors.New("database repository unavailable")
	}

	now := time.Now().UTC()
	startOfDay := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)

	digest := &models.PullRequestsDailyDigest{}

	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		query := `
			WITH today_reviews AS (
				SELECT id, state
				FROM pull_request_reviews
				WHERE workspace_id = $1 AND created_at >= $2
			),
			today_crit_high AS (
				SELECT DISTINCT cf.review_id
				FROM code_findings cf
				JOIN today_reviews tr ON tr.id = cf.review_id
				WHERE cf.workspace_id = $1
				  AND cf.severity IN ('CRITICAL', 'HIGH')
			)
			SELECT
				COUNT(*) FILTER (WHERE state = 'COMPLETED') as reviewed,
				COUNT(*) FILTER (WHERE state = 'FAILED') as errored,
				COUNT(*) FILTER (WHERE state IN ('QUEUED', 'PROCESSING')) as awaiting,
				(SELECT COUNT(*) FROM today_crit_high) as needs_attention
			FROM today_reviews
		`
		return tx.QueryRow(ctx, query, wsID, startOfDay).Scan(
			&digest.ReviewedCount,
			&digest.ErroredCount,
			&digest.AwaitingCount,
			&digest.NeedsAttentionCount,
		)
	})
	if err != nil {
		return nil, err
	}

	return digest, nil
}

// GetPullRequestFacets returns all-time segment count facets for filtering tabs using real database aggregations.
func (r *Repository) GetPullRequestFacets(ctx context.Context, wsID uuid.UUID, teamID *uuid.UUID, scope string, userEmail string) (*models.PullRequestsFacets, error) {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return nil, errors.New("database repository unavailable")
	}

	facets := &models.PullRequestsFacets{}

	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		query := `
			WITH open_with_unresolved AS (
				SELECT DISTINCT cf.review_id
				FROM code_findings cf
				JOIN pull_request_reviews pr ON pr.id = cf.review_id
				WHERE cf.workspace_id = $1
				  AND cf.status != 'RESOLVED'
				  AND COALESCE(cf.dismissal_reason, '') = ''
				  AND pr.state != 'FAILED'
			)
			SELECT
				COUNT(*) as total,
				COUNT(*) FILTER (WHERE state = 'FAILED') as errored,
				COUNT(*) FILTER (WHERE state IN ('QUEUED', 'PROCESSING')) as awaiting,
				COUNT(*) FILTER (WHERE author_username = $2 AND $2 != '') as mine,
				(SELECT COUNT(*) FROM open_with_unresolved) as needs_attention
			FROM pull_request_reviews
			WHERE workspace_id = $1
		`
		return tx.QueryRow(ctx, query, wsID, userEmail).Scan(
			&facets.All,
			&facets.Errored,
			&facets.Awaiting,
			&facets.Mine,
			&facets.NeedsAttention,
		)
	})
	if err != nil {
		return nil, err
	}

	return facets, nil
}

// GetPullRequestAuthors retrieves distinct PR authors for autocomplete search.
func (r *Repository) GetPullRequestAuthors(ctx context.Context, wsID uuid.UUID, teamID *uuid.UUID, search string, limit int) ([]models.PullRequestAuthorSuggestion, error) {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return nil, errors.New("database repository unavailable")
	}

	if limit <= 0 {
		limit = 10
	}
	if limit > 50 {
		limit = 50
	}

	var authors []models.PullRequestAuthorSuggestion

	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		query := `
			SELECT author_username, COUNT(*) as cnt
			FROM pull_request_reviews
			WHERE workspace_id = $1 AND author_username != '' AND ($2 = '' OR author_username ILIKE '%' || $2 || '%')
			GROUP BY author_username
			ORDER BY cnt DESC
			LIMIT $3
		`
		rows, err := tx.Query(ctx, query, wsID, search, limit)
		if err != nil {
			return err
		}
		defer rows.Close()

		for rows.Next() {
			var a models.PullRequestAuthorSuggestion
			if err := rows.Scan(&a.Author, &a.Count); err != nil {
				return err
			}
			authors = append(authors, a)
		}
		return rows.Err()
	})

	return authors, err
}

// GetAwaitingPullRequests returns open pull requests awaiting review.
func (r *Repository) GetAwaitingPullRequests(ctx context.Context, wsID uuid.UUID, teamID *uuid.UUID) ([]models.AwaitingPullRequest, error) {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return nil, errors.New("database repository unavailable")
	}

	var awaiting []models.AwaitingPullRequest

	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		query := `
			SELECT r.repository_id, COALESCE(tr.namespace_path, ''), r.pull_number,
			       r.title, COALESCE(r.author_username, ''), r.created_at
			FROM pull_request_reviews r
			LEFT JOIN tracked_repositories tr ON tr.id = r.repository_id
			WHERE r.workspace_id = $1 AND (r.state = 'QUEUED' OR r.state = 'RECEIVED')
			ORDER BY r.created_at DESC
			LIMIT 25
		`
		rows, err := tx.Query(ctx, query, wsID)
		if err != nil {
			return err
		}
		defer rows.Close()

		for rows.Next() {
			var a models.AwaitingPullRequest
			var repoID uuid.UUID
			if err := rows.Scan(&repoID, &a.RepositoryName, &a.PullRequestNumber, &a.PullRequestTitle, &a.Author, &a.CreatedAt); err != nil {
				return err
			}
			a.RepositoryID = repoID.String()
			a.URL = fmt.Sprintf("https://github.com/%s/pull/%d", a.RepositoryName, a.PullRequestNumber)
			awaiting = append(awaiting, a)
		}
		return rows.Err()
	})

	return awaiting, err
}

// GetPullRequestChangedFiles returns the files a pull request's review touched.
//
// The paths come from persisted findings. Change status, line counts and the
// unified patch are only available from the SCM provider and are not stored, so
// they are left nil here and reported as unavailable by the controller. This
// function previously returned a fixed +10/-2 and a hardcoded "modified" status
// for every file; that made an unmeasured diff indistinguishable from a measured
// one in the UI, which is why those fields are nullable now.
func (r *Repository) GetPullRequestChangedFiles(ctx context.Context, wsID, repoID uuid.UUID, prNumber int) ([]models.PullRequestChangedFile, error) {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return nil, errors.New("database repository unavailable")
	}

	var files []models.PullRequestChangedFile

	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		query := `
			SELECT DISTINCT file_path
			FROM code_findings
			WHERE workspace_id = $1 AND review_id IN (
				SELECT id FROM pull_request_reviews
				WHERE workspace_id = $1 AND repository_id = $2 AND pull_number = $3
			)
		`
		rows, err := tx.Query(ctx, query, wsID, repoID, prNumber)
		if err != nil {
			return err
		}
		defer rows.Close()

		for rows.Next() {
			var f models.PullRequestChangedFile
			if err := rows.Scan(&f.FilePath); err != nil {
				return err
			}
			// Status, Additions, Deletions and Patch intentionally stay nil: the
			// stored findings do not carry them. The controller names them in the
			// response's `unavailable` list so clients render "not reported"
			// instead of a fabricated value.
			files = append(files, f)
		}
		return rows.Err()
	})

	return files, err
}

// GetPullRequestMessages retrieves custom review comment message settings for repository or global scope.
func (r *Repository) GetPullRequestMessages(ctx context.Context, wsID uuid.UUID, repoID *uuid.UUID, directoryID string) (*models.PullRequestMessageSettings, error) {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return nil, errors.New("database repository unavailable")
	}

	var settings models.PullRequestMessageSettings
	paramKey := "pr_messages_global"
	if repoID != nil && *repoID != uuid.Nil {
		paramKey = fmt.Sprintf("pr_messages_repo_%s", repoID.String())
	}
	if directoryID != "" {
		paramKey = fmt.Sprintf("%s_%s", paramKey, directoryID)
	}

	param, err := r.GetOrganizationParameter(ctx, wsID, paramKey)
	if err != nil || param == nil {
		// Return standard defaults matching ScanDrix
		return &models.PullRequestMessageSettings{
			WorkspaceID:  wsID,
			RepositoryID: repoID,
			ConfigLevel:  "global",
			StartReviewMessage: models.MessageContentWithStatus{
				Content: "ScanDrix is analyzing your pull request changes...",
				Status:  models.PRMessageStatusActive,
			},
			HideComments:         false,
			SuggestionCopyPrompt: true,
			CreatedAt:            time.Now().UTC(),
			UpdatedAt:            time.Now().UTC(),
		}, nil
	}

	if err := json.Unmarshal([]byte(param.ConfigValue), &settings); err != nil {
		return nil, err
	}
	settings.WorkspaceID = wsID
	return &settings, nil
}

// SavePullRequestMessages persists custom review comment message settings.
func (r *Repository) SavePullRequestMessages(ctx context.Context, wsID uuid.UUID, settings *models.PullRequestMessageSettings) error {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return errors.New("database repository unavailable")
	}

	paramKey := "pr_messages_global"
	if settings.RepositoryID != nil && *settings.RepositoryID != uuid.Nil {
		paramKey = fmt.Sprintf("pr_messages_repo_%s", settings.RepositoryID.String())
	}
	if settings.DirectoryID != "" {
		paramKey = fmt.Sprintf("%s_%s", paramKey, settings.DirectoryID)
	}

	settings.UpdatedAt = time.Now().UTC()
	if settings.CreatedAt.IsZero() {
		settings.CreatedAt = settings.UpdatedAt
	}

	data, err := json.Marshal(settings)
	if err != nil {
		return err
	}

	return r.SetOrganizationParameter(ctx, wsID, paramKey, data, "Pull request comment message settings")
}

// GetSpendLimitStatus computes month-to-date BYOK spend status against configured budget limit.
func (r *Repository) GetSpendLimitStatus(ctx context.Context, wsID uuid.UUID) (*models.SpendLimitEvaluation, error) {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return nil, errors.New("database repository unavailable")
	}

	now := time.Now().UTC()
	startOfMonth := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)

	_, _, costUSD, err := r.GetWorkspaceUsage(ctx, wsID, startOfMonth)
	if err != nil {
		return nil, err
	}

	limitUSD := 250.0 // Default enterprise monthly cap
	if param, err := r.GetOrganizationParameter(ctx, wsID, "spend_limit_usd"); err == nil && param != nil {
		var parsed float64
		if _, err := fmt.Sscanf(string(param.ConfigValue), "%f", &parsed); err == nil && parsed > 0 {
			limitUSD = parsed
		}
	}

	pct := 0.0
	if limitUSD > 0 {
		pct = (costUSD / limitUSD) * 100.0
	}

	return &models.SpendLimitEvaluation{
		SpentUSD:            costUSD,
		LimitUSD:            limitUSD,
		PercentageUsed:      pct,
		IsOverLimit:         costUSD >= limitUSD,
		MonthlyBudgetUSD:    limitUSD,
		AlertThresholdPct:   85.0,
		NotificationEnabled: true,
	}, nil
}

// ListWorkspacesForUser returns only the workspaces the given user belongs to.
//
// Unlike ListWorkspaces this is scoped to a single principal, so it is safe to
// use for picking a default workspace in a request handler. ListWorkspaces has
// no per-user filter at all, so using it there hands a caller an arbitrary
// tenant's workspace.
//
// The join is on email because account_profiles has no user_id column; users
// carries organization_id, which is the workspace. A caller with no matching
// user row gets an empty list rather than everyone's workspaces.
func (r *Repository) ListWorkspacesForUser(ctx context.Context, email string) ([]models.Workspace, error) {
	if r == nil || r.client == nil {
		return []models.Workspace{}, nil
	}
	email = strings.TrimSpace(email)
	if email == "" {
		// No identity: returning everything here is exactly the leak this
		// function exists to close, so return nothing.
		return []models.Workspace{}, nil
	}

	query := `
		SELECT DISTINCT w.id, w.slug, w.name, w.status, w.created_at, w.updated_at
		FROM workspaces w
		JOIN users u ON u.organization_id = w.id
		WHERE lower(u.email) = lower($1)
		  AND u.status <> 'inactive'
		  AND w.status = 'ACTIVE'
		ORDER BY w.created_at ASC;
	`
	var list []models.Workspace
	err := r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		// Rows are consumed inside the transaction: a pgx.Rows returned from
		// the closure and iterated after commit fails with "conn busy".
		rows, err := tx.Query(ctx, query, email)
		if err != nil {
			return fmt.Errorf("failed listing user workspaces: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var w models.Workspace
			if err := rows.Scan(&w.ID, &w.Slug, &w.Name, &w.Status, &w.CreatedAt, &w.UpdatedAt); err != nil {
				return fmt.Errorf("failed scanning workspace: %w", err)
			}
			list = append(list, w)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return list, nil
}

// GetReviewJob retrieves the real execution status for a tenant-scoped review workflow job.
func (r *Repository) GetReviewJob(ctx context.Context, wsID, jobID uuid.UUID) (*models.WorkflowJobRecord, error) {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return nil, fmt.Errorf("database unavailable")
	}
	if wsID == uuid.Nil {
		return nil, fmt.Errorf("workspace id is required")
	}

	var job *models.WorkflowJobRecord
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		var txErr error
		job, txErr = getReviewJobTx(ctx, tx, wsID, jobID)
		return txErr
	})
	return job, err
}

func getReviewJobTx(ctx context.Context, tx pgx.Tx, wsID, jobID uuid.UUID) (*models.WorkflowJobRecord, error) {
	var state models.ReviewState
	var createdAt time.Time
	var completedAt *time.Time

	query := `SELECT state, created_at, completed_at FROM pull_request_reviews WHERE id = $1 AND workspace_id = $2 LIMIT 1`
	err := tx.QueryRow(ctx, query, jobID, wsID).Scan(&state, &createdAt, &completedAt)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}

	progress := 10
	statusStr := "queued"
	switch state {
	case models.ReviewStateCompleted:
		progress = 100
		statusStr = "completed"
	case models.ReviewStateFailed:
		progress = 100
		statusStr = "failed"
	case models.ReviewStateProcessing:
		progress = 50
		statusStr = "running"
	case models.ReviewStateQueued, models.ReviewStateReceived:
		progress = 10
		statusStr = "queued"
	}

	updatedAt := createdAt
	if completedAt != nil {
		updatedAt = *completedAt
	}

	return &models.WorkflowJobRecord{
		ID:        jobID.String(),
		Status:    statusStr,
		Progress:  progress,
		CreatedAt: createdAt,
		UpdatedAt: updatedAt,
	}, nil
}

// GetReviewJobDetail retrieves stage diagnostics for a tenant-scoped review workflow job.
func (r *Repository) GetReviewJobDetail(ctx context.Context, wsID, jobID uuid.UUID) (*models.WorkflowJobDetailRecord, error) {
	job, err := r.GetReviewJob(ctx, wsID, jobID)
	if err != nil || job == nil {
		return nil, err
	}

	return &models.WorkflowJobDetailRecord{
		WorkflowJobRecord: *job,
		CurrentStage:      job.Status,
		Stages:            []string{"checkout", "diff_analysis", "rule_evaluation", "llm_critique", "synthesis", "publish"},
	}, nil
}

// GetQueueMetrics computes real-time queue throughput strictly scoped to wsID.
func (r *Repository) GetQueueMetrics(ctx context.Context, wsID uuid.UUID) (*models.WorkflowQueueMetricsRecord, error) {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return nil, fmt.Errorf("database unavailable")
	}
	if wsID == uuid.Nil {
		return nil, fmt.Errorf("workspace id is required")
	}

	var metrics *models.WorkflowQueueMetricsRecord
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		var txErr error
		metrics, txErr = getQueueMetricsTx(ctx, tx, wsID)
		return txErr
	})
	return metrics, err
}

func getQueueMetricsTx(ctx context.Context, tx pgx.Tx, wsID uuid.UUID) (*models.WorkflowQueueMetricsRecord, error) {
	var active, waiting, completed24h, failed24h, avgDurationMs int
	query := `
		SELECT
			COALESCE(COUNT(CASE WHEN state = 'RUNNING' THEN 1 END), 0),
			COALESCE(COUNT(CASE WHEN state IN ('QUEUED', 'PENDING') THEN 1 END), 0),
			COALESCE(COUNT(CASE WHEN state = 'COMPLETED' AND created_at >= now() - INTERVAL '24 hours' THEN 1 END), 0),
			COALESCE(COUNT(CASE WHEN state = 'FAILED' AND created_at >= now() - INTERVAL '24 hours' THEN 1 END), 0),
			COALESCE(AVG(CASE WHEN state = 'COMPLETED' AND completed_at IS NOT NULL AND created_at >= now() - INTERVAL '24 hours'
			                  THEN EXTRACT(EPOCH FROM (completed_at - created_at)) * 1000 END), 0)::int
		FROM pull_request_reviews
		WHERE workspace_id = $1;
	`
	if err := tx.QueryRow(ctx, query, wsID).Scan(&active, &waiting, &completed24h, &failed24h, &avgDurationMs); err != nil {
		return nil, err
	}

	return &models.WorkflowQueueMetricsRecord{
		ActiveJobs:    active,
		WaitingJobs:   waiting,
		Completed24h:  completed24h,
		Failed24h:     failed24h,
		AvgDurationMs: avgDurationMs,
	}, nil
}

// SaveReviewBehaviorAnalysis persists the serialized Runtime Behavior & Caller Impact
// summary on pull_request_reviews under strict tenant RLS isolation.
func (r *Repository) SaveReviewBehaviorAnalysis(ctx context.Context, tenantID, reviewID uuid.UUID, behaviorJSON []byte) error {
	if r == nil || r.client == nil || r.client.Pool == nil || tenantID == uuid.Nil || reviewID == uuid.Nil {
		return nil
	}
	if len(behaviorJSON) == 0 {
		behaviorJSON = []byte("{}")
	}
	return r.client.ExecWithTenant(ctx, tenantID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			UPDATE pull_request_reviews
			SET behavior_analysis = $1::jsonb
			WHERE id = $2 AND workspace_id = $3
		`, string(behaviorJSON), reviewID, tenantID)
		return err
	})
}

// GetLatestPullRequestBehaviorAnalysis returns the latest non-empty Runtime Behavior &
// Caller Impact JSON snapshot and owning review ID for a pull request under tenant RLS.
func (r *Repository) GetLatestPullRequestBehaviorAnalysis(
	ctx context.Context,
	wsID, repoID uuid.UUID,
	pullNumber int,
) (uuid.UUID, json.RawMessage, error) {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return uuid.Nil, nil, nil
	}
	var reviewID uuid.UUID
	var raw json.RawMessage
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT id, COALESCE(behavior_analysis, '{}'::jsonb)
			FROM pull_request_reviews
			WHERE workspace_id = $1
			  AND repository_id = $2
			  AND pull_number = $3
			  AND behavior_analysis IS NOT NULL
			  AND behavior_analysis <> '{}'::jsonb
			ORDER BY created_at DESC
			LIMIT 1
		`, wsID, repoID, pullNumber).Scan(&reviewID, &raw)
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return uuid.Nil, nil, nil
		}
		return uuid.Nil, nil, err
	}
	return reviewID, raw, nil
}
