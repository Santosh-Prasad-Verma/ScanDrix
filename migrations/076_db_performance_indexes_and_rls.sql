-- migrations/076_db_performance_indexes_and_rls.sql
-- Non-destructive performance & RLS hardening migration:
-- 1. Sets fixed empty search_path on RLS helper functions & restricts SECURITY DEFINER event trigger helper
-- 2. Adds hot-path partial/composite indexes (fixes outbox_events, pull_request_reviews, finding_feedback,
--    workspaces, account_profiles) + covering indexes for all unindexed foreign keys
-- 3. Wraps all RLS current_setting()/helper expressions in InitPlan (SELECT ...) subselects and restores
--    app.is_system_worker access for background worker queries
-- 4. Adds missing RLS policies on analytics partitions, organizations, and schema_migrations
-- 5. Records migration in public.schema_migrations & refreshes planner statistics via ANALYZE

-- 1. Harden helper functions with explicit empty search_path (lint 0011)
CREATE OR REPLACE FUNCTION public.scandrix_current_tenant_id()
RETURNS uuid
LANGUAGE sql
STABLE
PARALLEL SAFE
SET search_path = ''
AS $$
    SELECT NULLIF(COALESCE(
        pg_catalog.current_setting('scandrix.current_tenant', true),
        pg_catalog.current_setting('app.current_tenant_id', true),
        pg_catalog.current_setting('app.current_workspace_id', true)
    ), '')::uuid;
$$;

CREATE OR REPLACE FUNCTION public.scandrix_current_user_id()
RETURNS uuid
LANGUAGE sql
STABLE
PARALLEL SAFE
SET search_path = ''
AS $$
    SELECT NULLIF(COALESCE(
        pg_catalog.current_setting('scandrix.current_user', true),
        pg_catalog.current_setting('app.current_user_id', true)
    ), '')::uuid;
$$;

-- Restrict SECURITY DEFINER event trigger helper from PostgREST roles (lints 0028/0029)
DO $mig076$
BEGIN
    IF EXISTS (
        SELECT 1 FROM pg_proc p
        JOIN pg_namespace n ON n.oid = p.pronamespace
        WHERE n.nspname = 'public' AND p.proname = 'rls_auto_enable'
    ) THEN
        REVOKE ALL ON FUNCTION public.rls_auto_enable() FROM PUBLIC;
        IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'anon') THEN
            REVOKE ALL ON FUNCTION public.rls_auto_enable() FROM anon;
        END IF;
        IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'authenticated') THEN
            REVOKE ALL ON FUNCTION public.rls_auto_enable() FROM authenticated;
        END IF;
    END IF;
END $mig076$;

