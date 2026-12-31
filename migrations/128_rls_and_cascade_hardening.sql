-- migrations/128_rls_and_cascade_hardening.sql
-- Hardens RLS tenant isolation on cli_auth_sessions and sandbox_leases,
-- expands billing_credit_checkout_orders.status CHECK for refunds/disputes,
-- and adds ON DELETE CASCADE foreign keys on UUID-typed workspace-scoped tables.

BEGIN;

-- 1. Fix cli_auth_sessions RLS: use public.scandrix_current_tenant_id() instead of
--    unset app.workspace_id, and restrict workspace_id IS NULL rows strictly to
--    app.is_system_worker = 'true'.
DO $mig128$
BEGIN
    IF to_regclass('public.cli_auth_sessions') IS NOT NULL THEN
        ALTER TABLE public.cli_auth_sessions ENABLE ROW LEVEL SECURITY;
        ALTER TABLE public.cli_auth_sessions FORCE ROW LEVEL SECURITY;
        DROP POLICY IF EXISTS cli_auth_sessions_lifecycle ON public.cli_auth_sessions;
        CREATE POLICY cli_auth_sessions_lifecycle ON public.cli_auth_sessions
            FOR ALL
            USING (
                (SELECT pg_catalog.current_setting('app.is_system_worker', true)) = 'true'
                OR workspace_id = (SELECT public.scandrix_current_tenant_id())
            )
            WITH CHECK (
                (SELECT pg_catalog.current_setting('app.is_system_worker', true)) = 'true'
                OR workspace_id = (SELECT public.scandrix_current_tenant_id())
            );
    END IF;
END $mig128$;

-- 2. Fix sandbox_leases RLS: remove open OR organization_id IS NULL so NULL-tenant
--    rows are visible/writable exclusively to app.is_system_worker = 'true'.
DO $mig128$
BEGIN
    IF to_regclass('public.sandbox_leases') IS NOT NULL THEN
        ALTER TABLE public.sandbox_leases ENABLE ROW LEVEL SECURITY;
        ALTER TABLE public.sandbox_leases FORCE ROW LEVEL SECURITY;
        DROP POLICY IF EXISTS tenant_isolation_sandbox_leases ON public.sandbox_leases;
        CREATE POLICY tenant_isolation_sandbox_leases ON public.sandbox_leases
            FOR ALL
            USING (
                (SELECT pg_catalog.current_setting('app.is_system_worker', true)) = 'true'
                OR organization_id = (SELECT public.scandrix_current_tenant_id())
            )
            WITH CHECK (
                (SELECT pg_catalog.current_setting('app.is_system_worker', true)) = 'true'
                OR organization_id = (SELECT public.scandrix_current_tenant_id())
            );
    END IF;
END $mig128$;

-- 3. Expand billing_credit_checkout_orders.status CHECK constraint to allow
--    'refunded' and 'disputed' alongside existing statuses.
DO $mig128$
DECLARE
    chk_name TEXT;
BEGIN
    IF to_regclass('public.billing_credit_checkout_orders') IS NOT NULL THEN
        FOR chk_name IN
            SELECT c.conname
            FROM pg_constraint c
            JOIN pg_class t ON t.oid = c.conrelid
            JOIN pg_namespace n ON n.oid = t.relnamespace
            WHERE n.nspname = 'public'
              AND t.relname = 'billing_credit_checkout_orders'
              AND c.contype = 'c'
              AND (
                  c.conname = 'billing_credit_checkout_orders_status_check'
                  OR pg_get_constraintdef(c.oid) ILIKE '%status%'
              )
        LOOP
            EXECUTE format('ALTER TABLE public.billing_credit_checkout_orders DROP CONSTRAINT IF EXISTS %I', chk_name);
        END LOOP;

        ALTER TABLE public.billing_credit_checkout_orders
            ADD CONSTRAINT billing_credit_checkout_orders_status_check
            CHECK (status IN ('created', 'paid', 'failed', 'expired', 'refunded', 'disputed'));
    END IF;
END $mig128$;

