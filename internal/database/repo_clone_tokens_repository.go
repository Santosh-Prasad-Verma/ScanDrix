package database

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/scandrix/backend/internal/security/kms"
	"github.com/scandrix/backend/pkg/models"
)

// WorkspaceSandboxPolicy holds P0-08/P0-04 workspace-scoped GL/BB sandbox allowlist
// and emergency workspace sandbox pause state.
type WorkspaceSandboxPolicy struct {
	WorkspaceID         uuid.UUID  `json:"workspaceId"`
	GLBBSandboxEnabled  bool       `json:"glBbSandboxEnabled"`
	SandboxPaused       bool       `json:"sandboxPaused"`
	SandboxPausedReason string     `json:"sandboxPausedReason,omitempty"`
	SandboxPausedAt     *time.Time `json:"sandboxPausedAt,omitempty"`
}

// RepoCloneTokenStatus reports non-secret metadata about a tracked repository's
// per-repo read-only sandbox clone credential (P0-08).
type RepoCloneTokenStatus struct {
	RepositoryID  uuid.UUID          `json:"repositoryId"`
	Provider      models.SCMProvider `json:"provider"`
	NamespacePath string             `json:"namespacePath"`
	Configured    bool               `json:"configured"`
	Scopes        string             `json:"scopes,omitempty"`
	RotatedAt     *time.Time         `json:"rotatedAt,omitempty"`
}

// ErrTrackedRepositoryNotFound is returned when a per-repo credential mutation targets a missing/foreign repo.
var ErrTrackedRepositoryNotFound = errors.New("tracked repository not found in workspace")

