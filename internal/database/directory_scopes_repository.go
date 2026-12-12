package database

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// SaveScopedCodeReviewConfig persists code review settings at Global, Repository, or Directory scope.
func (r *Repository) SaveScopedCodeReviewConfig(
	ctx context.Context,
	wsID uuid.UUID,
	repositoryID string,
	directoryID string,
	directoryPaths []string,
	configRaw []byte,
) error {
	if r == nil || r.client == nil {
		return fmt.Errorf("database client unavailable")
	}

	repoKey := strings.TrimSpace(repositoryID)
	if repoKey == "" || strings.EqualFold(repoKey, "global") {
		return r.UpdateWorkspaceReviewParameters(ctx, wsID, configRaw)
	}

	repoUUID, err := uuid.Parse(repoKey)
	if err != nil {
		return fmt.Errorf("invalid repositoryId: %w", err)
	}

	dirKey := strings.TrimSpace(directoryID)
	return r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		if dirKey == "" {
			tag, err := tx.Exec(ctx, `
				UPDATE tracked_repositories
				SET code_review_config = $3::jsonb, updated_at = NOW()
				WHERE workspace_id = $1 AND id = $2
			`, wsID, repoUUID, string(configRaw))
			if err != nil {
				return err
			}
			if tag.RowsAffected() == 0 {
				return pgx.ErrNoRows
			}
			return nil
		}

		var scopesRaw, dirCfgRaw []byte
		if err := tx.QueryRow(ctx, `
			SELECT directory_scopes, directory_code_review_configs
			FROM tracked_repositories
			WHERE workspace_id = $1 AND id = $2
		`, wsID, repoUUID).Scan(&scopesRaw, &dirCfgRaw); err != nil {
			return err
		}

		var scopes []CodeReviewDirectoryScope
		_ = json.Unmarshal(scopesRaw, &scopes)
		if len(directoryPaths) > 0 {
			found := false
			for i := range scopes {
				if scopes[i].ID == dirKey {
					scopes[i].Paths = directoryPaths
					found = true
					break
				}
			}
			if !found {
				scopes = append(scopes, CodeReviewDirectoryScope{ID: dirKey, Paths: directoryPaths})
			}
		}

		dirCfgMap := map[string]json.RawMessage{}
		_ = json.Unmarshal(dirCfgRaw, &dirCfgMap)
		dirCfgMap[dirKey] = json.RawMessage(configRaw)

		nextScopes, _ := json.Marshal(scopes)
		nextDirCfg, _ := json.Marshal(dirCfgMap)
		_, err := tx.Exec(ctx, `
			UPDATE tracked_repositories
			SET directory_scopes = $3::jsonb,
			    directory_code_review_configs = $4::jsonb,
			    updated_at = NOW()
			WHERE workspace_id = $1 AND id = $2
		`, wsID, repoUUID, string(nextScopes), string(nextDirCfg))
		return err
	})
}

// GetScopedCodeReviewConfig returns global, repository, and optional directory config layers.
func (r *Repository) GetScopedCodeReviewConfig(
	ctx context.Context,
	wsID uuid.UUID,
	repositoryID string,
	directoryID string,
) (globalRaw []byte, repoRaw []byte, dirRaw []byte, dirScopes []CodeReviewDirectoryScope, err error) {
	if r == nil || r.client == nil {
		return nil, nil, nil, nil, fmt.Errorf("database client unavailable")
	}

	globalRaw, _, err = r.GetWorkspaceParameters(ctx, wsID)
	if err != nil {
		return nil, nil, nil, nil, err
	}

	repoKey := strings.TrimSpace(repositoryID)
	if repoKey == "" || strings.EqualFold(repoKey, "global") {
		return globalRaw, nil, nil, nil, nil
	}
	repoUUID, err := uuid.Parse(repoKey)
	if err != nil {
		return globalRaw, nil, nil, nil, nil
	}

	err = r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		var scopesRaw, dirMapRaw []byte
		if scanErr := tx.QueryRow(ctx, `
			SELECT code_review_config, directory_scopes, directory_code_review_configs
			FROM tracked_repositories
			WHERE workspace_id = $1 AND id = $2
		`, wsID, repoUUID).Scan(&repoRaw, &scopesRaw, &dirMapRaw); scanErr != nil {
			return scanErr
		}
		_ = json.Unmarshal(scopesRaw, &dirScopes)
		if dirID := strings.TrimSpace(directoryID); dirID != "" {
			dirMap := map[string]json.RawMessage{}
			_ = json.Unmarshal(dirMapRaw, &dirMap)
			if raw, ok := dirMap[dirID]; ok {
				dirRaw = raw
			}
		}
		return nil
	})
	return globalRaw, repoRaw, dirRaw, dirScopes, err
}

