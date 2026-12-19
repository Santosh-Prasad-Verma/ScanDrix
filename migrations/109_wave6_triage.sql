-- migrations/109_wave6_triage.sql
-- Wave 6: CodeRabbit Triage schema, pgvector HNSW index, 50-view cap trigger, and strict tenant RLS.

BEGIN;

CREATE EXTENSION IF NOT EXISTS vector;
CREATE EXTENSION IF NOT EXISTS pg_trgm;

-- 1. Materialized PR Triage Read-Model
CREATE TABLE IF NOT EXISTS public.triage_prs (
    id                       UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id             UUID NOT NULL REFERENCES public.workspaces(id) ON DELETE CASCADE,
    repository_id            UUID NOT NULL REFERENCES public.tracked_repositories(id) ON DELETE CASCADE,
    provider                 TEXT NOT NULL CHECK (provider IN ('github','gitlab','bitbucket','azure','azure_devops','azure_repos','forgejo')),
    external_pr_id           TEXT NOT NULL,
    pr_number                INT NOT NULL,
    pr_url                   TEXT NOT NULL DEFAULT '',
    head_sha                 TEXT NOT NULL,
    base_branch              TEXT NOT NULL,
    state                    TEXT NOT NULL CHECK (state IN ('open','closed','merged')),
    is_draft                 BOOLEAN NOT NULL DEFAULT false,
    is_tracked               BOOLEAN NOT NULL DEFAULT true,
    author_git_id            TEXT NOT NULL,
    title                    TEXT NOT NULL,
    additions                INT NOT NULL DEFAULT 0,
    deletions                INT NOT NULL DEFAULT 0,
    mergeable_state          TEXT CHECK (mergeable_state IS NULL OR mergeable_state IN ('clean','conflicting','behind','blocked','unknown')),
    commits_behind_base      INT NOT NULL DEFAULT 0,
    provider_review_decision TEXT,
    check_rollup_state       TEXT CHECK (check_rollup_state IS NULL OR check_rollup_state IN ('pass','fail','pending','truncated','unknown')),
    reviewers_json           JSONB NOT NULL DEFAULT '[]'::jsonb,
    labels_json              JSONB NOT NULL DEFAULT '[]'::jsonb,
    modified_paths           TEXT[] NOT NULL DEFAULT '{}',
    -- Commit-bound review signals (withdrawn synchronously on synchronize)
    signals_commit_sha       TEXT,
    change_type              TEXT,
    max_issue_severity       TEXT,
    blast_radius             TEXT,
    security_arch_risk       TEXT,
    merge_risk               TEXT,
    -- Derived triage & 2-step close & embedding
    review_depth             NUMERIC(5,2),
    downstream_blocked_count INT NOT NULL DEFAULT 0,
    linked_issue_priority    TEXT,
    workflow_bucket          TEXT NOT NULL DEFAULT 'not_reviewed',
    computed_priority        TEXT CHECK (computed_priority IS NULL OR computed_priority IN ('P0','P1','P2','P3','close_candidate','none')),
    manual_priority          TEXT CHECK (manual_priority IS NULL OR manual_priority IN ('P0','P1','P2','P3','close_candidate')),
    manual_priority_reason   TEXT CHECK (manual_priority_reason IS NULL OR length(manual_priority_reason) <= 200),
    manual_priority_by       UUID,
    priority_reason          TEXT,
    priority_reason_source   TEXT CHECK (priority_reason_source IS NULL OR priority_reason_source IN ('manual','comparative','review_summary','signal','next_action')),
    close_nomination_source  TEXT CHECK (close_nomination_source IS NULL OR close_nomination_source IN ('auto_duplicate','auto_abandoned','auto_drifted','manual')),
    close_nomination_detail  JSONB,
    close_comment_posted     BOOLEAN NOT NULL DEFAULT false,
    close_comment_text       TEXT,
    embedding                halfvec(1536),
    last_human_activity_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    created_at               TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at               TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (workspace_id, repository_id, external_pr_id)
);

CREATE INDEX IF NOT EXISTS idx_triage_prs_ws_repo_num
    ON public.triage_prs (workspace_id, repository_id, pr_number);

CREATE INDEX IF NOT EXISTS idx_triage_prs_ws_state_updated
    ON public.triage_prs (workspace_id, state, workflow_bucket, updated_at DESC);

CREATE INDEX IF NOT EXISTS idx_triage_prs_embedding_hnsw
    ON public.triage_prs USING hnsw (embedding halfvec_cosine_ops) WITH (m = 16, ef_construction = 64);

CREATE INDEX IF NOT EXISTS idx_triage_prs_title_trgm
    ON public.triage_prs USING gin (title gin_trgm_ops);

