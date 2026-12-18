package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/joho/godotenv"
	"github.com/scandrix/backend/internal/pathguard"
)

const (
	// migrationAdvisoryLockID serializes concurrent cmd/migrate runs when multiple
	// EC2 instances boot simultaneously against the same PostgreSQL database.
	migrationAdvisoryLockID   int64 = 7284910384712041
	migrationAdvisoryLockWait       = 2 * time.Minute
	migrationAdvisoryLockPoll       = 500 * time.Millisecond
)

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	_ = godotenv.Load(".env")
	_ = godotenv.Load("../.env")

	// Migrations need privileges the runtime role deliberately lacks: CREATE
	// EXTENSION for uuid-ossp / pgcrypto / vector is superuser-only. So the
	// migration job reads its own DSN, and the services keep only the
	// least-privilege DATABASE_URL. This is what stops the privileged credential
	// from being present in every API and worker container.
	dbURL := firstNonEmptyEnv(
		"MIGRATION_DATABASE_URL",
		"DIRECT_URL",
		"DATABASE_URL_UNPOOLED",
		"NEON_DATABASE_URL",
		"DATABASE_URL",
	)
	if dbURL == "" {
		return fmt.Errorf("MIGRATION_DATABASE_URL (or DATABASE_URL) environment variable is required")
	}
	if os.Getenv("MIGRATION_DATABASE_URL") == "" {
		log.Println("MIGRATION_DATABASE_URL is not set; falling back to a service DSN. " +
			"Migrations may fail if that role cannot create extensions.")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	fmt.Println("Connecting to PostgreSQL database...")
	poolConfig, err := pgxpool.ParseConfig(dbURL)
	if err != nil {
		return fmt.Errorf("parse database configuration: %w", err)
	}
	// Ensure at least two connections so the session-level advisory lock connection
	// never starves transactional or no-tx migration queries.
	if poolConfig.MaxConns < 2 {
		poolConfig.MaxConns = 4
	}
	// PgBouncer / Neon pooler compatibility
	poolConfig.ConnConfig.DefaultQueryExecMode = pgx.QueryExecModeSimpleProtocol

	if host := strings.ToLower(poolConfig.ConnConfig.Host); strings.Contains(host, "-pooler.") || poolConfig.ConnConfig.Port == 6543 {
		log.Println("WARNING: migration DSN appears to use a transaction-mode pooler; use MIGRATION_DATABASE_URL or DIRECT_URL so pg_try_advisory_lock and DDL run on a direct session connection.")
	}

	pool, err := pgxpool.NewWithConfig(ctx, poolConfig)
	if err != nil {
		return fmt.Errorf("create connection pool: %w", err)
	}
	defer pool.Close()

	if err := pool.Ping(ctx); err != nil {
		return fmt.Errorf("connect to database: %w", err)
	}
	fmt.Println("Connected successfully!")

	releaseLock, err := acquireMigrationAdvisoryLock(ctx, pool, migrationAdvisoryLockID, migrationAdvisoryLockWait, migrationAdvisoryLockPoll)
	if err != nil {
		return fmt.Errorf("acquire migration advisory lock: %w", err)
	}
	defer releaseLock()
	fmt.Println("Acquired migration advisory lock.")

	// 1. Enable required extensions in the dedicated `extensions` schema so
	// `public` stays clean (extension isolation) and
	// search_path includes `extensions` for all sessions.
	extensionsSQL := `
CREATE SCHEMA IF NOT EXISTS extensions;
GRANT USAGE ON SCHEMA extensions TO PUBLIC;
DO $$
BEGIN
	EXECUTE format('ALTER DATABASE %I SET search_path TO "$user", public, extensions', current_database());
EXCEPTION WHEN insufficient_privilege THEN
	NULL;
END $$;
SET search_path TO "$user", public, extensions;
CREATE EXTENSION IF NOT EXISTS "uuid-ossp" WITH SCHEMA extensions;
CREATE EXTENSION IF NOT EXISTS "pgcrypto" WITH SCHEMA extensions;
CREATE EXTENSION IF NOT EXISTS "pg_trgm" WITH SCHEMA extensions;
CREATE EXTENSION IF NOT EXISTS "vector" WITH SCHEMA extensions;
`
	fmt.Println("Enabling required PostgreSQL extensions (uuid-ossp, pgcrypto, pg_trgm, vector)...")
	if _, err := pool.Exec(ctx, extensionsSQL); err != nil {
		log.Printf("Warning during extension initialization: %v", err)
	} else {
		fmt.Println("Extensions verified successfully.")
	}

	// 2. Discover and run migrations in order
	migrationsDir := "migrations"
	if len(os.Args) > 1 {
		migrationsDir = os.Args[1]
	}

	// Ensure schema_migrations tracker exists
	_, err = pool.Exec(ctx, `
		CREATE TABLE IF NOT EXISTS schema_migrations (
			version VARCHAR(255) PRIMARY KEY,
			applied_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		);
	`)
	if err != nil {
		return fmt.Errorf("ensure schema_migrations table: %w", err)
	}

	files, err := filepath.Glob(filepath.Join(migrationsDir, "*.sql"))
	if err != nil {
		return fmt.Errorf("list migrations: %w", err)
	}
	sort.Strings(files)

	// Glob already restricts to *.sql inside migrationsDir, but each path is
	// re-checked before it is read: this is a privileged migration binary, and a
	// file it opens is executed as SQL against the database.
	confined := make([]string, 0, len(files))
	for _, file := range files {
		safe, gErr := pathguard.ResolveExisting(migrationsDir, filepath.Base(file))
		if gErr != nil {
			return fmt.Errorf("refusing migration path %q: %w", file, gErr)
		}
		confined = append(confined, safe)
	}
	files = confined

	for _, file := range files {
		baseName := filepath.Base(file)

		// Check if already applied
		var alreadyApplied bool
		err := pool.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM schema_migrations WHERE version = $1)", baseName).Scan(&alreadyApplied)
		if err == nil && alreadyApplied {
			fmt.Printf("Skipping already applied migration: %s\n", baseName)
			continue
		}

		fmt.Printf("Applying migration: %s\n", baseName)
		content, err := os.ReadFile(file) // #nosec G703 -- file comes from filepath.Glob(*.sql) inside migrationsDir and is re-confined by pathguard.ResolveExisting on the loop above; its contents are executed as SQL
		if err != nil {
			return fmt.Errorf("read migration %s: %w", file, err)
		}
		sqlText := string(content)
		lockTimeout := resolveMigrationLockTimeout()

		if isNonTransactionalMigration(baseName, sqlText) {
			fmt.Printf("  Running %s outside transaction block (no-tx / CONCURRENTLY mode)\n", baseName)
			if err := applyMigrationNonTx(ctx, pool, baseName, sqlText, lockTimeout); err != nil {
				return fmt.Errorf("non-transactional migration failed on %s: %w", baseName, err)
			}
			fmt.Printf("Successfully applied %s\n", baseName)
			continue
		}

		tx, err := pool.Begin(ctx)
		if err != nil {
			return fmt.Errorf("start transaction for %s: %w", baseName, err)
		}

		if _, err := tx.Exec(ctx, fmt.Sprintf("SET LOCAL lock_timeout = '%s'", lockTimeout)); err != nil {
			_ = tx.Rollback(ctx)
			return fmt.Errorf("set lock_timeout for %s: %w", baseName, err)
		}

		if _, err := tx.Exec(ctx, sqlText); err != nil {
			_ = tx.Rollback(ctx)
			return fmt.Errorf("migration failed on %s (transaction rolled back): %w", baseName, err)
		}

		if _, err := tx.Exec(ctx, "INSERT INTO schema_migrations (version) VALUES ($1) ON CONFLICT DO NOTHING", baseName); err != nil {
			_ = tx.Rollback(ctx)
			return fmt.Errorf("record migration %s (transaction rolled back): %w", baseName, err)
		}

		if err := tx.Commit(ctx); err != nil {
			return fmt.Errorf("commit migration transaction for %s: %w", baseName, err)
		}
		fmt.Printf("Successfully applied %s\n", baseName)
	}

	fmt.Println("\nAll database migrations applied successfully!")

	// 3. Print verified table list
	rows, err := pool.Query(ctx, "SELECT table_name FROM information_schema.tables WHERE table_schema = 'public' ORDER BY table_name")
	if err == nil {
		defer rows.Close()
		fmt.Println("\nVerified Public Tables in Database:")
		for rows.Next() {
			var tableName string
			_ = rows.Scan(&tableName)
			fmt.Printf("  ✔ %s\n", tableName)
		}
	}
	return nil
}

