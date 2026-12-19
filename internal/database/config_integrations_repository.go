package database

import (
	"context"
	"errors"
	"fmt"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/scandrix/backend/internal/security/kms"
	"github.com/scandrix/backend/pkg/models"
	"strings"
)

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
