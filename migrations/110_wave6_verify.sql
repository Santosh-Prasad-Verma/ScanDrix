-- migrations/110_wave6_verify.sql
-- Wave 6: CodeRabbit Verify schema, additive coding_environments columns, pgvector HNSW dedup index, and strict tenant RLS.

BEGIN;

CREATE EXTENSION IF NOT EXISTS vector;

-- Additive extensions on Wave 1 coding_environments preserving snapshot_status CHECK & existing callers.
ALTER TABLE public.coding_environments
    ADD COLUMN IF NOT EXISTS startup_instructions TEXT,
    ADD COLUMN IF NOT EXISTS health_checks_json   JSONB NOT NULL DEFAULT '[]'::jsonb,
    ADD COLUMN IF NOT EXISTS env_vars_plain_json  JSONB NOT NULL DEFAULT '{}'::jsonb,
    ADD COLUMN IF NOT EXISTS env_secrets_enc      BYTEA,
    ADD COLUMN IF NOT EXISTS last_error_summary   TEXT,
    ADD COLUMN IF NOT EXISTS updated_by           UUID;

-- 1. Repository Verify Configs
CREATE TABLE IF NOT EXISTS public.verify_repo_configs (
    repository_id          UUID PRIMARY KEY REFERENCES public.tracked_repositories(id) ON DELETE CASCADE,
    workspace_id           UUID NOT NULL REFERENCES public.workspaces(id) ON DELETE CASCADE,
    environment_id         UUID NOT NULL REFERENCES public.coding_environments(id) ON DELETE RESTRICT,
    default_journey_branch TEXT NOT NULL DEFAULT 'main',
    test_instructions      TEXT,
    pr_testing_enabled     BOOLEAN NOT NULL DEFAULT false,
    auto_verify_on_open    BOOLEAN NOT NULL DEFAULT false,
    auto_verify_on_push    BOOLEAN NOT NULL DEFAULT false,
    custom_selection_rules TEXT,
    updated_at             TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_verify_repo_configs_ws
    ON public.verify_repo_configs (workspace_id, repository_id);

-- 2. User Journeys
CREATE TABLE IF NOT EXISTS public.verify_user_journeys (
    id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id    UUID NOT NULL REFERENCES public.workspaces(id) ON DELETE CASCADE,
    repository_id   UUID NOT NULL REFERENCES public.tracked_repositories(id) ON DELETE CASCADE,
    title           TEXT NOT NULL,
    persona         TEXT NOT NULL,
    goal            TEXT NOT NULL,
    steps_json      JSONB NOT NULL DEFAULT '[]'::jsonb,
    assertions_json JSONB NOT NULL DEFAULT '[]'::jsonb,
    source_kind     TEXT NOT NULL CHECK (source_kind IN ('auto_discovered', 'manual')),
    status          TEXT NOT NULL DEFAULT 'draft' CHECK (status IN ('draft', 'active', 'archived')),
    created_by      UUID,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_verify_user_journeys_lookup
    ON public.verify_user_journeys (workspace_id, repository_id, status, updated_at DESC);

-- 3. Scheduled Journey Runs
CREATE TABLE IF NOT EXISTS public.verify_schedules (
    id                   UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id         UUID NOT NULL REFERENCES public.workspaces(id) ON DELETE CASCADE,
    repository_id        UUID NOT NULL REFERENCES public.tracked_repositories(id) ON DELETE CASCADE,
    branch               TEXT NOT NULL,
    environment_id       UUID NOT NULL REFERENCES public.coding_environments(id) ON DELETE RESTRICT,
    journey_ids          UUID[] NOT NULL DEFAULT '{}',
    cron_expr            TEXT NOT NULL,
    timezone             TEXT NOT NULL DEFAULT 'UTC',
    auto_ticket_provider TEXT CHECK (auto_ticket_provider IN ('jira', 'linear')),
    auto_ticket_config   JSONB,
    enabled              BOOLEAN NOT NULL DEFAULT true,
    next_run_at          TIMESTAMPTZ,
    last_run_at          TIMESTAMPTZ,
    created_at           TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at           TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_verify_schedules_ws_repo
    ON public.verify_schedules (workspace_id, repository_id);

CREATE INDEX IF NOT EXISTS idx_verify_schedules_due
    ON public.verify_schedules (enabled, next_run_at)
    WHERE enabled = true;

-- 4. Verify Runs (PR, User Journey, Local CLI)
CREATE TABLE IF NOT EXISTS public.verify_runs (
    id                   UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id         UUID NOT NULL REFERENCES public.workspaces(id) ON DELETE CASCADE,
    repository_id        UUID NOT NULL REFERENCES public.tracked_repositories(id) ON DELETE CASCADE,
    run_type             TEXT NOT NULL CHECK (run_type IN ('pull_request', 'user_journey', 'local_cli')),
    environment_id       UUID NOT NULL REFERENCES public.coding_environments(id) ON DELETE RESTRICT,
    pr_id                UUID,
    pull_number          INT,
    commit_sha           TEXT NOT NULL,
    base_sha             TEXT,
    trigger_source       TEXT NOT NULL CHECK (trigger_source IN ('comment', 'checkbox', 'explain', 'auto_open', 'auto_push', 'manual_journey', 'schedule', 'cli')),
    triggered_by_user_id UUID,
    trigger_comment_id   TEXT,
    steering_instructions TEXT,
    workflow_id          TEXT NOT NULL DEFAULT '',
    stage                TEXT NOT NULL DEFAULT 'queued' CHECK (stage IN ('queued', 'inspecting', 'preparing', 'planning', 'scenarios_ready', 'testing', 'aggregating', 'publishing', 'done')),
    outcome              TEXT NOT NULL DEFAULT 'in_progress' CHECK (outcome IN ('in_progress', 'bugs', 'blocked', 'blockers', 'failed', 'passed', 'inconclusive', 'unsupported', 'skipped', 'superseded', 'generated_not_run')),
    action_budget_limit  INT NOT NULL DEFAULT 50 CHECK (action_budget_limit > 0),
    action_budget_used   INT NOT NULL DEFAULT 0,
    pr_comment_id        TEXT,
    error_summary        TEXT,
    started_at           TIMESTAMPTZ,
    completed_at         TIMESTAMPTZ,
    created_at           TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at           TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_verify_runs_ws_repo_created
    ON public.verify_runs (workspace_id, repository_id, created_at DESC);

CREATE INDEX IF NOT EXISTS idx_verify_runs_pr_head
    ON public.verify_runs (workspace_id, repository_id, pull_number, commit_sha);

CREATE UNIQUE INDEX IF NOT EXISTS uq_verify_runs_trigger_comment
    ON public.verify_runs (workspace_id, repository_id, trigger_comment_id)
    WHERE trigger_comment_id IS NOT NULL AND trigger_comment_id <> '';

CREATE INDEX IF NOT EXISTS idx_verify_runs_active_head
    ON public.verify_runs (workspace_id, repository_id, commit_sha)
    WHERE stage <> 'done';

-- 5. Verify Scenarios
CREATE TABLE IF NOT EXISTS public.verify_scenarios (
    id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id    UUID NOT NULL REFERENCES public.workspaces(id) ON DELETE CASCADE,
    repository_id   UUID NOT NULL REFERENCES public.tracked_repositories(id) ON DELETE CASCADE,
    pr_id           UUID,
    pull_number     INT,
    journey_id      UUID REFERENCES public.verify_user_journeys(id) ON DELETE SET NULL,
    title           TEXT NOT NULL,
    goal            TEXT NOT NULL,
    steps_json      JSONB NOT NULL DEFAULT '[]'::jsonb,
    assertions_json JSONB NOT NULL DEFAULT '[]'::jsonb,
    origin          TEXT NOT NULL CHECK (origin IN ('generated', 'user_edited', 'user_added', 'journey_snapshot')),
    active_on_pr    BOOLEAN NOT NULL DEFAULT true,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_verify_scenarios_pr
    ON public.verify_scenarios (workspace_id, repository_id, pull_number, active_on_pr);

CREATE INDEX IF NOT EXISTS idx_verify_scenarios_pr_id
    ON public.verify_scenarios (workspace_id, pr_id)
    WHERE pr_id IS NOT NULL;

-- 6. Verify Scenario Executions
CREATE TABLE IF NOT EXISTS public.verify_scenario_executions (
    id                    UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id          UUID NOT NULL REFERENCES public.workspaces(id) ON DELETE CASCADE,
    run_id                UUID NOT NULL REFERENCES public.verify_runs(id) ON DELETE CASCADE,
    scenario_id           UUID NOT NULL REFERENCES public.verify_scenarios(id) ON DELETE CASCADE,
    outcome               TEXT NOT NULL DEFAULT 'in_progress' CHECK (outcome IN ('in_progress', 'bugs', 'blocked', 'blockers', 'failed', 'passed', 'inconclusive', 'unsupported', 'skipped', 'superseded', 'generated_not_run')),
    run_summary           TEXT,
    fix_prompt_md         TEXT,
    actions_used          INT NOT NULL DEFAULT 0,
    full_video_key        TEXT,
    shortened_video_key   TEXT,
    timeline_markers_json JSONB NOT NULL DEFAULT '[]'::jsonb,
    screenshots_json      JSONB NOT NULL DEFAULT '[]'::jsonb,
    api_requests_json     JSONB NOT NULL DEFAULT '[]'::jsonb,
    text_artifacts_json   JSONB NOT NULL DEFAULT '[]'::jsonb,
    created_at            TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at            TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_verify_scenario_executions_run
    ON public.verify_scenario_executions (workspace_id, run_id);

CREATE INDEX IF NOT EXISTS idx_verify_scenario_executions_scenario
    ON public.verify_scenario_executions (scenario_id);

-- 7. Cross-Run Dedup Findings (Bugs & Blockers)
CREATE TABLE IF NOT EXISTS public.verify_findings (
    id                    UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id          UUID NOT NULL REFERENCES public.workspaces(id) ON DELETE CASCADE,
    repository_id         UUID NOT NULL REFERENCES public.tracked_repositories(id) ON DELETE CASCADE,
    scope_kind            TEXT NOT NULL CHECK (scope_kind IN ('pull_request', 'repository_journey')),
    branch                TEXT,
    environment_id        UUID REFERENCES public.coding_environments(id) ON DELETE SET NULL,
    journey_id            UUID REFERENCES public.verify_user_journeys(id) ON DELETE SET NULL,
    finding_type          TEXT NOT NULL CHECK (finding_type IN ('bug', 'blocker')),
    dedup_signature       TEXT,
    dedup_embedding       halfvec(1536),
    title                 TEXT NOT NULL,
    description           TEXT NOT NULL,
    expected_behavior     TEXT,
    actual_behavior       TEXT,
    repro_steps_json      JSONB,
    blocker_impact        TEXT,
    blocked_tasks_json    JSONB,
    suggested_remediation TEXT,
    status                TEXT NOT NULL DEFAULT 'open' CHECK (status IN ('open', 'closed')),
    occurrence_count      INT NOT NULL DEFAULT 1,
    first_run_id          UUID NOT NULL REFERENCES public.verify_runs(id) ON DELETE CASCADE,
    last_run_id           UUID NOT NULL REFERENCES public.verify_runs(id) ON DELETE CASCADE,
    latest_execution_id   UUID NOT NULL REFERENCES public.verify_scenario_executions(id) ON DELETE CASCADE,
    external_ticket_ref   TEXT,
    created_at            TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at            TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_verify_findings_repo_scope
    ON public.verify_findings (workspace_id, repository_id, scope_kind, status, updated_at DESC);

CREATE INDEX IF NOT EXISTS idx_verify_findings_dedup_sig
    ON public.verify_findings (workspace_id, repository_id, dedup_signature)
    WHERE dedup_signature IS NOT NULL;

CREATE INDEX IF NOT EXISTS idx_verify_findings_dedup_embedding_hnsw
    ON public.verify_findings USING hnsw (dedup_embedding halfvec_cosine_ops) WITH (m = 16, ef_construction = 64);

-- Apply uniform least-privilege grants and FORCE ROW LEVEL SECURITY across all Verify tables.
DO $$
DECLARE
    tbl TEXT;
    pol TEXT;
BEGIN
    FOREACH tbl IN ARRAY ARRAY[
        'verify_repo_configs',
        'verify_user_journeys',
        'verify_schedules',
        'verify_runs',
        'verify_scenarios',
        'verify_scenario_executions',
        'verify_findings'
    ]
    LOOP
        IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'anon') THEN
            EXECUTE format('REVOKE ALL ON public.%I FROM anon', tbl);
        END IF;
        IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'authenticated') THEN
            EXECUTE format('REVOKE ALL ON public.%I FROM authenticated', tbl);
        END IF;
        IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'scandrix_app') THEN
            EXECUTE format('GRANT SELECT, INSERT, UPDATE, DELETE ON public.%I TO scandrix_app', tbl);
        END IF;
        IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'scandrix_runtime') THEN
            EXECUTE format('GRANT SELECT, INSERT, UPDATE, DELETE ON public.%I TO scandrix_runtime', tbl);
        END IF;

        EXECUTE format('ALTER TABLE public.%I ENABLE ROW LEVEL SECURITY', tbl);
        EXECUTE format('ALTER TABLE public.%I FORCE ROW LEVEL SECURITY', tbl);
        pol := tbl || '_tenant_isolation';
        EXECUTE format('DROP POLICY IF EXISTS %I ON public.%I', pol, tbl);
        EXECUTE format(
            'CREATE POLICY %I ON public.%I FOR ALL USING (current_setting(''app.is_system_worker'', true) = ''true'' OR workspace_id = public.scandrix_current_tenant_id()) WITH CHECK (current_setting(''app.is_system_worker'', true) = ''true'' OR workspace_id = public.scandrix_current_tenant_id())',
            pol, tbl
        );
    END LOOP;
END $$;

COMMIT;
