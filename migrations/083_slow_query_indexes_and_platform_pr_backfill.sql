-- ============================================================================
-- migrations/083_slow_query_indexes_and_platform_pr_backfill.sql
--
-- 1. Add missing composite/partial indexes for hot recurring queries observed
--    in pg_stat_statements (CLI session cleanup, active user counts, webhook
--    repo/secret lookups, DORA report aggregations, analytics PR event upserts).
-- 2. Backfill existing pull_request_reviews into platform_pull_requests and
--    analytics_pull_request_events using real persisted fields only (no
--    synthetic closed/merged timestamps or line counts).
-- ============================================================================

DO $$
DECLARE
    idx_spec TEXT[];
    idx_list TEXT[][] := ARRAY[
        ARRAY['cli_auth_sessions', 'idx_cli_auth_sessions_active_updated', '("updatedAt" ASC) WHERE status IN (''pending'', ''authorized'')'],
        ARRAY['users', 'idx_users_org_status', '(organization_id, status)'],
        ARRAY['tracked_repositories', 'idx_tracked_repos_provider_ns_active', '(provider, namespace_path, workspace_id) WHERE is_active = TRUE'],
        ARRAY['pull_request_reviews', 'idx_pr_reviews_created_repo_inc', '(created_at DESC, repository_id) INCLUDE (workspace_id, findings_count, author_username, state)'],
        ARRAY['code_findings', 'idx_code_findings_review_severity', '(review_id, severity, workspace_id)'],
        ARRAY['analytics_pull_request_events', 'idx_analytics_pr_events_ws_repo_pr', '(workspace_id, repository_id, pr_number, created_at DESC)']
    ];
BEGIN
    FOREACH idx_spec SLICE 1 IN ARRAY idx_list
    LOOP
        IF to_regclass('public.' || idx_spec[1]) IS NOT NULL THEN
            EXECUTE format(
                'CREATE INDEX IF NOT EXISTS %I ON public.%I %s',
                idx_spec[2], idx_spec[1], idx_spec[3]
            );
        END IF;
    END LOOP;
END $$;