-- 2. Add hot-path query optimization indexes & covering indexes for unindexed foreign keys (lint 0001)
DO $mig076$
DECLARE
    idx_spec TEXT[];
    idx_list TEXT[][] := ARRAY[
        ARRAY['outbox_events', 'idx_outbox_events_active_created', '(created_at ASC, status, visibility_timeout) WHERE (status)::text IN (''PENDING'', ''PROCESSING'')'],
        ARRAY['outbox_events', 'idx_outbox_events_workspace_created', '(workspace_id, created_at DESC)'],
        ARRAY['pull_request_reviews', 'idx_pr_reviews_repo_created', '(repository_id, created_at DESC)'],
        ARRAY['pull_request_reviews', 'idx_pr_reviews_state_created', '(state, created_at DESC)'],
        ARRAY['pull_request_reviews', 'idx_pr_reviews_ws_state_created', '(workspace_id, state, created_at DESC)'],
        ARRAY['finding_feedback', 'idx_finding_feedback_ws_created', '(workspace_id, created_at DESC)'],
        ARRAY['workspaces', 'idx_workspaces_status_created', '(status, created_at ASC)'],
        ARRAY['account_profiles', 'idx_account_profiles_ws_role', '(workspace_id, role)'],
        ARRAY['business_logic_previews', 'idx_business_logic_previews_repo', '(repository_id)'],
        ARRAY['business_logic_runs', 'idx_business_logic_runs_repo', '(repository_id)'],
        ARRAY['business_logic_runs', 'idx_business_logic_runs_team', '(team_id)'],
        ARRAY['code_ast_edges', 'idx_code_ast_edges_from_node', '(from_node_id)'],
        ARRAY['code_ast_edges', 'idx_code_ast_edges_to_node', '(to_node_id)'],
        ARRAY['custom_agent_runs', 'idx_custom_agent_runs_repo', '(repository_id)'],
        ARRAY['custom_agent_try_runs', 'idx_custom_agent_try_runs_repo', '(repository_id)'],
        ARRAY['in_app_notifications', 'idx_in_app_notifications_user_created', '(user_id, created_at DESC)'],
        ARRAY['materialized_dora_daily_rollups', 'idx_dora_daily_rollups_repo', '(repository_id)'],
        ARRAY['onboarding_surveys', 'idx_onboarding_surveys_user', '(user_id)'],
        ARRAY['parameters', 'idx_parameters_team', '(team_id)'],
        ARRAY['pm_auto_ticket_configs', 'idx_pm_auto_ticket_configs_repo', '(repository_id)'],
        ARRAY['review_rules', 'idx_review_rules_repo', '(repository_id)'],
        ARRAY['security_scan_schedules', 'idx_security_scan_schedules_last_scan', '(last_scan_id)'],
        ARRAY['security_scan_schedules', 'idx_security_scan_schedules_repo', '(repository_id)'],
        ARRAY['security_scan_schedules', 'idx_security_scan_schedules_team', '(team_id)'],
        ARRAY['security_scans', 'idx_security_scans_repo', '(repository_id)'],
        ARRAY['security_scans', 'idx_security_scans_team', '(team_id)'],
        ARRAY['team_cli_key', 'idx_team_cli_key_team', '(team_id)'],
        ARRAY['team_invitations', 'idx_team_invitations_member', '(team_member_id)'],
        ARRAY['token_usage_records', 'idx_token_usage_review', '(review_id)'],
        ARRAY['tracked_issues', 'idx_tracked_issues_origin_review', '(origin_review_id)'],
        ARRAY['tracked_issues', 'idx_tracked_issues_security_scan', '(security_scan_id)'],
        ARRAY['user_referrals', 'idx_user_referrals_workspace', '(workspace_id)']
    ];
BEGIN
    FOREACH idx_spec SLICE 1 IN ARRAY idx_list
    LOOP
        IF to_regclass('public.' || idx_spec[1]) IS NOT NULL THEN
            EXECUTE format('CREATE INDEX IF NOT EXISTS %I ON public.%I %s', idx_spec[2], idx_spec[1], idx_spec[3]);
        END IF;
    END LOOP;
END $mig076$;

