-- migrations/067_legacy_rls_and_mcp_hardening.sql
-- Backfills FORCE ROW LEVEL SECURITY, WITH CHECK isolation clauses, and
-- least-privilege grants / PostgREST revocations across legacy tables and the
-- isolated "mcp-manager" schema.

BEGIN;

-- 1. Enforce FORCE ROW LEVEL SECURITY + complete USING/WITH CHECK policies on legacy tenant tables.
ALTER TABLE IF EXISTS public.organization_parameters ENABLE ROW LEVEL SECURITY;
ALTER TABLE IF EXISTS public.organization_parameters FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS tenant_isolation_org_parameters ON public.organization_parameters;
CREATE POLICY tenant_isolation_org_parameters ON public.organization_parameters
    FOR ALL
    USING (
        current_setting('app.is_system_worker', true) = 'true'
        OR workspace_id = NULLIF(current_setting('app.current_tenant_id', true), '')::uuid
    )
    WITH CHECK (
        current_setting('app.is_system_worker', true) = 'true'
        OR workspace_id = NULLIF(current_setting('app.current_tenant_id', true), '')::uuid
    );

ALTER TABLE IF EXISTS public.parameters ENABLE ROW LEVEL SECURITY;
ALTER TABLE IF EXISTS public.parameters FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS tenant_isolation_parameters ON public.parameters;
CREATE POLICY tenant_isolation_parameters ON public.parameters
    FOR ALL
    USING (
        current_setting('app.is_system_worker', true) = 'true'
        OR workspace_id = NULLIF(current_setting('app.current_tenant_id', true), '')::uuid
    )
    WITH CHECK (
        current_setting('app.is_system_worker', true) = 'true'
        OR workspace_id = NULLIF(current_setting('app.current_tenant_id', true), '')::uuid
    );

ALTER TABLE IF EXISTS public.platform_pull_requests ENABLE ROW LEVEL SECURITY;
ALTER TABLE IF EXISTS public.platform_pull_requests FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS tenant_isolation_platform_prs ON public.platform_pull_requests;
CREATE POLICY tenant_isolation_platform_prs ON public.platform_pull_requests
    FOR ALL
    USING (
        current_setting('app.is_system_worker', true) = 'true'
        OR workspace_id = NULLIF(current_setting('app.current_tenant_id', true), '')::uuid
        OR current_user IN ('postgres', 'supabase_admin', 'service_role')
    )
    WITH CHECK (
        current_setting('app.is_system_worker', true) = 'true'
        OR workspace_id = NULLIF(current_setting('app.current_tenant_id', true), '')::uuid
        OR current_user IN ('postgres', 'supabase_admin', 'service_role')
    );

ALTER TABLE IF EXISTS public.global_parameters ENABLE ROW LEVEL SECURITY;
ALTER TABLE IF EXISTS public.global_parameters FORCE ROW LEVEL SECURITY;

-- 2. Lock down system-worker-only tables & read-only catalog configuration.
ALTER TABLE IF EXISTS public.inbox_records ENABLE ROW LEVEL SECURITY;
ALTER TABLE IF EXISTS public.inbox_records FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS inbox_records_system_only ON public.inbox_records;
CREATE POLICY inbox_records_system_only ON public.inbox_records
    FOR ALL
    USING (current_setting('app.is_system_worker', true) = 'true')
    WITH CHECK (current_setting('app.is_system_worker', true) = 'true');

ALTER TABLE IF EXISTS public.razorpay_webhook_events ENABLE ROW LEVEL SECURITY;
ALTER TABLE IF EXISTS public.razorpay_webhook_events FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS razorpay_webhook_events_system_only ON public.razorpay_webhook_events;
CREATE POLICY razorpay_webhook_events_system_only ON public.razorpay_webhook_events
    FOR ALL
    USING (current_setting('app.is_system_worker', true) = 'true')
    WITH CHECK (current_setting('app.is_system_worker', true) = 'true');