// DeleteScopedCodeReviewConfig clears repository or directory code review overrides.
func (r *Repository) DeleteScopedCodeReviewConfig(ctx context.Context, wsID uuid.UUID, repositoryID, directoryID string) error {
	if r == nil || r.client == nil {
		return fmt.Errorf("database client unavailable")
	}
	repoUUID, err := uuid.Parse(strings.TrimSpace(repositoryID))
	if err != nil {
		return fmt.Errorf("invalid repositoryId: %w", err)
	}
	dirKey := strings.TrimSpace(directoryID)
	return r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		if dirKey == "" {
			_, err := tx.Exec(ctx, `
				UPDATE tracked_repositories
				SET code_review_config = '{}'::jsonb, updated_at = NOW()
				WHERE workspace_id = $1 AND id = $2
			`, wsID, repoUUID)
			return err
		}
		var scopesRaw, dirCfgRaw []byte
		if err := tx.QueryRow(ctx, `
			SELECT directory_scopes, directory_code_review_configs
			FROM tracked_repositories WHERE workspace_id = $1 AND id = $2
		`, wsID, repoUUID).Scan(&scopesRaw, &dirCfgRaw); err != nil {
			return err
		}
		var scopes []CodeReviewDirectoryScope
		_ = json.Unmarshal(scopesRaw, &scopes)
		kept := make([]CodeReviewDirectoryScope, 0, len(scopes))
		for _, s := range scopes {
			if s.ID != dirKey {
				kept = append(kept, s)
			}
		}
		dirMap := map[string]json.RawMessage{}
		_ = json.Unmarshal(dirCfgRaw, &dirMap)
		delete(dirMap, dirKey)
		nextScopes, _ := json.Marshal(kept)
		nextMap, _ := json.Marshal(dirMap)
		_, err := tx.Exec(ctx, `
			UPDATE tracked_repositories
			SET directory_scopes = $3::jsonb,
			    directory_code_review_configs = $4::jsonb,
			    updated_at = NOW()
			WHERE workspace_id = $1 AND id = $2
		`, wsID, repoUUID, string(nextScopes), string(nextMap))
		return err
	})
}

// TrackedCodeReviewConfig holds a workspace repository and its scoped review configs.
type TrackedCodeReviewConfig struct {
	RepositoryID        uuid.UUID
	NamespacePath       string
	IsActive            bool
	IsTracked           bool
	CodeReviewConfigRaw []byte
	DirectoryScopes     []CodeReviewDirectoryScope
	DirectoryConfigsRaw []byte
}

