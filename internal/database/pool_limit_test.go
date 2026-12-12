package database

import "testing"

func TestResolveDefaultMaxConns_SupabaseSessionPooler(t *testing.T) {
	t.Setenv("DATABASE_MAX_CONNS", "")
	t.Setenv("DB_MAX_CONNS", "")

	sessionDSN := "postgres://postgres.proj:pw@aws-0-ap-south-1.pooler.supabase.com:5432/postgres"
	if got := resolveDefaultMaxConns(sessionDSN, "aws-0-ap-south-1.pooler.supabase.com", 5432); got != 4 {
		t.Fatalf("expected cap of 4 for Supabase port 5432 session pooler, got %d", got)
	}

	txDSN := "postgres://postgres.proj:pw@aws-0-ap-south-1.pooler.supabase.com:6543/postgres"
	if got := resolveDefaultMaxConns(txDSN, "aws-0-ap-south-1.pooler.supabase.com", 6543); got != 40 {
		t.Fatalf("expected 40 for transaction pooler, got %d", got)
	}

	t.Setenv("DATABASE_MAX_CONNS", "7")
	if got := resolveDefaultMaxConns(sessionDSN, "aws-0-ap-south-1.pooler.supabase.com", 5432); got != 7 {
		t.Fatalf("expected DATABASE_MAX_CONNS override 7, got %d", got)
	}
}
