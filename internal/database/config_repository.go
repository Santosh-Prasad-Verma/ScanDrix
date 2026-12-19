// ═══════════════════════════════════════════════════════════════
// ScanDrix AI - Enterprise Database Access Layer
// File: config_repository.go
// ═══════════════════════════════════════════════════════════════

package database

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/scandrix/backend/internal/cache"
	"github.com/scandrix/backend/pkg/models"
	"strings"
	"time"
)

// GetTrackedRepositoryByID returns one tracked repository scoped to its workspace.
//
// The workspace id is part of the predicate, not merely the row id, so a caller
// cannot read a repository belonging to another workspace by guessing its id.
func (r *Repository) GetTrackedRepositoryByID(ctx context.Context, wsID, repositoryID uuid.UUID) (*models.TrackedRepository, error) {
	if r == nil || r.client == nil {
		return nil, fmt.Errorf("database unavailable")
	}

	query := `
		SELECT id, workspace_id, provider, external_id, namespace_path, default_branch, is_active, created_at, updated_at
		FROM tracked_repositories
		WHERE workspace_id = $1 AND id = $2
		LIMIT 1;
	`
	var tr models.TrackedRepository
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, query, wsID, repositoryID).Scan(
			&tr.ID, &tr.WorkspaceID, &tr.Provider, &tr.ExternalID, &tr.NamespacePath,
			&tr.DefaultBranch, &tr.IsActive, &tr.CreatedAt, &tr.UpdatedAt,
		)
	})
	if err != nil {
		return nil, err
	}
	return &tr, nil
}

// ListTrackedRepositories lists all monitored repositories for a workspace.
// GetTrackedRepositoryByNamespace resolves a provider + namespace to its
// tracked repository row.
//
// The review pipeline needs the repository id, not just the workspace: the
// pull_request_reviews.repository_id foreign key points at tracked_repositories,
// so a review inserted with a nil repository id violates the constraint and no
// review row is ever persisted.
func (r *Repository) GetTrackedRepositoryByNamespace(ctx context.Context, provider models.SCMProvider, namespacePath string) (*models.TrackedRepository, error) {
	if r == nil || r.client == nil {
		return nil, fmt.Errorf("database unavailable")
	}

	query := `
		SELECT id, workspace_id, provider, external_id, namespace_path, default_branch, is_active, created_at, updated_at
		FROM tracked_repositories
		WHERE provider = $1 AND namespace_path = $2 AND is_active = TRUE
		LIMIT 1;
	`
	var tr models.TrackedRepository
	// Reverse lookup with no tenant in hand: this is what supplies the tenant.
	err := r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, query, string(provider), namespacePath).Scan(
			&tr.ID, &tr.WorkspaceID, &tr.Provider, &tr.ExternalID, &tr.NamespacePath,
			&tr.DefaultBranch, &tr.IsActive, &tr.CreatedAt, &tr.UpdatedAt,
		)
	})
	if err != nil {
		return nil, fmt.Errorf("no tracked repository for %s/%s: %w", provider, namespacePath, err)
	}
	return &tr, nil
}

// GetTrackedRepositoryByWorkspaceAndNamespace resolves a provider + namespace
// strictly within the caller/installation workspace so multi-workspace repos
// cannot leak or hijack webhooks across tenants.
func (r *Repository) GetTrackedRepositoryByWorkspaceAndNamespace(ctx context.Context, wsID uuid.UUID, provider models.SCMProvider, namespacePath string) (*models.TrackedRepository, error) {
	if r == nil || r.client == nil {
		return nil, fmt.Errorf("database unavailable")
	}
	if wsID == uuid.Nil {
		return nil, fmt.Errorf("workspace id required")
	}

	query := `
		SELECT id, workspace_id, provider, external_id, namespace_path, default_branch, is_active, created_at, updated_at
		FROM tracked_repositories
		WHERE workspace_id = $1 AND provider = $2 AND namespace_path = $3 AND is_active = TRUE
		ORDER BY updated_at DESC
		LIMIT 1;
	`
	var tr models.TrackedRepository
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, query, wsID, string(provider), namespacePath).Scan(
			&tr.ID, &tr.WorkspaceID, &tr.Provider, &tr.ExternalID, &tr.NamespacePath,
			&tr.DefaultBranch, &tr.IsActive, &tr.CreatedAt, &tr.UpdatedAt,
		)
	})
	if err != nil {
		return nil, fmt.Errorf("no tracked repository for workspace %s %s/%s: %w", wsID, provider, namespacePath, err)
	}
	return &tr, nil
}

