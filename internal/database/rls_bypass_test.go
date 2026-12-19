package database

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// RLS_TABLES is the set of tables protected by row level security. Keep in sync
// with migrations; the audit below reads it from the live database when one is
// reachable and falls back to this list otherwise.
var RLS_TABLES = map[string]bool{
	"account_profiles": true, "analytics_pull_request_events": true, "audit_logs": true, "auth": true,
	"automation_execution_logs": true,
	"drixy_embedding_vectors":   true, "global_parameters": true,
	"billing_transactions": true, "business_logic_previews": true, "business_logic_runs": true, "cli_devices": true,
	"code_ast_edges": true, "code_ast_nodes": true, "code_chunks": true, "code_findings": true, "code_symbols": true,
	"custom_agent_runs": true, "custom_agent_try_runs": true,
	"drixy_rule_likes": true, "drixy_rules": true,
	"email_verification_tokens":            true,
	"in_app_notifications":                 true,
	"instruction_file_sources":             true,
	"pr_review_preferences":                true,
	"conversation_learnings":               true,
	"webhook_idempotency_keys":             true,
	"review_gate_evaluations":              true,
	"review_artifacts":                     true,
	"pull_request_review_heads":            true,
	"pr_release_notes":                     true,
	"workspace_kms_bindings":               true,
	"fix_commits":                          true,
	"materialized_dora_daily_rollups":      true,
	"workspace_notification_routing_rules": true,
	"revoked_access_tokens":                true,
	"cli_review_runs":                      true, "cli_session_captures": true, "cli_session_events": true,
	"consumer_dead_letters": true,
	"email_dead_letters":    true,
	"finding_feedback":      true, "finding_tickets": true, "inbox_records": true, "integration_connections": true,
	"interaction_executions": true, "onboarding_surveys": true,
	"license_seat_assignments": true,
	"notification_channels":    true,
	"org_credit_ledger":        true, "organization_billing_seats": true, "organization_configs": true, "organization_licenses": true,
	"organization_parameters": true, "outbox_events": true, "parameters": true,
	"pentest_audit_reports": true, "plan_configurations": true, "platform_pull_requests": true, "pm_auto_ticket_configs": true, "privacy_grievances": true,
	"pull_request_reviews": true, "razorpay_webhook_events": true, "review_attestations": true, "review_rules": true, "review_stage_checkpoints": true, "review_stream_events": true,
	"ide_oauth_codes": true, "ide_reviews": true, "ide_findings": true, "ide_finding_feedback": true,
	"sandbox_leases": true, "scandrix_agent_sessions": true, "scim_group_members": true, "scim_groups": true,
	"security_scan_schedules": true, "security_scans": true, "repository_security_ledgers": true,
	// AUDIT_REMEDIATION.md F-37: bound on the browser-approval leg, then
	// covered by migration 042_cli_auth_sessions_rls.sql.
	"cli_auth_sessions": true,
	"security_memory":   true, "sso_configs": true, "sso_domain_verifications": true, "team_cli_key": true,
	"team_invitations": true, "team_members": true, "teams": true, "token_usage_records": true,
	"user_repository_assignments": true,
	"tracked_issues":              true, "tracked_repositories": true, "users": true,
	"warehouse_domain_events": true, "workflow_automations": true,
	"user_avatars": true, "user_referrals": true,
	"workspace_parameters": true, "workspace_spend_limits": true, "workspace_trial_review_consumptions": true, "workspace_trials": true, "workspaces": true,
	"billing_coupons": true, "billing_coupon_redemptions": true, "billing_credit_auto_topup": true, "billing_credit_checkout_orders": true, "billing_subscriptions": true,
	"notification_deliveries": true, "notification_routing_rules": true, "user_notifications": true,
	"warehouse_configs": true, "warehouse_ingestion_runs": true,
	"email_change_tokens": true, "public_consent_records": true, "trial_extension_requests": true, "trial_payment_fingerprints": true, "trial_scm_identities": true,
	"coding_environments": true, "credit_ledger_entries": true, "cross_repo_guidelines": true, "formal_verification_runs": true,
	"knowledge_repo_chunks": true, "knowledge_repositories": true, "pr_approval_state": true, "pr_check_overrides": true,
	"pr_risk_assessments": true, "pr_slop_assessments": true, "review_run_config_snapshots": true, "tracked_findings": true,
	"walkthrough_documents": true, "workspace_config_policies": true, "workspace_credit_balances": true,
	"attack_surface_edges": true, "attack_surface_nodes": true, "dependency_advisories": true,
	"effect_oracle_verifications": true, "effect_oracle_oob_tokens": true, "pr_blast_radius_graphs": true, "pr_security_arch_reviews": true,
	"sbom_snapshots": true, "security_learnings": true,
	// Wave 4: Explain, Plan & Issue Intelligence
	"user_scm_oauth_tokens": true,
	"explain_snapshots":     true, "explain_layers": true, "explain_range_summaries": true,
	"explain_chat_threads": true, "explain_chat_messages": true, "explain_draft_reviews": true,
	"explain_viewed_files": true, "explain_user_preferences": true,
	"issue_tracker_connections": true, "indexed_issues": true, "issue_enrichments": true,
	"pr_linked_issue_assessments": true,
	"auto_planning_rulesets":      true, "coding_plans": true, "coding_plan_versions": true,
	"coding_plan_messages": true, "coding_plan_handoffs": true,
	// Wave 6: CodeRabbit Triage & CodeRabbit Verify
	"triage_prs": true, "triage_user_close_ignores": true, "triage_saved_views": true,
	"triage_user_capacity": true, "triage_priority_guidance": true,
	"triage_automation_rules": true, "triage_rule_executions": true,
	"triage_slack_subscriptions": true, "triage_close_fp_reports": true,
	"user_slack_links":    true,
	"verify_repo_configs": true, "verify_user_journeys": true, "verify_schedules": true,
	"verify_runs": true, "verify_scenarios": true, "verify_scenario_executions": true,
	"verify_findings": true,
	// ChatOps & Skills
	"chat_conversation_refs": true, "chat_command_audit": true,
	"chat_channel_approvals": true, "chat_skill_artifacts": true, "chat_workspace_bindings": true,
	// Enterprise Platform, MCP OAuth, Reports & Tunnel
	"api_idempotency_keys": true, "mcp_oauth_clients": true, "mcp_oauth_codes": true,
	"outbound_webhook_subscriptions": true, "outbound_webhook_deliveries": true,
	"scheduled_reports": true, "report_runs": true, "tunnel_agents": true,
	"stripe_webhook_events": true,
	// Live Neon partitioned & core tables with RLS enabled
	"organizations": true, "schema_migrations": true,
	"analytics_pr_events_default": true,
	"analytics_pr_events_2026_01": true, "analytics_pr_events_2026_02": true,
	"analytics_pr_events_2026_03": true, "analytics_pr_events_2026_04": true,
	"analytics_pr_events_2026_05": true, "analytics_pr_events_2026_06": true,
	"analytics_pr_events_2026_07": true, "analytics_pr_events_2026_08": true,
	"analytics_pr_events_2026_09": true, "analytics_pr_events_2026_10": true,
	"analytics_pr_events_2026_11": true, "analytics_pr_events_2026_12": true,
	"analytics_pr_events_2027_01": true, "analytics_pr_events_2027_02": true,
	"analytics_pr_events_2027_03": true, "analytics_pr_events_2027_04": true,
	"analytics_pr_events_2027_05": true, "analytics_pr_events_2027_06": true,
	"analytics_pr_events_2027_07": true, "analytics_pr_events_2027_08": true,
	"analytics_pr_events_2027_09": true, "analytics_pr_events_2027_10": true,
	"analytics_pr_events_2027_11": true, "analytics_pr_events_2027_12": true,
	"analytics_pr_events_2028_01": true, "analytics_pr_events_2028_02": true,
	"analytics_pr_events_2028_03": true, "analytics_pr_events_2028_04": true,
	"analytics_pr_events_2028_05": true, "analytics_pr_events_2028_06": true,
	"analytics_pr_events_2028_07": true, "analytics_pr_events_2028_08": true,
	"analytics_pr_events_2028_09": true, "analytics_pr_events_2028_10": true,
	"analytics_pr_events_2028_11": true, "analytics_pr_events_2028_12": true,
}

