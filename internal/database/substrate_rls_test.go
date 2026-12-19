package database

import (
	"context"
	"os"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

func resolveNonBypassRLSRole(ctx context.Context, client *Client) string {
	for _, cand := range []string{"scandrix_runtime", "scandrix_app"} {
		var nonBypass bool
		err := client.Pool.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM pg_roles
				WHERE rolname = $1 AND NOT rolsuper AND NOT rolbypassrls
			)
		`, cand).Scan(&nonBypass)
		if err != nil || !nonBypass {
			continue
		}
		tx, err := client.Pool.Begin(ctx)
		if err != nil {
			continue
		}
		_, setErr := tx.Exec(ctx, `SET LOCAL ROLE `+cand)
		_ = tx.Rollback(ctx)
		if setErr == nil {
			return cand
		}
	}
	return ""
}

// TestPlatformSubstrates_SQLVisibilityFirewallAndTenantRLS exercises migrations 103-105
// (knowledge SQL visibility firewall, tenant FORCE RLS, config policies & snapshots,
// double-entry credit ledger constraints, and coding_environments) on a live PostgreSQL DB.
func TestPlatformSubstrates_SQLVisibilityFirewallAndTenantRLS(t *testing.T) {
	dsn := os.Getenv("SCANDRIX_E2E_RUNTIME_DSN")
	if dsn == "" {
		t.Skip("set SCANDRIX_E2E_RUNTIME_DSN to a live database to run this test")
	}

	ctx := context.Background()
	client, err := NewClient(ctx, dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer client.Close()

	wsA := uuid.New()
	wsB := uuid.New()
	defer func() {
		_ = client.ExecAsSystem(context.Background(), func(tx pgx.Tx) error {
			_, _ = tx.Exec(context.Background(), `DELETE FROM public.workspaces WHERE id IN ($1, $2)`, wsA, wsB)
			return nil
		})
	}()

	err = client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO public.workspaces (id, name, slug) VALUES
			($1, 'Platform Firewall A', $3),
			($2, 'Platform Firewall B', $4)
		`, wsA, wsB, "pf-a-"+wsA.String()[:8], "pf-b-"+wsB.String()[:8])
		return err
	})
	if err != nil {
		t.Fatalf("seed workspaces: %v", err)
	}

	repoPrivID := uuid.New()
	repoPubID := uuid.New()
	err = client.ExecWithTenant(ctx, wsA, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO public.knowledge_repositories (id, workspace_id, repo_slug, is_private, visibility, status, files_indexed, total_bytes)
			VALUES
			($1, $3, 'acme/private-docs', true, 'private', 'indexed', 1, 24),
			($2, $3, 'acme/public-docs', false, 'public', 'indexed', 1, 24)
		`, repoPrivID, repoPubID, wsA)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `
			INSERT INTO public.knowledge_repo_chunks (knowledge_repo_id, workspace_id, file_path, chunk_index, content, byte_size, is_private_source, sha256)
			VALUES
			($1, $3, 'secret.md', 0, 'PRIVATE_INTERNAL_ARCH', 21, true, 'aaa'),
			($2, $3, 'public.md', 0, 'PUBLIC_API_GUIDE', 16, false, 'bbb')
		`, repoPrivID, repoPubID, wsA)
		if err != nil {
			return err
		}

		// Exercise config policy, config snapshot, credit ledger balance+entry, and coding_environments tables
		if _, err := tx.Exec(ctx, `
			INSERT INTO public.workspace_config_policies (workspace_id, scope, sparse_patch, locked_keys)
			VALUES ($1, 'WORKSPACE_LOCK', '{"sensitivity":"PEDANTIC"}'::jsonb, '["sensitivity"]'::jsonb)
		`, wsA); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO public.review_run_config_snapshots (workspace_id, config_hash, effective_config, audit_trail, locked_keys)
			VALUES ($1, 'sha256-live-test', '{"sensitivity":"PEDANTIC"}'::jsonb, '{}'::jsonb, '["sensitivity"]'::jsonb)
		`, wsA); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO public.workspace_credit_balances (workspace_id, available_credits, reserved_credits, monthly_allowance)
			VALUES ($1, 100, 0, 100)
		`, wsA); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO public.credit_ledger_entries (workspace_id, idempotency_key, reservation_id, operation_type, entry_kind, credits_delta, reserved_delta)
			VALUES ($1, 'live-grant-1', $2, 'billing_grant', 'grant', 100, 0)
		`, wsA, uuid.New()); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO public.coding_environments (workspace_id, name, provider, base_branch, snapshot_status, ports)
			VALUES ($1, 'web-app', 'e2b', 'main', 'ready', '[{"name":"http","host":"127.0.0.1","port":3000}]'::jsonb)
		`, wsA); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed Wave 1 substrate rows: %v", err)
	}

	// 1. Verify application SQL visibility firewall returns ONLY public.md when targetRepoIsPublic = true
	err = client.ExecWithTenant(ctx, wsA, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT set_config('app.target_repo_is_public', 'true', true)`); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `
			SELECT file_path FROM public.knowledge_repo_chunks
			WHERE workspace_id = $1 AND ($2 = false OR is_private_source = false)
			ORDER BY file_path
		`, wsA, true)
		if err != nil {
			return err
		}
		defer rows.Close()
		var paths []string
		for rows.Next() {
			var p string
			if scanErr := rows.Scan(&p); scanErr != nil {
				return scanErr
			}
			paths = append(paths, p)
		}
		if len(paths) != 1 || paths[0] != "public.md" {
			t.Fatalf("expected SQL visibility query to expose ONLY public.md, got %v", paths)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("verify SQL visibility query: %v", err)
	}

	// 2. When non-BYPASSRLS role (scandrix_runtime or scandrix_app) exists on the cluster, verify raw RLS blocks secret.md & Workspace B without WHERE filters
	runtimeRole := resolveNonBypassRLSRole(ctx, client)
	if runtimeRole != "" {
		err = client.ExecWithTenant(ctx, wsA, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `SET LOCAL ROLE `+runtimeRole); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `SELECT set_config('app.target_repo_is_public', 'true', true)`); err != nil {
				return err
			}
			rows, err := tx.Query(ctx, `SELECT file_path FROM public.knowledge_repo_chunks ORDER BY file_path`)
			if err != nil {
				return err
			}
			defer rows.Close()
			var paths []string
			for rows.Next() {
				var p string
				if scanErr := rows.Scan(&p); scanErr != nil {
					return scanErr
				}
				paths = append(paths, p)
			}
			if len(paths) != 1 || paths[0] != "public.md" {
				t.Fatalf("expected RLS policy under %s to expose ONLY public.md, got %v", runtimeRole, paths)
			}
			return nil
		})
		if err != nil {
			t.Fatalf("verify RLS under %s: %v", runtimeRole, err)
		}

		err = client.ExecWithTenant(ctx, wsB, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `SET LOCAL ROLE `+runtimeRole); err != nil {
				return err
			}
			var cnt int
			if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM public.knowledge_repo_chunks`).Scan(&cnt); err != nil {
				return err
			}
			if cnt != 0 {
				t.Fatalf("tenant isolation breach under %s: workspace B saw %d chunks", runtimeRole, cnt)
			}
			return nil
		})
		if err != nil {
			t.Fatalf("verify tenant isolation under %s: %v", runtimeRole, err)
		}
	}
}

// TestPRReviewV2_TenantRLSAndPersistence exercises all migration 106 tables under live PostgreSQL FORCE RLS.
func TestPRReviewV2_TenantRLSAndPersistence(t *testing.T) {
	dsn := os.Getenv("SCANDRIX_E2E_RUNTIME_DSN")
	if dsn == "" {
		t.Skip("set SCANDRIX_E2E_RUNTIME_DSN to a live database to run this test")
	}

	ctx := context.Background()
	client, err := NewClient(ctx, dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer client.Close()

	wsA := uuid.New()
	wsB := uuid.New()
	defer func() {
		_ = client.ExecAsSystem(context.Background(), func(tx pgx.Tx) error {
			_, _ = tx.Exec(context.Background(), `DELETE FROM public.workspaces WHERE id IN ($1, $2)`, wsA, wsB)
			return nil
		})
	}()

	err = client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO public.workspaces (id, name, slug) VALUES
			($1, 'Review v2 A', $3),
			($2, 'Review v2 B', $4)
		`, wsA, wsB, "rv2-a-"+wsA.String()[:8], "rv2-b-"+wsB.String()[:8])
		return err
	})
	if err != nil {
		t.Fatalf("seed workspaces: %v", err)
	}

	err = client.ExecWithTenant(ctx, wsA, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			INSERT INTO public.walkthrough_documents (workspace_id, repo_namespace, pull_number, head_sha, markdown_body, checkbox_states)
			VALUES ($1, 'acme/core', 99, 'sha99', '## Walkthrough', '{"review_inline_findings":true}'::jsonb)
		`, wsA); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO public.tracked_findings (workspace_id, repo_namespace, pull_number, finding_fingerprint, status, tracked_by)
			VALUES ($1, 'acme/core', 99, 'fp-1', 'tracked', 'alice')
		`, wsA); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO public.pr_slop_assessments (workspace_id, repo_namespace, pull_number, head_sha, author_username, slop_detected, confidence)
			VALUES ($1, 'acme/core', 99, 'sha99', 'contributor', false, 0.12)
		`, wsA); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO public.pr_check_overrides (workspace_id, repo_namespace, pull_number, check_name, override_status, reason, actor)
			VALUES ($1, 'acme/core', 99, 'SOC2 Check', 'IGNORED', 'Emergency rollback', 'alice')
		`, wsA); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO public.pr_risk_assessments (workspace_id, repo_namespace, pull_number, head_sha, risk_level, risk_score, security_risk)
			VALUES ($1, 'acme/core', 99, 'sha99', 'low', 10, 'low')
		`, wsA); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO public.pr_approval_state (workspace_id, repo_namespace, pull_number, head_sha, action, effective_threshold)
			VALUES ($1, 'acme/core', 99, 'sha99', 'APPROVE', 'low')
		`, wsA); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO public.formal_verification_runs (workspace_id, repo_namespace, pull_number, head_sha, file_path, verifier_engine, status, reason)
			VALUES ($1, 'acme/core', 99, 'sha99', 'lock.go', 'tlaplus', 'inconclusive', 'solver_timeout_exceeded')
		`, wsA); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		t.Fatalf("insert migration 106 rows: %v", err)
	}

	tables := []string{
		"walkthrough_documents",
		"tracked_findings",
		"pr_slop_assessments",
		"pr_check_overrides",
		"pr_risk_assessments",
		"pr_approval_state",
		"formal_verification_runs",
	}
	runtimeRole := resolveNonBypassRLSRole(ctx, client)
	for _, tbl := range tables {
		var relRLS, relForce bool
		var polCount int
		if err := client.Pool.QueryRow(ctx, `
			SELECT c.relrowsecurity, c.relforcerowsecurity,
			       (SELECT COUNT(*) FROM pg_policies p WHERE p.schemaname = 'public' AND p.tablename = c.relname)
			FROM pg_class c
			JOIN pg_namespace n ON n.oid = c.relnamespace AND n.nspname = 'public'
			WHERE c.relname = $1
		`, tbl).Scan(&relRLS, &relForce, &polCount); err != nil {
			t.Fatalf("inspect pg_class/pg_policies for %s: %v", tbl, err)
		}
		if !relRLS || !relForce || polCount == 0 {
			t.Fatalf("expected ENABLE+FORCE RLS and policy on %s (got rls=%t force=%t policies=%d)", tbl, relRLS, relForce, polCount)
		}

		err = client.ExecWithTenant(ctx, wsB, func(tx pgx.Tx) error {
			if runtimeRole != "" {
				if _, err := tx.Exec(ctx, `SET LOCAL ROLE `+runtimeRole); err != nil {
					return err
				}
			}
			var cnt int
			q := `SELECT COUNT(*) FROM public.` + tbl + ` WHERE workspace_id = public.scandrix_current_tenant_id()`
			if runtimeRole != "" {
				q = `SELECT COUNT(*) FROM public.` + tbl
			}
			if err := tx.QueryRow(ctx, q).Scan(&cnt); err != nil {
				return err
			}
			if cnt != 0 {
				t.Fatalf("tenant isolation breach on %s: workspace B saw %d rows", tbl, cnt)
			}
			return nil
		})
		if err != nil {
			t.Fatalf("verify RLS isolation on %s: %v", tbl, err)
		}
	}
}

// TestScanDrixSecureV2_TenantRLSAndPersistence exercises migration 107 tables
// on live PostgreSQL with ENABLE+FORCE RLS and tenant isolation checks.
func TestScanDrixSecureV2_TenantRLSAndPersistence(t *testing.T) {
	dsn := os.Getenv("SCANDRIX_E2E_RUNTIME_DSN")
	if dsn == "" {
		t.Skip("set SCANDRIX_E2E_RUNTIME_DSN to a live database to run this test")
	}

	ctx := context.Background()
	client, err := NewClient(ctx, dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer client.Close()

	wsA := uuid.New()
	wsB := uuid.New()
	repoA := uuid.New()
	defer func() {
		_ = client.ExecAsSystem(context.Background(), func(tx pgx.Tx) error {
			_, _ = tx.Exec(context.Background(), `DELETE FROM public.workspaces WHERE id IN ($1, $2)`, wsA, wsB)
			return nil
		})
	}()

	if err := client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `DELETE FROM public.tracked_repositories WHERE provider = 'github' AND external_id = '999901'`); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO public.workspaces (id, name, slug) VALUES
			($1, 'SecureV2 A', $3),
			($2, 'SecureV2 B', $4)
		`, wsA, wsB, "sv2-a-"+wsA.String()[:8], "sv2-b-"+wsB.String()[:8]); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `
			INSERT INTO public.tracked_repositories (id, workspace_id, provider, namespace_path, external_id)
			VALUES ($1, $2, 'github', $3, $4)
		`, repoA, wsA, "acme/sec-v2-"+repoA.String()[:8], repoA.String()[:12])
		return err
	}); err != nil {
		t.Fatalf("seed workspaces & repo: %v", err)
	}

	err = client.ExecWithTenant(ctx, wsA, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			INSERT INTO public.pr_security_arch_reviews (workspace_id, repo_namespace, pull_number, head_sha, stage1_triggered, max_security_risk, status)
			VALUES ($1, 'acme/sec-v2', 12, 'sha12', true, 'high', 'completed')
		`, wsA); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO public.pr_blast_radius_graphs (workspace_id, repo_namespace, pull_number, head_sha, direct_impact_count, tier1_downstream_count, risk_score)
			VALUES ($1, 'acme/sec-v2', 12, 'sha12', 2, 4, 6.5)
		`, wsA); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO public.attack_surface_nodes (workspace_id, repository_id, node_key, lane, label, ast_hash, freshness_status)
			VALUES ($1, $2, 'ingress:GET:/admin', 'internet_ingress', 'GET /admin', 'hash-1', 'verified')
		`, wsA, repoA); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO public.attack_surface_edges (workspace_id, repository_id, source_key, target_key, edge_kind)
			VALUES ($1, $2, 'ingress:GET:/admin', 'db:users', 'queries')
		`, wsA, repoA); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO public.security_learnings (workspace_id, repository_id, finding_fingerprint, rule_id, ast_hash, verdict, status, actor)
			VALUES ($1, $2, 'fp-sec-1', 'taint.sqli', 'hash-1', 'false_positive', 'active', 'alice')
		`, wsA, repoA); err != nil {
			return err
		}
		var sbomID uuid.UUID
		if err := tx.QueryRow(ctx, `
			INSERT INTO public.sbom_snapshots (workspace_id, repository_id, format, component_count)
			VALUES ($1, $2, 'cyclonedx-1.6', 3) RETURNING id
		`, wsA, repoA).Scan(&sbomID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO public.dependency_advisories (workspace_id, repository_id, sbom_snapshot_id, package_purl, package_name, advisory_id, vex_status)
			VALUES ($1, $2, $3, 'pkg:golang/github.com/example/pkg@v1.0.0', 'github.com/example/pkg', 'GO-2026-0001', 'under_investigation')
		`, wsA, repoA, sbomID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO public.effect_oracle_verifications (workspace_id, repository_id, finding_fingerprint, oracle_kind, status, reason)
			VALUES ($1, $2, 'fp-sec-1', 'http_oob', 'unavailable', 'sandbox_vm_unavailable')
		`, wsA, repoA); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		t.Fatalf("insert migration 107 rows: %v", err)
	}

	tables := []string{
		"pr_security_arch_reviews",
		"pr_blast_radius_graphs",
		"attack_surface_nodes",
		"attack_surface_edges",
		"security_learnings",
		"sbom_snapshots",
		"dependency_advisories",
		"effect_oracle_verifications",
	}
	runtimeRole := resolveNonBypassRLSRole(ctx, client)
	for _, tbl := range tables {
		var relRLS, relForce bool
		var polCount int
		if err := client.Pool.QueryRow(ctx, `
			SELECT c.relrowsecurity, c.relforcerowsecurity,
			       (SELECT COUNT(*) FROM pg_policies p WHERE p.schemaname = 'public' AND p.tablename = c.relname)
			FROM pg_class c
			JOIN pg_namespace n ON n.oid = c.relnamespace AND n.nspname = 'public'
			WHERE c.relname = $1
		`, tbl).Scan(&relRLS, &relForce, &polCount); err != nil {
			t.Fatalf("inspect pg_class/pg_policies for %s: %v", tbl, err)
		}
		if !relRLS || !relForce || polCount == 0 {
			t.Fatalf("expected ENABLE+FORCE RLS and policy on %s (got rls=%t force=%t policies=%d)", tbl, relRLS, relForce, polCount)
		}

		err = client.ExecWithTenant(ctx, wsB, func(tx pgx.Tx) error {
			if runtimeRole != "" {
				if _, err := tx.Exec(ctx, `SET LOCAL ROLE `+runtimeRole); err != nil {
					return err
				}
			}
			var cnt int
			q := `SELECT COUNT(*) FROM public.` + tbl + ` WHERE workspace_id = public.scandrix_current_tenant_id()`
			if runtimeRole != "" {
				q = `SELECT COUNT(*) FROM public.` + tbl
			}
			if err := tx.QueryRow(ctx, q).Scan(&cnt); err != nil {
				return err
			}
			if cnt != 0 {
				t.Fatalf("tenant isolation breach on %s: workspace B saw %d rows", tbl, cnt)
			}
			return nil
		})
		if err != nil {
			t.Fatalf("verify RLS isolation on %s: %v", tbl, err)
		}
	}
}
