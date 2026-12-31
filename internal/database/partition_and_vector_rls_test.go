package database

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

func openHardeningRuntimeClient(t *testing.T) *Client {
	t.Helper()
	dsn := os.Getenv("SCANDRIX_E2E_RUNTIME_DSN")
	if dsn == "" {
		t.Skip("set SCANDRIX_E2E_RUNTIME_DSN to run live DB hardening tests")
	}
	if err := ValidateSafeTestDSN(dsn); err != nil {
		t.Fatalf("unsafe test DSN: %v", err)
	}
	client, err := NewClient(context.Background(), dsn)
	if err != nil {
		t.Fatalf("connect runtime DSN: %v", err)
	}
	t.Cleanup(client.Close)
	return client
}

func TestRLS_SystemWorkerPoliciesAndStripeEvents(t *testing.T) {
	client := openHardeningRuntimeClient(t)
	ctx := context.Background()

	// Verify 113, 114, 115 all use app.is_system_worker (never app.bypass_rls).
	var badPolicies int
	err := client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT COUNT(*)
			FROM pg_policies
			WHERE schemaname = 'public'
			  AND tablename IN ('chat_workspace_bindings', 'effect_oracle_oob_tokens', 'sso_domain_verifications')
			  AND (qual LIKE '%bypass_rls%' OR COALESCE(with_check, '') LIKE '%bypass_rls%')
		`).Scan(&badPolicies)
	})
	if err != nil {
		t.Fatalf("query pg_policies: %v", err)
	}
	if badPolicies != 0 {
		t.Fatalf("expected 0 policies still referencing app.bypass_rls on 113/114/115 tables, got %d", badPolicies)
	}

	// DB-009: stripe_webhook_events enforces FORCE RLS and unused verify_findings HNSW index is dropped.
	var rlsEnabled, forceRLS bool
	var unusedHNSW int
	err = client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `
			SELECT c.relrowsecurity, c.relforcerowsecurity
			FROM pg_class c
			JOIN pg_namespace n ON n.oid = c.relnamespace AND n.nspname = 'public'
			WHERE c.relname = 'stripe_webhook_events'
		`).Scan(&rlsEnabled, &forceRLS); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `
			SELECT COUNT(*) FROM pg_indexes
			WHERE schemaname = 'public' AND indexname = 'idx_verify_findings_dedup_embedding_hnsw'
		`).Scan(&unusedHNSW)
	})
	if err != nil {
		t.Fatalf("inspect stripe_webhook_events & dropped index: %v", err)
	}
	if !rlsEnabled || !forceRLS {
		t.Fatalf("expected stripe_webhook_events FORCE RLS enabled, got rls=%v force=%v", rlsEnabled, forceRLS)
	}
	if unusedHNSW != 0 {
		t.Fatalf("expected idx_verify_findings_dedup_embedding_hnsw to be dropped, still exists")
	}

	wsA := uuid.New()
	wsB := uuid.New()
	userA := uuid.New()
	repoA := uuid.New()
	domainA := fmt.Sprintf("wave2-%s.example.com", wsA.String()[:8])
	stripeEvt := "evt_wave2_" + wsA.String()[:8]

	t.Cleanup(func() {
		_ = client.ExecAsSystem(context.Background(), func(tx pgx.Tx) error {
			_, _ = tx.Exec(context.Background(), `DELETE FROM stripe_webhook_events WHERE event_id = $1`, stripeEvt)
			_, _ = tx.Exec(context.Background(), `DELETE FROM workspaces WHERE id IN ($1, $2)`, wsA, wsB)
			return nil
		})
	})

	// DB-001: chat_workspace_bindings, effect_oracle_oob_tokens, sso_domain_verifications, and
	// stripe_webhook_events must work under ExecAsSystem and enforce tenant isolation under ExecWithTenant.
	err = client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			INSERT INTO workspaces (id, slug, name) VALUES ($1, $2, 'W2 A'), ($3, $4, 'W2 B')
		`, wsA, "w2-a-"+wsA.String()[:8], wsB, "w2-b-"+wsB.String()[:8]); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO tracked_repositories (id, workspace_id, provider, external_id, namespace_path)
			VALUES ($1, $2, 'GITHUB', $3, $4)
		`, repoA, wsA, "ext-"+repoA.String()[:8], "wave2/repo-"+repoA.String()[:8]); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO chat_workspace_bindings (workspace_id, provider, team_or_guild_id, linked_by_user_id)
			VALUES ($1, 'slack', $2, $3)
		`, wsA, "T-"+wsA.String()[:8], userA); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO effect_oracle_oob_tokens (token_hash, workspace_id, repository_id, assertion_key, expires_at)
			VALUES ($1, $2, $3, 'sqli-check', NOW() + INTERVAL '1 hour')
		`, "tokhash-"+wsA.String()[:8], wsA, repoA); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO sso_domain_verifications (workspace_id, domain, txt_record_host, txt_record_expected, expires_at)
			VALUES ($1, $2, $3, 'tok', NOW() + INTERVAL '1 hour')
		`, wsA, domainA, "_scandrix."+domainA); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `
			INSERT INTO stripe_webhook_events (event_id, event_type) VALUES ($1, 'checkout.session.completed')
		`, stripeEvt)
		return err
	})
	if err != nil {
		t.Fatalf("seed rows under ExecAsSystem failed: %v", err)
	}

	var chatA, oobA, ssoA, stripeA int
	if err := client.ExecWithTenant(ctx, wsA, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM chat_workspace_bindings WHERE workspace_id = $1`, wsA).Scan(&chatA); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM effect_oracle_oob_tokens WHERE workspace_id = $1`, wsA).Scan(&oobA); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM sso_domain_verifications WHERE workspace_id = $1`, wsA).Scan(&ssoA); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `SELECT COUNT(*) FROM stripe_webhook_events`).Scan(&stripeA)
	}); err != nil {
		t.Fatalf("tenant A read: %v", err)
	}

	var chatB, oobB, ssoB int
	if err := client.ExecWithTenant(ctx, wsB, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM chat_workspace_bindings WHERE workspace_id = $1`, wsA).Scan(&chatB); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM effect_oracle_oob_tokens WHERE workspace_id = $1`, wsA).Scan(&oobB); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `SELECT COUNT(*) FROM sso_domain_verifications WHERE workspace_id = $1`, wsA).Scan(&ssoB)
	}); err != nil {
		t.Fatalf("tenant B read: %v", err)
	}

	if chatA != 1 || oobA != 1 || ssoA != 1 || stripeA != 0 || chatB != 0 || oobB != 0 || ssoB != 0 {
		t.Fatalf("unexpected RLS visibility: A=(chat:%d oob:%d sso:%d stripe:%d) B=(chat:%d oob:%d sso:%d)",
			chatA, oobA, ssoA, stripeA, chatB, oobB, ssoB)
	}

	// DB-009: Runtime tenant session must also be denied writing stripe_webhook_events directly.
	err = client.ExecWithTenant(ctx, wsA, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO stripe_webhook_events (event_id, event_type) VALUES ($1, 'spoof')`, "evt_spoof_"+wsA.String()[:8])
		return err
	})
	if err == nil {
		t.Fatal("expected tenant insert into stripe_webhook_events under FORCE RLS to fail, but succeeded")
	}
}