func (r *Repository) ListTrackedRepositories(ctx context.Context, wsID uuid.UUID) ([]models.TrackedRepository, error) {
	if r == nil || r.client == nil {
		return []models.TrackedRepository{}, nil
	}

	cKey := wsCacheKey(wsID, "tracked_repos")
	if cached, ok := cache.GetJSON[[]models.TrackedRepository](ctx, r.cache, cKey); ok {
		return cached, nil
	}

	// is_active is filtered so this agrees with
	// PostgresTrackedRepositoryReader.ListTrackedRepositories. Untracking a
	// repository (UntrackRepository) clears is_active, and without this filter a
	// deleted repository kept appearing in repo listings, cockpit dashboards and
	// language detection.
	query := `
		SELECT id, workspace_id, provider, external_id, namespace_path, default_branch, is_active, created_at, updated_at
		FROM tracked_repositories
		WHERE workspace_id = $1 AND is_active = true
		ORDER BY namespace_path ASC;
	`

	var repos []models.TrackedRepository
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, query, wsID)
		if err != nil {
			return err
		}
		defer rows.Close()

		for rows.Next() {
			var repo models.TrackedRepository
			if err := rows.Scan(
				&repo.ID, &repo.WorkspaceID, &repo.Provider, &repo.ExternalID,
				&repo.NamespacePath, &repo.DefaultBranch, &repo.IsActive,
				&repo.CreatedAt, &repo.UpdatedAt,
			); err != nil {
				return err
			}
			repos = append(repos, repo)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, fmt.Errorf("failed listing tracked repositories: %w", err)
	}
	if repos == nil {
		repos = []models.TrackedRepository{}
	}
	cache.SetJSON(ctx, r.cache, cKey, repos, 30*time.Second)
	return repos, nil
}

func isNumericID(s string) bool {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return false
	}
	for i := 0; i < len(trimmed); i++ {
		if trimmed[i] < '0' || trimmed[i] > '9' {
			return false
		}
	}
	return true
}

