package database

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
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

// LoadSupabaseConfig reads dual connection strings from environment variables,
// preferring primary Neon/DATABASE_URL settings over secondary Supabase URLs.
func LoadSupabaseConfig() SupabasePoolConfig {
	poolerURL := os.Getenv("DATABASE_URL")
	if poolerURL == "" {
		poolerURL = os.Getenv("NEON_DATABASE_URL")
	}
	if poolerURL == "" {
		poolerURL = os.Getenv("SUPABASE_POOLER_URL")
	}

	directURL := os.Getenv("MIGRATION_DATABASE_URL")
	if directURL == "" {
		directURL = os.Getenv("DIRECT_URL")
	}
	if directURL == "" {
		directURL = os.Getenv("DATABASE_URL_UNPOOLED")
	}
	if directURL == "" {
		directURL = os.Getenv("SUPABASE_DIRECT_URL")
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
		poolerURL = os.Getenv("DATABASE_URL")
	}
	if poolerURL == "" {
		poolerURL = os.Getenv("NEON_DATABASE_URL")
	}
	if poolerURL == "" {
		poolerURL = os.Getenv("SUPABASE_POOLER_URL")
	}
	if poolerURL == "" {
		return nil, fmt.Errorf("no database connection URL provided (DATABASE_URL, NEON_DATABASE_URL, or SUPABASE_POOLER_URL required)")
	}

	cfg, err := pgxpool.ParseConfig(poolerURL)
	if err != nil {
		return nil, fmt.Errorf("failed to parse Supabase pooler URL: %w", err)
	}

	// CRITICAL for Supabase Supavisor Transaction Mode (Port 6543):
	cfg.ConnConfig.DefaultQueryExecMode = pgx.QueryExecModeExec

	// Pool limits: honor DATABASE_MAX_CONNS / DB_MAX_CONNS and stay within Supabase session-mode
	// pooler limits (pool_size: 15 shared across api + worker + webhooks) on port 5432.
	cfg.MaxConns = resolveDefaultMaxConns(poolerURL, cfg.ConnConfig.Host, cfg.ConnConfig.Port)
	cfg.MinConns = 1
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

	// Set tenant_id cleanly first (required for Supavisor transaction-mode RLS),
	// then enable pgvector >= 0.8 relaxed iterative scan only when supported.
	_, err = tx.Exec(ctx, `
		SELECT set_config('app.current_tenant_id', $1, true),
		       set_config('app.current_workspace_id', $1, true)
	`, tenantID.String())
	if err != nil {
		return zero, fmt.Errorf("failed setting tenant RLS context: %w", err)
	}
	EnableHNSWIterativeScanTx(ctx, pool, tx)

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

var hnswIterativeScanCache sync.Map // map[*pgxpool.Pool]bool

// SupportsHNSWIterativeScan reports whether the database's installed pgvector extension
// is >= 0.8 (which introduced hnsw.iterative_scan), caching the result per connection pool.
func SupportsHNSWIterativeScan(ctx context.Context, pool *pgxpool.Pool) bool {
	if pool == nil {
		return false
	}
	if cached, ok := hnswIterativeScanCache.Load(pool); ok {
		if b, ok := cached.(bool); ok {
			return b
		}
	}

	probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()

	var extVersion string
	err := pool.QueryRow(probeCtx, `SELECT COALESCE((SELECT extversion FROM pg_extension WHERE extname = 'vector' LIMIT 1), '')`).Scan(&extVersion)
	if err != nil {
		// Do not cache transient network/pool timeouts permanently.
		return false
	}

	supported := isPgvectorVersionAtLeast08(extVersion)
	hnswIterativeScanCache.Store(pool, supported)
	return supported
}

func isPgvectorVersionAtLeast08(extVersion string) bool {
	clean := strings.TrimSpace(extVersion)
	if clean == "" {
		return false
	}
	parts := strings.Split(clean, ".")
	if len(parts) < 2 {
		return false
	}
	major, err := strconv.Atoi(strings.TrimSpace(parts[0]))
	if err != nil {
		return false
	}
	if major > 0 {
		return true
	}
	minorStr := parts[1]
	for i := 0; i < len(minorStr); i++ {
		if minorStr[i] < '0' || minorStr[i] > '9' {
			minorStr = minorStr[:i]
			break
		}
	}
	minor, err := strconv.Atoi(minorStr)
	if err != nil {
		return false
	}
	return minor >= 8
}

// EnableHNSWIterativeScanTx enables hnsw.iterative_scan within tx inside a SAVEPOINT when
// pgvector >= 0.8 is present so older pgvector installs or pre-load sessions never abort the tx (SQLSTATE 25P02).
func EnableHNSWIterativeScanTx(ctx context.Context, pool *pgxpool.Pool, tx pgx.Tx) {
	if tx == nil || !SupportsHNSWIterativeScan(ctx, pool) {
		return
	}
	if _, err := tx.Exec(ctx, "SAVEPOINT scandrix_hnsw_scan"); err != nil {
		return
	}
	if _, err := tx.Exec(ctx, "SET LOCAL hnsw.iterative_scan = 'relaxed_order'"); err != nil {
		_, _ = tx.Exec(ctx, "ROLLBACK TO SAVEPOINT scandrix_hnsw_scan")
	}
	_, _ = tx.Exec(ctx, "RELEASE SAVEPOINT scandrix_hnsw_scan")
}

// IsSupabasePoolerPort returns true if the connection URL points to Supavisor transaction pooler (port 6543).
func IsSupabasePoolerPort(connURL string) bool {
	u, err := url.Parse(connURL)
	if err != nil {
		return false
	}
	return u.Port() == "6543"
}
