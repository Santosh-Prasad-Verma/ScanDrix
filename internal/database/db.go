package database

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/scandrix/backend/internal/core/observability"
	"github.com/scandrix/backend/internal/telemetry"
)

func resolveDefaultMaxConns(_ string, _ string, _ uint16) int32 {
	for _, key := range []string{"DATABASE_MAX_CONNS", "DB_MAX_CONNS"} {
		if val := strings.TrimSpace(os.Getenv(key)); val != "" {
			if parsed, err := strconv.ParseInt(val, 10, 32); err == nil && parsed > 0 && parsed <= 1000 {
				return int32(parsed)
			}
		}
	}
	return 40
}

// ═══════════════════════════════════════════════════════════════
// 1. POSTGRESQL CLIENT WRAPPER (Thread-safe pgx connection pool)
// ═══════════════════════════════════════════════════════════════

// Client wraps a thread-safe PostgreSQL connection pool with tenant RLS isolation support.
type Client struct {
	Pool *pgxpool.Pool
	opts PoolOptions
}

// ═══════════════════════════════════════════════════════════════
// 2. CONNECTION POOL INITIALIZATION & TUNING (PgBouncer protocol & limits)
// ═══════════════════════════════════════════════════════════════

// PoolOptions provides programmatic configuration of the PostgreSQL connection pool.
type PoolOptions struct {
	MaxConns          int32
	MinConns          int32
	MaxConnLifetime   time.Duration
	MaxConnIdleTime   time.Duration
	HealthCheckPeriod time.Duration
	AcquireTimeout    time.Duration
}

func resolveRuntimeTimeoutMS(envKey, fallback string) string {
	if raw := strings.TrimSpace(os.Getenv(envKey)); raw != "" {
		if v, err := strconv.Atoi(raw); err == nil && v >= 0 {
			return strconv.Itoa(v)
		}
	}
	return fallback
}

func configurePoolConfig(databaseURL string, opts PoolOptions) (*pgxpool.Config, error) {
	config, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		return nil, fmt.Errorf("failed to parse database configuration: %w", err)
	}

	// CRITICAL for PgBouncer transaction poolers (Neon `-pooler.` and port 6543):
	// Use QueryExecModeExec to eliminate prepared statement collisions (SQLSTATE 26000).
	if config.ConnConfig.Port == 6543 || strings.Contains(strings.ToLower(config.ConnConfig.Host), "-pooler.") {
		config.ConnConfig.DefaultQueryExecMode = pgx.QueryExecModeExec
	} else {
		config.ConnConfig.DefaultQueryExecMode = pgx.QueryExecModeSimpleProtocol
	}

	if opts.MaxConns > 0 {
		config.MaxConns = opts.MaxConns
	} else {
		config.MaxConns = resolveDefaultMaxConns(databaseURL, config.ConnConfig.Host, config.ConnConfig.Port)
	}
	if opts.MinConns >= 0 {
		config.MinConns = opts.MinConns
	} else {
		config.MinConns = 1
	}
	if opts.MaxConnLifetime > 0 {
		config.MaxConnLifetime = opts.MaxConnLifetime
	} else {
		config.MaxConnLifetime = 1 * time.Hour
	}
	if opts.MaxConnIdleTime > 0 {
		config.MaxConnIdleTime = opts.MaxConnIdleTime
	} else {
		config.MaxConnIdleTime = 15 * time.Minute
	}
	if opts.HealthCheckPeriod > 0 {
		config.HealthCheckPeriod = opts.HealthCheckPeriod
	} else {
		config.HealthCheckPeriod = 1 * time.Minute
	}
	return config, nil
}

// DefaultPoolOptions reads pool limits from the environment or leaves MaxConns
// unset (0) so configurePoolConfig delegates to resolveDefaultMaxConns.
func DefaultPoolOptions() PoolOptions {
	var maxConns int32
	for _, key := range []string{"DATABASE_MAX_CONNS", "DB_MAX_CONNS"} {
		if val := strings.TrimSpace(os.Getenv(key)); val != "" {
			if parsed, err := strconv.ParseInt(val, 10, 32); err == nil && parsed > 0 && parsed <= 1000 {
				maxConns = int32(parsed)
				break
			}
		}
	}
	var minConns int32 = 2
	if val := os.Getenv("DATABASE_MIN_CONNS"); val != "" {
		if parsed, err := strconv.ParseInt(val, 10, 32); err == nil && parsed >= 0 && parsed <= 1000 {
			minConns = int32(parsed)
		}
	}

	acquireTimeout := 8 * time.Second
	if val := os.Getenv("DATABASE_ACQUIRE_TIMEOUT"); val != "" {
		if parsed, err := time.ParseDuration(val); err == nil && parsed > 0 {
			acquireTimeout = parsed
		}
	}

	return PoolOptions{
		MaxConns:          maxConns,
		MinConns:          minConns,
		MaxConnLifetime:   1 * time.Hour,
		MaxConnIdleTime:   2 * time.Minute,
		HealthCheckPeriod: 1 * time.Minute,
		AcquireTimeout:    acquireTimeout,
	}
}