-- 3. Rewrite RLS policies with per-statement InitPlan subselects (lint 0003) & system worker access
DO $mig076$
DECLARE
    pair TEXT[];
    sys_ws_pols TEXT[][] := ARRAY[
        ARRAY['account_profiles', 'tenant_isolation_profiles'],
        ARRAY['analytics_pull_request_events', 'tenant_isolation_analytics_pr_events'],
        ARRAY['audit_logs', 'tenant_isolation_audit_logs'],
        ARRAY['billing_coupon_redemptions', 'tenant_isolation_billing_coupon_redemptions'],
        ARRAY['billing_credit_auto_topup', 'tenant_isolation_billing_credit_auto_topup'],
        ARRAY['billing_credit_checkout_orders', 'tenant_isolation_billing_credit_checkout_orders'],
        ARRAY['billing_transactions', 'tenant_isolation_billing_tx'],
        ARRAY['business_logic_previews', 'tenant_isolation_business_logic_previews'],
        ARRAY['business_logic_runs', 'tenant_isolation_business_logic_runs'],
        ARRAY['cli_devices', 'tenant_isolation_cli_devices'],
        ARRAY['cli_review_runs', 'cli_review_runs_tenant_isolation'],
        ARRAY['cli_session_captures', 'cli_session_captures_tenant_isolation'],
        ARRAY['cli_session_events', 'cli_session_events_tenant_isolation'],
        ARRAY['code_chunks', 'code_chunks_tenant_isolation'],
        ARRAY['code_findings', 'tenant_isolation_findings'],
        ARRAY['code_symbols', 'code_symbols_tenant_isolation_policy'],
        ARRAY['custom_agent_runs', 'tenant_isolation_custom_agent_runs'],
        ARRAY['custom_agent_try_runs', 'tenant_isolation_custom_agent_try_runs'],
        ARRAY['finding_tickets', 'tenant_isolation_finding_tickets'],
        ARRAY['in_app_notifications', 'tenant_isolation_in_app_notifications'],
        ARRAY['integration_connections', 'tenant_isolation_integrations'],
        ARRAY['interaction_executions', 'interaction_executions_tenant_isolation'],
        ARRAY['license_seat_assignments', 'license_seat_assignments_tenant_isolation'],
        ARRAY['materialized_dora_daily_rollups', 'tenant_isolation_dora_rollups'],
        ARRAY['onboarding_surveys', 'onboarding_surveys_tenant_isolation'],
        ARRAY['org_credit_ledger', 'org_credit_ledger_tenant'],
        ARRAY['organization_billing_seats', 'tenant_isolation_billing_seats'],
        ARRAY['organization_configs', 'organization_configs_tenant_isolation'],
        ARRAY['organization_licenses', 'tenant_isolation_licenses'],
        ARRAY['organization_parameters', 'tenant_isolation_org_parameters'],
        ARRAY['parameters', 'tenant_isolation_parameters'],
        ARRAY['pentest_audit_reports', 'tenant_isolation_pentest_reports'],
        ARRAY['pull_request_reviews', 'tenant_isolation_reviews'],
        ARRAY['scim_group_members', 'tenant_isolation_scim_group_members'],
        ARRAY['scim_groups', 'tenant_isolation_scim_groups'],
        ARRAY['security_scan_schedules', 'tenant_isolation_security_scan_schedules'],
        ARRAY['security_scans', 'tenant_isolation_security_scans'],
        ARRAY['sso_configs', 'tenant_isolation_sso_configs'],
        ARRAY['team_cli_key', 'tenant_isolation_team_cli_key'],
        ARRAY['team_invitations', 'team_invitations_tenant_isolation'],
        ARRAY['teams', 'tenant_isolation_teams'],
        ARRAY['token_usage_records', 'tenant_isolation_token_usage'],
        ARRAY['tracked_issues', 'tenant_isolation_tracked_issues'],
        ARRAY['tracked_repositories', 'tenant_isolation_repos'],
        ARRAY['user_repository_assignments', 'tenant_isolation_user_repo_assignments'],
        ARRAY['warehouse_configs', 'tenant_isolation_warehouse_configs'],
        ARRAY['warehouse_domain_events', 'tenant_isolation_warehouse_events'],
        ARRAY['warehouse_ingestion_runs', 'tenant_isolation_warehouse_runs'],
        ARRAY['workspace_notification_routing_rules', 'tenant_isolation_workspace_notification_routing_rules'],
        ARRAY['workspace_spend_limits', 'tenant_isolation_spend_limits'],
        ARRAY['workspace_trial_review_consumptions', 'tenant_isolation_workspace_trial_review_consumptions'],
        ARRAY['workspace_trials', 'tenant_isolation_workspace_trials']
    ];
    strict_ws_pols TEXT[][] := ARRAY[
        ARRAY['automation_execution_logs', 'tenant_isolation_automation_execution_logs'],
        ARRAY['drixy_embedding_vectors', 'tenant_isolation_drixy_embeddings'],
        ARRAY['drixy_embedding_vectors', 'tenant_isolation_embeddings'],
        ARRAY['finding_feedback', 'tenant_isolation_feedback'],
        ARRAY['notification_channels', 'tenant_isolation_notif_channels'],
        ARRAY['pm_auto_ticket_configs', 'tenant_isolation_pm_auto_ticket_configs'],
        ARRAY['review_attestations', 'tenant_isolation_review_attestations'],
        ARRAY['review_rules', 'tenant_isolation_rules'],
        ARRAY['security_memory', 'tenant_isolation_security_memory'],
        ARRAY['workflow_automations', 'tenant_isolation_workflow_automations'],
        ARRAY['workspace_parameters', 'tenant_isolation_workspace_params']
    ];
    sys_only_pols TEXT[][] := ARRAY[
        ARRAY['billing_coupons', 'billing_coupons_system_write'],
        ARRAY['billing_transactions', 'billing_system_lookup'],
        ARRAY['email_dead_letters', 'system_worker_email_dead_letters'],
        ARRAY['inbox_records', 'inbox_records_system_only'],
        ARRAY['organization_billing_seats', 'billing_system_maintenance'],
        ARRAY['plan_configurations', 'plan_configurations_system_write'],
        ARRAY['razorpay_webhook_events', 'razorpay_webhook_events_system_only'],
        ARRAY['revoked_access_tokens', 'system_only_revoked_access_tokens']
    ];
    sys_expr TEXT := '((SELECT pg_catalog.current_setting(''app.is_system_worker'', true)) = ''true'')';
    tenant_expr TEXT := '(workspace_id = (SELECT public.scandrix_current_tenant_id()))';
    sys_ws_expr TEXT := '(((SELECT pg_catalog.current_setting(''app.is_system_worker'', true)) = ''true'') OR (workspace_id = (SELECT public.scandrix_current_tenant_id())))';
