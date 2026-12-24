-- migrations/124_data_eng_rls_and_index_hygiene.sql
-- Hardens remaining FORCE ROW LEVEL SECURITY gaps (13 analytics_pr_events partitions,
-- organizations, schema_migrations), drops dead/redundant indexes confirmed via
-- pg_stat_user_indexes + EXPLAIN, and adds partial indexes to keep retention sweeps O(log N).

BEGIN;

-- 1. Enable FORCE ROW LEVEL SECURITY on all remaining RLS-enabled tables in public
-- (matches migration 116, which already forced RLS on 2027-2028 partitions).
DO $$
DECLARE
    tbl TEXT;
BEGIN
    FOREACH tbl IN ARRAY ARRAY[
        'analytics_pr_events_2026_01',
        'analytics_pr_events_2026_02',
        'analytics_pr_events_2026_03',
        'analytics_pr_events_2026_04',
        'analytics_pr_events_2026_05',
        'analytics_pr_events_2026_06',
        'analytics_pr_events_2026_07',
        'analytics_pr_events_2026_08',
        'analytics_pr_events_2026_09',
        'analytics_pr_events_2026_10',
        'analytics_pr_events_2026_11',
        'analytics_pr_events_2026_12',
        'analytics_pr_events_default',
        'organizations',
        'schema_migrations'
    ]
    LOOP
        IF to_regclass('public.' || tbl) IS NOT NULL THEN
            EXECUTE format('ALTER TABLE public.%I ENABLE ROW LEVEL SECURITY', tbl);
            EXECUTE format('ALTER TABLE public.%I FORCE ROW LEVEL SECURITY', tbl);
        END IF;
    END LOOP;
END $$;

-- 2. Drop dead outbox relay index from migration 080 (2,048 kB, idx_scan = 0):
-- predicate WHERE dead_lettered_at IS NULL includes all PUBLISHED rows, while
-- outbox_repository.go queries status IN ('PENDING','PROCESSING') ORDER BY created_at ASC
-- (served by idx_outbox_events_active_created, confirmed via EXPLAIN).
DROP INDEX IF EXISTS public.idx_outbox_relay_pending;

-- 3. Drop redundant non-unique indexes:
--    - drixy_rules: uq_drixy_rules_org already enforces uniqueness and serves organization_id lookups.
--    - pull_request_reviews: idx_reviews_workspace_repo is a strict prefix of idx_pr_reviews_workspace_repo.
DROP INDEX IF EXISTS public.idx_drixy_rules_org;
DROP INDEX IF EXISTS public.idx_drixy_rules_org_id;
DROP INDEX IF EXISTS public.idx_reviews_workspace_repo;

-- 4. Partial / targeted indexes for bounded operational retention sweeps and token-usage analytics.
DO $$
BEGIN
    IF to_regclass('public.outbox_events') IS NOT NULL THEN
        CREATE INDEX IF NOT EXISTS idx_outbox_events_published_age
            ON public.outbox_events (COALESCE(published_at, created_at))
            WHERE status = 'PUBLISHED';
    END IF;

    IF to_regclass('public.inbox_records') IS NOT NULL THEN
        CREATE INDEX IF NOT EXISTS idx_inbox_records_completed_age
            ON public.inbox_records (processed_at)
            WHERE status = 'COMPLETED';
    END IF;

    IF to_regclass('public.review_stage_checkpoints') IS NOT NULL THEN
        CREATE INDEX IF NOT EXISTS idx_review_stage_checkpoints_created_at
            ON public.review_stage_checkpoints (created_at);
    END IF;

    IF to_regclass('public.token_usage_records') IS NOT NULL THEN
        CREATE INDEX IF NOT EXISTS idx_token_usage_ws_byok_created
            ON public.token_usage_records (workspace_id, is_byok, created_at);
    END IF;
END $$;

-- 5. Automated partition provisioning helper for analytics_pull_request_events
-- so future monthly partitions always inherit FORCE RLS and least-privilege grants.
CREATE OR REPLACE FUNCTION public.ensure_analytics_pr_events_partitions(months_ahead INT DEFAULT 18)
RETURNS INT
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = public, pg_catalog
AS $$
DECLARE
    i INT;
    part_start TIMESTAMPTZ;
    part_end TIMESTAMPTZ;
    part_name TEXT;
    created_count INT := 0;
    base_month TIMESTAMPTZ := date_trunc('month', now() AT TIME ZONE 'UTC') AT TIME ZONE 'UTC';
BEGIN
    IF to_regclass('public.analytics_pull_request_events') IS NULL THEN
        RETURN 0;
    END IF;

    IF months_ahead < 1 THEN
        months_ahead := 1;
    ELSIF months_ahead > 36 THEN
        months_ahead := 36;
    END IF;

    FOR i IN 0..months_ahead LOOP
        part_start := base_month + make_interval(months => i);
        part_end := base_month + make_interval(months => i + 1);
        part_name := format('analytics_pr_events_%s', to_char(part_start AT TIME ZONE 'UTC', 'YYYY_MM'));

        IF to_regclass('public.' || part_name) IS NULL THEN
            EXECUTE format(
                'CREATE TABLE public.%I PARTITION OF public.analytics_pull_request_events FOR VALUES FROM (%L) TO (%L)',
                part_name, part_start, part_end
            );
            created_count := created_count + 1;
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
                    OR workspace_id = (SELECT public.scandrix_current_tenant_id())
                )
                WITH CHECK (
                    (SELECT pg_catalog.current_setting('app.is_system_worker', true)) = 'true'
                    OR workspace_id = (SELECT public.scandrix_current_tenant_id())
                )
        $pol$, part_name);
    END LOOP;

    RETURN created_count;
END $$;

REVOKE ALL ON FUNCTION public.ensure_analytics_pr_events_partitions(INT) FROM PUBLIC;
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'anon') THEN
        REVOKE ALL ON FUNCTION public.ensure_analytics_pr_events_partitions(INT) FROM anon;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'authenticated') THEN
        REVOKE ALL ON FUNCTION public.ensure_analytics_pr_events_partitions(INT) FROM authenticated;
    END IF;
END $$;

COMMIT;
