package repositories_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/joho/godotenv"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/notifications/domain/entities"
	"github.com/scandrix/backend/internal/notifications/domain/enums"
	"github.com/scandrix/backend/internal/notifications/infrastructure/repositories"
	"github.com/stretchr/testify/require"
)

func setupNotificationRLSTestClient(t *testing.T) (client *database.Client, runtimePool *pgxpool.Pool, wsA, wsB, userA, userB uuid.UUID) {
	t.Helper()
	_ = godotenv.Load(filepath.Join("..", "..", "..", "..", ".env"))
	dsn := strings.TrimSpace(os.Getenv("SCANDRIX_ANALYTICS_TEST_DATABASE_URL"))
	if dsn == "" {
		dsn = strings.TrimSpace(os.Getenv("SCANDRIX_TEST_DATABASE_URL"))
	}
	if dsn == "" {
		t.Skip("SCANDRIX_TEST_DATABASE_URL not set; skipping Postgres notification RLS integration test")
	}

	ctx := context.Background()
	adminCfg, err := pgxpool.ParseConfig(dsn)
	require.NoError(t, err)
	adminCfg.MaxConns = 2

	adminPool, err := pgxpool.NewWithConfig(ctx, adminCfg)
	require.NoError(t, err)

	suffix := strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	schemaName := "notif_rls_" + suffix
	roleName := "notif_runtime_" + suffix

	_, err = adminPool.Exec(ctx, fmt.Sprintf(
		"CREATE SCHEMA %s; CREATE ROLE %s NOLOGIN NOSUPERUSER NOBYPASSRLS; GRANT %s TO CURRENT_USER;",
		schemaName, roleName, roleName,
	))
	require.NoError(t, err)

	t.Cleanup(func() {
		if runtimePool != nil {
			runtimePool.Close()
		}
		_, _ = adminPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE; DROP ROLE IF EXISTS %s;", schemaName, roleName))
		adminPool.Close()
	})

	setupCfg := adminCfg.Copy()
	setupCfg.MaxConns = 2
	setupCfg.ConnConfig.RuntimeParams["search_path"] = schemaName + ", public, extensions"
	setupCfg.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
		_, e := conn.Exec(ctx, "SET search_path = "+schemaName+", public, extensions")
		return e
	}
	setupPool, err := pgxpool.NewWithConfig(ctx, setupCfg)
	require.NoError(t, err)
	defer setupPool.Close()

	migrationsDir := filepath.Join("..", "..", "..", "..", "migrations")
	for _, m := range []string{
		"001_initial_schema.sql",
		"016_users_and_auth_tables.sql",
		"050_enable_tenant_rls.sql",
		"093_billing_subscriptions_and_notifications.sql",
	} {
		raw, rErr := os.ReadFile(filepath.Join(migrationsDir, m))
		require.NoError(t, rErr)
		sqlText := strings.ReplaceAll(string(raw), `"public".`, "")
		sqlText = strings.ReplaceAll(sqlText, "public.", "")
		_, execErr := setupPool.Exec(ctx, sqlText)
		require.NoError(t, execErr, "migration %s failed", m)
	}

	_, err = setupPool.Exec(ctx, fmt.Sprintf(
		"GRANT USAGE ON SCHEMA %s TO %s; GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA %s TO %s;",
		schemaName, roleName, schemaName, roleName,
	))
	require.NoError(t, err)

	wsA = uuid.New()
	wsB = uuid.New()
	userA = uuid.New()
	userB = uuid.New()

	_, err = setupPool.Exec(ctx, `INSERT INTO workspaces (id, slug, name) VALUES ($1, $2, 'Notif Org A'), ($3, $4, 'Notif Org B')`,
		wsA, "notif-a-"+suffix, wsB, "notif-b-"+suffix)
	require.NoError(t, err)

	_, err = setupPool.Exec(ctx, `
		INSERT INTO users (uuid, email, password, role, status, organization_id)
		VALUES ($1, $2, 'hash', 'owner', 'active', $3),
		       ($4, $5, 'hash', 'owner', 'active', $6)
	`, userA, "usera-"+suffix+"@example.test", wsA, userB, "userb-"+suffix+"@example.test", wsB)
	require.NoError(t, err)

	runtimeCfg := adminCfg.Copy()
	runtimeCfg.MaxConns = 6
	runtimeCfg.ConnConfig.RuntimeParams["search_path"] = schemaName + ", public, extensions"
	runtimeCfg.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
		if _, e := conn.Exec(ctx, "SET search_path = "+schemaName+", public, extensions"); e != nil {
			return e
		}
		_, e := conn.Exec(ctx, "SET ROLE "+roleName)
		return e
	}
	runtimePool, err = pgxpool.NewWithConfig(ctx, runtimeCfg)
	require.NoError(t, err)

	return database.NewClientWithPool(runtimePool), runtimePool, wsA, wsB, userA, userB
}

