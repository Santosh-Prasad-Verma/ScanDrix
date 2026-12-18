// Package database provides PostgreSQL data access implementations.

package database

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/scandrix/backend/internal/cache"
	"github.com/scandrix/backend/internal/security/kms"
	"github.com/scandrix/backend/pkg/models"
	"strings"
	"time"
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
		SELECT id, slug, name, status,
		       COALESCE(zero_retention_enabled, false),
		       COALESCE(enforce_mfa, false),
		       created_at, updated_at
		FROM workspaces
		WHERE id = $1
	`
	// The workspace id is the tenant id, so this self-scopes without changing
	// the signature: RLS admits the row because id = app.current_tenant_id.
	var ws models.Workspace
	err := r.client.ExecWithTenant(ctx, id, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, query, id).Scan(
			&ws.ID, &ws.Slug, &ws.Name, &ws.Status,
			&ws.ZeroRetentionEnabled, &ws.EnforceMFA,
			&ws.CreatedAt, &ws.UpdatedAt,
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

// SetWorkspaceZeroRetention toggles opt-in Zero Data Retention for workspace id under tenant RLS.
func (r *Repository) SetWorkspaceZeroRetention(ctx context.Context, id uuid.UUID, enabled bool) error {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return fmt.Errorf("database unavailable")
	}
	err := r.client.ExecWithTenant(ctx, id, func(tx pgx.Tx) error {
		_, execErr := tx.Exec(ctx, `UPDATE workspaces SET zero_retention_enabled = $1, updated_at = now() WHERE id = $2`, enabled, id)
		return execErr
	})
	if err == nil {
		r.InvalidateWorkspaceCache(ctx, id, "meta", "plan_details", "capabilities", "checklist")
	}
	return err
}

// SetWorkspaceEnforceMFA toggles workspace-wide mandatory MFA enforcement under tenant RLS.
func (r *Repository) SetWorkspaceEnforceMFA(ctx context.Context, id uuid.UUID, enforce bool) error {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return fmt.Errorf("database unavailable")
	}
	err := r.client.ExecWithTenant(ctx, id, func(tx pgx.Tx) error {
		_, execErr := tx.Exec(ctx, `UPDATE workspaces SET enforce_mfa = $1, updated_at = now() WHERE id = $2`, enforce, id)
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