BEGIN
    FOREACH pair SLICE 1 IN ARRAY sys_ws_pols
    LOOP
        IF EXISTS (SELECT 1 FROM pg_policies WHERE schemaname = 'public' AND tablename = pair[1] AND policyname = pair[2]) THEN
            EXECUTE format('ALTER POLICY %I ON public.%I USING (%s) WITH CHECK (%s)', pair[2], pair[1], sys_ws_expr, sys_ws_expr);
        END IF;
    END LOOP;

    FOREACH pair SLICE 1 IN ARRAY strict_ws_pols
    LOOP
        IF EXISTS (SELECT 1 FROM pg_policies WHERE schemaname = 'public' AND tablename = pair[1] AND policyname = pair[2]) THEN
            EXECUTE format('ALTER POLICY %I ON public.%I USING (%s) WITH CHECK (%s)', pair[2], pair[1], tenant_expr, tenant_expr);
        END IF;
    END LOOP;

    FOREACH pair SLICE 1 IN ARRAY sys_only_pols
    LOOP
        IF EXISTS (SELECT 1 FROM pg_policies WHERE schemaname = 'public' AND tablename = pair[1] AND policyname = pair[2]) THEN
            IF pair[2] = 'billing_system_lookup' THEN
                EXECUTE format('ALTER POLICY %I ON public.%I USING (%s)', pair[2], pair[1], sys_expr);
            ELSE
                EXECUTE format('ALTER POLICY %I ON public.%I USING (%s) WITH CHECK (%s)', pair[2], pair[1], sys_expr, sys_expr);
            END IF;
        END IF;
    END LOOP;

    -- Special-column & special-predicate policies
    IF EXISTS (SELECT 1 FROM pg_policies WHERE schemaname = 'public' AND tablename = 'workspaces' AND policyname = 'tenant_isolation_workspaces') THEN
        ALTER POLICY tenant_isolation_workspaces ON public.workspaces
            USING ((SELECT pg_catalog.current_setting('app.is_system_worker', true)) = 'true' OR id = (SELECT public.scandrix_current_tenant_id()));
    END IF;
    IF EXISTS (SELECT 1 FROM pg_policies WHERE schemaname = 'public' AND tablename = 'users' AND policyname = 'tenant_isolation_users') THEN
        ALTER POLICY tenant_isolation_users ON public.users
            USING ((SELECT pg_catalog.current_setting('app.is_system_worker', true)) = 'true' OR organization_id = (SELECT public.scandrix_current_tenant_id()))
            WITH CHECK ((SELECT pg_catalog.current_setting('app.is_system_worker', true)) = 'true' OR organization_id = (SELECT public.scandrix_current_tenant_id()));
    END IF;
    IF EXISTS (SELECT 1 FROM pg_policies WHERE schemaname = 'public' AND tablename = 'auth' AND policyname = 'auth_tenant_isolation') THEN
        ALTER POLICY auth_tenant_isolation ON public.auth
            USING ((SELECT pg_catalog.current_setting('app.is_system_worker', true)) = 'true' OR "userUuid" IN (SELECT uuid FROM public.users WHERE organization_id = (SELECT public.scandrix_current_tenant_id())))
            WITH CHECK ((SELECT pg_catalog.current_setting('app.is_system_worker', true)) = 'true' OR "userUuid" IN (SELECT uuid FROM public.users WHERE organization_id = (SELECT public.scandrix_current_tenant_id())));
    END IF;
    IF EXISTS (SELECT 1 FROM pg_policies WHERE schemaname = 'public' AND tablename = 'team_members' AND policyname = 'tenant_isolation_team_members') THEN
        ALTER POLICY tenant_isolation_team_members ON public.team_members
            USING ((SELECT pg_catalog.current_setting('app.is_system_worker', true)) = 'true' OR team_id IN (SELECT id FROM public.teams WHERE workspace_id = (SELECT public.scandrix_current_tenant_id())))
            WITH CHECK ((SELECT pg_catalog.current_setting('app.is_system_worker', true)) = 'true' OR team_id IN (SELECT id FROM public.teams WHERE workspace_id = (SELECT public.scandrix_current_tenant_id())));
    END IF;
    IF EXISTS (SELECT 1 FROM pg_policies WHERE schemaname = 'public' AND tablename = 'code_ast_edges' AND policyname = 'tenant_isolation_code_ast_edges') THEN
        ALTER POLICY tenant_isolation_code_ast_edges ON public.code_ast_edges
            USING ((SELECT pg_catalog.current_setting('app.is_system_worker', true)) = 'true' OR repository_id IN (SELECT id FROM public.tracked_repositories WHERE workspace_id = (SELECT public.scandrix_current_tenant_id())));
    END IF;
    IF EXISTS (SELECT 1 FROM pg_policies WHERE schemaname = 'public' AND tablename = 'code_ast_nodes' AND policyname = 'tenant_isolation_code_ast_nodes') THEN
        ALTER POLICY tenant_isolation_code_ast_nodes ON public.code_ast_nodes
            USING ((SELECT pg_catalog.current_setting('app.is_system_worker', true)) = 'true' OR repository_id IN (SELECT id FROM public.tracked_repositories WHERE workspace_id = (SELECT public.scandrix_current_tenant_id())));
    END IF;
    IF EXISTS (SELECT 1 FROM pg_policies WHERE schemaname = 'public' AND tablename = 'cli_auth_sessions' AND policyname = 'cli_auth_sessions_lifecycle') THEN
        ALTER POLICY cli_auth_sessions_lifecycle ON public.cli_auth_sessions
            USING ((SELECT pg_catalog.current_setting('app.is_system_worker', true)) = 'true' OR workspace_id IS NULL OR workspace_id = (SELECT NULLIF(pg_catalog.current_setting('app.workspace_id', true), '')::uuid))
            WITH CHECK ((SELECT pg_catalog.current_setting('app.is_system_worker', true)) = 'true' OR (workspace_id IS NULL AND upper(status::text) = 'PENDING') OR workspace_id = (SELECT NULLIF(pg_catalog.current_setting('app.workspace_id', true), '')::uuid));
    END IF;
    IF EXISTS (SELECT 1 FROM pg_policies WHERE schemaname = 'public' AND tablename = 'drixy_rule_likes' AND policyname = 'tenant_isolation_drixy_rule_likes') THEN
        ALTER POLICY tenant_isolation_drixy_rule_likes ON public.drixy_rule_likes
            USING (
                (SELECT pg_catalog.current_setting('app.is_system_worker', true)) = 'true'
                OR organization_id = (SELECT NULLIF(pg_catalog.current_setting('app.current_tenant_id', true), ''))
                OR organization_id = (SELECT NULLIF(pg_catalog.current_setting('app.current_workspace_id', true), ''))
            )
            WITH CHECK (
                (SELECT pg_catalog.current_setting('app.is_system_worker', true)) = 'true'
                OR organization_id = (SELECT NULLIF(pg_catalog.current_setting('app.current_tenant_id', true), ''))
                OR organization_id = (SELECT NULLIF(pg_catalog.current_setting('app.current_workspace_id', true), ''))
            );
    END IF;
    IF EXISTS (SELECT 1 FROM pg_policies WHERE schemaname = 'public' AND tablename = 'drixy_rules' AND policyname = 'tenant_isolation_drixy_rules') THEN
        ALTER POLICY tenant_isolation_drixy_rules ON public.drixy_rules
            USING (
                (SELECT pg_catalog.current_setting('app.is_system_worker', true)) = 'true'
                OR organization_id::text = (SELECT NULLIF(pg_catalog.current_setting('app.current_tenant_id', true), ''))
                OR organization_id::text = (SELECT NULLIF(pg_catalog.current_setting('app.current_workspace_id', true), ''))
            )
            WITH CHECK (
                (SELECT pg_catalog.current_setting('app.is_system_worker', true)) = 'true'
                OR organization_id::text = (SELECT NULLIF(pg_catalog.current_setting('app.current_tenant_id', true), ''))
                OR organization_id::text = (SELECT NULLIF(pg_catalog.current_setting('app.current_workspace_id', true), ''))
            );
    END IF;
    IF EXISTS (SELECT 1 FROM pg_policies WHERE schemaname = 'public' AND tablename = 'global_parameters' AND policyname = 'system_worker_global_parameters') THEN
        ALTER POLICY system_worker_global_parameters ON public.global_parameters
            USING ((SELECT pg_catalog.current_setting('app.is_system_worker', true)) = 'true' OR (SELECT pg_catalog.current_setting('app.current_user_role', true)) IN ('owner', 'admin', 'system') OR (SELECT CURRENT_USER) IN ('postgres'::name, 'supabase_admin'::name, 'service_role'::name));
    END IF;
    IF EXISTS (SELECT 1 FROM pg_policies WHERE schemaname = 'public' AND tablename = 'outbox_events' AND policyname = 'outbox_relay_worker_policy') THEN
        ALTER POLICY outbox_relay_worker_policy ON public.outbox_events
            USING ((SELECT pg_catalog.current_setting('app.outbox_relay_mode', true)) = 'true')
            WITH CHECK ((SELECT pg_catalog.current_setting('app.outbox_relay_mode', true)) = 'true');
    END IF;
    IF EXISTS (SELECT 1 FROM pg_policies WHERE schemaname = 'public' AND tablename = 'outbox_events' AND policyname = 'outbox_tenant_isolation_policy') THEN
        ALTER POLICY outbox_tenant_isolation_policy ON public.outbox_events
            USING (tenant_id = (SELECT public.scandrix_current_tenant_id()))
            WITH CHECK (tenant_id = (SELECT public.scandrix_current_tenant_id()));
    END IF;
    IF EXISTS (SELECT 1 FROM pg_policies WHERE schemaname = 'public' AND tablename = 'outbox_events' AND policyname = 'tenant_isolation_outbox') THEN
        ALTER POLICY tenant_isolation_outbox ON public.outbox_events
            USING ((SELECT pg_catalog.current_setting('app.is_system_worker', true)) = 'true' OR workspace_id = (SELECT public.scandrix_current_tenant_id()));
    END IF;
    IF EXISTS (SELECT 1 FROM pg_policies WHERE schemaname = 'public' AND tablename = 'platform_pull_requests' AND policyname = 'tenant_isolation_platform_prs') THEN
        ALTER POLICY tenant_isolation_platform_prs ON public.platform_pull_requests
            USING ((SELECT pg_catalog.current_setting('app.is_system_worker', true)) = 'true' OR workspace_id = (SELECT public.scandrix_current_tenant_id()) OR (SELECT CURRENT_USER) IN ('postgres'::name, 'supabase_admin'::name, 'service_role'::name))
            WITH CHECK ((SELECT pg_catalog.current_setting('app.is_system_worker', true)) = 'true' OR workspace_id = (SELECT public.scandrix_current_tenant_id()) OR (SELECT CURRENT_USER) IN ('postgres'::name, 'supabase_admin'::name, 'service_role'::name));
    END IF;
    IF EXISTS (SELECT 1 FROM pg_policies WHERE schemaname = 'public' AND tablename = 'review_stage_checkpoints' AND policyname = 'tenant_isolation_policy') THEN
        ALTER POLICY tenant_isolation_policy ON public.review_stage_checkpoints
            USING (tenant_id = (SELECT public.scandrix_current_tenant_id()) OR (SELECT pg_catalog.current_setting('app.is_system_worker', true)) = 'true')
            WITH CHECK (tenant_id = (SELECT public.scandrix_current_tenant_id()) OR (SELECT pg_catalog.current_setting('app.is_system_worker', true)) = 'true');
    END IF;
    IF EXISTS (SELECT 1 FROM pg_policies WHERE schemaname = 'public' AND tablename = 'sandbox_leases' AND policyname = 'tenant_isolation_sandbox_leases') THEN
        ALTER POLICY tenant_isolation_sandbox_leases ON public.sandbox_leases
            USING ((SELECT pg_catalog.current_setting('app.is_system_worker', true)) = 'true' OR organization_id IS NULL OR organization_id = (SELECT public.scandrix_current_tenant_id()));
    END IF;
    IF EXISTS (SELECT 1 FROM pg_policies WHERE schemaname = 'public' AND tablename = 'scandrix_agent_sessions' AND policyname = 'scandrix_agent_sessions_tenant_isolation') THEN
        ALTER POLICY scandrix_agent_sessions_tenant_isolation ON public.scandrix_agent_sessions
            USING ((SELECT pg_catalog.current_setting('app.is_system_worker', true)) = 'true' OR NULLIF(organization_id::text, '') = (SELECT NULLIF(pg_catalog.current_setting('app.current_tenant_id', true), '')))
            WITH CHECK ((SELECT pg_catalog.current_setting('app.is_system_worker', true)) = 'true' OR NULLIF(organization_id::text, '') = (SELECT NULLIF(pg_catalog.current_setting('app.current_tenant_id', true), '')));
    END IF;
    IF EXISTS (SELECT 1 FROM pg_policies WHERE schemaname = 'public' AND tablename = 'user_avatars' AND policyname = 'user_avatars_isolation') THEN
        ALTER POLICY user_avatars_isolation ON public.user_avatars
            USING ((SELECT pg_catalog.current_setting('app.is_system_worker', true)) = 'true' OR user_id = (SELECT public.scandrix_current_user_id()))
            WITH CHECK ((SELECT pg_catalog.current_setting('app.is_system_worker', true)) = 'true' OR user_id = (SELECT public.scandrix_current_user_id()));
    END IF;
    IF EXISTS (SELECT 1 FROM pg_policies WHERE schemaname = 'public' AND tablename = 'user_referrals' AND policyname = 'user_referrals_isolation') THEN
        ALTER POLICY user_referrals_isolation ON public.user_referrals
            USING ((SELECT pg_catalog.current_setting('app.is_system_worker', true)) = 'true' OR referrer_user_id = (SELECT public.scandrix_current_user_id()) OR workspace_id = (SELECT public.scandrix_current_tenant_id()))
            WITH CHECK ((SELECT pg_catalog.current_setting('app.is_system_worker', true)) = 'true' OR referrer_user_id = (SELECT public.scandrix_current_user_id()) OR workspace_id = (SELECT public.scandrix_current_tenant_id()));
    END IF;

    -- mcp-manager isolated schema policies
    IF EXISTS (SELECT 1 FROM pg_policies WHERE schemaname = 'mcp-manager' AND tablename = 'mcp_connections' AND policyname = 'mcp_connections_tenant_isolation') THEN
        ALTER POLICY mcp_connections_tenant_isolation ON "mcp-manager"."mcp_connections"
            USING ((SELECT pg_catalog.current_setting('app.is_system_worker', true)) = 'true' OR "organizationId"::text = (SELECT NULLIF(pg_catalog.current_setting('app.current_tenant_id', true), '')))
            WITH CHECK ((SELECT pg_catalog.current_setting('app.is_system_worker', true)) = 'true' OR "organizationId"::text = (SELECT NULLIF(pg_catalog.current_setting('app.current_tenant_id', true), '')));
    END IF;
    IF EXISTS (SELECT 1 FROM pg_policies WHERE schemaname = 'mcp-manager' AND tablename = 'mcp_integrations' AND policyname = 'mcp_integrations_tenant_isolation') THEN
        ALTER POLICY mcp_integrations_tenant_isolation ON "mcp-manager"."mcp_integrations"
            USING ((SELECT pg_catalog.current_setting('app.is_system_worker', true)) = 'true' OR "organizationId" = (SELECT NULLIF(pg_catalog.current_setting('app.current_tenant_id', true), '')))
            WITH CHECK ((SELECT pg_catalog.current_setting('app.is_system_worker', true)) = 'true' OR "organizationId" = (SELECT NULLIF(pg_catalog.current_setting('app.current_tenant_id', true), '')));
    END IF;
    IF EXISTS (SELECT 1 FROM pg_policies WHERE schemaname = 'mcp-manager' AND tablename = 'mcp_integration_oauth' AND policyname = 'mcp_integration_oauth_tenant_isolation') THEN
        ALTER POLICY mcp_integration_oauth_tenant_isolation ON "mcp-manager"."mcp_integration_oauth"
            USING ((SELECT pg_catalog.current_setting('app.is_system_worker', true)) = 'true' OR "organizationId" = (SELECT NULLIF(pg_catalog.current_setting('app.current_tenant_id', true), '')))
            WITH CHECK ((SELECT pg_catalog.current_setting('app.is_system_worker', true)) = 'true' OR "organizationId" = (SELECT NULLIF(pg_catalog.current_setting('app.current_tenant_id', true), '')));
    END IF;