-- Idempotent backfill of existing pull_request_reviews into platform_pull_requests
-- and analytics_pull_request_events so Cockpit & PR Analytics reflect prior reviews.
DO $$
BEGIN
    PERFORM set_config('app.is_system_worker', 'true', true);

    IF to_regclass('public.platform_pull_requests') IS NOT NULL
       AND to_regclass('public.pull_request_reviews') IS NOT NULL
       AND to_regclass('public.tracked_repositories') IS NOT NULL THEN
        INSERT INTO public.platform_pull_requests (
            id, workspace_id, repository_id, number, title, status, merged,
            is_draft, provider, url, base_branch_ref, head_branch_ref,
            user_data, repository_data, total_added, total_deleted, total_changes,
            opened_at, closed_at, created_at, updated_at
        )
        SELECT DISTINCT ON (r.workspace_id, r.repository_id, r.pull_number)
            gen_random_uuid(),
            r.workspace_id,
            r.repository_id::text,
            r.pull_number,
            COALESCE(NULLIF(r.title, ''), 'PR #' || r.pull_number::text),
            'OPEN',
            FALSE,
            FALSE,
            UPPER(COALESCE(tr.provider, 'GITHUB')),
            CASE UPPER(COALESCE(tr.provider, 'GITHUB'))
                WHEN 'GITLAB' THEN 'https://gitlab.com/' || tr.namespace_path || '/-/merge_requests/' || r.pull_number::text
                WHEN 'BITBUCKET' THEN 'https://bitbucket.org/' || tr.namespace_path || '/pull-requests/' || r.pull_number::text
                ELSE 'https://github.com/' || tr.namespace_path || '/pull/' || r.pull_number::text
            END,
            COALESCE(tr.default_branch, ''),
            '',
            jsonb_build_object(
                'login', COALESCE(r.author_username, ''),
                'username', COALESCE(r.author_username, ''),
                'name', COALESCE(r.author_username, '')
            ),
            jsonb_build_object(
                'id', tr.id::text,
                'full_name', tr.namespace_path,
                'name', split_part(tr.namespace_path, '/', 2),
                'organizationName', split_part(tr.namespace_path, '/', 1)
            ),
            0,
            0,
            0,
            r.created_at,
            NULL,
            r.created_at,
            COALESCE(r.completed_at, r.created_at)
        FROM public.pull_request_reviews r
        JOIN public.tracked_repositories tr
          ON tr.id = r.repository_id
         AND tr.workspace_id = r.workspace_id
        WHERE r.pull_number > 0
        ORDER BY r.workspace_id, r.repository_id, r.pull_number, r.created_at ASC
        ON CONFLICT (workspace_id, repository_id, number) DO NOTHING;
    END IF;

    IF to_regclass('public.analytics_pull_request_events') IS NOT NULL
       AND to_regclass('public.pull_request_reviews') IS NOT NULL THEN
        INSERT INTO public.analytics_pull_request_events (
            id, workspace_id, repository_id, pr_number, pr_title,
            category, author_email, lines_added, lines_deleted, files_changed,
            turnaround_seconds, review_status, created_at, merged_at
        )
        SELECT
            gen_random_uuid(),
            sub.workspace_id,
            sub.repository_id,
            sub.pull_number,
            COALESCE(NULLIF(sub.title, ''), 'PR #' || sub.pull_number::text),
            CASE
                WHEN LOWER(COALESCE(sub.title, '')) ~ '(fix|bug|hotfix)' THEN 'bug_fix'
                WHEN LOWER(COALESCE(sub.title, '')) ~ '(sec|cve|auth)' THEN 'security'
                WHEN LOWER(COALESCE(sub.title, '')) ~ '(refactor|cleanup)' THEN 'refactor'
                ELSE 'feature'
            END,
            COALESCE(sub.author_username, ''),
            0,
            0,
            0,
            CASE
                WHEN sub.completed_at IS NOT NULL AND sub.completed_at >= sub.created_at
                    THEN GREATEST(0, EXTRACT(EPOCH FROM (sub.completed_at - sub.created_at))::int)
                ELSE NULL
            END,
            CASE
                WHEN sub.state = 'FAILED' THEN 'CHANGES_REQUESTED'
                WHEN sub.has_crit_high THEN 'CHANGES_REQUESTED'
                WHEN sub.state IN ('COMPLETED', 'APPROVED') THEN 'APPROVED'
                ELSE 'PENDING'
            END,
            sub.created_at,
            NULL
        FROM (
            SELECT DISTINCT ON (r.workspace_id, r.repository_id, r.pull_number)
                r.workspace_id,
                r.repository_id,
                r.pull_number,
                r.title,
                r.author_username,
                r.state,
                r.created_at,
                r.completed_at,
                EXISTS (
                    SELECT 1
                    FROM public.code_findings cf
                    WHERE cf.review_id = r.id
                      AND UPPER(cf.severity) IN ('CRITICAL', 'HIGH')
                ) AS has_crit_high
            FROM public.pull_request_reviews r
            WHERE r.pull_number > 0
            ORDER BY r.workspace_id, r.repository_id, r.pull_number, r.created_at DESC
        ) sub
        WHERE NOT EXISTS (
            SELECT 1
            FROM public.analytics_pull_request_events e
            WHERE e.workspace_id = sub.workspace_id
              AND e.repository_id = sub.repository_id
              AND e.pr_number = sub.pull_number
        );
    END IF;
END $$;

ANALYZE public.workspaces;
ANALYZE public.users;
ANALYZE public.cli_auth_sessions;
ANALYZE public.tracked_repositories;
ANALYZE public.pull_request_reviews;
ANALYZE public.code_findings;
ANALYZE public.platform_pull_requests;
ANALYZE public.analytics_pull_request_events;
