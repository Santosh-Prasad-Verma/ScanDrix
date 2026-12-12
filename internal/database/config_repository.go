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
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/scandrix/backend/internal/cache"
	"github.com/scandrix/backend/internal/security/kms"
	"github.com/scandrix/backend/pkg/models"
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

	query := `
		INSERT INTO tracked_repositories (id, workspace_id, provider, external_id, namespace_path, default_branch, is_active, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
		ON CONFLICT (workspace_id, provider, external_id) DO UPDATE
		SET namespace_path = EXCLUDED.namespace_path, default_branch = EXCLUDED.default_branch, is_active = EXCLUDED.is_active, updated_at = EXCLUDED.updated_at
		RETURNING id, workspace_id, provider, external_id, namespace_path, default_branch, is_active, created_at, updated_at;
	`

	var res models.TrackedRepository
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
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

const integrationConnectionSelectCols = `id, workspace_id, provider, account_name, external_account_id, auth_type, installation_id, is_connected, access_token_enc, repo_count, last_synced_at, created_at, updated_at`

func scanIntegrationConnectionRaw(scanner interface{ Scan(dest ...any) error }) (models.IntegrationConnection, error) {
	var c models.IntegrationConnection
	if err := scanner.Scan(
		&c.ID, &c.WorkspaceID, &c.Provider, &c.AccountName, &c.ExternalAccountID, &c.AuthType, &c.InstallationID,
		&c.IsConnected, &c.AccessTokenEnc, &c.RepoCount, &c.LastSyncedAt, &c.CreatedAt, &c.UpdatedAt,
	); err != nil {
		return c, err
	}
	return c, nil
}

func (r *Repository) decryptIntegrationConnectionToken(ctx context.Context, wsID uuid.UUID, c *models.IntegrationConnection) {
	if c == nil || c.AccessTokenEnc == "" {
		return
	}
	effectiveWS := wsID
	if effectiveWS == uuid.Nil {
		effectiveWS = c.WorkspaceID
	}
	c.AccessTokenEnc = decryptStoredSecretForPurposeWithRouter(ctx, r.TenantKMSRouter(), effectiveWS, kms.PurposeIntegrationToken, c.AccessTokenEnc)
}

// ListIntegrationConnections retrieves external SCM connections for the workspace.
func (r *Repository) ListIntegrationConnections(ctx context.Context, wsID uuid.UUID) ([]models.IntegrationConnection, error) {
	if r == nil || r.client == nil {
		return []models.IntegrationConnection{}, nil
	}

	query := `
		SELECT ` + integrationConnectionSelectCols + `
		FROM integration_connections
		WHERE workspace_id = $1
		ORDER BY provider ASC;
	`

	var conns []models.IntegrationConnection
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, query, wsID)
		if err != nil {
			return err
		}
		defer rows.Close()

		for rows.Next() {
			c, err := scanIntegrationConnectionRaw(rows)
			if err != nil {
				return err
			}
			conns = append(conns, c)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, fmt.Errorf("failed listing integrations: %w", err)
	}
	for i := range conns {
		r.decryptIntegrationConnectionToken(ctx, wsID, &conns[i])
	}
	return conns, nil
}

// GetIntegrationConnection returns an active SCM connection by provider with decrypted token.
func (r *Repository) GetIntegrationConnection(ctx context.Context, wsID uuid.UUID, provider models.SCMProvider) (*models.IntegrationConnection, error) {
	if r == nil || r.client == nil {
		return nil, fmt.Errorf("database unavailable")
	}

	query := `
		SELECT ` + integrationConnectionSelectCols + `
		FROM integration_connections
		WHERE workspace_id = $1 AND provider = $2;
	`

	var c models.IntegrationConnection
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		row := tx.QueryRow(ctx, query, wsID, string(provider))
		scanned, err := scanIntegrationConnectionRaw(row)
		if err == nil {
			c = scanned
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	r.decryptIntegrationConnectionToken(ctx, wsID, &c)
	return &c, nil
}

// GetIntegrationConnectionByID returns one SCM connection by its identifier with
// a decrypted token.
//
// Lookup by id (rather than by provider) is what destructive operations need: the
// caller names the exact connection it wants removed, and the row's own provider
// column decides what gets deleted. Resolving the provider from the stored row
// rather than from a client-supplied string means a request cannot name a
// provider it does not own.
func (r *Repository) GetIntegrationConnectionByID(ctx context.Context, wsID, connectionID uuid.UUID) (*models.IntegrationConnection, error) {
	if r == nil || r.client == nil {
		return nil, fmt.Errorf("database unavailable")
	}

	query := `
		SELECT ` + integrationConnectionSelectCols + `
		FROM integration_connections
		WHERE workspace_id = $1 AND id = $2;
	`

	var c models.IntegrationConnection
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		row := tx.QueryRow(ctx, query, wsID, connectionID)
		scanned, err := scanIntegrationConnectionRaw(row)
		if err == nil {
			c = scanned
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	r.decryptIntegrationConnectionToken(ctx, wsID, &c)
	return &c, nil
}

// GetIntegrationConnectionByInstallationID resolves a GitHub App installation ID
// across tenants for inbound webhook ingestion and lifecycle synchronization.
func (r *Repository) GetIntegrationConnectionByInstallationID(ctx context.Context, installationID int64) (*models.IntegrationConnection, error) {
	if r == nil || r.client == nil {
		return nil, fmt.Errorf("database unavailable")
	}
	if installationID <= 0 {
		return nil, fmt.Errorf("invalid installation_id: %d", installationID)
	}

	query := `
		SELECT ` + integrationConnectionSelectCols + `
		FROM integration_connections
		WHERE provider = 'github' AND installation_id = $1 AND is_connected = true
		ORDER BY updated_at DESC
		LIMIT 1;
	`

	var c models.IntegrationConnection
	err := r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		row := tx.QueryRow(ctx, query, installationID)
		scanned, err := scanIntegrationConnectionRaw(row)
		if err == nil {
			c = scanned
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	r.decryptIntegrationConnectionToken(ctx, uuid.Nil, &c)
	return &c, nil
}

// DeleteIntegrationConnection removes an SCM connection for a workspace.
func (r *Repository) DeleteIntegrationConnection(ctx context.Context, wsID uuid.UUID, provider models.SCMProvider) error {
	if r == nil || r.client == nil {
		return fmt.Errorf("database unavailable")
	}

	query := `DELETE FROM integration_connections WHERE workspace_id = $1 AND provider = $2;`
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, query, wsID, string(provider))
		return err
	})
	if err == nil {
		r.InvalidateWorkspaceCache(ctx, wsID, "integrations_view", "checklist")
	}
	return err
}

