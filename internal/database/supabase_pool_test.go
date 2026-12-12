package database

import (
	"context"
	"os"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

func TestIsSupabasePoolerPort(t *testing.T) {
	tests := []struct {
		url      string
		expected bool
	}{
		{"postgresql://user:pass@aws-0-ap-south-1.pooler.supabase.com:6543/postgres", true},
		{"postgresql://user:pass@aws-0-ap-south-1.pooler.supabase.com:5432/postgres", false},
		{"postgres://user:pass@localhost:5432/mydb", false},
		{"invalid-url", false},
	}

	for _, tt := range tests {
		if got := IsSupabasePoolerPort(tt.url); got != tt.expected {
			t.Errorf("IsSupabasePoolerPort(%q) = %v, want %v", tt.url, got, tt.expected)
		}
	}
}

func TestLoadSupabaseConfig(t *testing.T) {
	t.Setenv("DATABASE_URL", "")
	t.Setenv("NEON_DATABASE_URL", "")
	t.Setenv("MIGRATION_DATABASE_URL", "")
	t.Setenv("DIRECT_URL", "")
	t.Setenv("DATABASE_URL_UNPOOLED", "")
	t.Setenv("SUPABASE_POOLER_URL", "postgresql://app:secret@aws-0.pooler.supabase.com:6543/postgres")
	t.Setenv("SUPABASE_DIRECT_URL", "postgresql://admin:secret@aws-0.pooler.supabase.com:5432/postgres")

	cfg := LoadSupabaseConfig()
	if cfg.PoolerURL != "postgresql://app:secret@aws-0.pooler.supabase.com:6543/postgres" {
		t.Errorf("unexpected PoolerURL: %s", cfg.PoolerURL)
	}
	if cfg.DirectURL != "postgresql://admin:secret@aws-0.pooler.supabase.com:5432/postgres" {
		t.Errorf("unexpected DirectURL: %s", cfg.DirectURL)
	}

	t.Setenv("DATABASE_URL", "postgresql://neon:secret@ep-main-pooler.aws.neon.tech/neondb?sslmode=require")
	t.Setenv("MIGRATION_DATABASE_URL", "postgresql://neon:secret@ep-main.aws.neon.tech/neondb?sslmode=require")
	cfgNeon := LoadSupabaseConfig()
	if cfgNeon.PoolerURL != "postgresql://neon:secret@ep-main-pooler.aws.neon.tech/neondb?sslmode=require" {
		t.Errorf("expected DATABASE_URL to take precedence over SUPABASE_POOLER_URL, got %s", cfgNeon.PoolerURL)
	}
	if cfgNeon.DirectURL != "postgresql://neon:secret@ep-main.aws.neon.tech/neondb?sslmode=require" {
		t.Errorf("expected MIGRATION_DATABASE_URL to take precedence over SUPABASE_DIRECT_URL, got %s", cfgNeon.DirectURL)
	}
}

func TestSupabasePool_QueryExecMode(t *testing.T) {
	var poolURL string
	for _, k := range []string{
		"SCANDRIX_TEST_DATABASE_URL",
		"SCANDRIX_ANALYTICS_TEST_DATABASE_URL",
		"NEON_TEST_DATABASE_URL",
		"SUPABASE_POOLER_URL",
		"DATABASE_URL",
	} {
		if v := os.Getenv(k); v != "" {
			poolURL = v
			break
		}
	}
	if poolURL == "" {
		t.Skip("SCANDRIX_TEST_DATABASE_URL/SUPABASE_POOLER_URL/DATABASE_URL not configured")
	}

	ctx := context.Background()
	pool, err := NewSupabasePool(ctx, poolURL)
	if err != nil {
		t.Fatalf("NewSupabasePool failed: %v", err)
	}
	defer pool.Close()

	// Verify DefaultQueryExecMode is pgx.QueryExecModeExec (Trap 1 Fix)
	if pool.Config().ConnConfig.DefaultQueryExecMode != pgx.QueryExecModeExec {
		t.Errorf("expected QueryExecModeExec (%v), got %v",
			pgx.QueryExecModeExec, pool.Config().ConnConfig.DefaultQueryExecMode)
	}

	// Verify WithTenantTx executes and sets tenant context & relaxed_order iterative scan (Trap 4 Fix)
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

	// Verify WithTenantTxVoid
	err = WithTenantTxVoid(ctx, pool, testTenantID, func(tx pgx.Tx) error {
		var cnt int
		return tx.QueryRow(ctx, "SELECT 1").Scan(&cnt)
	})
	if err != nil {
		t.Fatalf("WithTenantTxVoid failed: %v", err)
	}
}