END $mig076$;

-- 4. Create missing policies for RLS-enabled internal tables & analytics partitions (lint 0008)
DO $mig076$
DECLARE
    child_rec RECORD;
BEGIN
    IF to_regclass('public.organizations') IS NOT NULL
       AND NOT EXISTS (SELECT 1 FROM pg_policies WHERE schemaname = 'public' AND tablename = 'organizations') THEN
        CREATE POLICY organizations_system_only ON public.organizations
            FOR ALL
            USING ((SELECT pg_catalog.current_setting('app.is_system_worker', true)) = 'true')
            WITH CHECK ((SELECT pg_catalog.current_setting('app.is_system_worker', true)) = 'true');
    END IF;

    IF to_regclass('public.schema_migrations') IS NOT NULL
       AND NOT EXISTS (SELECT 1 FROM pg_policies WHERE schemaname = 'public' AND tablename = 'schema_migrations') THEN
        CREATE POLICY schema_migrations_system_only ON public.schema_migrations
            FOR ALL
            USING ((SELECT pg_catalog.current_setting('app.is_system_worker', true)) = 'true')
            WITH CHECK ((SELECT pg_catalog.current_setting('app.is_system_worker', true)) = 'true');
    END IF;

    IF to_regclass('public.analytics_pull_request_events') IS NOT NULL THEN
        FOR child_rec IN
            SELECT n.nspname AS schema_name, c.relname AS table_name
            FROM pg_inherits i
            JOIN pg_class c ON c.oid = i.inhrelid
            JOIN pg_namespace n ON n.oid = c.relnamespace
            WHERE i.inhparent = 'public.analytics_pull_request_events'::regclass
        LOOP
            IF NOT EXISTS (
                SELECT 1 FROM pg_policies
                WHERE schemaname = child_rec.schema_name AND tablename = child_rec.table_name
            ) THEN
                EXECUTE format(
                    'CREATE POLICY tenant_isolation_analytics_pr_events ON %I.%I FOR ALL USING ((SELECT pg_catalog.current_setting(''app.is_system_worker'', true)) = ''true'' OR workspace_id = (SELECT public.scandrix_current_tenant_id())) WITH CHECK ((SELECT pg_catalog.current_setting(''app.is_system_worker'', true)) = ''true'' OR workspace_id = (SELECT public.scandrix_current_tenant_id()))',
                    child_rec.schema_name, child_rec.table_name
                );
            END IF;
        END LOOP;
    END IF;
END $mig076$;

-- 5. Record migration in public.schema_migrations & refresh planner statistics
DO $mig076$
BEGIN
    IF to_regclass('public.schema_migrations') IS NOT NULL THEN
        INSERT INTO public.schema_migrations (version)
        VALUES ('076_db_performance_indexes_and_rls.sql')
        ON CONFLICT DO NOTHING;
    END IF;
END $mig076$;

ANALYZE public.outbox_events;
ANALYZE public.pull_request_reviews;
ANALYZE public.finding_feedback;
ANALYZE public.workspaces;
ANALYZE public.account_profiles;
ANALYZE public.organization_licenses;
ANALYZE public.plan_configurations;
ANALYZE public.workspace_trials;
