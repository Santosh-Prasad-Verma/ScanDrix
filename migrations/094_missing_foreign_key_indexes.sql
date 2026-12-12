-- ============================================================================
-- migrations/094_missing_foreign_key_indexes.sql
--
-- Ensures covering B-tree indexes exist on all 28 audited foreign-key columns
-- without creating duplicate indexes where a valid leading-column index
-- (including composite indexes starting with that FK column) is already present.
-- ============================================================================

DO $mig094$
DECLARE
    fk_spec   TEXT[];
    tbl_name  TEXT;
    col_name  TEXT;
    idx_name  TEXT;
    has_idx   BOOLEAN;
    fk_list   TEXT[][] := ARRAY[
        ARRAY['pull_request_reviews',           'repository_id',    'idx_pull_request_reviews_repo_id'],
        ARRAY['outbox_events',                  'workspace_id',     'idx_outbox_events_workspace_id'],
        ARRAY['review_rules',                   'repository_id',    'idx_review_rules_repo'],
        ARRAY['tracked_issues',                 'origin_review_id', 'idx_tracked_issues_origin_review'],
        ARRAY['code_ast_edges',                 'from_node_id',     'idx_code_ast_edges_from_node'],
        ARRAY['code_ast_edges',                 'to_node_id',       'idx_code_ast_edges_to_node'],
        ARRAY['finding_feedback',               'workspace_id',     'idx_finding_feedback_workspace_id'],
        ARRAY['token_usage_records',            'review_id',        'idx_token_usage_review'],
        ARRAY['pm_auto_ticket_configs',         'repository_id',    'idx_pm_auto_ticket_configs_repo'],
        ARRAY['team_cli_key',                   'team_id',          'idx_team_cli_key_team'],
        ARRAY['users',                          'organization_id',  'idx_users_organization_id'],
        ARRAY['auth',                           'userUuid',         'idx_auth_user_uuid'],
        ARRAY['parameters',                     'team_id',          'idx_parameters_team'],
        ARRAY['materialized_dora_daily_rollups','repository_id',    'idx_dora_daily_rollups_repo'],
        ARRAY['user_referrals',                 'workspace_id',     'idx_user_referrals_workspace'],
        ARRAY['team_invitations',               'team_member_id',   'idx_team_invitations_member'],
        ARRAY['onboarding_surveys',             'user_id',          'idx_onboarding_surveys_user'],
        ARRAY['security_scans',                 'team_id',          'idx_security_scans_team'],
        ARRAY['security_scans',                 'repository_id',    'idx_security_scans_repo'],
        ARRAY['security_scan_schedules',        'team_id',          'idx_security_scan_schedules_team'],
        ARRAY['security_scan_schedules',        'repository_id',    'idx_security_scan_schedules_repo'],
        ARRAY['security_scan_schedules',        'last_scan_id',     'idx_security_scan_schedules_last_scan'],
        ARRAY['custom_agent_runs',              'repository_id',    'idx_custom_agent_runs_repo'],
        ARRAY['custom_agent_try_runs',          'repository_id',    'idx_custom_agent_try_runs_repo'],
        ARRAY['business_logic_runs',            'team_id',          'idx_business_logic_runs_team'],
        ARRAY['business_logic_runs',            'repository_id',    'idx_business_logic_runs_repo'],
        ARRAY['business_logic_previews',        'repository_id',    'idx_business_logic_previews_repo'],
        ARRAY['in_app_notifications',           'user_id',          'idx_in_app_notifications_user_id']
    ];
BEGIN
    FOREACH fk_spec SLICE 1 IN ARRAY fk_list
    LOOP
        tbl_name := fk_spec[1];
        col_name := fk_spec[2];
        idx_name := fk_spec[3];

        -- Skip gracefully only if table or column does not exist in this schema.
        IF NOT EXISTS (
            SELECT 1
            FROM information_schema.columns c
            WHERE c.table_schema = current_schema()
              AND c.table_name = tbl_name
              AND c.column_name = col_name
        ) THEN
            CONTINUE;
        END IF;

        -- Reuse any existing valid B-tree/index whose leading key is col_name
        -- (avoids redundant duplicate index lints such as 0009_duplicate_index).
        SELECT EXISTS (
            SELECT 1
            FROM pg_class cl
            JOIN pg_namespace ns ON ns.oid = cl.relnamespace
            JOIN pg_attribute att ON att.attrelid = cl.oid AND att.attname = col_name AND NOT att.attisdropped
            JOIN pg_index ix ON ix.indrelid = cl.oid AND ix.indisvalid AND ix.indkey[0] = att.attnum
            WHERE ns.nspname = current_schema()
              AND cl.relname = tbl_name
        ) INTO has_idx;

        IF NOT has_idx THEN
            EXECUTE format(
                'CREATE INDEX IF NOT EXISTS %I ON %I.%I (%I)',
                idx_name, current_schema(), tbl_name, col_name
            );
        END IF;
    END LOOP;
END $mig094$;