// TrackRepository registers or updates a monitored repository.
func (r *Repository) TrackRepository(ctx context.Context, wsID uuid.UUID, provider models.SCMProvider, externalID, namespacePath, defaultBranch string) (*models.TrackedRepository, error) {
	if r == nil || r.client == nil {
		return nil, fmt.Errorf("database unavailable")
	}

	if defaultBranch == "" {
		defaultBranch = "main"
	}
	repo := &models.TrackedRepository{
		ID:            uuid.New(),
		WorkspaceID:   wsID,
		Provider:      provider,
		ExternalID:    externalID,
		NamespacePath: namespacePath,
		DefaultBranch: defaultBranch,
		IsActive:      true,
		CreatedAt:     time.Now().UTC(),
		UpdatedAt:     time.Now().UTC(),
	}

	if !isIgnorableSCMExternalID(externalID) {
		var conflictWS uuid.UUID
		var conflictName string
		checkErr := r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
			qErr := tx.QueryRow(ctx, `
				SELECT tr.workspace_id, COALESCE(w.name, '')
				FROM tracked_repositories tr
				LEFT JOIN workspaces w ON w.id = tr.workspace_id
				WHERE tr.provider = $1
				  AND tr.external_id = $2
				  AND tr.is_active = TRUE
				  AND tr.workspace_id <> $3
				LIMIT 1
			`, string(provider), externalID, wsID).Scan(&conflictWS, &conflictName)
			if qErr != nil && !errors.Is(qErr, pgx.ErrNoRows) {
				return qErr
			}
			return nil
		})
		if checkErr != nil {
			return nil, fmt.Errorf("failed checking repository ownership: %w", checkErr)
		}
		if conflictWS != uuid.Nil {
			return nil, &SCMConflictError{
				BaseErr:       ErrRepositoryTrackedOtherWorkspace,
				Provider:      string(provider),
				ResourceType:  "repository",
				WorkspaceID:   conflictWS,
				WorkspaceName: conflictName,
			}
		}
	}

	var res models.TrackedRepository
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		// Reuse an existing row for the same (workspace_id, provider, lower(namespace_path))
		// so mixing numeric provider IDs and "owner/repo" slugs never creates duplicate rows.
		if trimmedNS := strings.TrimSpace(namespacePath); trimmedNS != "" {
			var existingID uuid.UUID
			var existingExtID string
			matchErr := tx.QueryRow(ctx, `
				SELECT id, external_id
				FROM tracked_repositories
				WHERE workspace_id = $1
				  AND provider = $2
				  AND lower(namespace_path) = lower($3)
				ORDER BY is_active DESC, (external_id ~ '^[0-9]+$') DESC, created_at ASC
				LIMIT 1;
			`, wsID, string(provider), trimmedNS).Scan(&existingID, &existingExtID)
			if matchErr != nil && !errors.Is(matchErr, pgx.ErrNoRows) {
				return matchErr
			}
			if existingID != uuid.Nil {
				nextExtID := existingExtID
				if isNumericID(externalID) && !isNumericID(existingExtID) {
					nextExtID = externalID
				} else if existingExtID == "" {
					nextExtID = externalID
				}
				return tx.QueryRow(ctx, `
					UPDATE tracked_repositories
					SET external_id = CASE
					        WHEN $3 <> external_id AND NOT EXISTS (
					            SELECT 1 FROM tracked_repositories other
					            WHERE other.workspace_id = $1
					              AND other.provider = $2
					              AND other.external_id = $3
					              AND other.id <> $4
					        ) THEN $3
					        ELSE external_id
					    END,
					    namespace_path = $5,
					    default_branch = $6,
					    is_active = TRUE,
					    is_tracked = TRUE,
					    updated_at = $7
					WHERE workspace_id = $1 AND id = $4
					RETURNING id, workspace_id, provider, external_id, namespace_path, default_branch, is_active, created_at, updated_at;
				`, wsID, string(provider), nextExtID, existingID, trimmedNS, repo.DefaultBranch, repo.UpdatedAt).
					Scan(&res.ID, &res.WorkspaceID, &res.Provider, &res.ExternalID, &res.NamespacePath, &res.DefaultBranch, &res.IsActive, &res.CreatedAt, &res.UpdatedAt)
			}
		}

		query := `
			INSERT INTO tracked_repositories (id, workspace_id, provider, external_id, namespace_path, default_branch, is_active, is_tracked, created_at, updated_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, TRUE, $8, $9)
			ON CONFLICT (workspace_id, provider, external_id) DO UPDATE
			SET namespace_path = EXCLUDED.namespace_path, default_branch = EXCLUDED.default_branch, is_active = EXCLUDED.is_active, is_tracked = TRUE, updated_at = EXCLUDED.updated_at
			RETURNING id, workspace_id, provider, external_id, namespace_path, default_branch, is_active, created_at, updated_at;
		`
		return tx.QueryRow(ctx, query,
			repo.ID, repo.WorkspaceID, string(repo.Provider), repo.ExternalID,
			repo.NamespacePath, repo.DefaultBranch, repo.IsActive, repo.CreatedAt, repo.UpdatedAt,
		).Scan(&res.ID, &res.WorkspaceID, &res.Provider, &res.ExternalID, &res.NamespacePath, &res.DefaultBranch, &res.IsActive, &res.CreatedAt, &res.UpdatedAt)
	})
	if err != nil {
		if isUniqueViolation(err) {
			return nil, &SCMConflictError{
				BaseErr:      ErrRepositoryTrackedOtherWorkspace,
				Provider:     string(provider),
				ResourceType: "repository",
			}
		}
		return nil, fmt.Errorf("failed tracking repository: %w", err)
	}
	if !isIgnorableSCMExternalID(externalID) {
		_, _, _ = r.ClaimTrialSCMIdentities(ctx, wsID, []SCMIdentityClaim{
			{Provider: string(provider), IdentityType: "repository", ExternalID: externalID},
		})
	}
	r.InvalidateWorkspaceCache(ctx, wsID, "tracked_repos", "repo_count", "integrations_view", "checklist", "analytics:overview")
	return &res, nil
}