var (
	poolCallRe = regexp.MustCompile(`r\.pool\.(?:Query|QueryRow|Exec|SendBatch)\(`)
	tableRe    = regexp.MustCompile(`(?i)(?:FROM|INTO|UPDATE)\s+([a-z_][a-z0-9_]*)`)
)

// knownBypass is the audited inventory of repositories that reach an
// RLS-protected table through a bare pgxpool without setting a tenant or
// system-worker context.
//
// These are a real security gap, not a style choice: under the
// scandrix_runtime role such a query silently matches zero rows for reads and
// is rejected for writes. They are listed here so the gap is measurable and
// cannot silently grow. Each entry was found by running the stack under
// scandrix_runtime and reading the errors, not by inspection.
//
// See docs/LEAST_PRIVILEGE_ROLLOUT.md section R3.
// knownBypass is permanently empty: every repository touching an RLS-protected
// table must execute through Client.ExecWithTenant / ExecWithUser / ExecAsSystem.
var knownBypass = map[string]int{}

// TestNoNewRLSBypass is the guard for the RLS rollout.
//
// Two things are enforced:
//
//  1. The set of repositories that bypass RLS has not GROWN. A new bare-pool
//     query against an RLS table fails this test, which is the point: the
//     conversion is opt-in and the failure mode is silent, so it needs a ratchet.
//  2. internal/database, the layer the worker and API composition roots use
//     directly, is completely clean. That layer is fully converted; this
//     prevents a regression there.
//
// This test does not claim the known bypasses are acceptable. It only makes
// them visible and bounded.
func TestNoNewRLSBypass(t *testing.T) {
	root := repoRoot(t)

	found := map[string]int{}
	for _, path := range goFiles(t, root) {
		rel := strings.TrimPrefix(path, root+string(os.PathSeparator))
		rel = strings.TrimPrefix(rel, "internal/")
		rel = strings.TrimPrefix(rel, "cmd/")

		src, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		text := string(src)
		if !poolCallRe.MatchString(text) {
			continue
		}

		hitsRls := false
		for _, m := range tableRe.FindAllStringSubmatch(text, -1) {
			if RLS_TABLES[strings.ToLower(m[1])] {
				hitsRls = true
				break
			}
		}
		if hitsRls {
			found[rel] = len(poolCallRe.FindAllString(text, -1))
		}
	}

	// Rule 2: internal/database must be entirely clean.
	for rel, n := range found {
		if strings.HasPrefix(rel, "database/") {
			t.Errorf("internal/database must have zero bare-pool calls against an RLS table, "+
				"found %d in %s. Use Client.ExecWithTenant or Client.ExecAsSystem.", n, rel)
		}
	}

	// Rule 1: knownBypass must remain permanently empty and zero bypasses may exist.
	if len(knownBypass) != 0 {
		t.Fatalf("knownBypass must remain empty, got %d entries: %v", len(knownBypass), knownBypass)
	}
	var added []string
	for rel := range found {
		if _, known := knownBypass[rel]; !known {
			added = append(added, fmt.Sprintf("  %s (%d calls)", rel, found[rel]))
		}
	}
	if len(added) > 0 {
		sort.Strings(added)
		t.Errorf("new RLS bypass introduced in %d file(s):\n%s\n"+
			"Use Client.ExecWithTenant (caller has a workspace) or "+
			"Client.ExecAsSystem (identity lookup before a tenant exists). "+
			"Under scandrix_runtime a bare pool call silently matches zero rows.",
			len(added), strings.Join(added, "\n"))
	}

	// Removals are good news; report them so the inventory can be tightened.
	var removed []string
	for rel := range knownBypass {
		if _, still := found[rel]; !still {
			removed = append(removed, rel)
		}
	}
	if len(removed) > 0 {
		sort.Strings(removed)
		t.Logf("R3 progress: %d known bypass(es) no longer present, drop them from knownBypass:\n  %s",
			len(removed), strings.Join(removed, "\n  "))
	}
}