// RepositoryPurgeResult captures database counts and downstream storage/sandbox handles
// removed or invalidated during repository removal / app uninstallation.
type RepositoryPurgeResult struct {
	WorkspaceID       uuid.UUID   `json:"workspace_id"`
	RepositoryIDs     []uuid.UUID `json:"repository_ids"`
	Namespaces        []string    `json:"namespaces"`
	ArtifactKeys      []string    `json:"artifact_keys"`
	SandboxLeaseKeys  []string    `json:"sandbox_lease_keys"`
	RepositoriesPurge int64       `json:"repositories_purged"`
}

// ResolveInstallationRepositories finds the workspace and active tracked repositories mapped to a GitHub installation_id.
func (r *Repository) ResolveInstallationRepositories(ctx context.Context, installationID int64) (uuid.UUID, []uuid.UUID, []string, error) {
	if r == nil || r.client == nil || installationID <= 0 {
		return uuid.Nil, nil, nil, nil
	}
	var wsID uuid.UUID
	var repoIDs []uuid.UUID
	var namespaces []string
	err := r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		qErr := tx.QueryRow(ctx, `
			SELECT workspace_id
			FROM integration_connections
			WHERE provider = 'github' AND installation_id = $1
			LIMIT 1;
		`, installationID).Scan(&wsID)
		if errors.Is(qErr, pgx.ErrNoRows) {
			return nil
		}
		if qErr != nil {
			return qErr
		}
		rows, rErr := tx.Query(ctx, `
			SELECT id, namespace_path
			FROM tracked_repositories
			WHERE workspace_id = $1 AND provider = 'github';
		`, wsID)
		if rErr != nil {
			return rErr
		}
		defer rows.Close()
		for rows.Next() {
			var rid uuid.UUID
			var ns string
			if scanErr := rows.Scan(&rid, &ns); scanErr != nil {
				return scanErr
			}
			repoIDs = append(repoIDs, rid)
			namespaces = append(namespaces, ns)
		}
		return rows.Err()
	})
	return wsID, repoIDs, namespaces, err
}

type purgeTxRunner interface {
	ExecWithTenant(ctx context.Context, tenantID uuid.UUID, fn func(tx pgx.Tx) error) error
	ExecAsSystem(ctx context.Context, fn func(tx pgx.Tx) error) error
}

// PurgeRepositoriesCascade purges repository code/AST/vector/memory/artifact/stream data,
// invalidates active sandbox leases, and flushes workspace Redis cache keys for removed or uninstalled repositories.
func (r *Repository) PurgeRepositoriesCascade(
	ctx context.Context,
	wsID uuid.UUID,
	provider models.SCMProvider,
	repoIDs []uuid.UUID,
	namespaces []string,
	hardDeleteRepos bool,
) (*RepositoryPurgeResult, error) {
	if r == nil || r.client == nil {
		return nil, fmt.Errorf("database unavailable")
	}
	return purgeRepositoriesCascadeWithRunner(ctx, r.client, r.FlushWorkspaceCache, wsID, provider, repoIDs, namespaces, hardDeleteRepos)
}

