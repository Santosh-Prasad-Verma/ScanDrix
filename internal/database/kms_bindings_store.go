package database

import (
	"context"
	"errors"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/scandrix/backend/internal/security/kms"
)

// PgKMSBindingStore persists workspace_kms_bindings under PostgreSQL FORCE ROW LEVEL SECURITY.
type PgKMSBindingStore struct {
	client *Client
}

// NewPgKMSBindingStore creates a tenant-isolated PostgreSQL store for CMEK key bindings.
func NewPgKMSBindingStore(client *Client) *PgKMSBindingStore {
	if client == nil || client.Pool == nil {
		return nil
	}
	return &PgKMSBindingStore{client: client}
}

func (s *PgKMSBindingStore) GetBinding(ctx context.Context, wsID uuid.UUID) (*kms.TenantKMSBinding, error) {
	if s == nil || s.client == nil || s.client.Pool == nil {
		return nil, nil
	}
	var out *kms.TenantKMSBinding
	err := s.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		var b kms.TenantKMSBinding
		err := tx.QueryRow(ctx, `
			SELECT id, workspace_id, provider, key_uri, region, endpoint, key_version, active, last_rotated_at, updated_at
			FROM public.workspace_kms_bindings
			WHERE workspace_id = $1
		`, wsID).Scan(&b.ID, &b.WorkspaceID, &b.Provider, &b.KeyURI, &b.Region, &b.Endpoint, &b.KeyVersion, &b.Active, &b.LastRotatedAt, &b.UpdatedAt)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			return err
		}
		out = &b
		return nil
	})
	return out, err
}

func (s *PgKMSBindingStore) UpsertBinding(ctx context.Context, b kms.TenantKMSBinding) (*kms.TenantKMSBinding, error) {
	if s == nil || s.client == nil || s.client.Pool == nil {
		return &b, nil
	}
	if b.WorkspaceID == uuid.Nil {
		return nil, errors.New("workspace_id required for KMS binding")
	}
	if b.ID == uuid.Nil {
		b.ID = uuid.New()
	}
	if b.KeyVersion <= 0 {
		b.KeyVersion = 1
	}
	var saved kms.TenantKMSBinding
	err := s.client.ExecWithTenant(ctx, b.WorkspaceID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			INSERT INTO public.workspace_kms_bindings (
				id, workspace_id, provider, key_uri, region, endpoint, key_version, active, updated_at
			) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, now())
			ON CONFLICT (workspace_id) DO UPDATE SET
				provider   = EXCLUDED.provider,
				key_uri    = EXCLUDED.key_uri,
				region     = EXCLUDED.region,
				endpoint   = EXCLUDED.endpoint,
				active     = EXCLUDED.active,
				updated_at = now()
			RETURNING id, workspace_id, provider, key_uri, region, endpoint, key_version, active, last_rotated_at, updated_at
		`, b.ID, b.WorkspaceID, strings.TrimSpace(b.Provider), strings.TrimSpace(b.KeyURI),
			strings.TrimSpace(b.Region), strings.TrimSpace(b.Endpoint), b.KeyVersion, b.Active).Scan(
			&saved.ID, &saved.WorkspaceID, &saved.Provider, &saved.KeyURI, &saved.Region,
			&saved.Endpoint, &saved.KeyVersion, &saved.Active, &saved.LastRotatedAt, &saved.UpdatedAt,
		)
	})
	return &saved, err
}

func (s *PgKMSBindingStore) BumpKeyVersion(ctx context.Context, wsID uuid.UUID) (*kms.TenantKMSBinding, error) {
	if s == nil || s.client == nil || s.client.Pool == nil {
		return nil, nil
	}
	var saved kms.TenantKMSBinding
	err := s.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			UPDATE public.workspace_kms_bindings
			SET key_version = key_version + 1,
			    last_rotated_at = now(),
			    updated_at = now()
			WHERE workspace_id = $1
			RETURNING id, workspace_id, provider, key_uri, region, endpoint, key_version, active, last_rotated_at, updated_at
		`, wsID).Scan(
			&saved.ID, &saved.WorkspaceID, &saved.Provider, &saved.KeyURI, &saved.Region,
			&saved.Endpoint, &saved.KeyVersion, &saved.Active, &saved.LastRotatedAt, &saved.UpdatedAt,
		)
	})
	return &saved, err
}
