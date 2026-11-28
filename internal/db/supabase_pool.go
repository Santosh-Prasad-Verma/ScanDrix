package db

import (
	"context"
	"os"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/scandrix/backend/internal/database"
)

// SupabasePoolConfig captures dual connection strings for Supabase.
type SupabasePoolConfig = database.SupabasePoolConfig

// LoadSupabaseConfig loads dual connection strings from environment variables.
func LoadSupabaseConfig() SupabasePoolConfig {
	return database.LoadSupabaseConfig()
}

// NewSupabaseRuntimePool creates a pgxpool.Pool configured for Supavisor Port 6543 (Transaction Mode).
func NewSupabaseRuntimePool(ctx context.Context, poolerURL string) (*pgxpool.Pool, error) {
	if poolerURL == "" {
		poolerURL = os.Getenv("SUPABASE_POOLER_URL")
	}
	return database.NewSupabaseRuntimePool(ctx, poolerURL)
}

// NewSupabasePool creates a pgxpool.Pool configured for Supavisor Port 6543 (Transaction Mode)
// using pgx.QueryExecModeExec.
func NewSupabasePool(ctx context.Context, poolerURL string) (*pgxpool.Pool, error) {
	if poolerURL == "" {
		poolerURL = os.Getenv("SUPABASE_POOLER_URL")
	}
	return database.NewSupabasePool(ctx, poolerURL)
}

// WithTenantTx executes a tenant-scoped operation inside an explicit transaction block on Supavisor.
func WithTenantTx[T any](ctx context.Context, pool *pgxpool.Pool, tenantID uuid.UUID, fn func(pgx.Tx) (T, error)) (T, error) {
	return database.WithTenantTx(ctx, pool, tenantID, fn)
}

// WithTenantTxVoid executes a tenant-scoped operation inside an explicit transaction block without return value.
func WithTenantTxVoid(ctx context.Context, pool *pgxpool.Pool, tenantID uuid.UUID, fn func(pgx.Tx) error) error {
	return database.WithTenantTxVoid(ctx, pool, tenantID, fn)
}