func purgeRepositoriesCascadeWithRunner(
	ctx context.Context,
	runner purgeTxRunner,
	flushCache func(context.Context, uuid.UUID),
	wsID uuid.UUID,
	provider models.SCMProvider,
	repoIDs []uuid.UUID,
	namespaces []string,
	hardDeleteRepos bool,
) (*RepositoryPurgeResult, error) {
	if runner == nil {
		return nil, fmt.Errorf("database unavailable")
	}
	if wsID == uuid.Nil {
		return &RepositoryPurgeResult{}, nil
	}

	res := &RepositoryPurgeResult{WorkspaceID: wsID}
	fullWorkspaceProviderPurge := len(repoIDs) == 0 && len(namespaces) == 0

	err := runner.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		var rows pgx.Rows
		var qErr error
		if len(repoIDs) > 0 {
			rows, qErr = tx.Query(ctx, `
				SELECT id, namespace_path
				FROM tracked_repositories
				WHERE workspace_id = $1 AND id = ANY($2::uuid[]);
			`, wsID, uuidsToStrings(repoIDs))
		} else if len(namespaces) > 0 {
			rows, qErr = tx.Query(ctx, `
				SELECT id, namespace_path
				FROM tracked_repositories
				WHERE workspace_id = $1
				  AND ($2 = '' OR provider = $2)
				  AND namespace_path = ANY($3::text[]);
			`, wsID, string(provider), namespaces)
		} else {
			rows, qErr = tx.Query(ctx, `
				SELECT id, namespace_path
				FROM tracked_repositories
				WHERE workspace_id = $1
				  AND ($2 = '' OR provider = $2);
			`, wsID, string(provider))
		}
		if qErr != nil {
			return qErr
		}
		repoTextSet := make(map[string]struct{})
		for rows.Next() {
			var rid uuid.UUID
			var ns string
			if scanErr := rows.Scan(&rid, &ns); scanErr != nil {
				rows.Close()
				return scanErr
			}
			res.RepositoryIDs = append(res.RepositoryIDs, rid)
			res.Namespaces = append(res.Namespaces, ns)
			repoTextSet[rid.String()] = struct{}{}
		}
		if rErr := rows.Err(); rErr != nil {
			rows.Close()
			return rErr
		}
		rows.Close()

		for _, ns := range namespaces {
			if clean := strings.TrimSpace(ns); clean != "" {
				repoTextSet[clean] = struct{}{}
			}
		}
		for _, rid := range repoIDs {
			if rid != uuid.Nil {
				repoTextSet[rid.String()] = struct{}{}
			}
		}
		for _, ns := range res.Namespaces {
			if clean := strings.TrimSpace(ns); clean != "" {
				repoTextSet[clean] = struct{}{}
			}
		}
		repoTexts := make([]string, 0, len(repoTextSet))
		for k := range repoTextSet {
			repoTexts = append(repoTexts, k)
		}

		// If caller targeted explicit repoIDs/namespaces that yielded zero matches, exit cleanly.
		if len(res.RepositoryIDs) == 0 && len(repoTexts) == 0 && !fullWorkspaceProviderPurge {
			return nil
		}

		// Collect artifact storage keys before deleting review_artifacts rows.
		var artRows pgx.Rows
		if len(repoTexts) > 0 {
			artRows, qErr = tx.Query(ctx, `
				SELECT id::text, target_path
				FROM public.review_artifacts
				WHERE workspace_id = $1 AND repository_id = ANY($2::text[]);
			`, wsID, repoTexts)
		} else {
			artRows, qErr = tx.Query(ctx, `
				SELECT id::text, target_path
				FROM public.review_artifacts
				WHERE workspace_id = $1;
			`, wsID)
		}
		if qErr != nil {
			return qErr
		}
		seenKeys := make(map[string]struct{})
		for artRows.Next() {
			var aid, tpath string
			if scanErr := artRows.Scan(&aid, &tpath); scanErr != nil {
				artRows.Close()
				return scanErr
			}
			if cleanTP := strings.TrimSpace(tpath); cleanTP != "" {
				if _, dup := seenKeys[cleanTP]; !dup {
					seenKeys[cleanTP] = struct{}{}
					res.ArtifactKeys = append(res.ArtifactKeys, cleanTP)
				}
			}
			if cleanID := strings.TrimSpace(aid); cleanID != "" {
				if _, dup := seenKeys[cleanID]; !dup {
					seenKeys[cleanID] = struct{}{}
					res.ArtifactKeys = append(res.ArtifactKeys, cleanID)
				}
			}
		}
		if aErr := artRows.Err(); aErr != nil {
			artRows.Close()
			return aErr
		}
		artRows.Close()

		if len(res.RepositoryIDs) > 0 {
			repoUUIDStrs := uuidsToStrings(res.RepositoryIDs)
			if _, err := tx.Exec(ctx, `DELETE FROM public.code_ast_edges WHERE repository_id = ANY($1::uuid[]);`, repoUUIDStrs); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `DELETE FROM public.code_ast_nodes WHERE repository_id = ANY($1::uuid[]);`, repoUUIDStrs); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `
				DELETE FROM public.review_stream_events
				WHERE organization_id = $1
				  AND review_id IN (
					SELECT id FROM public.pull_request_reviews
					WHERE workspace_id = $1 AND repository_id = ANY($2::uuid[])
				  );
			`, wsID, repoUUIDStrs); err != nil {
				return err
			}
		} else if fullWorkspaceProviderPurge && provider == "" {
			if _, err := tx.Exec(ctx, `DELETE FROM public.review_stream_events WHERE organization_id = $1;`, wsID); err != nil {
				return err
			}
		}

		if len(repoTexts) > 0 {
			if _, err := tx.Exec(ctx, `DELETE FROM public.code_chunks WHERE workspace_id = $1 AND repo_id = ANY($2::text[]);`, wsID, repoTexts); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `DELETE FROM public.code_symbols WHERE workspace_id = $1 AND repo_name = ANY($2::text[]);`, wsID, repoTexts); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `DELETE FROM public.review_artifacts WHERE workspace_id = $1 AND repository_id = ANY($2::text[]);`, wsID, repoTexts); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `
				DELETE FROM public.security_memory
				WHERE workspace_id = $1
				  AND (COALESCE(metadata->>'repository_id', '') = ANY($2::text[])
				       OR COALESCE(metadata->>'repo', '') = ANY($2::text[]));
			`, wsID, repoTexts); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `
				DELETE FROM public.drixy_embedding_vectors
				WHERE workspace_id = $1
				  AND (
					rule_id IN (
						SELECT (elem->>'uuid')::uuid
						FROM public.drixy_rules, jsonb_array_elements(rules) AS elem
						WHERE organization_id = $2
						  AND (elem->>'repositoryId') = ANY($3::text[])
						  AND (elem->>'uuid') ~ '^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$'
					)
					OR (
						entity_type = 'SUGGESTION'
						AND LEFT(LTRIM(raw_content), 1) = '{'
						AND (
							COALESCE(raw_content::jsonb->>'repository_id', '') = ANY($3::text[])
							OR COALESCE(raw_content::jsonb->>'repositoryId', '') = ANY($3::text[])
							OR COALESCE(raw_content::jsonb->>'repository_full_name', '') = ANY($3::text[])
						)
					)
				  );
			`, wsID, wsID.String(), repoTexts); err != nil {
				return err
			}
		}

		if fullWorkspaceProviderPurge {
			if _, err := tx.Exec(ctx, `DELETE FROM public.security_memory WHERE workspace_id = $1;`, wsID); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `DELETE FROM public.drixy_embedding_vectors WHERE workspace_id = $1;`, wsID); err != nil {
				return err
			}
		}

		if len(res.RepositoryIDs) > 0 {
			repoUUIDStrs := uuidsToStrings(res.RepositoryIDs)
			if hardDeleteRepos {
				tag, dErr := tx.Exec(ctx, `
					DELETE FROM public.tracked_repositories
					WHERE workspace_id = $1 AND id = ANY($2::uuid[]);
				`, wsID, repoUUIDStrs)
				if dErr != nil {
					return dErr
				}
				res.RepositoriesPurge = tag.RowsAffected()
			} else {
				tag, uErr := tx.Exec(ctx, `
					UPDATE public.tracked_repositories
					SET is_active = false, updated_at = now()
					WHERE workspace_id = $1 AND id = ANY($2::uuid[]);
				`, wsID, repoUUIDStrs)
				if uErr != nil {
					return uErr
				}
				res.RepositoriesPurge = tag.RowsAffected()
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	// Mark any active sandbox leases invalidated and capture pr_key handles so workers can tear down sandboxes.
	repoStrs := make([]string, 0, len(res.RepositoryIDs)+len(namespaces))
	for _, id := range res.RepositoryIDs {
		repoStrs = append(repoStrs, id.String())
	}
	for _, ns := range namespaces {
		if clean := strings.TrimSpace(ns); clean != "" {
			repoStrs = append(repoStrs, clean)
		}
	}
	if sErr := runner.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		var rows pgx.Rows
		var qErr error
		if len(repoStrs) > 0 {
			rows, qErr = tx.Query(ctx, `
				UPDATE public.sandbox_leases
				SET state = 'INVALIDATED',
				    cleanup_status = COALESCE(cleanup_status, 'pending'),
				    expires_at = LEAST(expires_at, now())
				WHERE organization_id = $1
				  AND state <> 'INVALIDATED'
				  AND (repository_id = ANY($2::text[]) OR $3::bool)
				RETURNING pr_key;
			`, wsID, repoStrs, fullWorkspaceProviderPurge)
		} else if fullWorkspaceProviderPurge {
			rows, qErr = tx.Query(ctx, `
				UPDATE public.sandbox_leases
				SET state = 'INVALIDATED',
				    cleanup_status = COALESCE(cleanup_status, 'pending'),
				    expires_at = LEAST(expires_at, now())
				WHERE organization_id = $1
				  AND state <> 'INVALIDATED'
				RETURNING pr_key;
			`, wsID)
		}
		if qErr != nil {
			return qErr
		}
		if rows != nil {
			defer rows.Close()
			for rows.Next() {
				var pk string
				if scanErr := rows.Scan(&pk); scanErr != nil {
					return scanErr
				}
				if pk != "" {
					res.SandboxLeaseKeys = append(res.SandboxLeaseKeys, pk)
				}
			}
			if rErr := rows.Err(); rErr != nil {
				return rErr
			}
		}
		return nil
	}); sErr != nil {
		return nil, fmt.Errorf("invalidate sandbox leases: %w", sErr)
	}

	if flushCache != nil {
		flushCache(ctx, wsID)
	}
	return res, nil
}

// UntrackAllRepositories removes tracked repositories and cascades vector/AST/artifact/sandbox cleanup for a provider in a workspace.
func (r *Repository) UntrackAllRepositories(ctx context.Context, wsID uuid.UUID, provider models.SCMProvider) error {
	if r == nil || r.client == nil {
		return fmt.Errorf("database unavailable")
	}
	_, err := r.PurgeRepositoriesCascade(ctx, wsID, provider, nil, nil, true)
	return err
}

