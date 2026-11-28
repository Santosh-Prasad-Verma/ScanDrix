package database

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ═══════════════════════════════════════════════════════════════
// SUPABASE SUPAVISOR (PORT 6543) CONNECTION POOL & TENANT TX
// ═══════════════════════════════════════════════════════════════

// SupabasePoolConfig captures explicit dual connection strings for Supabase architecture:
// - PoolerURL (Port 6543): Transaction mode pooler with QueryExecModeExec for runtime services
// - DirectURL (Port 5432): Session mode connection for migrations (scandrix-migrate)
type SupabasePoolConfig struct {
	PoolerURL string
	DirectURL string
}

// LoadSupabaseConfig reads dual connection strings from environment variables.
func LoadSupabaseConfig() SupabasePoolConfig {
	poolerURL := os.Getenv("SUPABASE_POOLER_URL")
	if poolerURL == "" {
		poolerURL = os.Getenv("DATABASE_URL")
	}

	directURL := os.Getenv("SUPABASE_DIRECT_URL")
	if directURL == "" {
		directURL = os.Getenv("DIRECT_URL")
	}
	if directURL == "" {
		directURL = os.Getenv("MIGRATION_DATABASE_URL")
	}

	return SupabasePoolConfig{
		PoolerURL: poolerURL,
		DirectURL: directURL,
	}
}

// NewSupabaseRuntimePool is an alias for NewSupabasePool specifically used by runtime worker services.
func NewSupabaseRuntimePool(ctx context.Context, poolerURL string) (*pgxpool.Pool, error) {
	return NewSupabasePool(ctx, poolerURL)
}

// NewSupabasePool initializes a pgxpool.Pool configured specifically for Supabase Supavisor
// Transaction Mode (Port 6543).
//
// CRITICAL (Trap 1 Remediation):
// By default, pgx uses automatic statement preparation (QueryExecModeCacheStatement).
// When connecting to Supavisor on Port 6543, Supavisor routes each transaction to a
// different physical Postgres connection. If pgx tries to execute a cached statement on
// a connection that didn't prepare it, it crashes with SQLSTATE 26000.
// Setting DefaultQueryExecMode = pgx.QueryExecModeExec solves this permanently.
func NewSupabasePool(ctx context.Context, poolerURL string) (*pgxpool.Pool, error) {
	if poolerURL == "" {
		poolerURL = os.Getenv("SUPABASE_POOLER_URL")
	}
	if poolerURL == "" {
		poolerURL = os.Getenv("DATABASE_URL")
	}
	if poolerURL == "" {
		return nil, fmt.Errorf("no database connection URL provided (SUPABASE_POOLER_URL or DATABASE_URL required)")
	}

	cfg, err := pgxpool.ParseConfig(poolerURL)
	if err != nil {
		return nil, fmt.Errorf("failed to parse Supabase pooler URL: %w", err)
	}

	// CRITICAL for Supabase Supavisor Transaction Mode (Port 6543):
	cfg.ConnConfig.DefaultQueryExecMode = pgx.QueryExecModeExec

	// Pool limits optimized for serverless & containerized worker concurrency
	cfg.MaxConns = 25
	if val := os.Getenv("DATABASE_MAX_CONNS"); val != "" {
		if parsed, err := strconv.ParseInt(val, 10, 32); err == nil && parsed > 0 && parsed <= 1000 {
			cfg.MaxConns = int32(parsed)
		}
	}
	cfg.MinConns = 2
	if val := os.Getenv("DATABASE_MIN_CONNS"); val != "" {
		if parsed, err := strconv.ParseInt(val, 10, 32); err == nil && parsed >= 0 && parsed <= 1000 {
			cfg.MinConns = int32(parsed)
		}
	}
	cfg.MaxConnLifetime = 1 * time.Hour
	cfg.MaxConnIdleTime = 2 * time.Minute
	cfg.HealthCheckPeriod = 1 * time.Minute

	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("failed to initialize Supabase connection pool: %w", err)
	}

	pingCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	if err := pool.Ping(pingCtx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("failed connecting to Supabase database: %w", err)
	}

	return pool, nil
}

// WithTenantTx executes a tenant-scoped operation inside an explicit transaction block.
//
// CRITICAL (Trap 4 Remediation):
// On Supabase port 6543 (Transaction Mode), Supavisor returns the physical Postgres connection
// back to the pool after every single statement unless wrapped inside an explicit BEGIN ... COMMIT
// transaction block.
// Running queries outside a transaction causes app.current_tenant_id to be lost across statements.
func WithTenantTx[T any](ctx context.Context, pool *pgxpool.Pool, tenantID uuid.UUID, fn func(pgx.Tx) (T, error)) (T, error) {
	var zero T
	if pool == nil {
		return zero, fmt.Errorf("database pool is nil")
	}

	acquireTimeout := 3 * time.Second
	if val := os.Getenv("DATABASE_ACQUIRE_TIMEOUT"); val != "" {
		if parsed, err := time.ParseDuration(val); err == nil && parsed > 0 {
			acquireTimeout = parsed
		}
	}
	acquireCtx, cancelAcquire := context.WithTimeout(ctx, acquireTimeout)
	tx, err := pool.Begin(acquireCtx)
	cancelAcquire()
	if err != nil {
		return zero, fmt.Errorf("failed to begin tenant transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// Set tenant_id and enable relaxed iterative scan on pgvector HNSW for this transaction ONLY
	_, err = tx.Exec(ctx, `
		SELECT set_config('app.current_tenant_id', $1, true),
		       set_config('app.current_workspace_id', $1, true),
		       set_config('hnsw.iterative_scan', 'relaxed_order', true)
	`, tenantID.String())
	if err != nil {
		return zero, fmt.Errorf("failed setting tenant RLS context: %w", err)
	}

	res, err := fn(tx)
	if err != nil {
		return zero, err
	}

	if err := tx.Commit(ctx); err != nil {
		return zero, fmt.Errorf("failed committing tenant transaction: %w", err)
	}

	return res, nil
}

// WithTenantTxVoid executes a void tenant-scoped operation inside an explicit transaction block.
func WithTenantTxVoid(ctx context.Context, pool *pgxpool.Pool, tenantID uuid.UUID, fn func(pgx.Tx) error) error {
	_, err := WithTenantTx(ctx, pool, tenantID, func(tx pgx.Tx) (struct{}, error) {
		return struct{}{}, fn(tx)
	})
	return err
}

// IsSupabasePoolerPort returns true if the connection URL points to Supavisor transaction pooler (port 6543).
func IsSupabasePoolerPort(connURL string) bool {
	u, err := url.Parse(connURL)
	if err != nil {
		return false
	}
	return u.Port() == "6543"
}
