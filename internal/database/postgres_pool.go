package database

import (
	"context"
	"fmt"
	"log/slog"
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
// POSTGRESQL (NEON) POOLER CONNECTION & TENANT RLS TRANSACTION
// ═══════════════════════════════════════════════════════════════

// PostgresPoolConfig captures dual connection strings for Neon PostgreSQL:
// - PoolerURL: Transaction-mode pooler URL with QueryExecModeExec for runtime services
// - DirectURL: Direct session connection URL for migrations (scandrix-migrate)
type PostgresPoolConfig struct {
	PoolerURL string
	DirectURL string
}

// LoadPostgresPoolConfig reads dual connection strings from environment variables for Neon PostgreSQL.
func LoadPostgresPoolConfig() PostgresPoolConfig {
	poolerURL := os.Getenv("DATABASE_URL")
	if poolerURL == "" {
		poolerURL = os.Getenv("NEON_DATABASE_URL")
	}

	directURL := os.Getenv("MIGRATION_DATABASE_URL")
	if directURL == "" {
		directURL = os.Getenv("DIRECT_URL")
	}
	if directURL == "" {
		directURL = os.Getenv("DATABASE_URL_UNPOOLED")
	}

	return PostgresPoolConfig{
		PoolerURL: poolerURL,
		DirectURL: directURL,
	}
}

// NewPostgresPool initializes a pgxpool.Pool configured for Neon / PgBouncer transaction mode.
// Setting DefaultQueryExecMode = pgx.QueryExecModeExec avoids SQLSTATE 26000 cached-statement errors
// when a transaction pooler routes statements across backend PostgreSQL connections.
func NewPostgresPool(ctx context.Context, poolerURL string) (*pgxpool.Pool, error) {
	if poolerURL == "" {
		poolerURL = os.Getenv("DATABASE_URL")
	}
	if poolerURL == "" {
		poolerURL = os.Getenv("NEON_DATABASE_URL")
	}
	if poolerURL == "" {
		return nil, fmt.Errorf("no database connection URL provided (DATABASE_URL or NEON_DATABASE_URL required)")
	}

	cfg, err := pgxpool.ParseConfig(poolerURL)
	if err != nil {
		return nil, fmt.Errorf("failed to parse PostgreSQL pooler URL: %w", err)
	}

	cfg.ConnConfig.DefaultQueryExecMode = pgx.QueryExecModeExec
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
		return nil, fmt.Errorf("failed to initialize PostgreSQL connection pool: %w", err)
	}

	pingCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	if err := pool.Ping(pingCtx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("failed connecting to PostgreSQL database: %w", err)
	}

	if err := validateRuntimeRolePrivileges(pingCtx, pool); err != nil {
		pool.Close()
		return nil, err
	}

	return pool, nil
}

func resolveRuntimeEnvironment() string {
	candidates := []string{
		strings.ToLower(strings.TrimSpace(os.Getenv("APP_ENV"))),
		strings.ToLower(strings.TrimSpace(os.Getenv("ENVIRONMENT"))),
		strings.ToLower(strings.TrimSpace(os.Getenv("SCANDRIX_ENV"))),
		strings.ToLower(strings.TrimSpace(os.Getenv("GO_ENV"))),
	}
	for _, c := range candidates {
		if c == "production" || c == "prod" {
			return "production"
		}
	}
	for _, c := range candidates {
		if c == "staging" || c == "stage" {
			return "staging"
		}
	}
	for _, c := range candidates {
		if c != "" {
			return c
		}
	}
	return "development"
}

func checkRuntimeRolePrivileges(env string, rolSuper, rolBypassRLS bool) error {
	isDeployed := env == "production" || env == "staging"
	if !rolSuper && !rolBypassRLS {
		return nil
	}
	if isDeployed {
		return fmt.Errorf("database role privilege violation in %s: current_user must not have SUPERUSER (%t) or BYPASSRLS (%t)", env, rolSuper, rolBypassRLS)
	}
	slog.Warn("Database runtime role has elevated RLS-bypassing privileges",
		"env", env, "rolsuper", rolSuper, "rolbypassrls", rolBypassRLS)
	return nil
}