// UpdateIntegrationRepoCount updates the tracked repository count on active integrations.
func (r *Repository) UpdateIntegrationRepoCount(ctx context.Context, wsID uuid.UUID, count int) error {
	if r == nil || r.client == nil {
		return fmt.Errorf("database unavailable")
	}

	query := `UPDATE integration_connections SET repo_count = $1, last_synced_at = NOW(), updated_at = NOW() WHERE workspace_id = $2;`
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, query, count, wsID)
		return err
	})
	if err == nil {
		r.InvalidateWorkspaceCache(ctx, wsID, "integrations_view")
	}
	return err
}

// UpdateProviderIntegrationRepoCount updates the repository count for a single SCM provider in the workspace.
func (r *Repository) UpdateProviderIntegrationRepoCount(ctx context.Context, wsID uuid.UUID, provider models.SCMProvider, count int) error {
	if r == nil || r.client == nil {
		return fmt.Errorf("database unavailable")
	}

	query := `UPDATE integration_connections SET repo_count = $1, last_synced_at = NOW(), updated_at = NOW() WHERE workspace_id = $2 AND provider = $3;`
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, query, count, wsID, string(provider))
		return err
	})
	if err == nil {
		r.InvalidateWorkspaceCache(ctx, wsID, "integrations_view")
	}
	return err
}

// UpsertIntegrationConnection stores or updates an SCM connection with encrypted credentials.
func (r *Repository) UpsertIntegrationConnection(ctx context.Context, wsID uuid.UUID, provider models.SCMProvider, accountName, tokenPlain string, isConnected bool, repoCount int) error {
	return r.UpsertIntegrationConnectionWithSecret(ctx, wsID, provider, accountName, tokenPlain, "", isConnected, repoCount)
}

// UpsertIntegrationConnectionWithSecret stores or updates an SCM connection with encrypted credentials and optional webhook secret.
func (r *Repository) UpsertIntegrationConnectionWithSecret(ctx context.Context, wsID uuid.UUID, provider models.SCMProvider, accountName, tokenPlain, secretPlain string, isConnected bool, repoCount int) error {
	return r.UpsertIntegrationConnectionWithAccount(ctx, wsID, provider, accountName, "", tokenPlain, secretPlain, isConnected, repoCount)
}

// UpsertIntegrationConnectionWithAccount stores or updates an SCM connection alongside its immutable
// external account ID, enforcing single-active-workspace ownership when connected.
func (r *Repository) UpsertIntegrationConnectionWithAccount(ctx context.Context, wsID uuid.UUID, provider models.SCMProvider, accountName, externalAccountID, tokenPlain, secretPlain string, isConnected bool, repoCount int) error {
	if r == nil || r.client == nil {
		return fmt.Errorf("database unavailable")
	}
	cleanExtAcct := strings.TrimSpace(externalAccountID)

	if isConnected && cleanExtAcct != "" {
		var conflictWS uuid.UUID
		var conflictName string
		checkErr := r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
			qErr := tx.QueryRow(ctx, `
				SELECT ic.workspace_id, COALESCE(w.name, '')
				FROM integration_connections ic
				LEFT JOIN workspaces w ON w.id = ic.workspace_id
				WHERE ic.provider = $1
				  AND ic.external_account_id = $2
				  AND ic.is_connected = true
				  AND ic.workspace_id <> $3
				LIMIT 1
			`, string(provider), cleanExtAcct, wsID).Scan(&conflictWS, &conflictName)
			if qErr != nil && !errors.Is(qErr, pgx.ErrNoRows) {
				return qErr
			}
			return nil
		})
		if checkErr != nil {
			return checkErr
		}
		if conflictWS != uuid.Nil {
			return &SCMConflictError{
				BaseErr:       ErrSCMAlreadyConnectedOtherWorkspace,
				Provider:      string(provider),
				ResourceType:  "account",
				WorkspaceID:   conflictWS,
				WorkspaceName: conflictName,
			}
		}
	}

	tokenEnc := tokenPlain
	secretEnc := secretPlain
	if tokenPlain != "" {
		enc, err := r.encryptStoredSecret(ctx, wsID, kms.PurposeIntegrationToken, tokenPlain)
		if err != nil || enc == "" || enc == tokenPlain {
			return fmt.Errorf("cryptographic failure: cannot persist integration connection with unencrypted access token: %w", err)
		}
		tokenEnc = enc
	}
	if secretPlain != "" {
		enc, err := r.encryptStoredSecret(ctx, wsID, kms.PurposeWebhookSecret, secretPlain)
		if err != nil || enc == "" || enc == secretPlain {
			return fmt.Errorf("cryptographic failure: cannot persist integration connection with unencrypted webhook secret: %w", err)
		}
		secretEnc = enc
	}

	query := `
		INSERT INTO integration_connections (id, workspace_id, provider, account_name, external_account_id, auth_type, installation_id, is_connected, access_token_enc, webhook_secret_enc, repo_count, last_synced_at, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, 'token', 0, $6, $7, $8, $9, now(), now(), now())
		ON CONFLICT (workspace_id, provider) DO UPDATE
		SET account_name = EXCLUDED.account_name,
		    external_account_id = CASE WHEN EXCLUDED.external_account_id <> '' THEN EXCLUDED.external_account_id ELSE integration_connections.external_account_id END,
		    auth_type = CASE WHEN EXCLUDED.access_token_enc <> '' THEN 'token' ELSE integration_connections.auth_type END,
		    installation_id = CASE WHEN EXCLUDED.access_token_enc <> '' THEN 0 ELSE integration_connections.installation_id END,
		    is_connected = EXCLUDED.is_connected,
		    access_token_enc = EXCLUDED.access_token_enc,
		    webhook_secret_enc = CASE WHEN EXCLUDED.webhook_secret_enc <> '' THEN EXCLUDED.webhook_secret_enc ELSE integration_connections.webhook_secret_enc END,
		    repo_count = EXCLUDED.repo_count,
		    last_synced_at = now(),
		    updated_at = now();
	`
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, query, uuid.New(), wsID, string(provider), accountName, cleanExtAcct, isConnected, tokenEnc, secretEnc, repoCount)
		return err
	})
	if err != nil {
		if isUniqueViolation(err) {
			return &SCMConflictError{
				BaseErr:      ErrSCMAlreadyConnectedOtherWorkspace,
				Provider:     string(provider),
				ResourceType: "account",
			}
		}
		return err
	}
	if isConnected && cleanExtAcct != "" {
		_, _, _ = r.ClaimTrialSCMIdentities(ctx, wsID, []SCMIdentityClaim{
			{Provider: string(provider), IdentityType: "account", ExternalID: cleanExtAcct},
		})
	}
	r.InvalidateWorkspaceCache(ctx, wsID, "integrations_view", "checklist")
	return nil
}