// GetWorkspaceSandboxPolicy reads the workspace's P0-08 GL/BB sandbox allowlist & pause flags.
func (r *Repository) GetWorkspaceSandboxPolicy(ctx context.Context, wsID uuid.UUID) (*WorkspaceSandboxPolicy, error) {
	if r == nil || r.client == nil {
		return nil, fmt.Errorf("database unavailable")
	}
	if wsID == uuid.Nil {
		return nil, fmt.Errorf("workspace ID is required")
	}

	var out WorkspaceSandboxPolicy
	out.WorkspaceID = wsID
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT COALESCE(gl_bb_sandbox_enabled, false),
			       COALESCE(sandbox_paused, false),
			       COALESCE(sandbox_paused_reason, ''),
			       sandbox_paused_at
			FROM public.workspaces
			WHERE id = $1
		`, wsID).Scan(&out.GLBBSandboxEnabled, &out.SandboxPaused, &out.SandboxPausedReason, &out.SandboxPausedAt)
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// UpdateWorkspaceSandboxPolicy atomically updates gl_bb_sandbox_enabled and/or sandbox_paused
// under tenant RLS and invalidates workspace caches.
func (r *Repository) UpdateWorkspaceSandboxPolicy(
	ctx context.Context,
	wsID uuid.UUID,
	glBbEnabled *bool,
	sandboxPaused *bool,
	pausedReason *string,
) (*WorkspaceSandboxPolicy, error) {
	if r == nil || r.client == nil {
		return nil, fmt.Errorf("database unavailable")
	}
	if wsID == uuid.Nil {
		return nil, fmt.Errorf("workspace ID is required")
	}

	var reasonClean string
	if pausedReason != nil {
		reasonClean = strings.TrimSpace(*pausedReason)
		if len(reasonClean) > 280 {
			reasonClean = reasonClean[:280]
		}
	}

	var out WorkspaceSandboxPolicy
	out.WorkspaceID = wsID
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		var curGLBB, curPaused bool
		var curReason string
		var curPausedAt *time.Time
		if qErr := tx.QueryRow(ctx, `
			SELECT COALESCE(gl_bb_sandbox_enabled, false),
			       COALESCE(sandbox_paused, false),
			       COALESCE(sandbox_paused_reason, ''),
			       sandbox_paused_at
			FROM public.workspaces
			WHERE id = $1
			FOR UPDATE
		`, wsID).Scan(&curGLBB, &curPaused, &curReason, &curPausedAt); qErr != nil {
			return qErr
		}

		if glBbEnabled != nil {
			curGLBB = *glBbEnabled
		}
		if sandboxPaused != nil {
			curPaused = *sandboxPaused
			if curPaused {
				now := time.Now().UTC()
				curPausedAt = &now
				if reasonClean != "" {
					curReason = reasonClean
				} else if curReason == "" {
					curReason = "paused by workspace owner"
				}
			} else {
				curPausedAt = nil
				curReason = ""
			}
		} else if pausedReason != nil && curPaused {
			curReason = reasonClean
		}

		_, execErr := tx.Exec(ctx, `
			UPDATE public.workspaces
			SET gl_bb_sandbox_enabled = $1,
			    sandbox_paused = $2,
			    sandbox_paused_reason = $3,
			    sandbox_paused_at = $4,
			    updated_at = now()
			WHERE id = $5
		`, curGLBB, curPaused, curReason, curPausedAt, wsID)
		if execErr != nil {
			return execErr
		}
		out.GLBBSandboxEnabled = curGLBB
		out.SandboxPaused = curPaused
		out.SandboxPausedReason = curReason
		out.SandboxPausedAt = curPausedAt
		return nil
	})
	if err != nil {
		return nil, err
	}
	r.InvalidateWorkspaceCache(ctx, wsID, "meta", "plan_details", "capabilities", "checklist")
	return &out, nil
}

// UpsertRepoReadOnlyCloneToken validates repo ownership and seals tokenPlain using
// per-(workspace_id, repo_id) KMS AAD and AWS KMS EncryptionContext (P0-08).
func (r *Repository) UpsertRepoReadOnlyCloneToken(
	ctx context.Context,
	wsID, repoID uuid.UUID,
	provider models.SCMProvider,
	scopes, tokenPlain string,
) error {
	if r == nil || r.client == nil {
		return fmt.Errorf("database unavailable")
	}
	if wsID == uuid.Nil || repoID == uuid.Nil {
		return fmt.Errorf("workspace_id and repository_id are required")
	}
	cleanProv := strings.ToLower(strings.TrimSpace(string(provider)))
	if cleanProv != "gitlab" && cleanProv != "bitbucket" {
		return fmt.Errorf("per-repo RO clone tokens apply only to gitlab or bitbucket repositories (got %q)", cleanProv)
	}
	cleanTok := strings.TrimSpace(tokenPlain)
	if cleanTok == "" {
		return fmt.Errorf("non-empty read-only clone token is required")
	}

	sealed, encErr := r.encryptRepoStoredSecret(ctx, wsID, repoID, kms.PurposeRepoReadOnlyClone, cleanTok)
	if encErr != nil || sealed == "" || sealed == cleanTok {
		return fmt.Errorf("cryptographic failure: cannot seal per-repo read-only clone token: %w", encErr)
	}

	cleanScopes := strings.TrimSpace(scopes)
	if len(cleanScopes) > 512 {
		cleanScopes = cleanScopes[:512]
	}

	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		tag, execErr := tx.Exec(ctx, `
			UPDATE public.tracked_repositories
			SET ro_clone_token_enc = $1,
			    ro_clone_token_provider = $2,
			    ro_clone_token_scopes = $3,
			    ro_clone_token_rotated_at = now(),
			    updated_at = now()
			WHERE workspace_id = $4
			  AND id = $5
			  AND lower(provider) = $2
		`, sealed, cleanProv, cleanScopes, wsID, repoID)
		if execErr != nil {
			return execErr
		}
		if tag.RowsAffected() == 0 {
			return ErrTrackedRepositoryNotFound
		}
		return nil
	})
	return err
}

// GetDecryptedRepoReadOnlyCloneToken retrieves and unseals the per-repository GL/BB clone credential,
// verifying matching workspace_id + repository_id in KMS AAD / EncryptionContext (failing closed on mismatch/revocation).
func (r *Repository) GetDecryptedRepoReadOnlyCloneToken(
	ctx context.Context,
	wsID, repoID uuid.UUID,
) (models.SCMProvider, string, string, error) {
	if r == nil || r.client == nil {
		return "", "", "", fmt.Errorf("database unavailable")
	}
	if wsID == uuid.Nil || repoID == uuid.Nil {
		return "", "", "", fmt.Errorf("workspace_id and repository_id are required")
	}

	var providerRaw, enc, scopes string
	var active bool
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT lower(provider),
			       COALESCE(ro_clone_token_enc, ''),
			       COALESCE(ro_clone_token_scopes, ''),
			       is_active
			FROM public.tracked_repositories
			WHERE workspace_id = $1 AND id = $2
			LIMIT 1
		`, wsID, repoID).Scan(&providerRaw, &enc, &scopes, &active)
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", "", "", ErrTrackedRepositoryNotFound
		}
		return "", "", "", err
	}
	if !active || strings.TrimSpace(enc) == "" {
		return models.SCMProvider(providerRaw), "", scopes, nil
	}
	plain, decErr := r.decryptRepoStoredSecretStrict(ctx, wsID, repoID, kms.PurposeRepoReadOnlyClone, enc)
	if decErr != nil {
		return models.SCMProvider(providerRaw), "", scopes, decErr
	}
	return models.SCMProvider(providerRaw), plain, scopes, nil
}