ALTER TABLE IF EXISTS public.plan_configurations ENABLE ROW LEVEL SECURITY;
ALTER TABLE IF EXISTS public.plan_configurations FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS plan_configurations_read_only ON public.plan_configurations;
DROP POLICY IF EXISTS plan_configurations_system_write ON public.plan_configurations;
CREATE POLICY plan_configurations_read_only ON public.plan_configurations
    FOR SELECT
    USING (true);
CREATE POLICY plan_configurations_system_write ON public.plan_configurations
    FOR ALL
    USING (current_setting('app.is_system_worker', true) = 'true')
    WITH CHECK (current_setting('app.is_system_worker', true) = 'true');

-- 3. Formalize scandrix_agent_sessions with FORCE ROW LEVEL SECURITY & tenant isolation.
CREATE TABLE IF NOT EXISTS public.scandrix_agent_sessions (
    thread_id VARCHAR(255) PRIMARY KEY,
    session_id VARCHAR(255) NOT NULL,
    tenant_id VARCHAR(255) NOT NULL,
    organization_id VARCHAR(255),
    team_id VARCHAR(255),
    repository_id VARCHAR(255),
    channel VARCHAR(255),
    status VARCHAR(50) NOT NULL DEFAULT 'active',
    messages JSONB NOT NULL DEFAULT '[]'::jsonb,
    correlation_id_history JSONB NOT NULL DEFAULT '[]'::jsonb,
    last_correlation_id VARCHAR(255),
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    last_activity_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX IF NOT EXISTS idx_scandrix_agent_sessions_org_team
    ON public.scandrix_agent_sessions(organization_id, team_id);

ALTER TABLE public.scandrix_agent_sessions ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.scandrix_agent_sessions FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS scandrix_agent_sessions_tenant_isolation ON public.scandrix_agent_sessions;
CREATE POLICY scandrix_agent_sessions_tenant_isolation ON public.scandrix_agent_sessions
    FOR ALL
    USING (
        current_setting('app.is_system_worker', true) = 'true'
        OR (
            NULLIF(current_setting('app.current_tenant_id', true), '') IS NOT NULL
            AND NULLIF(organization_id, '') = current_setting('app.current_tenant_id', true)
        )
    )
    WITH CHECK (
        current_setting('app.is_system_worker', true) = 'true'
        OR (
            NULLIF(current_setting('app.current_tenant_id', true), '') IS NOT NULL
            AND NULLIF(organization_id, '') = current_setting('app.current_tenant_id', true)
        )
    );

-- 4. Lock down "mcp-manager" schema and enforce FORCE ROW LEVEL SECURITY on all three tables.
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM information_schema.schemata WHERE schema_name = 'mcp-manager') THEN
        ALTER TABLE IF EXISTS "mcp-manager"."mcp_connections" ENABLE ROW LEVEL SECURITY;
        ALTER TABLE IF EXISTS "mcp-manager"."mcp_connections" FORCE ROW LEVEL SECURITY;
        DROP POLICY IF EXISTS mcp_connections_tenant_isolation ON "mcp-manager"."mcp_connections";
        CREATE POLICY mcp_connections_tenant_isolation ON "mcp-manager"."mcp_connections"
            FOR ALL
            USING (
                current_setting('app.is_system_worker', true) = 'true'
                OR (
                    NULLIF(current_setting('app.current_tenant_id', true), '') IS NOT NULL
                    AND "organizationId" = current_setting('app.current_tenant_id', true)
                )
            )
            WITH CHECK (
                current_setting('app.is_system_worker', true) = 'true'
                OR (
                    NULLIF(current_setting('app.current_tenant_id', true), '') IS NOT NULL
                    AND "organizationId" = current_setting('app.current_tenant_id', true)
                )
            );

        ALTER TABLE IF EXISTS "mcp-manager"."mcp_integrations" ENABLE ROW LEVEL SECURITY;
        ALTER TABLE IF EXISTS "mcp-manager"."mcp_integrations" FORCE ROW LEVEL SECURITY;
        DROP POLICY IF EXISTS mcp_integrations_tenant_isolation ON "mcp-manager"."mcp_integrations";
        CREATE POLICY mcp_integrations_tenant_isolation ON "mcp-manager"."mcp_integrations"
            FOR ALL
            USING (
                current_setting('app.is_system_worker', true) = 'true'
                OR (
                    NULLIF(current_setting('app.current_tenant_id', true), '') IS NOT NULL
                    AND "organizationId" = current_setting('app.current_tenant_id', true)
                )
            )
            WITH CHECK (
                current_setting('app.is_system_worker', true) = 'true'
                OR (
                    NULLIF(current_setting('app.current_tenant_id', true), '') IS NOT NULL
                    AND "organizationId" = current_setting('app.current_tenant_id', true)
                )
            );

        ALTER TABLE IF EXISTS "mcp-manager"."mcp_integration_oauth" ENABLE ROW LEVEL SECURITY;
        ALTER TABLE IF EXISTS "mcp-manager"."mcp_integration_oauth" FORCE ROW LEVEL SECURITY;
        DROP POLICY IF EXISTS mcp_integration_oauth_tenant_isolation ON "mcp-manager"."mcp_integration_oauth";
        CREATE POLICY mcp_integration_oauth_tenant_isolation ON "mcp-manager"."mcp_integration_oauth"
            FOR ALL
            USING (
                current_setting('app.is_system_worker', true) = 'true'
                OR (
                    NULLIF(current_setting('app.current_tenant_id', true), '') IS NOT NULL
                    AND "organizationId" = current_setting('app.current_tenant_id', true)
                )
            )
            WITH CHECK (
                current_setting('app.is_system_worker', true) = 'true'
                OR (
                    NULLIF(current_setting('app.current_tenant_id', true), '') IS NOT NULL
                    AND "organizationId" = current_setting('app.current_tenant_id', true)
                )
            );
    END IF;