// UpsertGitHubAppInstallation binds a verified GitHub App installation_id to a workspace.
func (r *Repository) UpsertGitHubAppInstallation(ctx context.Context, wsID uuid.UUID, accountName string, installationID int64, repoCount int) error {
	return r.UpsertGitHubAppInstallationWithAccount(ctx, wsID, accountName, "", installationID, repoCount)
}

// UpsertGitHubAppInstallationWithAccount binds a verified GitHub App installation_id and immutable
// GitHub account ID to a workspace, rejecting installations or accounts currently active elsewhere.
func (r *Repository) UpsertGitHubAppInstallationWithAccount(ctx context.Context, wsID uuid.UUID, accountName, externalAccountID string, installationID int64, repoCount int) error {
	if r == nil || r.client == nil {
		return fmt.Errorf("database unavailable")
	}
	if installationID <= 0 {
		return fmt.Errorf("invalid GitHub installation_id: %d", installationID)
	}
	cleanExtAcct := strings.TrimSpace(externalAccountID)

	var conflictWS uuid.UUID
	var conflictName string
	var conflictResource string
	checkErr := r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		qErr := tx.QueryRow(ctx, `
			SELECT ic.workspace_id,
			       COALESCE(w.name, ''),
			       CASE WHEN ic.installation_id = $1 THEN 'installation' ELSE 'account' END
			FROM integration_connections ic
			LEFT JOIN workspaces w ON w.id = ic.workspace_id
			WHERE ic.provider = 'github'
			  AND ic.is_connected = true
			  AND ic.workspace_id <> $2
			  AND (
			      ic.installation_id = $1
			      OR ($3 <> '' AND ic.external_account_id = $3)
			  )
			LIMIT 1
		`, installationID, wsID, cleanExtAcct).Scan(&conflictWS, &conflictName, &conflictResource)
		if qErr != nil && !errors.Is(qErr, pgx.ErrNoRows) {
			return qErr
		}
		return nil
	})
	if checkErr != nil {
		return checkErr
	}
	if conflictWS != uuid.Nil {
		return &SCMConflictError{
			BaseErr:       ErrSCMAlreadyConnectedOtherWorkspace,
			Provider:      "github",
			ResourceType:  conflictResource,
			WorkspaceID:   conflictWS,
			WorkspaceName: conflictName,
		}
	}

	query := `
		INSERT INTO integration_connections (id, workspace_id, provider, account_name, external_account_id, auth_type, installation_id, is_connected, access_token_enc, webhook_secret_enc, repo_count, last_synced_at, created_at, updated_at)
		VALUES ($1, $2, 'github', $3, $4, 'app', $5, true, '', '', $6, now(), now(), now())
		ON CONFLICT (workspace_id, provider) DO UPDATE
		SET account_name = CASE WHEN EXCLUDED.account_name <> '' THEN EXCLUDED.account_name ELSE integration_connections.account_name END,
		    external_account_id = CASE WHEN EXCLUDED.external_account_id <> '' THEN EXCLUDED.external_account_id ELSE integration_connections.external_account_id END,
		    auth_type = 'app',
		    installation_id = EXCLUDED.installation_id,
		    is_connected = true,
		    access_token_enc = '',
		    repo_count = EXCLUDED.repo_count,
		    last_synced_at = now(),
		    updated_at = now();
	`
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, query, uuid.New(), wsID, accountName, cleanExtAcct, installationID, repoCount)
		return err
	})
	if err != nil {
		if isUniqueViolation(err) {
			return &SCMConflictError{
				BaseErr:      ErrSCMAlreadyConnectedOtherWorkspace,
				Provider:     "github",
				ResourceType: "installation",
			}
		}
		return err
	}

	claims := []SCMIdentityClaim{
		{Provider: "github", IdentityType: "installation", ExternalID: fmt.Sprintf("%d", installationID)},
	}
	if cleanExtAcct != "" {
		claims = append(claims, SCMIdentityClaim{Provider: "github", IdentityType: "account", ExternalID: cleanExtAcct})
	}
	_, _, _ = r.ClaimTrialSCMIdentities(ctx, wsID, claims)
	r.InvalidateWorkspaceCache(ctx, wsID, "integrations_view", "checklist")
	return nil
}

// SetGitHubInstallationActiveStatus updates connection status when GitHub emits
// installation lifecycle webhooks (created, suspend, unsuspend, deleted).
func (r *Repository) SetGitHubInstallationActiveStatus(ctx context.Context, installationID int64, isConnected bool) error {
	if r == nil || r.client == nil {
		return fmt.Errorf("database unavailable")
	}
	if installationID <= 0 {
		return fmt.Errorf("invalid GitHub installation_id: %d", installationID)
	}

	return r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			UPDATE integration_connections
			SET is_connected = $1,
			    updated_at = now(),
			    last_synced_at = now()
			WHERE provider = 'github' AND installation_id = $2
		`, isConnected, installationID)
		return err
	})
}

// DeactivateTrackedRepositoriesByNamespace marks removed repositories inactive in a workspace.
func (r *Repository) DeactivateTrackedRepositoriesByNamespace(ctx context.Context, wsID uuid.UUID, provider models.SCMProvider, namespaces []string) error {
	if r == nil || r.client == nil || len(namespaces) == 0 {
		return nil
	}
	return r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			UPDATE tracked_repositories
			SET is_active = false, updated_at = now()
			WHERE workspace_id = $1 AND provider = $2 AND namespace_path = ANY($3)
		`, wsID, string(provider), namespaces)
		return err
	})
}