// RevokeRepoReadOnlyCloneToken wipes a single repository's RO clone token and marks any lease invalidated.
func (r *Repository) RevokeRepoReadOnlyCloneToken(ctx context.Context, wsID, repoID uuid.UUID) error {
	if r == nil || r.client == nil {
		return fmt.Errorf("database unavailable")
	}
	return r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
			UPDATE public.tracked_repositories
			SET ro_clone_token_enc = '',
			    ro_clone_token_scopes = '',
			    ro_clone_token_rotated_at = now(),
			    updated_at = now()
			WHERE workspace_id = $1 AND id = $2
		`, wsID, repoID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return ErrTrackedRepositoryNotFound
		}
		return nil
	})
}

// RevokeAllGLBBRepoCloneTokens immediately wipes all GitLab/Bitbucket per-repo clone tokens in a workspace.
func (r *Repository) RevokeAllGLBBRepoCloneTokens(ctx context.Context, wsID uuid.UUID) (int64, error) {
	if r == nil || r.client == nil {
		return 0, fmt.Errorf("database unavailable")
	}
	var affected int64
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
			UPDATE public.tracked_repositories
			SET ro_clone_token_enc = '',
			    ro_clone_token_scopes = '',
			    ro_clone_token_rotated_at = now(),
			    updated_at = now()
			WHERE workspace_id = $1
			  AND lower(provider) IN ('gitlab', 'bitbucket')
			  AND COALESCE(ro_clone_token_enc, '') <> ''
		`, wsID)
		if err != nil {
			return err
		}
		affected = tag.RowsAffected()
		return nil
	})
	return affected, err
}

// ListRepoCloneTokenStatuses lists tracked GitLab and Bitbucket repositories alongside their
// non-secret RO clone token configuration state.
func (r *Repository) ListRepoCloneTokenStatuses(ctx context.Context, wsID uuid.UUID) ([]RepoCloneTokenStatus, error) {
	if r == nil || r.client == nil {
		return []RepoCloneTokenStatus{}, nil
	}
	out := make([]RepoCloneTokenStatus, 0)
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT id,
			       lower(provider),
			       namespace_path,
			       (COALESCE(ro_clone_token_enc, '') <> ''),
			       COALESCE(ro_clone_token_scopes, ''),
			       ro_clone_token_rotated_at
			FROM public.tracked_repositories
			WHERE workspace_id = $1
			  AND lower(provider) IN ('gitlab', 'bitbucket')
			  AND is_active = true
			ORDER BY provider ASC, namespace_path ASC
		`, wsID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var rec RepoCloneTokenStatus
			var provStr string
			if sErr := rows.Scan(&rec.RepositoryID, &provStr, &rec.NamespacePath, &rec.Configured, &rec.Scopes, &rec.RotatedAt); sErr != nil {
				return sErr
			}
			rec.Provider = models.SCMProvider(provStr)
			out = append(out, rec)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}