END $$;

-- 5. Explicitly revoke PostgREST anon/authenticated access and grant scandrix_app on all tables/schemas above.
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'anon') THEN
        REVOKE ALL ON ALL TABLES IN SCHEMA public FROM anon;
        IF EXISTS (SELECT 1 FROM information_schema.schemata WHERE schema_name = 'mcp-manager') THEN
            REVOKE ALL ON SCHEMA "mcp-manager" FROM anon;
            REVOKE ALL ON ALL TABLES IN SCHEMA "mcp-manager" FROM anon;
        END IF;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'authenticated') THEN
        REVOKE ALL ON ALL TABLES IN SCHEMA public FROM authenticated;
        IF EXISTS (SELECT 1 FROM information_schema.schemata WHERE schema_name = 'mcp-manager') THEN
            REVOKE ALL ON SCHEMA "mcp-manager" FROM authenticated;
            REVOKE ALL ON ALL TABLES IN SCHEMA "mcp-manager" FROM authenticated;
        END IF;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'scandrix_app') THEN
        GRANT SELECT, INSERT, UPDATE, DELETE ON public.inbox_records TO scandrix_app;
        GRANT SELECT, INSERT, UPDATE, DELETE ON public.scandrix_agent_sessions TO scandrix_app;
        GRANT SELECT ON public.plan_configurations TO scandrix_app;
        GRANT SELECT, INSERT, UPDATE, DELETE ON public.organization_parameters TO scandrix_app;
        GRANT SELECT, INSERT, UPDATE, DELETE ON public.parameters TO scandrix_app;
        GRANT SELECT, INSERT, UPDATE, DELETE ON public.platform_pull_requests TO scandrix_app;
        GRANT SELECT, INSERT, UPDATE, DELETE ON public.global_parameters TO scandrix_app;
        GRANT SELECT, INSERT, UPDATE, DELETE ON public.razorpay_webhook_events TO scandrix_app;
        IF EXISTS (SELECT 1 FROM information_schema.schemata WHERE schema_name = 'mcp-manager') THEN
            GRANT USAGE ON SCHEMA "mcp-manager" TO scandrix_app;
            GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA "mcp-manager" TO scandrix_app;
        END IF;
    END IF;
END $$;

COMMIT;
