-- Migration 082: Supabase Security & Performance Advisor Cleanup
-- Resolves actionable advisor lints in the active schema (public in production):
--   1. Pin search_path on set_users_canonical_email() (0011_function_search_path_mutable)
--   2. Add missing FK covering indexes on email_change_tokens & trial_extension_requests (0001_unindexed_foreign_keys)
--   3. Wrap current_setting() calls in (SELECT ...) InitPlans on 078/079 RLS policies (0003_auth_rls_initplan)
--   4. Consolidate overlapping permissive RLS policies (0006_multiple_permissive_policies)
--   5. Drop duplicate indexes safely when canonical indexes/PKs exist (0009_duplicate_index)

-- 1. Pin immutable search_path on canonical email normalization trigger function
DO $$
BEGIN
    IF EXISTS (
        SELECT 1
        FROM pg_proc p
        JOIN pg_namespace n ON n.oid = p.pronamespace
        WHERE n.nspname = current_schema()
          AND p.proname = 'set_users_canonical_email'
          AND p.pronargs = 0
    ) THEN
        EXECUTE format(
            'ALTER FUNCTION %I.set_users_canonical_email() SET search_path = pg_catalog',
            current_schema()
        );
    END IF;
END $$;

-- 2. Add covering indexes for unindexed foreign keys
DO $$
BEGIN
    IF EXISTS (
        SELECT 1 FROM information_schema.tables
        WHERE table_schema = current_schema() AND table_name = 'email_change_tokens'
    ) THEN
        CREATE INDEX IF NOT EXISTS idx_email_change_tokens_workspace_id
            ON email_change_tokens (workspace_id);
    END IF;

    IF EXISTS (
        SELECT 1 FROM information_schema.tables
        WHERE table_schema = current_schema() AND table_name = 'trial_extension_requests'
    ) THEN
        CREATE INDEX IF NOT EXISTS idx_trial_extension_requests_requested_by
            ON trial_extension_requests (requested_by);
    END IF;
END $$;

-- 3. Convert per-row current_setting() RLS checks into single-evaluation InitPlans
DO $$
BEGIN
    IF EXISTS (
        SELECT 1 FROM pg_policies
        WHERE schemaname = current_schema()
          AND tablename = 'email_change_tokens'
          AND policyname = 'p_email_change_tokens_rls'
    ) THEN
        ALTER POLICY p_email_change_tokens_rls ON email_change_tokens
            USING (
                (SELECT pg_catalog.current_setting('app.is_system_worker', true)) = 'true'
                OR workspace_id = (SELECT NULLIF(pg_catalog.current_setting('app.current_tenant_id', true), '')::uuid)
            )
            WITH CHECK (
                (SELECT pg_catalog.current_setting('app.is_system_worker', true)) = 'true'
                OR workspace_id = (SELECT NULLIF(pg_catalog.current_setting('app.current_tenant_id', true), '')::uuid)
            );
    END IF;

    IF EXISTS (
        SELECT 1 FROM pg_policies
        WHERE schemaname = current_schema()
          AND tablename = 'email_verification_tokens'
          AND policyname = 'email_verification_tokens_policy'
    ) THEN
        ALTER POLICY email_verification_tokens_policy ON email_verification_tokens
            USING (
                (SELECT pg_catalog.current_setting('app.is_system_worker', true)) = 'true'
                OR user_id = (SELECT NULLIF(pg_catalog.current_setting('app.current_user_id', true), '')::uuid)
            )
            WITH CHECK (
                (SELECT pg_catalog.current_setting('app.is_system_worker', true)) = 'true'
                OR user_id = (SELECT NULLIF(pg_catalog.current_setting('app.current_user_id', true), '')::uuid)
            );
    END IF;

    IF EXISTS (
        SELECT 1 FROM pg_policies
        WHERE schemaname = current_schema()
          AND tablename = 'trial_extension_requests'
          AND policyname = 'p_trial_extension_requests_rls'
    ) THEN
        ALTER POLICY p_trial_extension_requests_rls ON trial_extension_requests
            USING (
                (SELECT pg_catalog.current_setting('app.is_system_worker', true)) = 'true'
                OR workspace_id = (SELECT NULLIF(pg_catalog.current_setting('app.current_tenant_id', true), '')::uuid)
            )
            WITH CHECK (
                (SELECT pg_catalog.current_setting('app.is_system_worker', true)) = 'true'
                OR workspace_id = (SELECT NULLIF(pg_catalog.current_setting('app.current_tenant_id', true), '')::uuid)
            );
    END IF;

    IF EXISTS (
        SELECT 1 FROM pg_policies
        WHERE schemaname = current_schema()
          AND tablename = 'trial_payment_fingerprints'
          AND policyname = 'p_trial_payment_fingerprints_rls'
    ) THEN
        ALTER POLICY p_trial_payment_fingerprints_rls ON trial_payment_fingerprints
            USING (
                (SELECT pg_catalog.current_setting('app.is_system_worker', true)) = 'true'
                OR workspace_id = (SELECT NULLIF(pg_catalog.current_setting('app.current_tenant_id', true), '')::uuid)
            )
            WITH CHECK (
                (SELECT pg_catalog.current_setting('app.is_system_worker', true)) = 'true'
                OR workspace_id = (SELECT NULLIF(pg_catalog.current_setting('app.current_tenant_id', true), '')::uuid)
            );
    END IF;