func waitForAdvisoryLock(
	ctx context.Context,
	tryLock func(context.Context) (bool, error),
	waitTimeout time.Duration,
	pollInterval time.Duration,
) error {
	deadline := time.Now().Add(waitTimeout)
	for {
		locked, err := tryLock(ctx)
		if err != nil {
			return err
		}
		if locked {
			return nil
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return fmt.Errorf("timed out after %s waiting for another migration process to finish", waitTimeout)
		}
		sleep := pollInterval
		if remaining < sleep {
			sleep = remaining
		}
		timer := time.NewTimer(sleep)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

func acquireMigrationAdvisoryLock(
	ctx context.Context,
	pool *pgxpool.Pool,
	lockID int64,
	waitTimeout time.Duration,
	pollInterval time.Duration,
) (func(), error) {
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return nil, fmt.Errorf("acquire connection: %w", err)
	}
	tryLock := func(c context.Context) (bool, error) {
		var locked bool
		if qErr := conn.QueryRow(c, "SELECT pg_try_advisory_lock($1)", lockID).Scan(&locked); qErr != nil {
			return false, fmt.Errorf("pg_try_advisory_lock: %w", qErr)
		}
		return locked, nil
	}
	if err := waitForAdvisoryLock(ctx, tryLock, waitTimeout, pollInterval); err != nil {
		conn.Release()
		return nil, err
	}
	return func() {
		unlockCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, uErr := conn.Exec(unlockCtx, "SELECT pg_advisory_unlock($1)", lockID); uErr != nil {
			log.Printf("Warning releasing migration advisory lock: %v", uErr)
		}
		conn.Release()
	}, nil
}

// firstNonEmptyEnv returns the value of the first variable that is set and
// non-blank. Order matters: the most privileged DSN must be considered first.
func firstNonEmptyEnv(names ...string) string {
	for _, name := range names {
		if v := strings.TrimSpace(os.Getenv(name)); v != "" {
			return v
		}
	}
	return ""
}

var migrationLockTimeoutRe = regexp.MustCompile(`^\d+(ms|s|m|h)$`)

func resolveMigrationLockTimeout() string {
	raw := strings.TrimSpace(os.Getenv("MIGRATION_LOCK_TIMEOUT"))
	if raw == "" || !migrationLockTimeoutRe.MatchString(raw) {
		return "5s"
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 || d > 10*time.Minute {
		return "5s"
	}
	return raw
}

func isNonTransactionalMigration(filename, content string) bool {
	if strings.HasSuffix(strings.ToLower(filename), ".notx.sql") {
		return true
	}
	for _, line := range strings.Split(content, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if strings.HasPrefix(trimmed, "--") {
			lower := strings.ToLower(trimmed)
			if strings.Contains(lower, "scandrix:no-tx") || strings.Contains(lower, "--no-tx") {
				return true
			}
			continue
		}
		break
	}
	return false
}

func applyMigrationNonTx(ctx context.Context, pool *pgxpool.Pool, baseName, sqlText, lockTimeout string) error {
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return fmt.Errorf("acquire connection: %w", err)
	}
	defer func() {
		resetCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_, _ = conn.Exec(resetCtx, "RESET lock_timeout")
		conn.Release()
	}()

	if _, err := conn.Exec(ctx, `SET search_path TO "$user", public, extensions`); err != nil {
		return fmt.Errorf("set search_path: %w", err)
	}
	if _, err := conn.Exec(ctx, fmt.Sprintf("SET lock_timeout = '%s'", lockTimeout)); err != nil {
		return fmt.Errorf("set lock_timeout: %w", err)
	}

	stmts := splitTopLevelSQLStatements(sqlText)
	for i, stmt := range stmts {
		if _, err := conn.Exec(ctx, stmt); err != nil {
			return fmt.Errorf("statement #%d (%q): %w", i+1, truncateStmt(stmt, 80), err)
		}
	}

	if _, err := conn.Exec(ctx, "INSERT INTO schema_migrations (version) VALUES ($1) ON CONFLICT DO NOTHING", baseName); err != nil {
		return fmt.Errorf("record schema_migrations: %w", err)
	}
	return nil
}

func truncateStmt(s string, maxLen int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen] + "..."
}