// TestRLSTableInventoryIsCurrent keeps RLS_TABLES honest. When a live database
// is reachable, the list in this file is compared against reality.
func TestRLSTableInventoryIsCurrent(t *testing.T) {
	dsn := os.Getenv("SCANDRIX_E2E_RUNTIME_DSN")
	if dsn == "" {
		t.Skip("set SCANDRIX_E2E_RUNTIME_DSN to verify the RLS table inventory against a live database")
	}

	client, err := NewClient(context.Background(), dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer client.Close()

	rows, err := client.Pool.Query(context.Background(), `
		SELECT c.relname
		FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace AND n.nspname = 'public'
		WHERE c.relrowsecurity AND c.relkind IN ('r', 'p')
		ORDER BY c.relname`)
	if err != nil {
		t.Fatalf("list RLS tables: %v", err)
	}
	defer rows.Close()

	var live []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatalf("scan: %v", err)
		}
		live = append(live, name)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows: %v", err)
	}

	var missing, stale []string
	inFile := map[string]bool{}
	for name := range RLS_TABLES {
		inFile[name] = true
	}
	for _, name := range live {
		if !inFile[name] {
			missing = append(missing, name)
		}
	}
	liveSet := map[string]bool{}
	for _, n := range live {
		liveSet[n] = true
	}
	for name := range RLS_TABLES {
		if !liveSet[name] {
			stale = append(stale, name)
		}
	}
	sort.Strings(missing)
	sort.Strings(stale)

	if len(missing) > 0 {
		t.Errorf("RLS_TABLES is missing %d table(s) present in the database: %v", len(missing), missing)
	}
	if len(stale) > 0 {
		t.Logf("RLS_TABLES lists %d table(s) with no RLS in the database: %v", len(stale), stale)
	}
	t.Logf("RLS-protected tables in the live database: %d", len(live))
}

func repoRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	for i := 0; i < 6; i++ {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		dir = filepath.Dir(dir)
	}
	t.Fatal("could not locate go.mod")
	return ""
}

func goFiles(t *testing.T, root string) []string {
	t.Helper()
	var out []string
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return nil
		}
		if info.IsDir() {
			base := info.Name()
			if base == ".git" || base == "vendor" || base == "node_modules" {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasSuffix(path, ".go") && !strings.HasSuffix(path, "_test.go") {
			out = append(out, path)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk: %v", err)
	}
	return out
}