END $$;

-- 4. Consolidate overlapping permissive RLS policies without changing access semantics
DO $$
DECLARE
    has_outbox_tenant_id BOOLEAN;
    outbox_expr TEXT;
BEGIN
    -- billing_coupons: keep read_only for SELECT, split system_write to INSERT/UPDATE/DELETE
    IF EXISTS (
        SELECT 1 FROM information_schema.tables
        WHERE table_schema = current_schema() AND table_name = 'billing_coupons'
    ) THEN
        DROP POLICY IF EXISTS billing_coupons_system_write ON billing_coupons;
        DROP POLICY IF EXISTS billing_coupons_system_insert ON billing_coupons;
        DROP POLICY IF EXISTS billing_coupons_system_update ON billing_coupons;
        DROP POLICY IF EXISTS billing_coupons_system_delete ON billing_coupons;

        CREATE POLICY billing_coupons_system_insert ON billing_coupons
            FOR INSERT
            WITH CHECK ((SELECT pg_catalog.current_setting('app.is_system_worker', true)) = 'true');
        CREATE POLICY billing_coupons_system_update ON billing_coupons
            FOR UPDATE
            USING ((SELECT pg_catalog.current_setting('app.is_system_worker', true)) = 'true')
            WITH CHECK ((SELECT pg_catalog.current_setting('app.is_system_worker', true)) = 'true');
        CREATE POLICY billing_coupons_system_delete ON billing_coupons
            FOR DELETE
            USING ((SELECT pg_catalog.current_setting('app.is_system_worker', true)) = 'true');
    END IF;

    -- plan_configurations: keep read_only for SELECT, split system_write to INSERT/UPDATE/DELETE
    IF EXISTS (
        SELECT 1 FROM information_schema.tables
        WHERE table_schema = current_schema() AND table_name = 'plan_configurations'
    ) THEN
        DROP POLICY IF EXISTS plan_configurations_system_write ON plan_configurations;
        DROP POLICY IF EXISTS plan_configurations_system_insert ON plan_configurations;
        DROP POLICY IF EXISTS plan_configurations_system_update ON plan_configurations;
        DROP POLICY IF EXISTS plan_configurations_system_delete ON plan_configurations;

        CREATE POLICY plan_configurations_system_insert ON plan_configurations
            FOR INSERT
            WITH CHECK ((SELECT pg_catalog.current_setting('app.is_system_worker', true)) = 'true');
        CREATE POLICY plan_configurations_system_update ON plan_configurations
            FOR UPDATE
            USING ((SELECT pg_catalog.current_setting('app.is_system_worker', true)) = 'true')
            WITH CHECK ((SELECT pg_catalog.current_setting('app.is_system_worker', true)) = 'true');
        CREATE POLICY plan_configurations_system_delete ON plan_configurations
            FOR DELETE
            USING ((SELECT pg_catalog.current_setting('app.is_system_worker', true)) = 'true');
    END IF;

    -- billing_transactions: drop billing_system_lookup ONLY when tenant_isolation_billing_tx already permits app.is_system_worker (via 076)
    IF EXISTS (
        SELECT 1 FROM pg_policies
        WHERE schemaname = current_schema()
          AND tablename = 'billing_transactions'
          AND policyname = 'tenant_isolation_billing_tx'
          AND qual ILIKE '%app.is_system_worker%'
    ) THEN
        DROP POLICY IF EXISTS billing_system_lookup ON billing_transactions;
    END IF;

    -- organization_billing_seats: drop billing_system_maintenance ONLY when tenant_isolation_billing_seats already permits app.is_system_worker (via 076)
    IF EXISTS (
        SELECT 1 FROM pg_policies
        WHERE schemaname = current_schema()
          AND tablename = 'organization_billing_seats'
          AND policyname = 'tenant_isolation_billing_seats'
          AND qual ILIKE '%app.is_system_worker%'
    ) THEN
        DROP POLICY IF EXISTS billing_system_maintenance ON organization_billing_seats;
    END IF;

    -- drixy_embedding_vectors: tenant_isolation_embeddings is an identical duplicate of tenant_isolation_drixy_embeddings
    IF EXISTS (
        SELECT 1 FROM pg_policies
        WHERE schemaname = current_schema()
          AND tablename = 'drixy_embedding_vectors'
          AND policyname = 'tenant_isolation_drixy_embeddings'
    ) THEN
        DROP POLICY IF EXISTS tenant_isolation_embeddings ON drixy_embedding_vectors;
    END IF;

    -- outbox_events: merge relay worker, tenant_id isolation, and workspace_id isolation into one policy
    IF EXISTS (
        SELECT 1 FROM information_schema.tables
        WHERE table_schema = current_schema() AND table_name = 'outbox_events'
    ) THEN
        SELECT EXISTS (
            SELECT 1 FROM information_schema.columns
            WHERE table_schema = current_schema() AND table_name = 'outbox_events' AND column_name = 'tenant_id'
        ) INTO has_outbox_tenant_id;

        IF has_outbox_tenant_id THEN
            outbox_expr := format(
                '((SELECT pg_catalog.current_setting(''app.is_system_worker'', true)) = ''true'' OR (SELECT pg_catalog.current_setting(''app.outbox_relay_mode'', true)) = ''true'' OR workspace_id = (SELECT %I.scandrix_current_tenant_id()) OR tenant_id = (SELECT %I.scandrix_current_tenant_id()))',
                current_schema(),
                current_schema()
            );
        ELSE
            outbox_expr := format(
                '((SELECT pg_catalog.current_setting(''app.is_system_worker'', true)) = ''true'' OR (SELECT pg_catalog.current_setting(''app.outbox_relay_mode'', true)) = ''true'' OR workspace_id = (SELECT %I.scandrix_current_tenant_id()))',
                current_schema()
            );
        END IF;

        DROP POLICY IF EXISTS outbox_relay_worker_policy ON outbox_events;
        DROP POLICY IF EXISTS outbox_tenant_isolation_policy ON outbox_events;
        DROP POLICY IF EXISTS tenant_isolation_outbox ON outbox_events;

        EXECUTE format(
            'CREATE POLICY tenant_isolation_outbox ON outbox_events FOR ALL USING %s WITH CHECK %s',
            outbox_expr,
            outbox_expr
        );
    END IF;