type cachedWorkspaceParameters struct {
	ReviewParams json.RawMessage `json:"review_params"`
	OrgParams    json.RawMessage `json:"org_params"`
}

// GetWorkspaceParameters loads the review and organization parameters JSON payloads.
func (r *Repository) GetWorkspaceParameters(ctx context.Context, wsID uuid.UUID) (reviewParams, orgParams []byte, err error) {
	if r == nil || r.client == nil {
		return []byte("{}"), []byte("{}"), nil
	}

	cKey := wsCacheKey(wsID, "workspace_params")
	if cKey != "" {
		if cached, ok := cache.GetJSON[cachedWorkspaceParameters](ctx, r.cache, cKey); ok {
			rev := []byte(cached.ReviewParams)
			if len(rev) == 0 {
				rev = []byte("{}")
			}
			org := []byte(cached.OrgParams)
			if len(org) == 0 {
				org = []byte("{}")
			}
			return rev, org, nil
		}
	}

	query := `SELECT review_params, org_params FROM workspace_parameters WHERE workspace_id = $1;`
	err = r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		row := tx.QueryRow(ctx, query, wsID)
		return row.Scan(&reviewParams, &orgParams)
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			reviewParams = []byte("{}")
			orgParams = []byte("{}")
			if cKey != "" {
				cache.SetJSON(ctx, r.cache, cKey, cachedWorkspaceParameters{
					ReviewParams: reviewParams,
					OrgParams:    orgParams,
				}, 60*time.Second)
			}
			return reviewParams, orgParams, nil
		}
		return nil, nil, err
	}
	if len(reviewParams) == 0 {
		reviewParams = []byte("{}")
	}
	if len(orgParams) == 0 {
		orgParams = []byte("{}")
	}
	if cKey != "" {
		cache.SetJSON(ctx, r.cache, cKey, cachedWorkspaceParameters{
			ReviewParams: reviewParams,
			OrgParams:    orgParams,
		}, 60*time.Second)
	}
	return reviewParams, orgParams, nil
}

// UpdateWorkspaceReviewParameters stores updated review settings.
func (r *Repository) UpdateWorkspaceReviewParameters(ctx context.Context, wsID uuid.UUID, reviewParams []byte) error {
	if r == nil || r.client == nil {
		return fmt.Errorf("database unavailable")
	}

	query := `
		INSERT INTO workspace_parameters (workspace_id, review_params, org_params, updated_at)
		VALUES ($1, $2::jsonb, '{}'::jsonb, now())
		ON CONFLICT (workspace_id) DO UPDATE
		SET review_params = EXCLUDED.review_params, updated_at = now();
	`
	if len(reviewParams) == 0 {
		reviewParams = []byte("{}")
	}
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, query, wsID, string(reviewParams))
		return err
	})
	if err == nil {
		r.InvalidateWorkspaceCache(ctx, wsID, "workspace_params", "checklist")
	}
	return err
}

// UpdateWorkspaceOrgParameters stores updated organizational governance thresholds.
func (r *Repository) UpdateWorkspaceOrgParameters(ctx context.Context, wsID uuid.UUID, orgParams []byte) error {
	if r == nil || r.client == nil {
		return fmt.Errorf("database unavailable")
	}

	query := `
		INSERT INTO workspace_parameters (workspace_id, review_params, org_params, updated_at)
		VALUES ($1, '{}'::jsonb, $2::jsonb, now())
		ON CONFLICT (workspace_id) DO UPDATE
		SET org_params = EXCLUDED.org_params, updated_at = now();
	`
	if len(orgParams) == 0 {
		orgParams = []byte("{}")
	}
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, query, wsID, string(orgParams))
		return err
	})
	if err == nil {
		r.InvalidateWorkspaceCache(ctx, wsID, "workspace_params", "checklist")
	}
	return err
}