// splitTopLevelSQLStatements splits a SQL file on top-level semicolons so CONCURRENTLY
// DDL statements execute individually outside implicit multi-statement transaction blocks.
func splitTopLevelSQLStatements(sqlText string) []string {
	var stmts []string
	var cur strings.Builder
	inSingleQuote := false
	inDoubleQuote := false
	inLineComment := false
	blockCommentDepth := 0
	dollarTag := ""

	flush := func() {
		s := strings.TrimSpace(cur.String())
		if s != "" && hasExecutableSQL(s) {
			stmts = append(stmts, s)
		}
		cur.Reset()
	}

	for i := 0; i < len(sqlText); i++ {
		ch := sqlText[i]
		next := byte(0)
		if i+1 < len(sqlText) {
			next = sqlText[i+1]
		}

		if inLineComment {
			cur.WriteByte(ch)
			if ch == '\n' {
				inLineComment = false
			}
			continue
		}
		if blockCommentDepth > 0 {
			cur.WriteByte(ch)
			if ch == '/' && next == '*' {
				blockCommentDepth++
				cur.WriteByte(next)
				i++
			} else if ch == '*' && next == '/' {
				blockCommentDepth--
				cur.WriteByte(next)
				i++
			}
			continue
		}
		if dollarTag != "" {
			if strings.HasPrefix(sqlText[i:], dollarTag) {
				cur.WriteString(dollarTag)
				i += len(dollarTag) - 1
				dollarTag = ""
				continue
			}
			cur.WriteByte(ch)
			continue
		}
		if inSingleQuote {
			cur.WriteByte(ch)
			if ch == '\'' {
				if next == '\'' {
					cur.WriteByte(next)
					i++
				} else {
					inSingleQuote = false
				}
			}
			continue
		}
		if inDoubleQuote {
			cur.WriteByte(ch)
			if ch == '"' {
				if next == '"' {
					cur.WriteByte(next)
					i++
				} else {
					inDoubleQuote = false
				}
			}
			continue
		}

		if ch == '-' && next == '-' {
			inLineComment = true
			cur.WriteString("--")
			i++
			continue
		}
		if ch == '/' && next == '*' {
			blockCommentDepth = 1
			cur.WriteString("/*")
			i++
			continue
		}
		if ch == '\'' {
			inSingleQuote = true
			cur.WriteByte(ch)
			continue
		}
		if ch == '"' {
			inDoubleQuote = true
			cur.WriteByte(ch)
			continue
		}
		if ch == '$' {
			if tag := parseDollarTag(sqlText[i:]); tag != "" {
				dollarTag = tag
				cur.WriteString(tag)
				i += len(tag) - 1
				continue
			}
		}
		if ch == ';' {
			flush()
			continue
		}
		cur.WriteByte(ch)
	}
	flush()
	return stmts
}

func parseDollarTag(rest string) string {
	if len(rest) < 2 || rest[0] != '$' {
		return ""
	}
	for i := 1; i < len(rest); i++ {
		c := rest[i]
		if c == '$' {
			return rest[:i+1]
		}
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_') {
			return ""
		}
	}
	return ""
}

func hasExecutableSQL(stmt string) bool {
	for _, line := range strings.Split(stmt, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed != "" && !strings.HasPrefix(trimmed, "--") {
			return true
		}
	}
	return false
}