func TestPostgresNotificationRepositoriesUnderNonSuperuserRLS(t *testing.T) {
	client, runtimePool, wsA, wsB, userA, userB := setupNotificationRLSTestClient(t)
	ctx := context.Background()

	delRepo := repositories.NewPostgresNotificationDeliveryRepository(client)
	ruleRepo := repositories.NewPostgresRoutingRuleRepository(client)
	userNotifRepo := repositories.NewPostgresUserNotificationRepository(client)

	// 1. Bare un-scoped pool calls MUST fail closed against FORCE RLS under NOSUPERUSER NOBYPASSRLS.
	var unscopedCount int
	err := runtimePool.QueryRow(ctx, "SELECT COUNT(*) FROM notification_deliveries").Scan(&unscopedCount)
	require.NoError(t, err)
	require.Equal(t, 0, unscopedCount, "bare pool query without tenant setting must see 0 rows")

	// 2. Deliveries CRUD + tenant isolation
	delA := entities.NewDelivery(wsA, "review.auto_approved", enums.CriticalityInformational, enums.ChannelInApp, "PR #12 Ready", "Review complete for Org A", "review", "corr-a")
	delA.RecipientUserID = &userA
	delA.Metadata = map[string]any{"pr": 12}
	require.NoError(t, delRepo.Create(ctx, delA))

	delB := entities.NewDelivery(wsB, "review.blocked", enums.CriticalityCritical, enums.ChannelInApp, "PR #99 Blocked", "Review blocked for Org B", "review", "corr-b")
	delB.RecipientUserID = &userB
	require.NoError(t, delRepo.Create(ctx, delB))

	listA, totalA, err := delRepo.FindByOrganization(ctx, wsA, 10, 0)
	require.NoError(t, err)
	require.Equal(t, 1, totalA)
	require.Len(t, listA, 1)
	require.Equal(t, delA.UUID, listA[0].UUID)

	listB, totalB, err := delRepo.FindByOrganization(ctx, wsB, 10, 0)
	require.NoError(t, err)
	require.Equal(t, 1, totalB)
	require.Len(t, listB, 1)
	require.Equal(t, delB.UUID, listB[0].UUID)

	// 3. Retry scheduling + concurrent FOR UPDATE SKIP LOCKED ClaimRetryBatch via ExecAsSystem
	past := time.Now().UTC().Add(-2 * time.Minute)
	require.NoError(t, delRepo.ScheduleRetry(ctx, delA.UUID, past, "transient 502"))

	var wg sync.WaitGroup
	claimedCounts := make([]int, 2)
	for w := 0; w < 2; w++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			batch, cErr := delRepo.ClaimRetryBatch(ctx, 10, fmt.Sprintf("worker-%d", idx))
			require.NoError(t, cErr)
			claimedCounts[idx] = len(batch)
		}(w)
	}
	wg.Wait()
	require.Equal(t, 1, claimedCounts[0]+claimedCounts[1], "SKIP LOCKED must ensure only one worker claims the retry delivery")

	require.NoError(t, delRepo.UpdateStatus(ctx, delA.UUID, enums.StatusDelivered, nil))
	fetchedA, err := delRepo.FindByID(ctx, delA.UUID)
	require.NoError(t, err)
	require.NotNil(t, fetchedA)
	require.Equal(t, enums.StatusDelivered, fetchedA.DeliveryStatus)
	require.Nil(t, fetchedA.LockedBy)

	// 4. User inbox (ExecWithUser + JOIN with notification_deliveries + cross-user isolation)
	unA := entities.NewUserNotification(userA, delA.UUID)
	require.NoError(t, userNotifRepo.Create(ctx, unA))
	unB := entities.NewUserNotification(userB, delB.UUID)
	require.NoError(t, userNotifRepo.Create(ctx, unB))

	unreadA, err := userNotifRepo.CountUnread(ctx, userA)
	require.NoError(t, err)
	require.Equal(t, 1, unreadA)

	inboxA, totalInboxA, err := userNotifRepo.FindByUser(ctx, userA, 10, 0, true)
	require.NoError(t, err)
	require.Equal(t, 1, totalInboxA)
	require.Len(t, inboxA, 1)
	require.Equal(t, "PR #12 Ready", inboxA[0].Delivery.Title)

	require.NoError(t, userNotifRepo.MarkAsRead(ctx, unA.UUID, userA))
	unreadAAfter, err := userNotifRepo.CountUnread(ctx, userA)
	require.NoError(t, err)
	require.Equal(t, 0, unreadAAfter)

	// User B inbox must be unaffected by User A's read actions.
	unreadB, err := userNotifRepo.CountUnread(ctx, userB)
	require.NoError(t, err)
	require.Equal(t, 1, unreadB)

	// 5. Routing rules CRUD + fallback '*' resolution + tenant isolation
	cat := "review"
	ruleA1 := entities.NewRoutingRule(wsA, "review.auto_approved", &cat, "owner", map[string]bool{"in_app": true, "email": false})
	ruleA2 := entities.NewRoutingRule(wsA, "review.auto_approved", &cat, "*", map[string]bool{"in_app": true, "slack": true})
	require.NoError(t, ruleRepo.UpsertBatch(ctx, []*entities.RoutingRule{ruleA1, ruleA2}))

	resolvedOwner, err := ruleRepo.Resolve(ctx, wsA, "review.auto_approved", "owner")
	require.NoError(t, err)
	require.NotNil(t, resolvedOwner)
	require.False(t, resolvedOwner.Channels["email"])

	resolvedWildcard, err := ruleRepo.Resolve(ctx, wsA, "review.auto_approved", "contributor")
	require.NoError(t, err)
	require.NotNil(t, resolvedWildcard)
	require.True(t, resolvedWildcard.Channels["slack"])

	resolvedOtherOrg, err := ruleRepo.Resolve(ctx, wsB, "review.auto_approved", "owner")
	require.NoError(t, err)
	require.Nil(t, resolvedOtherOrg, "Org B must not see Org A's routing rules")

	deleted, err := ruleRepo.DeleteByOrgEventRole(ctx, wsA, "review.auto_approved", "owner")
	require.NoError(t, err)
	require.EqualValues(t, 1, deleted)
}
