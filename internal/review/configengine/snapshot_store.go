package configengine

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/scandrix/backend/internal/database"
)

// PostgresConfigStore persists sparse UI config patches, workspace policy locks, and run snapshots under tenant RLS.
type PostgresConfigStore struct {
	db *database.Client
}

// NewPostgresConfigStore constructs a Postgres-backed 7-step config and snapshot store.
func NewPostgresConfigStore(db *database.Client) *PostgresConfigStore {
	return &PostgresConfigStore{db: db}
}

// SaveConfigSnapshot writes an immutable config snapshot row for a review run.
func (s *PostgresConfigStore) SaveConfigSnapshot(ctx context.Context, snap ConfigSnapshotRecord) error {
	if s == nil || s.db == nil || snap.WorkspaceID == uuid.Nil {
		return nil
	}
	cfgJSON, err := json.Marshal(snap.EffectiveConfig)
	if err != nil {
		return err
	}
	auditJSON, err := json.Marshal(snap.AuditTrail)
	if err != nil {
		return err
	}
	lockedJSON, err := json.Marshal(snap.LockedKeys)
	if err != nil {
		return err
	}
	return s.db.ExecWithTenant(ctx, snap.WorkspaceID, func(tx pgx.Tx) error {
		_, execErr := tx.Exec(ctx, `
			INSERT INTO public.review_run_config_snapshots (
				id, workspace_id, repository_id, review_id, ide_review_id, config_hash,
				effective_config, audit_trail, locked_keys, subdir_rules_count, source_branch, protected_branch, created_at
			) VALUES ($1, $2, $3, $4, $5, $6, $7::jsonb, $8::jsonb, $9::jsonb, $10, $11, $12, $13)
		`, snap.ID, snap.WorkspaceID, snap.RepositoryID, snap.ReviewID, snap.IDEReviewID, snap.ConfigHash,
			string(cfgJSON), string(auditJSON), string(lockedJSON), snap.SubdirRulesCount,
			snap.SourceBranch, snap.ProtectedBranch, snap.CreatedAt)
		return execErr
	})
}

// SaveSparseUIConfig atomically merges only dirty UI fields into `workspace_config_policies` without overwriting inherited keys.
func (s *PostgresConfigStore) SaveSparseUIConfig(
	ctx context.Context,
	workspaceID, repositoryID, updatedBy uuid.UUID,
	dirtyPatch SparseUIConfigPatch,
) (SparseUIConfigPatch, error) {
	if s == nil || s.db == nil {
		return SparseUIConfigPatch{}, errors.New("config database store unavailable")
	}
	var merged SparseUIConfigPatch
	err := s.db.ExecWithTenant(ctx, workspaceID, func(tx pgx.Tx) error {
		var existingJSON []byte
		qErr := tx.QueryRow(ctx, `
			SELECT sparse_patch
			FROM public.workspace_config_policies
			WHERE workspace_id = $1 AND scope = 'REPO_UI' AND repository_id = $2
			FOR UPDATE
		`, workspaceID, repositoryID).Scan(&existingJSON)
		var existing *SparseUIConfigPatch
		if qErr == nil && len(existingJSON) > 0 {
			var parsed SparseUIConfigPatch
			if json.Unmarshal(existingJSON, &parsed) == nil {
				existing = &parsed
			}
		} else if qErr != nil && !errors.Is(qErr, pgx.ErrNoRows) {
			return qErr
		}

		merged = ApplySparseUIPatch(existing, dirtyPatch)
		encoded, err := json.Marshal(merged)
		if err != nil {
			return err
		}
		_, execErr := tx.Exec(ctx, `
			INSERT INTO public.workspace_config_policies (
				workspace_id, scope, repository_id, sparse_patch, updated_by, updated_at
			) VALUES ($1, 'REPO_UI', $2, $3::jsonb, $4, now())
			ON CONFLICT (workspace_id, scope, COALESCE(repository_id, '00000000-0000-0000-0000-000000000000'::uuid))
			DO UPDATE SET sparse_patch = EXCLUDED.sparse_patch, updated_by = EXCLUDED.updated_by, updated_at = now()
		`, workspaceID, repositoryID, string(encoded), updatedBy)
		return execErr
	})
	return merged, err
}

// LoadSparseUIConfig loads persisted sparse UI overrides for a repository.
func (s *PostgresConfigStore) LoadSparseUIConfig(ctx context.Context, workspaceID, repositoryID uuid.UUID) (*SparseUIConfigPatch, error) {
	if s == nil || s.db == nil {
		return nil, nil
	}
	var raw []byte
	err := s.db.ExecWithTenant(ctx, workspaceID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT sparse_patch
			FROM public.workspace_config_policies
			WHERE workspace_id = $1 AND scope = 'REPO_UI' AND repository_id = $2
		`, workspaceID, repositoryID).Scan(&raw)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out SparseUIConfigPatch
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	return &out, nil
}
