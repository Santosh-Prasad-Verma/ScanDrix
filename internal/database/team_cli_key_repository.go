package database

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/scandrix/backend/pkg/models"
)

// ErrTeamCLIKeyNotFound indicates a requested CLI key does not exist in the caller's workspace.
var ErrTeamCLIKeyNotFound = errors.New("team CLI key not found")

// ErrTeamNotFoundInWorkspace indicates a supplied team_id does not belong to the caller's workspace.
var ErrTeamNotFoundInWorkspace = errors.New("team not found in workspace")

// CreateTeamCLIKey persists a new hashed CLI/team API key under workspace RLS (PROD-005).
func (r *Repository) CreateTeamCLIKey(
	ctx context.Context,
	wsID uuid.UUID,
	teamID *uuid.UUID,
	name, keyHash, keyPrefix string,
	configJSON []byte,
	expiresAt *time.Time,
) (*models.TeamCLIKey, error) {
	if r == nil || r.client == nil {
		return nil, errors.New("database unavailable")
	}
	if wsID == uuid.Nil {
		return nil, errors.New("workspace_id is required")
	}
	if strings.TrimSpace(name) == "" || strings.TrimSpace(keyHash) == "" || strings.TrimSpace(keyPrefix) == "" {
		return nil, errors.New("name, keyHash, and keyPrefix are required")
	}
	if len(configJSON) == 0 || !json.Valid(configJSON) {
		configJSON = []byte("{}")
	}

	var out models.TeamCLIKey
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		if teamID != nil && *teamID != uuid.Nil {
			var exists bool
			if qErr := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM public.teams WHERE id = $1 AND workspace_id = $2)`, *teamID, wsID).Scan(&exists); qErr != nil {
				return qErr
			}
			if !exists {
				return ErrTeamNotFoundInWorkspace
			}
		}
		return tx.QueryRow(ctx, `
			INSERT INTO public.team_cli_key (
				workspace_id, team_id, name, "keyHash", "keyPrefix", active, config, "expiresAt"
			) VALUES ($1, $2, $3, $4, $5, true, $6::jsonb, $7)
			RETURNING uuid, workspace_id, team_id, name, "keyPrefix", active, config, "lastUsedAt", "expiresAt", "createdAt", "updatedAt"
		`, wsID, teamID, strings.TrimSpace(name), keyHash, keyPrefix, string(configJSON), expiresAt).Scan(
			&out.ID, &out.WorkspaceID, &out.TeamID, &out.Name, &out.KeyPrefix, &out.Active, &out.Config,
			&out.LastUsedAt, &out.ExpiresAt, &out.CreatedAt, &out.UpdatedAt,
		)
	})
	if err != nil {
		return nil, err
	}
	r.InvalidateWorkspaceCache(ctx, wsID, "checklist")
	return &out, nil
}

// ListTeamCLIKeys returns active and revoked CLI keys scoped to wsID (without key hashes).
func (r *Repository) ListTeamCLIKeys(ctx context.Context, wsID uuid.UUID) ([]*models.TeamCLIKey, error) {
	if r == nil || r.client == nil {
		return nil, errors.New("database unavailable")
	}
	if wsID == uuid.Nil {
		return nil, errors.New("workspace_id is required")
	}

	var keys []*models.TeamCLIKey
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT uuid, workspace_id, team_id, name, "keyPrefix", active, config, "lastUsedAt", "expiresAt", "createdAt", "updatedAt"
			FROM public.team_cli_key
			WHERE workspace_id = $1
			ORDER BY "createdAt" DESC
			LIMIT 200
		`, wsID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var k models.TeamCLIKey
			if scanErr := rows.Scan(
				&k.ID, &k.WorkspaceID, &k.TeamID, &k.Name, &k.KeyPrefix, &k.Active, &k.Config,
				&k.LastUsedAt, &k.ExpiresAt, &k.CreatedAt, &k.UpdatedAt,
			); scanErr != nil {
				return scanErr
			}
			keys = append(keys, &k)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return keys, nil
}

// RevokeTeamCLIKey deactivates a workspace CLI key under tenant RLS.
func (r *Repository) RevokeTeamCLIKey(ctx context.Context, wsID, keyID uuid.UUID) error {
	if r == nil || r.client == nil {
		return errors.New("database unavailable")
	}
	if wsID == uuid.Nil || keyID == uuid.Nil {
		return errors.New("workspace_id and key_id are required")
	}

	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		tag, execErr := tx.Exec(ctx, `
			UPDATE public.team_cli_key
			SET active = false, "updatedAt" = now()
			WHERE uuid = $1 AND workspace_id = $2
		`, keyID, wsID)
		if execErr != nil {
			return execErr
		}
		if tag.RowsAffected() == 0 {
			return ErrTeamCLIKeyNotFound
		}
		return nil
	})
	if err == nil {
		r.InvalidateWorkspaceCache(ctx, wsID, "checklist")
	}
	return err
}

// VerifyTeamCLIKeyByHash validates an active, unexpired API key hash across workspaces using
// ExecAsSystem (required because team_cli_key has FORCE RLS before workspace context is bound)
// and updates lastUsedAt throttled to once per minute.
func (r *Repository) VerifyTeamCLIKeyByHash(ctx context.Context, keyHash string) (*models.TeamCLIKey, error) {
	if r == nil || r.client == nil {
		return nil, errors.New("database unavailable")
	}
	cleanHash := strings.TrimSpace(keyHash)
	if cleanHash == "" {
		return nil, ErrTeamCLIKeyNotFound
	}

	var out models.TeamCLIKey
	err := r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		if qErr := tx.QueryRow(ctx, `
			SELECT k.uuid, k.workspace_id, k.team_id, k.name, k."keyPrefix", k.active, k.config, k."lastUsedAt", k."expiresAt", k."createdAt", k."updatedAt"
			FROM public.team_cli_key k
			JOIN public.workspaces w ON w.id = k.workspace_id
			WHERE k."keyHash" = $1
			  AND k.active = true
			  AND (k."expiresAt" IS NULL OR k."expiresAt" > now())
			  AND UPPER(COALESCE(w.status::text, 'ACTIVE')) = 'ACTIVE'
			LIMIT 1
		`, cleanHash).Scan(
			&out.ID, &out.WorkspaceID, &out.TeamID, &out.Name, &out.KeyPrefix, &out.Active, &out.Config,
			&out.LastUsedAt, &out.ExpiresAt, &out.CreatedAt, &out.UpdatedAt,
		); qErr != nil {
			if errors.Is(qErr, pgx.ErrNoRows) {
				return ErrTeamCLIKeyNotFound
			}
			return qErr
		}
		if _, updErr := tx.Exec(ctx, `
			UPDATE public.team_cli_key
			SET "lastUsedAt" = now(), "updatedAt" = now()
			WHERE uuid = $1
			  AND ("lastUsedAt" IS NULL OR "lastUsedAt" < now() - interval '1 minute')
		`, out.ID); updErr != nil {
			return updErr
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}
