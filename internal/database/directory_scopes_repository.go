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
