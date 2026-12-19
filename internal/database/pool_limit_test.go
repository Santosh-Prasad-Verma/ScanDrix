package database

import "testing"

func TestResolveDefaultMaxConns_NeonAndOverride(t *testing.T) {
	t.Setenv("DATABASE_MAX_CONNS", "")
	t.Setenv("DB_MAX_CONNS", "")

	neonDSN := "postgres://user:pw@ep-example-pooler.us-east-1.aws.neon.tech/neondb?sslmode=require"
	if got := resolveDefaultMaxConns(neonDSN, "ep-example-pooler.us-east-1.aws.neon.tech", 5432); got != 40 {
		t.Fatalf("expected default 40 for Neon pooler, got %d", got)
	}

	t.Setenv("DATABASE_MAX_CONNS", "7")
	if got := resolveDefaultMaxConns(neonDSN, "ep-example-pooler.us-east-1.aws.neon.tech", 5432); got != 7 {
		t.Fatalf("expected DATABASE_MAX_CONNS override 7, got %d", got)
	}
}

func TestConfigurePoolConfig_DelegatesToResolveDefaultMaxConns(t *testing.T) {
	t.Setenv("DATABASE_MAX_CONNS", "")
	t.Setenv("DB_MAX_CONNS", "")

	opts := DefaultPoolOptions()
	if opts.MaxConns != 0 {
		t.Fatalf("expected DefaultPoolOptions().MaxConns == 0 when unset so resolveDefaultMaxConns applies, got %d", opts.MaxConns)
	}

	neonCfg, err := configurePoolConfig("postgres://user:pw@ep-example-pooler.us-east-1.aws.neon.tech/neondb?sslmode=require", opts)
	if err != nil {
		t.Fatalf("configurePoolConfig Neon failed: %v", err)
	}
	if neonCfg.MaxConns != 40 {
		t.Fatalf("expected Neon pooler default 40 when DATABASE_MAX_CONNS unset, got %d", neonCfg.MaxConns)
	}
}