// ListTrackedCodeReviewConfigs returns active workspace repositories along with their
// repository and directory-level code review configuration JSON blobs.
func (r *Repository) ListTrackedCodeReviewConfigs(ctx context.Context, wsID uuid.UUID) ([]TrackedCodeReviewConfig, error) {
	if r == nil || r.client == nil {
		return []TrackedCodeReviewConfig{}, nil
	}

	out := make([]TrackedCodeReviewConfig, 0)
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT id, namespace_path, is_active, is_tracked, code_review_config, directory_scopes, directory_code_review_configs
			FROM tracked_repositories
			WHERE workspace_id = $1 AND is_active = TRUE
			ORDER BY namespace_path ASC
		`, wsID)
		if err != nil {
			return err
		}
		defer rows.Close()

		for rows.Next() {
			var (
				item         TrackedCodeReviewConfig
				dirScopesRaw []byte
			)
			if err := rows.Scan(
				&item.RepositoryID,
				&item.NamespacePath,
				&item.IsActive,
				&item.IsTracked,
				&item.CodeReviewConfigRaw,
				&dirScopesRaw,
				&item.DirectoryConfigsRaw,
			); err != nil {
				return err
			}
			_ = json.Unmarshal(dirScopesRaw, &item.DirectoryScopes)
			if item.DirectoryScopes == nil {
				item.DirectoryScopes = []CodeReviewDirectoryScope{}
			}
			out = append(out, item)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func mergeJSONPatchMap(dst, patch map[string]any) map[string]any {
	if dst == nil {
		dst = make(map[string]any)
	}
	for k, pv := range patch {
		pMap, pIsMap := pv.(map[string]any)
		if pIsMap {
			if existing, ok := dst[k].(map[string]any); ok {
				dst[k] = mergeJSONPatchMap(existing, pMap)
				continue
			}
			dst[k] = mergeJSONPatchMap(nil, pMap)
			continue
		}
		dst[k] = pv
	}
	return dst
}

func deleteDotPath(m map[string]any, parts []string) {
	if m == nil || len(parts) == 0 {
		return
	}
	if len(parts) == 1 {
		delete(m, parts[0])
		return
	}
	child, ok := m[parts[0]].(map[string]any)
	if !ok {
		return
	}
	deleteDotPath(child, parts[1:])
	if len(child) == 0 {
		delete(m, parts[0])
	}
}

func applyConfigPatchAndInherit(existingRaw, patchRaw []byte, inheritFields []string) ([]byte, error) {
	merged := make(map[string]any)
	if len(existingRaw) > 2 {
		_ = json.Unmarshal(existingRaw, &merged)
	}
	if len(patchRaw) > 0 && string(patchRaw) != "null" {
		var patchMap map[string]any
		if err := json.Unmarshal(patchRaw, &patchMap); err != nil {
			return nil, fmt.Errorf("invalid configValue patch object: %w", err)
		}
		if patchMap != nil {
			merged = mergeJSONPatchMap(merged, patchMap)
		}
	}
	for _, path := range inheritFields {
		trimmed := strings.TrimSpace(path)
		if trimmed == "" {
			continue
		}
		deleteDotPath(merged, strings.Split(trimmed, "."))
	}
	return json.Marshal(merged)
}

// PatchScopedCodeReviewConfig applies a partial settings patch (and optional inherited-field deletions)
// over the stored configuration at Global, Repository, or Directory scope.
func (r *Repository) PatchScopedCodeReviewConfig(
	ctx context.Context,
	wsID uuid.UUID,
	repositoryID string,
	directoryID string,
	directoryPaths []string,
	patchRaw []byte,
	inheritFields []string,
) ([]byte, error) {
	if r == nil || r.client == nil {
		return nil, fmt.Errorf("database client unavailable")
	}

	repoKey := strings.TrimSpace(repositoryID)
	if repoKey == "" || strings.EqualFold(repoKey, "global") {
		existingRaw, _, err := r.GetWorkspaceParameters(ctx, wsID)
		if err != nil {
			return nil, err
		}
		nextRaw, err := applyConfigPatchAndInherit(existingRaw, patchRaw, inheritFields)
		if err != nil {
			return nil, err
		}
		if err := r.UpdateWorkspaceReviewParameters(ctx, wsID, nextRaw); err != nil {
			return nil, err
		}
		return nextRaw, nil
	}

	repoUUID, err := uuid.Parse(repoKey)
	if err != nil {
		// Also allow callers passing GitHub/GitLab external_id or namespace_path.
		err = r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
			return tx.QueryRow(ctx, `
				SELECT id
				FROM tracked_repositories
				WHERE workspace_id = $1 AND (external_id = $2 OR LOWER(namespace_path) = LOWER($2))
				LIMIT 1
			`, wsID, repoKey).Scan(&repoUUID)
		})
		if err != nil {
			return nil, fmt.Errorf("invalid repositoryId: %w", err)
		}
	}

	dirKey := strings.TrimSpace(directoryID)
	var persisted []byte
	err = r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		if dirKey == "" {
			var existingRaw []byte
			if err := tx.QueryRow(ctx, `
				SELECT code_review_config
				FROM tracked_repositories
				WHERE workspace_id = $1 AND id = $2
			`, wsID, repoUUID).Scan(&existingRaw); err != nil {
				return err
			}
			nextRaw, err := applyConfigPatchAndInherit(existingRaw, patchRaw, inheritFields)
			if err != nil {
				return err
			}
			persisted = nextRaw
			tag, err := tx.Exec(ctx, `
				UPDATE tracked_repositories
				SET code_review_config = $3::jsonb, updated_at = NOW()
				WHERE workspace_id = $1 AND id = $2
			`, wsID, repoUUID, string(nextRaw))
			if err != nil {
				return err
			}
			if tag.RowsAffected() == 0 {
				return pgx.ErrNoRows
			}
			return nil
		}

		var scopesRaw, dirCfgRaw []byte
		if err := tx.QueryRow(ctx, `
			SELECT directory_scopes, directory_code_review_configs
			FROM tracked_repositories
			WHERE workspace_id = $1 AND id = $2
		`, wsID, repoUUID).Scan(&scopesRaw, &dirCfgRaw); err != nil {
			return err
		}

		var scopes []CodeReviewDirectoryScope
		_ = json.Unmarshal(scopesRaw, &scopes)
		if len(directoryPaths) > 0 {
			found := false
			for i := range scopes {
				if scopes[i].ID == dirKey {
					scopes[i].Paths = directoryPaths
					found = true
					break
				}
			}
			if !found {
				scopes = append(scopes, CodeReviewDirectoryScope{ID: dirKey, Paths: directoryPaths})
			}
		}

		dirCfgMap := map[string]json.RawMessage{}
		_ = json.Unmarshal(dirCfgRaw, &dirCfgMap)
		nextRaw, err := applyConfigPatchAndInherit(dirCfgMap[dirKey], patchRaw, inheritFields)
		if err != nil {
			return err
		}
		persisted = nextRaw
		dirCfgMap[dirKey] = json.RawMessage(nextRaw)

		nextScopes, _ := json.Marshal(scopes)
		nextDirCfg, _ := json.Marshal(dirCfgMap)
		_, err = tx.Exec(ctx, `
			UPDATE tracked_repositories
			SET directory_scopes = $3::jsonb,
			    directory_code_review_configs = $4::jsonb,
			    updated_at = NOW()
			WHERE workspace_id = $1 AND id = $2
		`, wsID, repoUUID, string(nextScopes), string(nextDirCfg))
		return err
	})
	if err != nil {
		return nil, err
	}
	return persisted, nil
}

// GetAllCodeReviewOverrideSummary returns per-repository & per-directory override summaries.
func (r *Repository) GetAllCodeReviewOverrideSummary(ctx context.Context, wsID uuid.UUID) ([]map[string]any, error) {
	if r == nil || r.client == nil {
		return nil, fmt.Errorf("database client unavailable")
	}
	out := make([]map[string]any, 0)
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT id::text, code_review_config, directory_code_review_configs
			FROM tracked_repositories
			WHERE workspace_id = $1
		`, wsID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var repoID string
			var repoCfgRaw, dirMapRaw []byte
			if err := rows.Scan(&repoID, &repoCfgRaw, &dirMapRaw); err != nil {
				return err
			}
			repoMap := map[string]any{}
			_ = json.Unmarshal(repoCfgRaw, &repoMap)
			dirMap := map[string]map[string]any{}
			_ = json.Unmarshal(dirMapRaw, &dirMap)
			dirCounts := make([]map[string]any, 0, len(dirMap))
			for dirID, cfg := range dirMap {
				dirCounts = append(dirCounts, map[string]any{
					"directoryId":   dirID,
					"overrideCount": len(cfg),
				})
			}
			out = append(out, map[string]any{
				"repositoryId":            repoID,
				"repositoryOverrideCount": len(repoMap),
				"directoryOverrideCounts": dirCounts,
			})
		}
		return rows.Err()
	})
	return out, err
}