// GetDecryptedIntegrationToken retrieves and decrypts the stored integration token for a provider.
// Fails closed when a tenant_kms_v1 secret cannot be decrypted (e.g., revoked or corrupted CMK).
func (r *Repository) GetDecryptedIntegrationToken(ctx context.Context, wsID uuid.UUID, provider models.SCMProvider) (string, error) {
	if r == nil || r.client == nil {
		return "", nil
	}
	var tokenEnc string
	var isConnected bool
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT is_connected, COALESCE(access_token_enc, '')
			FROM integration_connections
			WHERE workspace_id = $1 AND provider = $2
			LIMIT 1;
		`, wsID, string(provider)).Scan(&isConnected, &tokenEnc)
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", nil
		}
		return "", err
	}
	if !isConnected || tokenEnc == "" {
		return "", nil
	}
	return r.decryptStoredSecretStrict(ctx, wsID, kms.PurposeIntegrationToken, tokenEnc)
}

// GetOrganizationCockpitConfigTx loads normalized cockpit preferences from organization_configs inside an existing tx.
func GetOrganizationCockpitConfigTx(ctx context.Context, tx pgx.Tx, wsID uuid.UUID) (*models.OrganizationCockpitConfig, uuid.UUID, time.Time, time.Time, error) {
	const query = `
		SELECT id, show_metrics, overall_dora_metrics, deployment_frequency, lead_time_for_changes,
		       change_failure_rate, time_to_restore, pr_velocity, pr_size_metrics, drixy_impact_metrics,
		       bot_patterns, excluded_authors, target_cycle_time_hours, created_at, updated_at
		FROM organization_configs
		WHERE workspace_id = $1
		LIMIT 1;
	`
	var id uuid.UUID
	var cfg models.OrganizationCockpitConfig
	var createdAt, updatedAt time.Time
	err := tx.QueryRow(ctx, query, wsID).Scan(
		&id, &cfg.ShowMetrics, &cfg.OverallDORAMetrics, &cfg.DeploymentFrequency, &cfg.LeadTimeForChanges,
		&cfg.ChangeFailureRate, &cfg.TimeToRestore, &cfg.PRVelocity, &cfg.PRSizeMetrics, &cfg.DrixyImpactMetrics,
		&cfg.BotPatterns, &cfg.ExcludedAuthors, &cfg.TargetCycleTimeHours, &createdAt, &updatedAt,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, uuid.Nil, time.Time{}, time.Time{}, nil
		}
		return nil, uuid.Nil, time.Time{}, time.Time{}, fmt.Errorf("failed fetching normalized organization config: %w", err)
	}
	if cfg.BotPatterns == nil {
		cfg.BotPatterns = []string{}
	}
	if cfg.ExcludedAuthors == nil {
		cfg.ExcludedAuthors = []string{}
	}
	return &cfg, id, createdAt, updatedAt, nil
}

// UpsertOrganizationCockpitConfigTx writes normalized cockpit preferences into organization_configs inside an existing tx.
func UpsertOrganizationCockpitConfigTx(ctx context.Context, tx pgx.Tx, wsID uuid.UUID, cfg models.OrganizationCockpitConfig, createdAt, updatedAt time.Time) error {
	if cfg.BotPatterns == nil {
		cfg.BotPatterns = []string{}
	}
	if cfg.ExcludedAuthors == nil {
		cfg.ExcludedAuthors = []string{}
	}
	_, err := tx.Exec(ctx, `
		INSERT INTO organization_configs (
			workspace_id, show_metrics, overall_dora_metrics, deployment_frequency,
			lead_time_for_changes, change_failure_rate, time_to_restore, pr_velocity,
			pr_size_metrics, drixy_impact_metrics, bot_patterns, excluded_authors,
			target_cycle_time_hours, created_at, updated_at
		)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15)
		ON CONFLICT (workspace_id) DO UPDATE SET
			show_metrics = EXCLUDED.show_metrics,
			overall_dora_metrics = EXCLUDED.overall_dora_metrics,
			deployment_frequency = EXCLUDED.deployment_frequency,
			lead_time_for_changes = EXCLUDED.lead_time_for_changes,
			change_failure_rate = EXCLUDED.change_failure_rate,
			time_to_restore = EXCLUDED.time_to_restore,
			pr_velocity = EXCLUDED.pr_velocity,
			pr_size_metrics = EXCLUDED.pr_size_metrics,
			drixy_impact_metrics = EXCLUDED.drixy_impact_metrics,
			bot_patterns = EXCLUDED.bot_patterns,
			excluded_authors = EXCLUDED.excluded_authors,
			target_cycle_time_hours = EXCLUDED.target_cycle_time_hours,
			updated_at = EXCLUDED.updated_at;
	`, wsID, cfg.ShowMetrics, cfg.OverallDORAMetrics, cfg.DeploymentFrequency,
		cfg.LeadTimeForChanges, cfg.ChangeFailureRate, cfg.TimeToRestore, cfg.PRVelocity,
		cfg.PRSizeMetrics, cfg.DrixyImpactMetrics, cfg.BotPatterns, cfg.ExcludedAuthors,
		cfg.TargetCycleTimeHours, createdAt, updatedAt,
	)
	return err
}

type cachedOrganizationCockpitConfig struct {
	Found  bool                              `json:"found"`
	Config *models.OrganizationCockpitConfig `json:"config,omitempty"`
}

// GetOrganizationCockpitConfig loads normalized cockpit preferences from organization_configs.
func (r *Repository) GetOrganizationCockpitConfig(ctx context.Context, wsID uuid.UUID) (*models.OrganizationCockpitConfig, error) {
	if r == nil || r.client == nil {
		return nil, nil
	}

	cKey := ""
	if r.cache != nil && wsID != uuid.Nil {
		cKey = wsCacheKey(wsID, "org_cockpit_cfg")
		if cached, ok := cache.GetJSON[cachedOrganizationCockpitConfig](ctx, r.cache, cKey); ok {
			if !cached.Found {
				return nil, nil
			}
			return cached.Config, nil
		}
	}

	var out *models.OrganizationCockpitConfig
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		cfg, _, _, _, gErr := GetOrganizationCockpitConfigTx(ctx, tx, wsID)
		if gErr != nil {
			return gErr
		}
		out = cfg
		return nil
	})
	if err != nil {
		return nil, err
	}
	if cKey != "" {
		cache.SetJSON(ctx, r.cache, cKey, cachedOrganizationCockpitConfig{
			Found:  out != nil,
			Config: out,
		}, 60*time.Second)
	}
	return out, nil
}

// UpsertOrganizationCockpitConfig persists normalized cockpit preferences to organization_configs.
func (r *Repository) UpsertOrganizationCockpitConfig(ctx context.Context, wsID uuid.UUID, cfg models.OrganizationCockpitConfig) error {
	if r == nil || r.client == nil {
		return fmt.Errorf("database unavailable")
	}
	now := time.Now().UTC()
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		return UpsertOrganizationCockpitConfigTx(ctx, tx, wsID, cfg, now, now)
	})
	if err == nil {
		r.InvalidateWorkspaceCache(ctx, wsID, "checklist", "org_param:"+models.OrgParamKeyCockpitMetricsVisibility, "org_cockpit_cfg", "org_cockpit_cfg:missing", "cockpit_visibility")
	}
	return err
}

// GetOrganizationParameter loads a single organization parameter by key for a workspace.
func (r *Repository) GetOrganizationParameter(ctx context.Context, wsID uuid.UUID, key string) (*models.OrganizationParameter, error) {
	if r == nil || r.client == nil {
		return nil, nil
	}

	canCache := r.cache != nil && wsID != uuid.Nil && key != models.OrgParamKeyBYOKConfig
	cKey := wsCacheKey(wsID, "org_param:"+key)
	if canCache && cKey != "" {
		if cached, ok := cache.GetJSON[models.OrganizationParameter](ctx, r.cache, cKey); ok {
			if cached.ConfigKey == "" {
				return nil, nil
			}
			return &cached, nil
		}
	}

	if key == models.OrgParamKeyCockpitMetricsVisibility {
		if normalized, err := r.GetOrganizationCockpitConfig(ctx, wsID); err != nil {
			return nil, err
		} else if normalized != nil {
			raw, mErr := json.Marshal(normalized)
			if mErr != nil {
				return nil, fmt.Errorf("failed marshaling normalized cockpit config: %w", mErr)
			}
			out := &models.OrganizationParameter{
				WorkspaceID: wsID,
				ConfigKey:   key,
				ConfigValue: raw,
				Description: "Cockpit metrics visibility",
				IsActive:    true,
			}
			if canCache && cKey != "" {
				cache.SetJSON(ctx, r.cache, cKey, out, 60*time.Second)
			}
			return out, nil
		}
	}

	query := `
		SELECT id, workspace_id, config_key, config_value, description, is_active, created_at, updated_at
		FROM organization_parameters
		WHERE workspace_id = $1 AND config_key = $2 AND is_active = true;
	`
	var param models.OrganizationParameter
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		row := tx.QueryRow(ctx, query, wsID, key)
		return row.Scan(
			&param.ID, &param.WorkspaceID, &param.ConfigKey,
			&param.ConfigValue, &param.Description, &param.IsActive,
			&param.CreatedAt, &param.UpdatedAt,
		)
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			if canCache && cKey != "" {
				cache.SetJSON(ctx, r.cache, cKey, models.OrganizationParameter{}, 30*time.Second)
			}
			return nil, nil
		}
		return nil, fmt.Errorf("failed fetching organization parameter %s: %w", key, err)
	}
	if canCache && cKey != "" {
		cache.SetJSON(ctx, r.cache, cKey, param, 60*time.Second)
	}
	return &param, nil
}

// SetOrganizationParameter creates or updates an organization parameter for a workspace.
func (r *Repository) SetOrganizationParameter(ctx context.Context, wsID uuid.UUID, key string, val []byte, desc string) error {
	if r == nil || r.client == nil {
		return fmt.Errorf("database unavailable")
	}

	if len(val) == 0 {
		val = []byte("{}")
	}
	if len(val) > models.MaxOrganizationParameterPayloadBytes {
		return fmt.Errorf("organization parameter %s payload exceeds %d bytes", key, models.MaxOrganizationParameterPayloadBytes)
	}

	var cockpitCfg *models.OrganizationCockpitConfig
	if key == models.OrgParamKeyCockpitMetricsVisibility {
		base := models.DefaultOrganizationCockpitConfig()
		if existing, err := r.GetOrganizationCockpitConfig(ctx, wsID); err != nil {
			return err
		} else if existing != nil {
			base = *existing
		} else if legacyParam, _ := r.getRawOrganizationParameter(ctx, wsID, key); legacyParam != nil && len(legacyParam.ConfigValue) > 0 {
			if parsed, pErr := models.ParseOrganizationCockpitConfig(legacyParam.ConfigValue); pErr == nil {
				base = parsed
			}
		}
		merged, err := models.MergeOrganizationCockpitConfig(base, val)
		if err != nil {
			return err
		}
		cockpitCfg = &merged
		if normalizedBytes, mErr := json.Marshal(merged); mErr == nil {
			val = normalizedBytes
		}
	}

	query := `
		INSERT INTO organization_parameters (id, workspace_id, config_key, config_value, description, is_active, created_at, updated_at)
		VALUES ($1, $2, $3, $4::jsonb, $5, true, now(), now())
		ON CONFLICT (workspace_id, config_key) DO UPDATE
		SET config_value = EXCLUDED.config_value,
		    description = CASE WHEN EXCLUDED.description <> '' THEN EXCLUDED.description ELSE organization_parameters.description END,
		    is_active = true,
		    updated_at = now();
	`
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, query, uuid.New(), wsID, key, string(val), desc); err != nil {
			return err
		}
		if cockpitCfg != nil {
			now := time.Now().UTC()
			if err := UpsertOrganizationCockpitConfigTx(ctx, tx, wsID, *cockpitCfg, now, now); err != nil {
				return err
			}
		}
		return nil
	})
	if err == nil {
		r.InvalidateWorkspaceCache(ctx, wsID, "checklist", "org_param:"+key, "licensed_users", "llm_config_status", "llm_config_status:v2", "org_cockpit_cfg", "org_cockpit_cfg:missing", "cockpit_visibility")
	}
	return err
}

func (r *Repository) getRawOrganizationParameter(ctx context.Context, wsID uuid.UUID, key string) (*models.OrganizationParameter, error) {
	query := `
		SELECT id, workspace_id, config_key, config_value, description, is_active, created_at, updated_at
		FROM organization_parameters
		WHERE workspace_id = $1 AND config_key = $2 AND is_active = true;
	`
	var param models.OrganizationParameter
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, query, wsID, key).Scan(
			&param.ID, &param.WorkspaceID, &param.ConfigKey,
			&param.ConfigValue, &param.Description, &param.IsActive,
			&param.CreatedAt, &param.UpdatedAt,
		)
	})
	if err != nil {
		return nil, err
	}
	return &param, nil
}

// DeleteOrganizationParameter soft or hard deletes an organization parameter for a workspace.
func (r *Repository) DeleteOrganizationParameter(ctx context.Context, wsID uuid.UUID, key string) error {
	if r == nil || r.client == nil {
		return fmt.Errorf("database unavailable")
	}

	query := `DELETE FROM organization_parameters WHERE workspace_id = $1 AND config_key = $2;`
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, query, wsID, key); err != nil {
			return err
		}
		if key == models.OrgParamKeyCockpitMetricsVisibility {
			if _, err := tx.Exec(ctx, `DELETE FROM organization_configs WHERE workspace_id = $1;`, wsID); err != nil {
				return err
			}
		}
		return nil
	})
	if err == nil {
		r.InvalidateWorkspaceCache(ctx, wsID, "checklist", "org_param:"+key, "licensed_users", "llm_config_status", "llm_config_status:v2", "org_cockpit_cfg", "org_cockpit_cfg:missing", "cockpit_visibility")
	}
	return err
}

// ListOrganizationParameters retrieves all active organization parameters for a workspace.
func (r *Repository) ListOrganizationParameters(ctx context.Context, wsID uuid.UUID) ([]models.OrganizationParameter, error) {
	if r == nil || r.client == nil {
		return []models.OrganizationParameter{}, nil
	}

	query := `
		SELECT id, workspace_id, config_key, config_value, description, is_active, created_at, updated_at
		FROM organization_parameters
		WHERE workspace_id = $1 AND is_active = true
		ORDER BY config_key ASC;
	`
	var params []models.OrganizationParameter
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, query, wsID)
		if err != nil {
			return err
		}
		defer rows.Close()

		for rows.Next() {
			var p models.OrganizationParameter
			if err := rows.Scan(
				&p.ID, &p.WorkspaceID, &p.ConfigKey,
				&p.ConfigValue, &p.Description, &p.IsActive,
				&p.CreatedAt, &p.UpdatedAt,
			); err != nil {
				return err
			}
			params = append(params, p)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, fmt.Errorf("failed listing organization parameters: %w", err)
	}
	return params, nil
}

// ChecklistSummary summarizes workspace setup progress using a single cached database read.
type ChecklistSummary struct {
	WorkspaceCreated     bool     `json:"workspaceCreated"`
	VcsConnected         bool     `json:"vcsConnected"`
	VcsProviders         []string `json:"vcsProviders"`
	TrackedRepoCount     int      `json:"trackedRepoCount"`
	RepositoriesSelected bool     `json:"repositoriesSelected"`
	ReviewModeConfigured bool     `json:"reviewModeConfigured"`
	FirstReviewTriggered bool     `json:"firstReviewTriggered"`
	TeamInvited          bool     `json:"teamInvited"`
	CliInstalled         bool     `json:"cliInstalled"`
	IsDismissed          bool     `json:"isDismissed"`
}

// GetChecklistSummary loads all onboarding progress indicators for the workspace with Redis caching.
func (r *Repository) GetChecklistSummary(ctx context.Context, wsID uuid.UUID) (*ChecklistSummary, error) {
	if r == nil || r.client == nil {
		return nil, fmt.Errorf("database unavailable")
	}
	cKey := wsCacheKey(wsID, "checklist")
	if cached, ok := cache.GetJSON[ChecklistSummary](ctx, r.cache, cKey); ok {
		return &cached, nil
	}

	out := &ChecklistSummary{
		WorkspaceCreated: true,
		VcsProviders:     []string{},
	}

	var teamMembersCount int
	var referralInvitesCount int
	var hasCLIKeys bool
	var hasReviewMode bool
	var firstReviewTriggered bool
	var isDismissed bool
	var providers []string

	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT
				COALESCE((SELECT ARRAY_AGG(provider) FROM integration_connections WHERE workspace_id = $1 AND is_connected = true), ARRAY[]::text[]),
				COALESCE((SELECT COUNT(*) FROM tracked_repositories WHERE workspace_id = $1 AND is_active = true), 0)::int,
				COALESCE((SELECT COUNT(*) FROM team_members tm JOIN teams t ON t.id = tm.team_id WHERE t.workspace_id = $1), 0)::int,
				COALESCE((SELECT COUNT(*) FROM user_referrals WHERE workspace_id = $1), 0)::int,
				(
					EXISTS(SELECT 1 FROM team_cli_key WHERE workspace_id = $1 AND active = true) OR
					EXISTS(SELECT 1 FROM cli_devices WHERE workspace_id = $1) OR
					EXISTS(SELECT 1 FROM cli_auth_sessions WHERE workspace_id = $1 AND status IN ('completed', 'authorized', 'active'))
				),
				(
					EXISTS(SELECT 1 FROM parameters WHERE workspace_id = $1 AND config_key IN ('code_review_config', 'review_mode') AND active = true) OR
					EXISTS(SELECT 1 FROM organization_parameters WHERE workspace_id = $1 AND config_key IN ('code_review_config', 'platform_configs', 'review_mode') AND is_active = true) OR
					EXISTS(SELECT 1 FROM workspace_parameters WHERE workspace_id = $1) OR
					EXISTS(
						SELECT 1 FROM tracked_repositories
						WHERE workspace_id = $1
						  AND is_tracked = true
						  AND (
							(review_settings IS NOT NULL AND review_settings::text NOT IN ('{}', 'null', '')) OR
							(code_review_config IS NOT NULL AND code_review_config::text NOT IN ('{}', 'null', ''))
						  )
					) OR
					EXISTS(SELECT 1 FROM drixy_rules WHERE organization_id = $1)
				),
				(
					EXISTS(SELECT 1 FROM pull_request_reviews WHERE workspace_id = $1) OR
					EXISTS(SELECT 1 FROM code_findings WHERE workspace_id = $1) OR
					EXISTS(SELECT 1 FROM parameters WHERE workspace_id = $1 AND config_key = 'platform_configs' AND active = true AND COALESCE((config_value->>'finishOnboard')::boolean, false)) OR
					EXISTS(SELECT 1 FROM organization_parameters WHERE workspace_id = $1 AND config_key = 'platform_configs' AND is_active = true AND COALESCE((config_value->>'finishOnboard')::boolean, false))
				),
				COALESCE((SELECT (config_value->>'dismissed')::boolean FROM organization_parameters WHERE workspace_id = $1 AND config_key = 'checklist_dismissed' AND is_active = true LIMIT 1), false)
		`, wsID).Scan(
			&providers,
			&out.TrackedRepoCount,
			&teamMembersCount,
			&referralInvitesCount,
			&hasCLIKeys,
			&hasReviewMode,
			&firstReviewTriggered,
			&isDismissed,
		)
	})
	if err != nil {
		return nil, fmt.Errorf("failed loading checklist summary: %w", err)
	}

	out.IsDismissed = isDismissed

	for _, p := range providers {
		if trimmed := string(p); trimmed != "" {
			out.VcsProviders = append(out.VcsProviders, trimmed)
		}
	}
	out.VcsConnected = len(out.VcsProviders) > 0 || out.TrackedRepoCount > 0
	out.RepositoriesSelected = out.TrackedRepoCount > 0
	out.TeamInvited = teamMembersCount >= 1 || referralInvitesCount >= 1
	out.CliInstalled = hasCLIKeys
	out.ReviewModeConfigured = hasReviewMode
	out.FirstReviewTriggered = firstReviewTriggered

	cache.SetJSON(ctx, r.cache, cKey, out, 20*time.Second)
	return out, nil
}

