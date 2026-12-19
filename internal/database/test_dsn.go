package database

import (
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"
)

// IsPoolerDSN reports whether dsn targets a Neon/PgBouncer connection pooler
// that cannot authenticate newly created test login roles without direct session mode.
func IsPoolerDSN(dsn string) bool {
	cfg, err := pgxpool.ParseConfig(strings.TrimSpace(dsn))
	if err != nil {
		return false
	}
	return isPoolerHostPort(cfg.ConnConfig.Host, cfg.ConnConfig.Port)
}

func isPoolerHostPort(host string, port uint16) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	if port == 6543 {
		return true
	}
	return strings.Contains(h, "-pooler.")
}

// DescribeDSNTarget returns a credential-free host:port/db label for test diagnostics.
func DescribeDSNTarget(dsn string) string {
	cfg, err := pgxpool.ParseConfig(strings.TrimSpace(dsn))
	if err != nil {
		return "<invalid-dsn>"
	}
	return fmt.Sprintf("%s:%d/%s", cfg.ConnConfig.Host, cfg.ConnConfig.Port, cfg.ConnConfig.Database)
}

// ValidateSafeTestDSN prevents tests from executing destructive DDL or writes
// against remote non-test databases unless SCANDRIX_ALLOW_LIVE_TEST_DDL=true.
func ValidateSafeTestDSN(dsn string) error {
	trimmed := strings.TrimSpace(dsn)
	if trimmed == "" {
		return errors.New("test database DSN is empty")
	}
	cfg, err := pgxpool.ParseConfig(trimmed)
	if err != nil {
		return errors.New("invalid test database DSN")
	}
	if strings.EqualFold(strings.TrimSpace(os.Getenv("SCANDRIX_ALLOW_LIVE_TEST_DDL")), "true") {
		return nil
	}

	db := strings.ToLower(strings.TrimSpace(cfg.ConnConfig.Database))
	if strings.Contains(db, "test") {
		return nil
	}

	hosts := []string{cfg.ConnConfig.Host}
	for _, fb := range cfg.ConnConfig.Fallbacks {
		hosts = append(hosts, fb.Host)
	}
	for _, h := range hosts {
		if !isSafeLocalOrTestHost(h) {
			return fmt.Errorf("refusing destructive test DDL against non-local, non-test DSN (%s): set SCANDRIX_ALLOW_LIVE_TEST_DDL=true to override", DescribeDSNTarget(trimmed))
		}
	}
	return nil
}

func isSafeLocalOrTestHost(host string) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	switch h {
	case "localhost", "127.0.0.1", "::1", "postgres", "scandrix-postgres":
		return true
	default:
		return strings.Contains(h, "test")
	}
}
