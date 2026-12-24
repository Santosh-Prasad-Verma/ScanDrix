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

-- 3. Drop redundant non-unique indexes on drixy_rules(organization_id):
-- uq_drixy_rules_org already enforces uniqueness and serves organization_id lookups.
DROP INDEX IF EXISTS public.idx_drixy_rules_org;
DROP INDEX IF EXISTS public.idx_drixy_rules_org_id;

-- 4. Partial / targeted indexes for bounded operational retention sweeps.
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
END $$;

COMMIT;
