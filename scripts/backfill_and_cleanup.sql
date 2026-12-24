-- scripts/backfill_and_cleanup.sql
-- Safe DRY-RUN preview by default. Every mutating statement is commented out
-- so operators must explicitly opt in after taking a backup/PITR snapshot and
-- confirming stale worker replicas are stopped.

-- ═══════════════════════════════════════════════════════════════════════════
-- 1. PREVIEW: Historical duplicate dora.metrics.rollup rows (keeps newest/day)
-- ═══════════════════════════════════════════════════════════════════════════
WITH ranked AS (
    SELECT id,
           ROW_NUMBER() OVER (
               PARTITION BY workspace_id, event_type, date_trunc('day', occurred_at AT TIME ZONE 'UTC')
               ORDER BY occurred_at DESC, created_at DESC, id DESC
           ) AS rn
    FROM public.warehouse_domain_events
    WHERE event_type = 'dora.metrics.rollup'
)
SELECT 'preview_dora_rollup_duplicates_to_delete' AS step,
       COUNT(*) AS duplicate_rows
FROM ranked
WHERE rn > 1;

/*
-- OPT-IN EXECUTION (run only after verifying preview count above matches expectation):
BEGIN;
SET LOCAL app.is_system_worker = 'true';
WITH ranked AS (
    SELECT id,
           ROW_NUMBER() OVER (
               PARTITION BY workspace_id, event_type, date_trunc('day', occurred_at AT TIME ZONE 'UTC')
               ORDER BY occurred_at DESC, created_at DESC, id DESC
           ) AS rn
    FROM public.warehouse_domain_events
    WHERE event_type = 'dora.metrics.rollup'
)
DELETE FROM public.warehouse_domain_events w
USING ranked r
WHERE w.id = r.id
  AND r.rn > 1;
COMMIT;
*/

-- ═══════════════════════════════════════════════════════════════════════════
-- 2. PREVIEW: Multi-day DORA rollup backfill window
-- ═══════════════════════════════════════════════════════════════════════════
SELECT 'preview_dora_backfill_range' AS step,
       date_trunc('day', MIN(created_at) AT TIME ZONE 'UTC')::date AS min_utc_day,
       date_trunc('day', MAX(created_at) AT TIME ZONE 'UTC')::date AS max_utc_day,
       COUNT(*) AS total_events
FROM public.analytics_pull_request_events;

/*
-- OPT-IN EXECUTION: Backfill materialized_dora_daily_rollups across all historical PR event days.
BEGIN;
SET LOCAL app.is_system_worker = 'true';
WITH daily_stats AS (
    SELECT
        workspace_id,
        repository_id,
        date_trunc('day', created_at AT TIME ZONE 'UTC')::date AS rollup_day,
        COUNT(*) AS total_prs,
        COUNT(CASE WHEN review_status = 'MERGED' THEN 1 END) AS merged_count,
        PERCENTILE_CONT(0.50) WITHIN GROUP (ORDER BY turnaround_seconds) FILTER (WHERE turnaround_seconds IS NOT NULL) AS p50_turnaround,
        PERCENTILE_CONT(0.90) WITHIN GROUP (ORDER BY turnaround_seconds) FILTER (WHERE turnaround_seconds IS NOT NULL) AS p90_turnaround,
        COUNT(CASE WHEN category IN ('bug_fix', 'hotfix') THEN 1 END)::float8 / NULLIF(COUNT(*), 0)::float8 AS failure_rate,
        AVG(turnaround_seconds) FILTER (WHERE category IN ('bug_fix', 'hotfix')) AS mttr
    FROM public.analytics_pull_request_events
    GROUP BY workspace_id, repository_id, date_trunc('day', created_at AT TIME ZONE 'UTC')::date
)
INSERT INTO public.materialized_dora_daily_rollups (
    id, workspace_id, repository_id, rollup_date,
    deployment_frequency, lead_time_seconds, lead_time_p90_seconds,
    change_failure_rate, mttr_seconds, total_reviews, calculated_at
)
SELECT
    gen_random_uuid(),
    ds.workspace_id,
    ds.repository_id,
    ds.rollup_day,
    ds.merged_count::float8,
    ds.p50_turnaround,
    ds.p90_turnaround,
    ds.failure_rate,
    ds.mttr,
    ds.total_prs,
    now()
FROM daily_stats ds
ON CONFLICT (workspace_id, COALESCE(repository_id, '00000000-0000-0000-0000-000000000000'::uuid), rollup_date)
DO UPDATE SET
    deployment_frequency = EXCLUDED.deployment_frequency,
    lead_time_seconds = EXCLUDED.lead_time_seconds,
    lead_time_p90_seconds = EXCLUDED.lead_time_p90_seconds,
    change_failure_rate = EXCLUDED.change_failure_rate,
    mttr_seconds = EXCLUDED.mttr_seconds,
    total_reviews = EXCLUDED.total_reviews,
    calculated_at = now();
COMMIT;
*/

-- ═══════════════════════════════════════════════════════════════════════════
-- 3. PREVIEW: Stuck inbox_records & future partition provisioning
-- ═══════════════════════════════════════════════════════════════════════════
SELECT 'preview_stuck_inbox_records' AS step,
       consumer_id,
       status,
       COUNT(*) AS row_count,
       MIN(processed_at) AS oldest_processed_at,
       MAX(lease_expires_at) AS latest_lease_expires_at
FROM public.inbox_records
WHERE status IN ('PROCESSING', 'RETRYING')
GROUP BY consumer_id, status
ORDER BY row_count DESC;

/*
-- OPT-IN EXECUTION (outside transaction block):
-- Ensure 18 months of future monthly partitions exist with FORCE RLS:
SELECT public.ensure_analytics_pr_events_partitions(18);

-- Reclaim space and refresh planner stats after RetentionPurgeCron drains expired rows:
VACUUM (ANALYZE) public.outbox_events;
VACUUM (ANALYZE) public.inbox_records;
VACUUM (ANALYZE) public.review_stage_checkpoints;
VACUUM (ANALYZE) public.warehouse_domain_events;
*/