func validateRuntimeRolePrivileges(ctx context.Context, pool *pgxpool.Pool) error {
	env := resolveRuntimeEnvironment()
	var rolSuper, rolBypassRLS bool
	err := pool.QueryRow(ctx, `SELECT rolsuper, rolbypassrls FROM pg_roles WHERE rolname = current_user`).Scan(&rolSuper, &rolBypassRLS)
	if err != nil {
		if env == "production" || env == "staging" {
			return fmt.Errorf("failed verifying database runtime role privileges in %s: %w", env, err)
		}
		slog.Warn("Unable to verify database runtime role privileges", "env", env, "error", err)
		return nil
	}
	return checkRuntimeRolePrivileges(env, rolSuper, rolBypassRLS)
}

// WithTenantTx executes a tenant-scoped operation inside an explicit transaction block
// so transaction-local RLS context (app.current_tenant_id / app.current_workspace_id)
// stays bound on transaction-mode poolers (Neon / PgBouncer).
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

// supportsHNSWIterativeScanTx probes pgvector extension version directly on the already-acquired
// tx connection when the per-pool cache misses, avoiding a second pool acquisition inside tx.
func supportsHNSWIterativeScanTx(ctx context.Context, pool *pgxpool.Pool, tx pgx.Tx) bool {
	if pool == nil || tx == nil {
		return false
	}
	if cached, ok := hnswIterativeScanCache.Load(pool); ok {
		if b, ok := cached.(bool); ok {
			return b
		}
	}

	probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()

	if _, err := tx.Exec(probeCtx, "SAVEPOINT scandrix_hnsw_probe"); err != nil {
		return false
	}
	var extVersion string
	err := tx.QueryRow(probeCtx, `SELECT COALESCE((SELECT extversion FROM pg_extension WHERE extname = 'vector' LIMIT 1), '')`).Scan(&extVersion)
	if err != nil {
		rollbackCtx, cancelRollback := context.WithTimeout(context.Background(), time.Second)
		defer cancelRollback()
		_, _ = tx.Exec(rollbackCtx, "ROLLBACK TO SAVEPOINT scandrix_hnsw_probe")
		_, _ = tx.Exec(rollbackCtx, "RELEASE SAVEPOINT scandrix_hnsw_probe")
		return false
	}
	_, _ = tx.Exec(probeCtx, "RELEASE SAVEPOINT scandrix_hnsw_probe")

	supported := isPgvectorVersionAtLeast08(extVersion)
	hnswIterativeScanCache.Store(pool, supported)
	return supported
}

// EnableHNSWIterativeScanTx enables hnsw.iterative_scan within tx inside a SAVEPOINT when
// pgvector >= 0.8 is present so older pgvector installs or pre-load sessions never abort the tx (SQLSTATE 25P02).
func EnableHNSWIterativeScanTx(ctx context.Context, pool *pgxpool.Pool, tx pgx.Tx) {
	if !supportsHNSWIterativeScanTx(ctx, pool, tx) {
		return
	}
	if _, err := tx.Exec(ctx, "SAVEPOINT scandrix_hnsw_scan"); err != nil {
		return
	}
	if _, err := tx.Exec(ctx, "SET LOCAL hnsw.iterative_scan = 'relaxed_order'"); err != nil {
		rollbackCtx, cancelRollback := context.WithTimeout(context.Background(), time.Second)
		_, _ = tx.Exec(rollbackCtx, "ROLLBACK TO SAVEPOINT scandrix_hnsw_scan")
		cancelRollback()
	}
	_, _ = tx.Exec(ctx, "RELEASE SAVEPOINT scandrix_hnsw_scan")
}

// IsTransactionPoolerPort returns true if the connection URL points to a transaction pooler port (6543).
func IsTransactionPoolerPort(connURL string) bool {
	u, err := url.Parse(connURL)
	if err != nil {
		return false
	}
	return u.Port() == "6543"
}