-- 2. Personal Close Candidate Ignores
CREATE TABLE IF NOT EXISTS public.triage_user_close_ignores (
    workspace_id UUID NOT NULL REFERENCES public.workspaces(id) ON DELETE CASCADE,
    user_id      UUID NOT NULL,
    triage_pr_id UUID NOT NULL REFERENCES public.triage_prs(id) ON DELETE CASCADE,
    ignored_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (workspace_id, user_id, triage_pr_id)
);

-- 3. Saved Views (50-view per-user cap)
CREATE TABLE IF NOT EXISTS public.triage_saved_views (
    id                UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id      UUID NOT NULL REFERENCES public.workspaces(id) ON DELETE CASCADE,
    user_id           UUID NOT NULL,
    name              TEXT NOT NULL CHECK (length(name) > 0 AND length(name) <= 100),
    filter_query_json JSONB NOT NULL DEFAULT '{}'::jsonb,
    group_by          TEXT NOT NULL,
    sort_spec_json    JSONB NOT NULL DEFAULT '{}'::jsonb,
    layout            TEXT NOT NULL CHECK (layout IN ('list','board')),
    created_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at        TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_triage_saved_views_ws_user
    ON public.triage_saved_views (workspace_id, user_id, created_at DESC);

CREATE OR REPLACE FUNCTION public.enforce_triage_saved_views_cap()
RETURNS TRIGGER
LANGUAGE plpgsql
AS $$
DECLARE
    view_count INT;
BEGIN
    SELECT COUNT(*) INTO view_count
    FROM public.triage_saved_views
    WHERE workspace_id = NEW.workspace_id
      AND user_id = NEW.user_id;

    IF view_count >= 50 THEN
        RAISE EXCEPTION 'triage_saved_views limit of 50 views per user exceeded'
            USING ERRCODE = 'P0001';
    END IF;
    RETURN NEW;
END;
$$;

DROP TRIGGER IF EXISTS trg_triage_saved_views_cap ON public.triage_saved_views;
CREATE TRIGGER trg_triage_saved_views_cap
    BEFORE INSERT ON public.triage_saved_views
    FOR EACH ROW
    EXECUTE FUNCTION public.enforce_triage_saved_views_cap();

-- 4. 30-Day Rolling User Capacity
CREATE TABLE IF NOT EXISTS public.triage_user_capacity (
    workspace_id           UUID NOT NULL REFERENCES public.workspaces(id) ON DELETE CASCADE,
    user_id                UUID NOT NULL,
    rolling_30d_complexity NUMERIC(10,2) NOT NULL DEFAULT 0,
    computed_at            TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (workspace_id, user_id)
);

-- 5. Compiled Priority Guidance
CREATE TABLE IF NOT EXISTS public.triage_priority_guidance (
    id                  UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id        UUID NOT NULL REFERENCES public.workspaces(id) ON DELETE CASCADE,
    raw_instructions    TEXT NOT NULL,
    compiled_rules_json JSONB NOT NULL DEFAULT '[]'::jsonb,
    version             INT NOT NULL DEFAULT 1,
    updated_by          UUID NOT NULL,
    updated_at          TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (workspace_id, version)
);

CREATE INDEX IF NOT EXISTS idx_triage_priority_guidance_ws_ver
    ON public.triage_priority_guidance (workspace_id, version DESC);

-- 6. DNF Triage Automation Rules
CREATE TABLE IF NOT EXISTS public.triage_automation_rules (
    id                       UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id             UUID NOT NULL REFERENCES public.workspaces(id) ON DELETE CASCADE,
    title                    TEXT NOT NULL,
    status                   TEXT NOT NULL CHECK (status IN ('active','paused','draft_paused')),
    repo_scope_mode          TEXT NOT NULL CHECK (repo_scope_mode IN ('all','selected')),
    repo_filters_json        JSONB NOT NULL DEFAULT '[]'::jsonb,
    trigger_groups_json      JSONB NOT NULL DEFAULT '[]'::jsonb,
    git_action_type          TEXT CHECK (git_action_type IS NULL OR git_action_type IN ('merge','close','auto_fix','add_label')),
    git_action_config_json   JSONB NOT NULL DEFAULT '{}'::jsonb,
    slack_action_config_json JSONB,
    boundary_activated_at    TIMESTAMPTZ,
    created_by               UUID NOT NULL,
    approved_by_admin        UUID,
    created_at               TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at               TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_triage_automation_rules_ws_status
    ON public.triage_automation_rules (workspace_id, status, updated_at DESC);

-- 7. Triage Rule Executions (Notice-Period, Merge Queue & Ping Dedup)
CREATE TABLE IF NOT EXISTS public.triage_rule_executions (
    id                   UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id         UUID NOT NULL REFERENCES public.workspaces(id) ON DELETE CASCADE,
    rule_id              UUID NOT NULL REFERENCES public.triage_automation_rules(id) ON DELETE CASCADE,
    triage_pr_id         UUID NOT NULL REFERENCES public.triage_prs(id) ON DELETE CASCADE,
    state                TEXT NOT NULL CHECK (state IN ('notice_waiting','queued','queued_in_provider','executed','cancelled','failed')),
    notice_comment_id    TEXT,
    scheduled_execute_at TIMESTAMPTZ,
    rule_version_hash    TEXT NOT NULL,
    recipient_key        TEXT NOT NULL DEFAULT '',
    error_message        TEXT,
    created_at           TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at           TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_triage_rule_exec_due
    ON public.triage_rule_executions (state, scheduled_execute_at)
    WHERE state = 'notice_waiting';

CREATE INDEX IF NOT EXISTS idx_triage_rule_exec_ws_pr
    ON public.triage_rule_executions (workspace_id, triage_pr_id, created_at DESC);

CREATE INDEX IF NOT EXISTS idx_triage_rule_exec_slack_dedup
    ON public.triage_rule_executions (workspace_id, triage_pr_id, recipient_key, created_at DESC)
    WHERE recipient_key <> '';

-- 8. Slack Digest & PR Follow Subscriptions
CREATE TABLE IF NOT EXISTS public.triage_slack_subscriptions (
    id                      UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id            UUID NOT NULL REFERENCES public.workspaces(id) ON DELETE CASCADE,
    user_id                 UUID NOT NULL,
    kind                    TEXT NOT NULL CHECK (kind IN ('daily_digest','pr_home_follow','pr_channel_follow')),
    triage_pr_id            UUID REFERENCES public.triage_prs(id) ON DELETE CASCADE,
    frequency               TEXT CHECK (frequency IS NULL OR frequency IN ('once_daily','twice_daily','off')),
    timezone                TEXT,
    repo_ids                UUID[] NOT NULL DEFAULT '{}',
    role_filter             TEXT,
    target_channel_id       TEXT,
    enabled_events          TEXT[] NOT NULL DEFAULT '{}',
    last_digest_fingerprint TEXT,
    last_delivered_at       TIMESTAMPTZ,
    created_at              TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at              TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE UNIQUE INDEX IF NOT EXISTS uq_triage_slack_sub_digest
    ON public.triage_slack_subscriptions (workspace_id, user_id)
    WHERE kind = 'daily_digest';

CREATE UNIQUE INDEX IF NOT EXISTS uq_triage_slack_sub_home
    ON public.triage_slack_subscriptions (workspace_id, user_id, triage_pr_id)
    WHERE kind = 'pr_home_follow';

CREATE INDEX IF NOT EXISTS idx_triage_slack_sub_ws_kind
    ON public.triage_slack_subscriptions (workspace_id, kind, user_id);

-- 9. Close Candidate False-Positive Telemetry
CREATE TABLE IF NOT EXISTS public.triage_close_fp_reports (
    id                UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id      UUID NOT NULL REFERENCES public.workspaces(id) ON DELETE CASCADE,
    triage_pr_id      UUID NOT NULL REFERENCES public.triage_prs(id) ON DELETE CASCADE,
    reporter_user_id  UUID NOT NULL,
    trigger_reason    TEXT NOT NULL,
    nomination_source TEXT NOT NULL DEFAULT '',
    notes             TEXT NOT NULL DEFAULT '',
    created_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (workspace_id, triage_pr_id, reporter_user_id, trigger_reason)
);

-- 10. Slack User Identity Links & Disambiguation
CREATE TABLE IF NOT EXISTS public.user_slack_links (
    id                      UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id            UUID NOT NULL REFERENCES public.workspaces(id) ON DELETE CASCADE,
    user_id                 UUID NOT NULL,
    slack_team_id           TEXT NOT NULL DEFAULT '',
    slack_user_id           TEXT NOT NULL DEFAULT '',
    slack_email             TEXT NOT NULL DEFAULT '',
    slack_display_name      TEXT NOT NULL DEFAULT '',
    status                  TEXT NOT NULL DEFAULT 'unlinked' CHECK (status IN ('linked','ambiguous','unlinked','needs_setup')),
    candidate_profiles_json JSONB NOT NULL DEFAULT '[]'::jsonb,
    verified_at             TIMESTAMPTZ,
    created_at              TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at              TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (workspace_id, user_id)
);

CREATE INDEX IF NOT EXISTS idx_user_slack_links_slack_id
    ON public.user_slack_links (workspace_id, slack_team_id, slack_user_id)
    WHERE slack_user_id <> '';

-- Apply uniform least-privilege grants and FORCE ROW LEVEL SECURITY across all Triage tables.
DO $$
DECLARE
    tbl TEXT;
    pol TEXT;
BEGIN
    FOREACH tbl IN ARRAY ARRAY[
        'triage_prs',
        'triage_user_close_ignores',
        'triage_saved_views',
        'triage_user_capacity',
        'triage_priority_guidance',
        'triage_automation_rules',
        'triage_rule_executions',
        'triage_slack_subscriptions',
        'triage_close_fp_reports',
        'user_slack_links'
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
