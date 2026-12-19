-- migrations/116_db_hardening_rls_vectors_indexes_partitions.sql
-- Remediates DB-001 (system-worker RLS GUC mismatch on 113/114/115), DB-002 (nullable security_memory.embedding + zero-vector cleanup),
-- DB-008 (2027-2028 analytics_pull_request_events partitions), and DB-009 (stripe_webhook_events RLS, unused HNSW drop, missing FK indexes).

BEGIN;

-- 1. DB-001: Replace app.bypass_rls with (SELECT pg_catalog.current_setting('app.is_system_worker', true)) = 'true'
-- on chat_workspace_bindings (113), effect_oracle_oob_tokens (114), and sso_domain_verifications (115),
-- plus ensure scandrix_runtime and scandrix_app hold table privileges.
DO $$
DECLARE
    tbl TEXT;
BEGIN
    FOREACH tbl IN ARRAY ARRAY[
        'chat_workspace_bindings',
        'effect_oracle_oob_tokens',
        'sso_domain_verifications'
    ]
    LOOP
        IF to_regclass('public.' || tbl) IS NULL THEN
            CONTINUE;
        END IF;

        IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'scandrix_app') THEN
            EXECUTE format('GRANT SELECT, INSERT, UPDATE, DELETE ON public.%I TO scandrix_app', tbl);
        END IF;
        IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'scandrix_runtime') THEN
            EXECUTE format('GRANT SELECT, INSERT, UPDATE, DELETE ON public.%I TO scandrix_runtime', tbl);
        END IF;

        EXECUTE format('ALTER TABLE public.%I ENABLE ROW LEVEL SECURITY', tbl);
        EXECUTE format('ALTER TABLE public.%I FORCE ROW LEVEL SECURITY', tbl);
        EXECUTE format('DROP POLICY IF EXISTS app_tenant_isolation_policy ON public.%I', tbl);
        EXECUTE format($pol$
            CREATE POLICY app_tenant_isolation_policy ON public.%I
                AS PERMISSIVE FOR ALL
                USING (
                    (SELECT pg_catalog.current_setting('app.is_system_worker', true)) = 'true'
                    OR workspace_id = (SELECT public.scandrix_current_tenant_id())
                )
                WITH CHECK (
                    (SELECT pg_catalog.current_setting('app.is_system_worker', true)) = 'true'
                    OR workspace_id = (SELECT public.scandrix_current_tenant_id())
                )
        $pol$, tbl);
    END LOOP;
END $$;

-- 2. DB-009: Enable strict FORCE RLS on stripe_webhook_events for system worker execution
DO $$
BEGIN
    IF to_regclass('public.stripe_webhook_events') IS NOT NULL THEN
        ALTER TABLE public.stripe_webhook_events ENABLE ROW LEVEL SECURITY;
        ALTER TABLE public.stripe_webhook_events FORCE ROW LEVEL SECURITY;
        DROP POLICY IF EXISTS stripe_webhook_events_system_only ON public.stripe_webhook_events;
        CREATE POLICY stripe_webhook_events_system_only ON public.stripe_webhook_events
            AS PERMISSIVE FOR ALL
            USING ((SELECT pg_catalog.current_setting('app.is_system_worker', true)) = 'true')
            WITH CHECK ((SELECT pg_catalog.current_setting('app.is_system_worker', true)) = 'true');
    END IF;
END $$;

-- 3. DB-009: Drop unused HNSW index on verify_findings.dedup_embedding (zero <=> queries exist)
DROP INDEX IF EXISTS public.idx_verify_findings_dedup_embedding_hnsw;

-- 4. DB-002: Allow NULL embeddings in security_memory and scrub existing zero-norm vectors (cosine NaN hazard)
DO $$
BEGIN
    IF to_regclass('public.security_memory') IS NOT NULL THEN
        ALTER TABLE public.security_memory ALTER COLUMN embedding DROP NOT NULL;
        UPDATE public.security_memory
        SET embedding = NULL
        WHERE embedding = array_fill(0.0::real, ARRAY[1536])::halfvec;
    END IF;
END $$;

-- 5. DB-008: Pre-create monthly partitions for 2027 and 2028 on analytics_pull_request_events with FORCE RLS
DO $$
DECLARE
    yr INT;
    mo INT;
    part_name TEXT;
    start_ts TIMESTAMPTZ;
    end_ts TIMESTAMPTZ;