// GetGlobalParameter loads a system-wide parameter JSON payload by key.
func (r *Repository) GetGlobalParameter(ctx context.Context, key string) ([]byte, error) {
	if r == nil || r.client == nil {
		return nil, nil
	}

	query := `SELECT config_value FROM global_parameters WHERE config_key = $1;`
	var raw []byte
	err := r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		row := tx.QueryRow(ctx, query, key)
		return row.Scan(&raw)
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("failed fetching global parameter %s: %w", key, err)
	}
	return raw, nil
}

// SetGlobalParameter creates or updates a system-wide parameter.
func (r *Repository) SetGlobalParameter(ctx context.Context, key string, val []byte, desc string) error {
	if r == nil || r.client == nil {
		return fmt.Errorf("database unavailable")
	}

	if len(val) == 0 {
		val = []byte("{}")
	}

	query := `
		INSERT INTO global_parameters (id, config_key, config_value, description, created_at, updated_at)
		VALUES ($1, $2, $3::jsonb, $4, now(), now())
		ON CONFLICT (config_key) DO UPDATE
		SET config_value = EXCLUDED.config_value,
		    description = CASE WHEN EXCLUDED.description <> '' THEN EXCLUDED.description ELSE global_parameters.description END,
		    updated_at = now();
	`
	return r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, query, uuid.New(), key, string(val), desc)
		return err
	})
}
