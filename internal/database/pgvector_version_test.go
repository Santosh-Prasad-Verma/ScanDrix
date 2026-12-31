package database

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

func TestIsPgvectorVersionAtLeast08(t *testing.T) {
	cases := []struct {
		ver  string
		want bool
	}{
		{"", false},
		{"0.5.1", false},
		{"0.7.0", false},
		{"0.7.4", false},
		{"0.8.0", true},
		{"0.8.0-rc1", true},
		{"0.8.1", true},
		{"0.10.2", true},
		{"1.0.0", true},
		{"invalid", false},
	}
	for _, tc := range cases {
		if got := isPgvectorVersionAtLeast08(tc.ver); got != tc.want {
			t.Errorf("isPgvectorVersionAtLeast08(%q) = %v, want %v", tc.ver, got, tc.want)
		}
	}

	if SupportsHNSWIterativeScan(context.Background(), nil) {
		t.Fatal("expected nil pool to return false")
	}
	// Must be safe when pool is nil
	EnableHNSWIterativeScanTx(context.Background(), nil, nil)
}

func TestEnableHNSWIterativeScanTx_NoSelfDeadlockWhenMaxConnsOne(t *testing.T) {
	dsn := os.Getenv("SCANDRIX_E2E_RUNTIME_DSN")
	if dsn == "" {
		t.Skip("set SCANDRIX_E2E_RUNTIME_DSN to verify live MaxConns=1 HNSW tx probe")
	}
	if err := ValidateSafeTestDSN(dsn); err != nil {
		t.Fatalf("unsafe test DSN: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	client, err := NewClientWithOptions(ctx, dsn, PoolOptions{
		MaxConns:       1,
		MinConns:       1,
		AcquireTimeout: 2 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewClientWithOptions(MaxConns=1): %v", err)
	}
	defer func() {
		hnswIterativeScanCache.Delete(client.Pool)
		client.Close()
	}()

	start := time.Now()
	err = client.ExecWithTenant(ctx, uuid.New(), func(tx pgx.Tx) error {
		EnableHNSWIterativeScanTx(ctx, client.Pool, tx)
		var setting string
		return tx.QueryRow(ctx, "SELECT current_setting('hnsw.iterative_scan', true)").Scan(&setting)
	})
	if err != nil {
		t.Fatalf("ExecWithTenant with MaxConns=1 failed (possible pool self-deadlock): %v", err)
	}
	if elapsed := time.Since(start); elapsed >= 1500*time.Millisecond {
		t.Fatalf("ExecWithTenant took %v with MaxConns=1; expected immediate tx probe without pool wait", elapsed)
	}
	if _, ok := hnswIterativeScanCache.Load(client.Pool); !ok {
		t.Fatal("expected hnswIterativeScanCache to be populated after first tenant tx")
	}
}
