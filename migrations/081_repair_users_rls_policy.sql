-- Migration 081: Repair tenant_isolation_users RLS policy
-- Restores app.is_system_worker = 'true' access, InitPlan subselect wrapping,
-- and an explicit WITH CHECK clause on users.tenant_isolation_users in case an
-- earlier schema-scoped test overwrote the policy via search_path.

DO $$
BEGIN
    IF EXISTS (
        SELECT 1 FROM information_schema.tables
        WHERE table_schema = current_schema() AND table_name = 'users'
    ) THEN
        ALTER TABLE users ENABLE ROW LEVEL SECURITY;
        ALTER TABLE users FORCE ROW LEVEL SECURITY;

        DROP POLICY IF EXISTS tenant_isolation_users ON users;
        CREATE POLICY tenant_isolation_users ON users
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
END $$;