END $$;

-- 5. Drop duplicate indexes when their canonical sibling index or PK exists
DO $$
BEGIN
    IF EXISTS (
        SELECT 1 FROM pg_indexes
        WHERE schemaname = current_schema() AND tablename = 'cli_auth_sessions' AND indexname = 'idx_cli_auth_sessions_device_code'
    ) THEN
        DROP INDEX IF EXISTS idx_cli_auth_sessions_device;
    END IF;

    IF EXISTS (
        SELECT 1 FROM pg_indexes
        WHERE schemaname = current_schema() AND tablename = 'cli_auth_sessions' AND indexname = 'idx_cli_auth_sessions_user_code'
    ) THEN
        DROP INDEX IF EXISTS idx_cli_auth_sessions_user;
    END IF;

    IF EXISTS (
        SELECT 1 FROM pg_indexes
        WHERE schemaname = current_schema() AND tablename = 'drixy_rules' AND indexname = 'idx_drixy_rules_org_id'
    ) THEN
        DROP INDEX IF EXISTS idx_drixy_rules_org;
    END IF;

    IF EXISTS (
        SELECT 1 FROM pg_indexes
        WHERE schemaname = current_schema() AND tablename = 'drixy_rules' AND indexname = 'idx_drixy_rules_jsonb_gin'
    ) THEN
        DROP INDEX IF EXISTS idx_drixy_rules_gin;
    END IF;

    IF EXISTS (
        SELECT 1 FROM pg_indexes
        WHERE schemaname = current_schema() AND tablename = 'teams' AND indexname = 'teams_pkey'
    ) THEN
        DROP INDEX IF EXISTS idx_teams_id;
    END IF;
END $$;