// NewClient initializes a connection pool using default environment-derived options.
func NewClient(ctx context.Context, databaseURL string) (*Client, error) {
	return NewClientWithOptions(ctx, databaseURL, DefaultPoolOptions())
}

// NewClientWithPool wraps an existing pgxpool.Pool with DefaultPoolOptions.
func NewClientWithPool(pool *pgxpool.Pool) *Client {
	return &Client{Pool: pool, opts: DefaultPoolOptions()}
}

// NewClientWithOptions initializes a connection pool with explicit programmatic pool options.
func NewClientWithOptions(ctx context.Context, databaseURL string, opts PoolOptions) (*Client, error) {
	config, err := configurePoolConfig(databaseURL, opts)
	if err != nil {
		return nil, err
	}

	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		return nil, fmt.Errorf("failed to initialize connection pool: %w", err)
	}

	pingTimeout := opts.AcquireTimeout
	if pingTimeout <= 0 {
		pingTimeout = 20 * time.Second
	}
	pingCtx, cancel := context.WithTimeout(ctx, pingTimeout)
	defer cancel()

	if err := pool.Ping(pingCtx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("database unreachable: %w", err)
	}
	if err := validateRuntimeRolePrivileges(pingCtx, pool); err != nil {
		pool.Close()
		return nil, err
	}

	return &Client{Pool: pool, opts: opts}, nil
}

// ═══════════════════════════════════════════════════════════════
// 3. POOL LIFECYCLE & HEALTH CHECKS (Graceful close & ping timeout)
// ═══════════════════════════════════════════════════════════════

// NewClientFromPool wraps an existing pgxpool.Pool in a database Client with default pool options.
func NewClientFromPool(pool *pgxpool.Pool) *Client {
	if pool == nil {
		return nil
	}
	return &Client{Pool: pool, opts: DefaultPoolOptions()}
}

// Close gracefully terminates all connections in the pool.
func (c *Client) Close() {
	if c.Pool != nil {
		c.Pool.Close()
	}
}

// Ping verifies connectivity to the underlying PostgreSQL pool.
func (c *Client) Ping(ctx context.Context) error {
	if c == nil || c.Pool == nil {
		return fmt.Errorf("database client is nil or uninitialized")
	}
	return c.Pool.Ping(ctx)
}

// ═══════════════════════════════════════════════════════════════
// 4. MULTI-TENANT RLS ISOLATION & SYSTEM TRANSACTIONS (Row-level security enforcement)
// ═══════════════════════════════════════════════════════════════

// ExecWithTenant runs a database operation within a transaction, strictly enforcing
// PostgreSQL Row-Level Security by setting the session-local tenant context.
func (c *Client) ExecWithTenant(ctx context.Context, tenantID uuid.UUID, fn func(tx pgx.Tx) error) (retErr error) {
	if c == nil || c.Pool == nil {
		return fmt.Errorf("database pool unavailable")
	}
	txStart := time.Now()
	defer func() {
		m := telemetry.GetMetrics()
		m.ObserveDBQuery("tenant_tx", time.Since(txStart), retErr)
		if stat := c.Pool.Stat(); stat != nil {
			m.UpdateDBPoolStats(stat.AcquiredConns(), stat.MaxConns())
		}
	}()
	if parent := observability.SpanFromContext(ctx); parent != nil {
		var span observability.Span
		ctx, span = observability.GetGlobalTracer().Start(
			ctx,
			"db.tenant_tx",
			observability.WithSpanKind(observability.SpanKindClient),
			observability.WithAttributes(map[string]any{
				"db.system": "postgresql",
				"tenant.id": tenantID.String(),
			}),
		)
		defer func() {
			if retErr != nil {
				span.SetStatus(observability.StatusError, retErr.Error())
			}
			span.End()
		}()
	}
	acquireCtx, cancelAcquire := context.WithTimeout(ctx, c.resolveAcquireTimeout())
	tx, err := c.Pool.Begin(acquireCtx)
	cancelAcquire()
	if err != nil {
		return fmt.Errorf("failed to begin tenant transaction: %w", err)
	}
	defer func() {
		rollbackCtx, cancelRollback := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancelRollback()
		_ = tx.Rollback(rollbackCtx)
	}()

	// Set session tenant ID for RLS policies and bounded transaction timeouts (DB-005).
	stmtTimeout := resolveRuntimeTimeoutMS("DATABASE_STATEMENT_TIMEOUT_MS", "15000")
	idleTxTimeout := resolveRuntimeTimeoutMS("DATABASE_IDLE_TX_TIMEOUT_MS", "30000")
	setTenantSQL := `SELECT set_config('app.current_tenant_id', $1, true), 
	                        set_config('app.current_workspace_id', $1, true),
	                        set_config('statement_timeout', $2, true),
	                        set_config('idle_in_transaction_session_timeout', $3, true)`
	if _, err := tx.Exec(ctx, setTenantSQL, tenantID.String(), stmtTimeout, idleTxTimeout); err != nil {
		return fmt.Errorf("failed to set tenant RLS context: %w", err)
	}
	// Note: hnsw.iterative_scan is enabled only inside pgvector search methods
	// (code_chunk_repository.go, embeddings_repository.go) to avoid 3 extra
	// SAVEPOINT/SET/RELEASE round-trips on every non-vector tenant query.

	if err := fn(tx); err != nil {
		return err
	}

	return tx.Commit(ctx)
}