// ListNotificationChannels retrieves configured alert destinations.
func (r *Repository) ListNotificationChannels(ctx context.Context, wsID uuid.UUID) ([]models.NotificationChannel, error) {
	if r == nil || r.client == nil {
		return []models.NotificationChannel{}, nil
	}

	query := `
		SELECT id, workspace_id, type, target, severity, enabled, created_at
		FROM notification_channels
		WHERE workspace_id = $1
		ORDER BY created_at ASC;
	`
	var channels []models.NotificationChannel
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, query, wsID)
		if err != nil {
			return err
		}
		defer rows.Close()

		for rows.Next() {
			var ch models.NotificationChannel
			if err := rows.Scan(&ch.ID, &ch.WorkspaceID, &ch.Type, &ch.Target, &ch.Severity, &ch.Enabled, &ch.CreatedAt); err != nil {
				return err
			}
			channels = append(channels, ch)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, fmt.Errorf("failed listing channels: %w", err)
	}
	return channels, nil
}

// CreateNotificationChannel creates a new alert destination.
func (r *Repository) CreateNotificationChannel(ctx context.Context, wsID uuid.UUID, chType, target string, severity models.FindingSeverity) (*models.NotificationChannel, error) {
	if r == nil || r.client == nil {
		return nil, fmt.Errorf("database unavailable")
	}

	ch := &models.NotificationChannel{
		ID:          uuid.New(),
		WorkspaceID: wsID,
		Type:        chType,
		Target:      target,
		Severity:    severity,
		Enabled:     true,
		CreatedAt:   time.Now().UTC(),
	}

	query := `
		INSERT INTO notification_channels (id, workspace_id, type, target, severity, enabled, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		RETURNING id, workspace_id, type, target, severity, enabled, created_at;
	`

	var res models.NotificationChannel
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, query, ch.ID, ch.WorkspaceID, ch.Type, ch.Target, string(ch.Severity), ch.Enabled, ch.CreatedAt).
			Scan(&res.ID, &res.WorkspaceID, &res.Type, &res.Target, &res.Severity, &res.Enabled, &res.CreatedAt)
	})
	if err != nil {
		return nil, fmt.Errorf("failed creating channel: %w", err)
	}
	return &res, nil
}

// UpdateNotificationChannel updates an alert destination scoped strictly to the tenant workspace.
func (r *Repository) UpdateNotificationChannel(ctx context.Context, wsID, channelID uuid.UUID, target string, severity models.FindingSeverity, enabled *bool) (*models.NotificationChannel, error) {
	if r == nil || r.client == nil {
		return nil, fmt.Errorf("database unavailable")
	}

	var res models.NotificationChannel
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		query := `
			UPDATE notification_channels
			SET
				target = COALESCE(NULLIF($3, ''), target),
				severity = COALESCE(NULLIF($4, ''), severity),
				enabled = COALESCE($5, enabled)
			WHERE id = $1 AND workspace_id = $2
			RETURNING id, workspace_id, type, target, severity, enabled, created_at;
		`
		return tx.QueryRow(ctx, query, channelID, wsID, target, string(severity), enabled).
			Scan(&res.ID, &res.WorkspaceID, &res.Type, &res.Target, &res.Severity, &res.Enabled, &res.CreatedAt)
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, pgx.ErrNoRows
		}
		return nil, fmt.Errorf("failed updating channel: %w", err)
	}
	return &res, nil
}

// DeleteNotificationChannel deletes an alert destination scoped strictly to the tenant workspace.
func (r *Repository) DeleteNotificationChannel(ctx context.Context, wsID, channelID uuid.UUID) error {
	if r == nil || r.client == nil {
		return fmt.Errorf("database unavailable")
	}

	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `DELETE FROM notification_channels WHERE id = $1 AND workspace_id = $2`, channelID, wsID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return pgx.ErrNoRows
		}
		return nil
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return pgx.ErrNoRows
		}
		return fmt.Errorf("failed deleting channel: %w", err)
	}
	return nil
}
