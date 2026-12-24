-- scripts/data_quality_check.sql
-- Read-only data quality, RLS isolation, freshness, and operational health checks.
-- Safe to run against production via:
--   psql "$DATABASE_URL" -v ON_ERROR_STOP=1 -f scripts/data_quality_check.sql

-- 1. Tenant isolation gate: every RLS-enabled table in public must also have FORCE RLS.
--    Expected: 0 rows.
SELECT 'rls_missing_force' AS check_name,
       c.relname AS object_name,
       'CRITICAL' AS severity
FROM pg_class c
JOIN pg_namespace n ON n.oid = c.relnamespace
WHERE n.nspname = 'public'
  AND c.relrowsecurity
  AND NOT c.relforcerowsecurity
ORDER BY c.relname;

-- 2. DORA domain event uniqueness check (expected: duplicate_rows = 0 after migration 124 + dedup).
SELECT 'dora_rollup_duplicates' AS check_name,
       COUNT(*) AS total_rows,
       COUNT(DISTINCT (workspace_id, event_type, date_trunc('day', occurred_at AT TIME ZONE 'UTC'))) AS distinct_workspace_days,
       COUNT(*) - COUNT(DISTINCT (workspace_id, event_type, date_trunc('day', occurred_at AT TIME ZONE 'UTC'))) AS duplicate_rows
FROM public.warehouse_domain_events
WHERE event_type = 'dora.metrics.rollup';

-- 3. Outbox freshness and retention backlog.
SELECT 'outbox_health' AS check_name,
       status,
       COUNT(*) AS row_count,
       pg_size_pretty(COALESCE(SUM(pg_column_size(payload)), 0)::bigint) AS payload_bytes,
       MIN(created_at) AS oldest_created_at,
       COUNT(*) FILTER (WHERE status = 'PENDING' AND created_at < now() - interval '5 minutes') AS stale_pending_gt_5m,
       COUNT(*) FILTER (WHERE status = 'PUBLISHED' AND COALESCE(published_at, created_at) < now() - interval '14 days') AS purgeable_gt_14d
FROM public.outbox_events
GROUP BY status
ORDER BY status;

-- 4. Stuck inbox records (expired PROCESSING leases or lingering RETRYING rows).
SELECT 'inbox_health' AS check_name,
       status,
       COUNT(*) AS row_count,
       MIN(processed_at) AS oldest_processed_at,
       COUNT(*) FILTER (WHERE status = 'PROCESSING' AND ((lease_expires_at IS NOT NULL AND lease_expires_at < now()) OR (lease_expires_at IS NULL AND processed_at < now() - interval '24 hours'))) AS expired_or_stale_leases,
       COUNT(*) FILTER (WHERE status = 'COMPLETED' AND processed_at < now() - interval '30 days') AS purgeable_gt_30d
FROM public.inbox_records
GROUP BY status
ORDER BY status;

-- 5. DORA materialized rollup freshness SLA (alert if > 12h old when PR events exist).
SELECT 'dora_rollup_freshness' AS check_name,
       (SELECT MAX(created_at) FROM public.analytics_pull_request_events) AS latest_pr_event_at,
       (SELECT MAX(calculated_at) FROM public.materialized_dora_daily_rollups) AS latest_rollup_at,
       EXTRACT(EPOCH FROM (now() - (SELECT MAX(calculated_at) FROM public.materialized_dora_daily_rollups))) / 3600.0 AS hours_since_last_rollup;

-- 6. Partition horizon check for analytics_pull_request_events (expect >= 12 future monthly partitions).
SELECT 'analytics_partition_horizon' AS check_name,
       COUNT(*) AS total_partitions,
       MAX(child.relname) AS latest_partition_name
FROM pg_inherits i
JOIN pg_class parent ON parent.oid = i.inhparent
JOIN pg_class child ON child.oid = i.inhrelid
JOIN pg_namespace n ON n.oid = parent.relnamespace
WHERE n.nspname = 'public'
  AND parent.relname = 'analytics_pull_request_events'
  AND child.relname <> 'analytics_pr_events_default';

-- 7. External warehouse sync watermark lag and error visibility.
SELECT 'warehouse_sync_status' AS check_name,
       workspace_id,
       warehouse_type,
       enabled,
       last_sync_at,
       last_watermark
FROM public.warehouse_configs
ORDER BY last_sync_at ASC NULLS FIRST;