// ExecAsSystem runs a database operation within a transaction as a privileged system background worker,
// setting app.is_system_worker to true so background jobs (outbox relay, aggregations) can operate safely across tenants.
func (c *Client) ExecAsSystem(ctx context.Context, fn func(tx pgx.Tx) error) (retErr error) {
	if c == nil || c.Pool == nil {
		return fmt.Errorf("database pool unavailable")
	}
	txStart := time.Now()
	defer func() {
		m := telemetry.GetMetrics()
		m.ObserveDBQuery("system_tx", time.Since(txStart), retErr)
		if stat := c.Pool.Stat(); stat != nil {
			m.UpdateDBPoolStats(stat.AcquiredConns(), stat.MaxConns())
		}
	}()
	if parent := observability.SpanFromContext(ctx); parent != nil {
		var span observability.Span
		ctx, span = observability.GetGlobalTracer().Start(
			ctx,
			"db.system_tx",
			observability.WithSpanKind(observability.SpanKindClient),
			observability.WithAttributes(map[string]any{
				"db.system": "postgresql",
			}),
		)
		defer func() {
			if retErr != nil {
				span.SetStatus(observability.StatusError, retErr.Error())
			}
			span.End()
		}()
	}
	acquireCtx, cancelAcquire := context.WithTimeout(ctx, c.resolveAcquireTimeout())
	tx, err := c.Pool.Begin(acquireCtx)
	cancelAcquire()
	if err != nil {
		return fmt.Errorf("failed to begin system transaction: %w", err)
	}
	defer func() {
		rollbackCtx, cancelRollback := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancelRollback()
		_ = tx.Rollback(rollbackCtx)
	}()

	sysStmtTimeout := resolveRuntimeTimeoutMS("DATABASE_SYSTEM_STATEMENT_TIMEOUT_MS", "60000")
	idleTxTimeout := resolveRuntimeTimeoutMS("DATABASE_IDLE_TX_TIMEOUT_MS", "30000")
	setSystemSQL := `SELECT set_config('app.is_system_worker', 'true', true),
	                        set_config('statement_timeout', $1, true),
	                        set_config('idle_in_transaction_session_timeout', $2, true)`
	if _, err := tx.Exec(ctx, setSystemSQL, sysStmtTimeout, idleTxTimeout); err != nil {
		return fmt.Errorf("failed to set system worker context: %w", err)
	}

	if err := fn(tx); err != nil {
		return err
	}

	return tx.Commit(ctx)
}

// ExecWithUser runs a database operation within a transaction bound to an authenticated user identity
// via app.current_user_id for user-owned RLS policies without enabling system bypass.
func (c *Client) ExecWithUser(ctx context.Context, userID uuid.UUID, fn func(tx pgx.Tx) error) error {
	if c == nil || c.Pool == nil {
		return fmt.Errorf("database pool unavailable")
	}
	if userID == uuid.Nil {
		return fmt.Errorf("user id is required")
	}
	acquireCtx, cancelAcquire := context.WithTimeout(ctx, c.resolveAcquireTimeout())
	tx, err := c.Pool.Begin(acquireCtx)
	cancelAcquire()
	if err != nil {
		return fmt.Errorf("failed to begin user transaction: %w", err)
	}
	defer func() {
		rollbackCtx, cancelRollback := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancelRollback()
		_ = tx.Rollback(rollbackCtx)
	}()

	if _, err := tx.Exec(ctx, `SELECT set_config('app.current_user_id', $1, true)`, userID.String()); err != nil {
		return fmt.Errorf("failed to set user RLS context: %w", err)
	}

	if err := fn(tx); err != nil {
		return err
	}

	return tx.Commit(ctx)
}

func (c *Client) resolveAcquireTimeout() time.Duration {
	if c != nil && c.opts.AcquireTimeout > 0 {
		return c.opts.AcquireTimeout
	}
	return 8 * time.Second
}

// uuidsToStrings converts UUID slices to string slices so pgx text/simple protocol mode encodes PostgreSQL uuid[] parameters safely.
func uuidsToStrings(ids []uuid.UUID) []string {
	out := make([]string, len(ids))
	for i, id := range ids {
		out[i] = id.String()
	}
	return out
}