BEGIN
    IF to_regclass('public.analytics_pull_request_events') IS NULL THEN
        RETURN;
    END IF;

    FOREACH yr IN ARRAY ARRAY[2027, 2028]
    LOOP
        FOR mo IN 1..12
        LOOP
            part_name := format('analytics_pr_events_%s_%s', yr, lpad(mo::text, 2, '0'));
            start_ts := make_timestamptz(yr, mo, 1, 0, 0, 0, 'UTC');
            end_ts := start_ts + INTERVAL '1 month';

            IF to_regclass('public.' || part_name) IS NULL THEN
                EXECUTE format(
                    'CREATE TABLE public.%I PARTITION OF public.analytics_pull_request_events FOR VALUES FROM (%L) TO (%L)',
                    part_name, start_ts, end_ts
                );
            END IF;

            IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'anon') THEN
                EXECUTE format('REVOKE ALL ON public.%I FROM anon', part_name);
            END IF;
            IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'authenticated') THEN
                EXECUTE format('REVOKE ALL ON public.%I FROM authenticated', part_name);
            END IF;
            IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'scandrix_app') THEN
                EXECUTE format('GRANT SELECT, INSERT, UPDATE, DELETE ON public.%I TO scandrix_app', part_name);
            END IF;
            IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'scandrix_runtime') THEN
                EXECUTE format('GRANT SELECT, INSERT, UPDATE, DELETE ON public.%I TO scandrix_runtime', part_name);
            END IF;

            EXECUTE format('ALTER TABLE public.%I ENABLE ROW LEVEL SECURITY', part_name);
            EXECUTE format('ALTER TABLE public.%I FORCE ROW LEVEL SECURITY', part_name);
            EXECUTE format('DROP POLICY IF EXISTS tenant_isolation_analytics_pr_events ON public.%I', part_name);
            EXECUTE format($pol$
                CREATE POLICY tenant_isolation_analytics_pr_events ON public.%I
                    AS PERMISSIVE FOR ALL
                    USING (
                        (SELECT pg_catalog.current_setting('app.is_system_worker', true)) = 'true'
                        OR (
                            NULLIF((SELECT pg_catalog.current_setting('app.current_tenant_id', true)), '') IS NOT NULL
                            AND workspace_id = NULLIF((SELECT pg_catalog.current_setting('app.current_tenant_id', true)), '')::uuid
                        )
                    )
                    WITH CHECK (
                        (SELECT pg_catalog.current_setting('app.is_system_worker', true)) = 'true'
                        OR (
                            NULLIF((SELECT pg_catalog.current_setting('app.current_tenant_id', true)), '') IS NOT NULL
                            AND workspace_id = NULLIF((SELECT pg_catalog.current_setting('app.current_tenant_id', true)), '')::uuid
                        )
                    )
            $pol$, part_name);
        END LOOP;
    END LOOP;
END $$;

-- 6. DB-009: Dynamically ensure every single-column FK in public schema has a leading B-tree index
DO $$
DECLARE
    fk_rec RECORD;
    has_idx BOOLEAN;
    idx_name TEXT;
BEGIN
    FOR fk_rec IN
        SELECT
            c.conname,
            cl.relname AS table_name,
            att.attname AS column_name,
            att.attnum AS attnum
        FROM pg_constraint c
        JOIN pg_class cl ON cl.oid = c.conrelid
        JOIN pg_namespace ns ON ns.oid = cl.relnamespace
        JOIN pg_attribute att ON att.attrelid = cl.oid AND att.attnum = c.conkey[1] AND NOT att.attisdropped
        WHERE c.contype = 'f'
          AND ns.nspname = 'public'
          AND array_length(c.conkey, 1) = 1
          AND cl.relkind IN ('r', 'p')
    LOOP
        SELECT EXISTS (
            SELECT 1
            FROM pg_index ix
            JOIN pg_class ic ON ic.oid = ix.indrelid
            WHERE ix.indrelid = ('public.' || quote_ident(fk_rec.table_name))::regclass
              AND ix.indisvalid
              AND ix.indkey[0] = fk_rec.attnum
        ) INTO has_idx;

        IF NOT has_idx THEN
            idx_name := left(format('idx_fk_%s_%s', fk_rec.table_name, fk_rec.column_name), 60);
            EXECUTE format(
                'CREATE INDEX IF NOT EXISTS %I ON public.%I (%I)',
                idx_name, fk_rec.table_name, fk_rec.column_name
            );
        END IF;
    END LOOP;
END $$;

COMMIT;
