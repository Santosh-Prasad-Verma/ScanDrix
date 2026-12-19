package razorpay_test

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/scandrix/backend/internal/database"
	"github.com/stretchr/testify/require"
)

var (
	sharedOnce    sync.Once
	sharedRepo    *database.Repository
	sharedPool    *pgxpool.Pool
	sharedAdmin   *pgxpool.Pool
	sharedSchema  string
	sharedRole    string
	sharedInitErr error
)

func initSharedTestDB() {
	// Require an explicit opt-in test DSN (matching auth_billing_concurrency_proof_test.go)
	// so local `go test` runs never create temporary schemas/roles inside production .env DBs.
	dsn := strings.TrimSpace(os.Getenv("SCANDRIX_ANALYTICS_TEST_DATABASE_URL"))
	if dsn == "" {
		dsn = strings.TrimSpace(os.Getenv("SCANDRIX_TEST_DATABASE_URL"))
	}
	if dsn == "" {
		sharedInitErr = fmt.Errorf("no explicit test database configured (set SCANDRIX_ANALYTICS_TEST_DATABASE_URL or SCANDRIX_TEST_DATABASE_URL)")
		return
	}
	if err := database.ValidateSafeTestDSN(dsn); err != nil {
		sharedInitErr = err
		return
	}

	ctx := context.Background()
	adminConfig, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		sharedInitErr = err
		return
	}
	adminConfig.MaxConns = 2

	sharedAdmin, err = pgxpool.NewWithConfig(ctx, adminConfig)
	if err != nil {
		sharedInitErr = err
		return
	}

	suffix := strings.ReplaceAll(uuid.NewString(), "-", "")
	sharedSchema = "billing_test_" + suffix
	sharedRole = "billing_role_" + suffix

	_, err = sharedAdmin.Exec(ctx, "CREATE SCHEMA "+sharedSchema+"; CREATE ROLE "+sharedRole+" NOLOGIN NOSUPERUSER NOBYPASSRLS; GRANT "+sharedRole+" TO CURRENT_USER")
	if err != nil {
		sharedInitErr = err
		return
	}

	setupConfig := adminConfig.Copy()
	setupConfig.ConnConfig.RuntimeParams["search_path"] = sharedSchema + ", public, extensions"
	setupConfig.MaxConns = 2
	// Managed proxies (e.g., Neon SNI proxy) may omit startup search_path
	// parameters; pin search_path explicitly on connect.
	setupConfig.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
		_, err := conn.Exec(ctx, "SET search_path = "+sharedSchema+", public, extensions")
		return err
	}
	setup, err := pgxpool.NewWithConfig(ctx, setupConfig)
	if err != nil {
		sharedInitErr = err
		return
	}
	defer setup.Close()

	for _, migration := range []string{
		"001_initial_schema", "004_extended_warehouse_and_billing",
		"005_teams_parameters_audit_and_integrations", "006_billing_transactions",
		"007_plan_configurations", "012_system_worker_outbox_rls",
		"018_workspaces_rls", "032_plan_pricing_integrity",
		"043_billing_intervals", "045_billing_webhook_integrity",
		"046_billing_seats_single_row_per_workspace", "047_plan_annual_pricing",
		"050_enable_tenant_rls", "056_razorpay_finops_ledger",
		"070_dashboard_completeness", "071_storage_buckets_and_trial_emails",
		"072_scandrix_tier_seat_pricing", "073_remediation_hardening",
		"075_email_dlq_and_trial_stages", "077_billing_checkout_cancelled_email",
		"078_auth_billing_concurrency_hardening", "082_supabase_advisor_cleanup",
		"093_billing_subscriptions_and_notifications",
	} {
		body, err := os.ReadFile("../../../migrations/" + migration + ".sql")
		if err != nil {
			sharedInitErr = err
			return
		}
		sqlText := strings.ReplaceAll(string(body), `"public".`, "")
		sqlText = strings.ReplaceAll(sqlText, "public.", "")
		_, err = setup.Exec(ctx, sqlText)
		if err != nil {
			sharedInitErr = err
			return
		}
	}

	_, err = setup.Exec(ctx, "GRANT USAGE ON SCHEMA "+sharedSchema+" TO "+sharedRole+"; GRANT SELECT,INSERT,UPDATE,DELETE ON ALL TABLES IN SCHEMA "+sharedSchema+" TO "+sharedRole)
	if err != nil {
		sharedInitErr = err
		return
	}

	poolConfig := adminConfig.Copy()
	poolConfig.ConnConfig.RuntimeParams["search_path"] = sharedSchema + ", public, extensions"
	poolConfig.MaxConns = 8
	poolConfig.AfterConnect = func(ctx context.Context, connection *pgx.Conn) error {
		if _, err := connection.Exec(ctx, "SET search_path = "+sharedSchema+", public, extensions"); err != nil {
			return err
		}
		_, err := connection.Exec(ctx, "SET ROLE "+sharedRole)
		return err
	}
	sharedPool, err = pgxpool.NewWithConfig(ctx, poolConfig)
	if err != nil {
		sharedInitErr = err
		return
	}

	sharedRepo = database.NewRepository(&database.Client{Pool: sharedPool})
}

func TestMain(m *testing.M) {
	code := m.Run()
	if sharedPool != nil {
		sharedPool.Close()
	}
	if sharedAdmin != nil && sharedSchema != "" {
		ctx := context.Background()
		_, _ = sharedAdmin.Exec(ctx, "DROP SCHEMA IF EXISTS "+sharedSchema+" CASCADE; DROP ROLE IF EXISTS "+sharedRole)
		sharedAdmin.Close()
	}
	os.Exit(code)
}

func billingTestRepository(t *testing.T) (*database.Repository, uuid.UUID) {
	t.Helper()
	sharedOnce.Do(initSharedTestDB)
	if sharedInitErr != nil {
		t.Skipf("Skipping due to DB init: %v", sharedInitErr)
	}
	require.NotNil(t, sharedRepo)

	ctx := context.Background()
	workspace := uuid.New()
	slug := fmt.Sprintf("billing-fixture-%s", workspace.String()[:8])
	email := fmt.Sprintf("owner-%s@example.test", workspace.String()[:8])
	_, err := sharedAdmin.Exec(ctx, fmt.Sprintf(`INSERT INTO %s.workspaces(id,slug,name) VALUES ($1,$2,'Billing fixture');`, sharedSchema), workspace, slug)
	require.NoError(t, err)
	_, err = sharedAdmin.Exec(ctx, fmt.Sprintf(`INSERT INTO %s.account_profiles(workspace_id,email,display_name,role) VALUES ($1,$2,'Billing fixture owner','OWNER');`, sharedSchema), workspace, email)
	require.NoError(t, err)

	return sharedRepo, workspace
}
