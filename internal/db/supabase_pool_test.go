package db

import (
	"context"
	"os"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

func TestInternalDB_SupabasePool(t *testing.T) {
	poolURL := os.Getenv("SUPABASE_POOLER_URL")
	if poolURL == "" {
		poolURL = os.Getenv("DATABASE_URL")
	}
	if poolURL == "" {
		t.Skip("SUPABASE_POOLER_URL/DATABASE_URL not set")
	}

	ctx := context.Background()
	pool, err := NewSupabasePool(ctx, poolURL)
	if err != nil {
		t.Fatalf("NewSupabasePool failed: %v", err)
	}
	defer pool.Close()

	if pool.Config().ConnConfig.DefaultQueryExecMode != pgx.QueryExecModeExec {
		t.Errorf("expected QueryExecModeExec, got %v", pool.Config().ConnConfig.DefaultQueryExecMode)
	}

	tenantID := uuid.New()
	val, err := WithTenantTx(ctx, pool, tenantID, func(tx pgx.Tx) (int, error) {
		var n int
		err := tx.QueryRow(ctx, "SELECT 42").Scan(&n)
		return n, err
	})
	if err != nil {
		t.Fatalf("WithTenantTx failed: %v", err)
	}
	if val != 42 {
		t.Errorf("expected 42, got %d", val)
	}
}