-- 4. Add ON DELETE CASCADE FKs to public.workspaces(id) on UUID-typed workspace-scoped
--    tables that previously lacked one. Constraints are added NOT VALID first so legacy
--    orphan rows do not abort deployment (PostgreSQL still enforces cascades immediately
--    on DELETE and checks all new INSERT/UPDATE rows), then validated if zero orphans exist.
--
--    Tables intentionally NOT altered here (of the 13 lacking CASCADE FKs):
--      * drixy_rules (organization_id VARCHAR(255)), drixy_rule_likes (organization_id TEXT),
--        scandrix_agent_sessions (organization_id/tenant_id VARCHAR(255)): non-UUID text
--        columns; cleaned explicitly in internal/enterprise/retention/purger.go.
--      * "mcp-manager".{mcp_connections, mcp_integrations, mcp_integration_oauth}: separate
--        schema with non-UUID "organizationId" columns; left untouched.
--      * user_referrals: intentionally ON DELETE SET NULL to preserve referral history.
DO $mig128$
DECLARE
    spec TEXT[];
    fk_specs TEXT[][] := ARRAY[
        ARRAY['cli_auth_sessions', 'workspace_id', 'fk_cli_auth_sessions_workspace'],
        ARRAY['consumer_dead_letters', 'workspace_id', 'fk_consumer_dead_letters_workspace'],
        ARRAY['review_stage_checkpoints', 'tenant_id', 'fk_review_stage_checkpoints_tenant'],
        ARRAY['review_stream_events', 'organization_id', 'fk_review_stream_events_organization'],
        ARRAY['sandbox_leases', 'organization_id', 'fk_sandbox_leases_organization'],
        ARRAY['stripe_webhook_events', 'workspace_id', 'fk_stripe_webhook_events_workspace']
    ];
    tbl TEXT;
    col TEXT;
    cname TEXT;
    col_type TEXT;
    has_fk BOOLEAN;
    has_orphans BOOLEAN;
BEGIN
    IF to_regclass('public.workspaces') IS NULL THEN
        RETURN;
    END IF;

    FOREACH spec SLICE 1 IN ARRAY fk_specs
    LOOP
        tbl := spec[1];
        col := spec[2];
        cname := spec[3];

        IF to_regclass('public.' || tbl) IS NULL THEN
            CONTINUE;
        END IF;

        SELECT a.udt_name INTO col_type
        FROM information_schema.columns a
        WHERE a.table_schema = 'public'
          AND a.table_name = tbl
          AND a.column_name = col;

        IF col_type IS DISTINCT FROM 'uuid' THEN
            CONTINUE;
        END IF;

        SELECT EXISTS (
            SELECT 1
            FROM pg_constraint c
            JOIN pg_class t ON t.oid = c.conrelid
            JOIN pg_namespace n ON n.oid = t.relnamespace
            JOIN pg_attribute att ON att.attrelid = t.oid AND att.attnum = c.conkey[1]
            WHERE n.nspname = 'public'
              AND t.relname = tbl
              AND c.contype = 'f'
              AND c.confrelid = 'public.workspaces'::regclass
              AND array_length(c.conkey, 1) = 1
              AND att.attname = col
        ) INTO has_fk;

        IF NOT has_fk THEN
            EXECUTE format(
                'ALTER TABLE public.%I ADD CONSTRAINT %I FOREIGN KEY (%I) REFERENCES public.workspaces(id) ON DELETE CASCADE NOT VALID',
                tbl, cname, col
            );

            EXECUTE format(
                'SELECT EXISTS (SELECT 1 FROM public.%I x WHERE x.%I IS NOT NULL AND NOT EXISTS (SELECT 1 FROM public.workspaces w WHERE w.id = x.%I))',
                tbl, col, col
            ) INTO has_orphans;

            IF NOT has_orphans THEN
                EXECUTE format(
                    'ALTER TABLE public.%I VALIDATE CONSTRAINT %I',
                    tbl, cname
                );
            END IF;
        END IF;
    END LOOP;
END $mig128$;

-- 5. Record migration in public.schema_migrations when present.
DO $mig128$
BEGIN
    IF to_regclass('public.schema_migrations') IS NOT NULL THEN
        INSERT INTO public.schema_migrations (version)
        VALUES ('128_rls_and_cascade_hardening.sql')
        ON CONFLICT DO NOTHING;
    END IF;
END $mig128$;

COMMIT;
