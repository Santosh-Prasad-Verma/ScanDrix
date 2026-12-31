package database

import (
	"context"
	"os"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

func TestIsTransactionPoolerPort(t *testing.T) {
	tests := []struct {
		url      string
		expected bool
	}{
		{"postgresql://user:pass@pgbouncer.internal:6543/postgres", true},
		{"postgresql://user:pass@ep-main.us-east-1.aws.neon.tech:5432/neondb", false},
		{"postgres://user:pass@localhost:5432/mydb", false},
		{"invalid-url", false},
	}

	for _, tt := range tests {
		if got := IsTransactionPoolerPort(tt.url); got != tt.expected {
			t.Errorf("IsTransactionPoolerPort(%q) = %v, want %v", tt.url, got, tt.expected)
		}
	}
}

func TestLoadPostgresPoolConfig(t *testing.T) {
	t.Setenv("DATABASE_URL", "")
	t.Setenv("NEON_DATABASE_URL", "postgresql://neon:secret@ep-main-pooler.aws.neon.tech/neondb?sslmode=require")
	t.Setenv("MIGRATION_DATABASE_URL", "")
	t.Setenv("DIRECT_URL", "")
	t.Setenv("DATABASE_URL_UNPOOLED", "postgresql://neon:secret@ep-main.aws.neon.tech/neondb?sslmode=require")

	cfg := LoadPostgresPoolConfig()
	if cfg.PoolerURL != "postgresql://neon:secret@ep-main-pooler.aws.neon.tech/neondb?sslmode=require" {
		t.Errorf("unexpected PoolerURL: %s", cfg.PoolerURL)
	}
	if cfg.DirectURL != "postgresql://neon:secret@ep-main.aws.neon.tech/neondb?sslmode=require" {
		t.Errorf("unexpected DirectURL: %s", cfg.DirectURL)
	}

	t.Setenv("DATABASE_URL", "postgresql://neon-primary:secret@ep-prod-pooler.aws.neon.tech/neondb?sslmode=require")
	t.Setenv("MIGRATION_DATABASE_URL", "postgresql://neon-admin:secret@ep-prod.aws.neon.tech/neondb?sslmode=require")
	cfgPrimary := LoadPostgresPoolConfig()
	if cfgPrimary.PoolerURL != "postgresql://neon-primary:secret@ep-prod-pooler.aws.neon.tech/neondb?sslmode=require" {
		t.Errorf("expected DATABASE_URL to take precedence over NEON_DATABASE_URL, got %s", cfgPrimary.PoolerURL)
	}
	if cfgPrimary.DirectURL != "postgresql://neon-admin:secret@ep-prod.aws.neon.tech/neondb?sslmode=require" {
		t.Errorf("expected MIGRATION_DATABASE_URL to take precedence over DATABASE_URL_UNPOOLED, got %s", cfgPrimary.DirectURL)
	}
}

func TestPostgresPool_QueryExecMode(t *testing.T) {
	var poolURL string
	for _, k := range []string{
		"SCANDRIX_TEST_DATABASE_URL",
		"SCANDRIX_ANALYTICS_TEST_DATABASE_URL",
		"NEON_TEST_DATABASE_URL",
	} {
		if v := os.Getenv(k); v != "" {
			poolURL = v
			break
		}
	}
	if poolURL == "" {
		t.Skip("SCANDRIX_TEST_DATABASE_URL / SCANDRIX_ANALYTICS_TEST_DATABASE_URL / NEON_TEST_DATABASE_URL not configured")
	}
	if err := ValidateSafeTestDSN(poolURL); err != nil {
		t.Skip(err.Error())
	}

	ctx := context.Background()
	pool, err := NewPostgresPool(ctx, poolURL)
	if err != nil {
		t.Fatalf("NewPostgresPool failed: %v", err)
	}
	defer pool.Close()

	if pool.Config().ConnConfig.DefaultQueryExecMode != pgx.QueryExecModeExec {
		t.Errorf("expected QueryExecModeExec (%v), got %v",
			pgx.QueryExecModeExec, pool.Config().ConnConfig.DefaultQueryExecMode)
	}

	testTenantID := uuid.New()
	res, err := WithTenantTx(ctx, pool, testTenantID, func(tx pgx.Tx) (string, error) {
		var tenantSetting, wsSetting, hnswSetting string
		err := tx.QueryRow(ctx, `
			SELECT current_setting('app.current_tenant_id', true),
			       current_setting('app.current_workspace_id', true),
			       current_setting('hnsw.iterative_scan', true)
		`).Scan(&tenantSetting, &wsSetting, &hnswSetting)
		if err != nil {
			return "", err
		}
		if tenantSetting != testTenantID.String() {
			t.Errorf("expected tenant %s, got %s", testTenantID.String(), tenantSetting)
		}
		if wsSetting != testTenantID.String() {
			t.Errorf("expected workspace %s, got %s", testTenantID.String(), wsSetting)
		}
		if hnswSetting != "relaxed_order" {
			t.Errorf("expected hnsw.iterative_scan 'relaxed_order', got %s", hnswSetting)
		}
		return "ok", nil
	})

	if err != nil {
		t.Fatalf("WithTenantTx failed: %v", err)
	}
	if res != "ok" {
		t.Errorf("expected 'ok', got %s", res)
	}

	err = WithTenantTxVoid(ctx, pool, testTenantID, func(tx pgx.Tx) error {
		var cnt int
		return tx.QueryRow(ctx, "SELECT 1").Scan(&cnt)
	})
	if err != nil {
		t.Fatalf("WithTenantTxVoid failed: %v", err)
	}
}

func TestCheckRuntimeRolePrivileges(t *testing.T) {
	for _, env := range []string{"production", "staging"} {
		if err := checkRuntimeRolePrivileges(env, false, false); err != nil {
			t.Errorf("%s should allow non-super, non-bypassrls role: %v", env, err)
		}
		if err := checkRuntimeRolePrivileges(env, true, false); err == nil {
			t.Errorf("%s must reject SUPERUSER role", env)
		}
		if err := checkRuntimeRolePrivileges(env, false, true); err == nil {
			t.Errorf("%s must reject BYPASSRLS role", env)
		}
	}
	if err := checkRuntimeRolePrivileges("development", true, true); err != nil {
		t.Errorf("development should warn instead of failing: %v", err)
	}
}

func TestResolveRuntimeEnvironmentPrecedence(t *testing.T) {
	t.Setenv("APP_ENV", "")
	t.Setenv("ENVIRONMENT", "staging")
	t.Setenv("SCANDRIX_ENV", "production")
	t.Setenv("GO_ENV", "development")
	if got := resolveRuntimeEnvironment(); got != "production" {
		t.Fatalf("expected production precedence, got %q", got)
	}
}
