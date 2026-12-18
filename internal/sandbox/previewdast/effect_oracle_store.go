package previewdast

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/scandrix/backend/internal/database"
)

// EffectOracleStore persists Dual-VM Effect Oracle proofs under PostgreSQL tenant RLS.
type EffectOracleStore struct {
	client *database.Client
}

// NewEffectOracleStore creates a Postgres-backed EffectOracleStore.
func NewEffectOracleStore(client *database.Client) *EffectOracleStore {
	if client == nil || client.Pool == nil {
		return nil
	}
	return &EffectOracleStore{client: client}
}

// SaveVerification inserts an effect_oracle_verifications record under workspace RLS.
func (s *EffectOracleStore) SaveVerification(ctx context.Context, v OracleVerificationResult) (*OracleVerificationResult, error) {
	if s == nil || s.client == nil || s.client.Pool == nil {
		return &v, nil
	}
	if v.WorkspaceID == uuid.Nil || v.RepositoryID == uuid.Nil {
		return nil, errors.New("workspace_id and repository_id are required")
	}
	evRaw, _ := json.Marshal(v.EffectEvidence)
	if len(evRaw) == 0 {
		evRaw = []byte("{}")
	}
	var out OracleVerificationResult
	err := s.client.ExecWithTenant(ctx, v.WorkspaceID, func(tx pgx.Tx) error {
		var kindStr string
		var oEv []byte
		err := tx.QueryRow(ctx, `
			INSERT INTO public.effect_oracle_verifications (
				workspace_id, repository_id, scan_id, finding_fingerprint, target_vm_id,
				exploit_vm_id, oracle_kind, status, reason, effect_evidence, duration_ms
			)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10::jsonb, $11)
			RETURNING id, workspace_id, repository_id, scan_id, finding_fingerprint, target_vm_id,
			          exploit_vm_id, oracle_kind, status, reason, effect_evidence, duration_ms, verified_at
		`,
			v.WorkspaceID, v.RepositoryID, v.ScanID, v.FindingFingerprint, v.TargetVMID,
			v.ExploitVMID, string(v.OracleKind), v.Status, v.Reason, string(evRaw), v.DurationMs,
		).Scan(
			&out.ID, &out.WorkspaceID, &out.RepositoryID, &out.ScanID, &out.FindingFingerprint, &out.TargetVMID,
			&out.ExploitVMID, &kindStr, &out.Status, &out.Reason, &oEv, &out.DurationMs, &out.VerifiedAt,
		)
		if err != nil {
			return err
		}
		out.OracleKind = OracleKind(kindStr)
		_ = json.Unmarshal(oEv, &out.EffectEvidence)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// ListVerifications queries recent Dual-VM Effect Oracle proofs for a repository.
func (s *EffectOracleStore) ListVerifications(ctx context.Context, wsID, repoID uuid.UUID, limit int) ([]OracleVerificationResult, error) {
	if s == nil || s.client == nil || s.client.Pool == nil || wsID == uuid.Nil || repoID == uuid.Nil {
		return []OracleVerificationResult{}, nil
	}
	if limit <= 0 || limit > 100 {
		limit = 25
	}
	out := make([]OracleVerificationResult, 0)
	err := s.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		rows, qErr := tx.Query(ctx, `
			SELECT id, workspace_id, repository_id, scan_id, finding_fingerprint, target_vm_id,
			       exploit_vm_id, oracle_kind, status, reason, effect_evidence, duration_ms, verified_at
			FROM public.effect_oracle_verifications
			WHERE workspace_id = $1 AND repository_id = $2
			ORDER BY verified_at DESC
			LIMIT $3
		`, wsID, repoID, limit)
		if qErr != nil {
			return qErr
		}
		defer rows.Close()
		for rows.Next() {
			var v OracleVerificationResult
			var kindStr string
			var oEv []byte
			if err := rows.Scan(
				&v.ID, &v.WorkspaceID, &v.RepositoryID, &v.ScanID, &v.FindingFingerprint, &v.TargetVMID,
				&v.ExploitVMID, &kindStr, &v.Status, &v.Reason, &oEv, &v.DurationMs, &v.VerifiedAt,
			); err != nil {
				return err
			}
			v.OracleKind = OracleKind(kindStr)
			_ = json.Unmarshal(oEv, &v.EffectEvidence)
			out = append(out, v)
		}
		return rows.Err()
	})
	return out, err
}

// IsRepositoryAuthorized reports whether a Workspace Owner has explicitly persisted Dual-VM Effect Oracle consent.
func (s *EffectOracleStore) IsRepositoryAuthorized(ctx context.Context, wsID, repoID uuid.UUID) (bool, error) {
	if s == nil || s.client == nil || s.client.Pool == nil {
		return false, errors.New("effect oracle store unavailable")
	}
	if wsID == uuid.Nil || repoID == uuid.Nil {
		return false, errors.New("workspace_id and repository_id are required")
	}
	var authorized bool
	err := s.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT effect_oracle_authorized
			FROM public.tracked_repositories
			WHERE workspace_id = $1 AND id = $2 AND is_tracked
		`, wsID, repoID).Scan(&authorized)
	})
	return authorized, err
}

// SetRepositoryAuthorization persists Owner consent for Dual-VM Effect Oracle exploitation on one tracked repository.
func (s *EffectOracleStore) SetRepositoryAuthorization(ctx context.Context, wsID, repoID, ownerUserID uuid.UUID, authorized bool) error {
	if s == nil || s.client == nil || s.client.Pool == nil {
		return errors.New("effect oracle store unavailable")
	}
	if wsID == uuid.Nil || repoID == uuid.Nil || ownerUserID == uuid.Nil {
		return errors.New("workspace_id, repository_id, and owner user_id are required")
	}
	return s.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
			UPDATE public.tracked_repositories
			SET effect_oracle_authorized = $3,
			    effect_oracle_authorized_by = CASE WHEN $3 THEN $4 ELSE NULL END,
			    effect_oracle_authorized_at = CASE WHEN $3 THEN now() ELSE NULL END,
			    updated_at = now()
			WHERE workspace_id = $1 AND id = $2 AND is_tracked
		`, wsID, repoID, authorized, ownerUserID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return pgx.ErrNoRows
		}
		return nil
	})
}

