package database

import "testing"

func TestValidateSafeTestDSN_AndPoolerDetection(t *testing.T) {
	t.Run("allows local and test DSNs without opt-in flag", func(t *testing.T) {
		t.Setenv("SCANDRIX_ALLOW_LIVE_TEST_DDL", "")
		for _, dsn := range []string{
			"postgres://postgres:pw@localhost:5432/postgres?sslmode=disable",
			"postgres://scandrix_test:pw@127.0.0.1:5433/scandrix?sslmode=disable",
			"postgres://user:pw@ep-test-123.us-east-1.aws.neon.tech/neondb?sslmode=require",
			"postgres://user:pw@db.internal:5432/scandrix_test_db",
		} {
			if err := ValidateSafeTestDSN(dsn); err != nil {
				t.Fatalf("expected safe DSN %q, got error: %v", dsn, err)
			}
		}
	})

	t.Run("rejects remote non-test DSN unless SCANDRIX_ALLOW_LIVE_TEST_DDL=true", func(t *testing.T) {
		t.Setenv("SCANDRIX_ALLOW_LIVE_TEST_DDL", "")
		remote := "postgres://user:secret@ep-prod-pooler.us-east-1.aws.neon.tech:5432/neondb?sslmode=require"
		if err := ValidateSafeTestDSN(remote); err == nil {
			t.Fatal("expected remote non-test DSN to be rejected")
		}
		t.Setenv("SCANDRIX_ALLOW_LIVE_TEST_DDL", "true")
		if err := ValidateSafeTestDSN(remote); err != nil {
			t.Fatalf("expected explicit SCANDRIX_ALLOW_LIVE_TEST_DDL=true to allow DSN, got: %v", err)
		}
	})

	t.Run("detects Neon and port-6543 pooler DSNs", func(t *testing.T) {
		if !IsPoolerDSN("postgres://user:pw@ep-main-pooler.aws.neon.tech/neondb") {
			t.Fatal("expected neon pooler host to be detected")
		}
		if !IsPoolerDSN("postgres://user:pw@db.example.com:6543/postgres") {
			t.Fatal("expected port 6543 to be detected as pooler")
		}
		if IsPoolerDSN("postgres://scandrix_test:pw@localhost:5432/scandrix_test_db") {
			t.Fatal("expected local direct DSN not to be flagged as pooler")
		}
	})
}