func TestPartitionRouting_AndVectorHNSWPlan(t *testing.T) {
	client := openHardeningRuntimeClient(t)
	ctx := context.Background()

	wsID := uuid.New()
	repoID := uuid.New()
	t.Cleanup(func() {
		_ = client.ExecAsSystem(context.Background(), func(tx pgx.Tx) error {
			_, _ = tx.Exec(context.Background(), `DELETE FROM workspaces WHERE id = $1`, wsID)
			return nil
		})
	})

	if err := client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO workspaces (id, slug, name) VALUES ($1, $2, 'Part Test')`, wsID, "w2-part-"+wsID.String()[:8]); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `
			INSERT INTO tracked_repositories (id, workspace_id, provider, external_id, namespace_path)
			VALUES ($1, $2, 'GITHUB', $3, $4)
		`, repoID, wsID, "ext-"+repoID.String()[:8], "wave2/part-"+repoID.String()[:8])
		return err
	}); err != nil {
		t.Fatalf("seed workspace & repo: %v", err)
	}

	// DB-008: Verify 2027-06 partition accepts insert under FORCE RLS and is queryable by tenant.
	futureTS := time.Date(2027, 6, 15, 12, 0, 0, 0, time.UTC)
	var insertedCount int
	err := client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			INSERT INTO analytics_pull_request_events
			  (workspace_id, repository_id, pr_number, pr_title, created_at)
			VALUES ($1, $2, 42, '2027 partition test', $3)
		`, wsID, repoID, futureTS); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `SELECT COUNT(*) FROM analytics_pr_events_2027_06 WHERE workspace_id = $1`, wsID).Scan(&insertedCount)
	})
	if err != nil {
		t.Fatalf("expected 2027-06 analytics_pull_request_events partition insert to succeed: %v", err)
	}
	if insertedCount != 1 {
		t.Fatalf("expected 1 row routed to analytics_pr_events_2027_06, got %d", insertedCount)
	}

	// DB-002: Verify security_memory.embedding is nullable, has 0 zero-norm vectors,
	// and SearchCodeChunksHybridRRF top_vec CTE uses idx_code_chunks_embedding_hnsw.
	var isNullable string
	var zeroVecCount int
	err = client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `
			SELECT is_nullable
			FROM information_schema.columns
			WHERE table_schema = 'public' AND table_name = 'security_memory' AND column_name = 'embedding'
		`).Scan(&isNullable); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `
			SELECT COUNT(*) FROM security_memory WHERE embedding = array_fill(0.0::real, ARRAY[1536])::halfvec
		`).Scan(&zeroVecCount)
	})
	if err != nil {
		t.Fatalf("DB-002 verification query failed: %v", err)
	}
	if isNullable != "YES" {
		t.Fatalf("expected security_memory.embedding nullable=YES, got %q", isNullable)
	}
	if zeroVecCount != 0 {
		t.Fatalf("expected zero zero-norm vectors in security_memory, got %d", zeroVecCount)
	}

	// Verify SearchCodeChunksHybridRRF top_vec CTE selects idx_code_chunks_embedding_hnsw at realistic cardinality (2000 rows, rolled back).
	ownerDSN := os.Getenv("SCANDRIX_TEST_DATABASE_URL")
	if ownerDSN == "" {
		ownerDSN = os.Getenv("SCANDRIX_E2E_RUNTIME_DSN")
	}
	if err := ValidateSafeTestDSN(ownerDSN); err != nil {
		t.Fatalf("unsafe owner DSN: %v", err)
	}
	ownerClient, err := NewClient(ctx, ownerDSN)
	if err != nil {
		t.Fatalf("connect owner DSN: %v", err)
	}
	defer ownerClient.Close()

	var planLines []string
	sentinelRollback := errors.New("intentional explain rollback")
	err = ownerClient.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			INSERT INTO code_chunks (workspace_id, repo_id, file_path, chunk_index, commit_sha, code_content, embedding)
			SELECT $1, 'org/repo', 'f.go', g, 'deadbeef', 'func x(){}',
			       (array_fill(0.01::real, ARRAY[1536]))::halfvec(1536)
			FROM generate_series(1, 2000) g
		`, wsID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `ANALYZE code_chunks`); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `SET LOCAL enable_seqscan = off`); err != nil {
			return err
		}
		EnableHNSWIterativeScanTx(ctx, ownerClient.Pool, tx)
		vec := make([]float32, 1536)
		vec[0] = 1.0
		vecStr := formatVector(vec)
		rows, err := tx.Query(ctx, `
			EXPLAIN
			WITH top_vec AS (
				SELECT id
				FROM code_chunks
				WHERE workspace_id = $1 AND repo_id = 'org/repo' AND embedding IS NOT NULL
				ORDER BY embedding <=> $2::halfvec(1536) ASC
				LIMIT 30
			)
			SELECT id FROM top_vec
		`, wsID, vecStr)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var line string
			if err := rows.Scan(&line); err != nil {
				return err
			}
			planLines = append(planLines, line)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		return sentinelRollback
	})
	if !errors.Is(err, sentinelRollback) {
		t.Fatalf("expected rolled-back HNSW EXPLAIN check, got err=%v", err)
	}
	plan := strings.Join(planLines, "\n")
	if !strings.Contains(plan, "idx_code_chunks_embedding_hnsw") {
		t.Fatalf("expected SearchCodeChunksHybridRRF top_vec EXPLAIN to use idx_code_chunks_embedding_hnsw, got:\n%s", plan)
	}
}

func TestInboxLeaseReclaimAndDurableDeadLetter(t *testing.T) {
	client := openHardeningRuntimeClient(t)
	repo := NewRepository(client)
	ctx := context.Background()

	msgID := uuid.New().String()
	taskUUID := uuid.MustParse(msgID)
	wsID := uuid.New()
	groupID := "review-consumer-test"

	t.Cleanup(func() {
		_ = client.ExecAsSystem(context.Background(), func(tx pgx.Tx) error {
			_, _ = tx.Exec(context.Background(), `DELETE FROM inbox_records WHERE message_id = $1`, msgID)
			_, _ = tx.Exec(context.Background(), `DELETE FROM consumer_dead_letters WHERE task_id = $1`, taskUUID)
			_, _ = tx.Exec(context.Background(), `DELETE FROM workspaces WHERE id = $1`, wsID)
			return nil
		})
	})

	if err := client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO workspaces (id, slug, name) VALUES ($1, $2, 'DLQ Test')`, wsID, "w2-dlq-"+wsID.String()[:8])
		return err
	}); err != nil {
		t.Fatalf("seed workspace for DLQ FK: %v", err)
	}

	// 1. Race 4 concurrent claims on the same message_id + consumer_group_id: strictly 1 must win.
	var wg sync.WaitGroup
	won := make([]bool, 4)
	errs := make([]error, 4)
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			won[idx], errs[idx] = repo.ClaimInboxMessageWithLease(ctx, msgID, groupID, 5*time.Minute)
		}(i)
	}
	wg.Wait()

	var winCount int
	for i := range won {
		if errs[i] != nil {
			t.Fatalf("concurrent ClaimInboxMessageWithLease err: %v", errs[i])
		}
		if won[i] {
			winCount++
		}
	}
	if winCount != 1 {
		t.Fatalf("expected strictly 1 winner among concurrent claims, got %d", winCount)
	}

	// 2. Backdate lease_expires_at to simulate crashed worker, then verify reclaim succeeds & increments attempt_count.
	if err := client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE inbox_records SET lease_expires_at = NOW() - INTERVAL '10 seconds' WHERE message_id = $1 AND consumer_id = $2`, msgID, groupID)
		return err
	}); err != nil {
		t.Fatalf("expire lease: %v", err)
	}

	reclaimed, err := repo.ClaimInboxMessageWithLease(ctx, msgID, groupID, 5*time.Minute)
	if err != nil || !reclaimed {
		t.Fatalf("expected expired PROCESSING lease to reclaim cleanly, got reclaimed=%v err=%v", reclaimed, err)
	}
	if attempts := repo.GetInboxAttemptCount(ctx, msgID, groupID); attempts != 1 {
		t.Fatalf("expected reclaimed attempt_count=1, got %d", attempts)
	}

	// 3. Record durable dead-letter under FORCE RLS and read back as tenant.
	if err := repo.RecordConsumerDeadLetter(ctx, taskUUID, wsID, groupID, "review_tasks", "GITHUB", "acme/app", 9, 5, "max retries", []byte(`{"task":"test"}`)); err != nil {
		t.Fatalf("RecordConsumerDeadLetter failed: %v", err)
	}
	var dlqCount int
	if err := client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT COUNT(*) FROM consumer_dead_letters WHERE task_id = $1`, taskUUID).Scan(&dlqCount)
	}); err != nil {
		t.Fatalf("read consumer_dead_letters as tenant: %v", err)
	}
	if dlqCount != 1 {
		t.Fatalf("expected 1 durable DLQ row visible to tenant, got %d", dlqCount)
	}
}