// RegisterOOBToken persists a short-lived HTTP OOB callback token hash inside the workspace RLS boundary.
func (s *EffectOracleStore) RegisterOOBToken(ctx context.Context, wsID, repoID uuid.UUID, tokenHash, assertionKey string, expiresAt time.Time) error {
	if s == nil || s.client == nil || s.client.Pool == nil {
		return errors.New("effect oracle store unavailable")
	}
	return s.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO public.effect_oracle_oob_tokens (token_hash, workspace_id, repository_id, assertion_key, expires_at)
			VALUES ($1, $2, $3, $4, $5)
			ON CONFLICT (token_hash) DO NOTHING
		`, tokenHash, wsID, repoID, assertionKey, expiresAt)
		return err
	})
}

// RecordOOBTokenHit records an unauthenticated external callback hit matched strictly by cryptographic tokenHash.
func (s *EffectOracleStore) RecordOOBTokenHit(ctx context.Context, tokenHash string) (bool, error) {
	if s == nil || s.client == nil || s.client.Pool == nil {
		return false, nil
	}
	var updated bool
	err := s.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		tag, execErr := tx.Exec(ctx, `
			UPDATE public.effect_oracle_oob_tokens
			SET hit_at = COALESCE(hit_at, now())
			WHERE token_hash = $1 AND expires_at > now()
		`, tokenHash)
		if execErr == nil && tag.RowsAffected() > 0 {
			updated = true
		}
		return execErr
	})
	return updated, err
}

// GetOOBTokenHit checks if an issued OOB token received a callback hit within the workspace RLS boundary.
func (s *EffectOracleStore) GetOOBTokenHit(ctx context.Context, wsID uuid.UUID, tokenHash string) (time.Time, bool, error) {
	if s == nil || s.client == nil || s.client.Pool == nil {
		return time.Time{}, false, nil
	}
	var hitAt *time.Time
	err := s.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT hit_at FROM public.effect_oracle_oob_tokens
			WHERE workspace_id = $1 AND token_hash = $2
		`, wsID, tokenHash).Scan(&hitAt)
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return time.Time{}, false, nil
		}
		return time.Time{}, false, err
	}
	if hitAt == nil {
		return time.Time{}, false, nil
	}
	return *hitAt, true, nil
}
