-- migrations/108_wave4_explain_issues_plan.sql
-- Wave 4: CodeRabbit Explain (Change Stack, AST Semantic Diff, Range-Anchored Q&A, Live OAuth Drafts),
-- Issue Intelligence (Tracker Connections, Indexed Issues Hybrid Vector+BM25, Living Enrichment, PR-to-Issue Validation),
-- and CodeRabbit Plan (Versioned Coding Plans, Collaborative Refinement, Phase-Selectable Handoffs, Auto-Planning Rulesets).

BEGIN;

CREATE EXTENSION IF NOT EXISTS vector;
CREATE EXTENSION IF NOT EXISTS pg_trgm;

-- 0. Acting-User Personal SCM OAuth Tokens (strictly per-user live writes; never fallback to org installation tokens)
CREATE TABLE IF NOT EXISTS public.user_scm_oauth_tokens (
    id                UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id      UUID NOT NULL REFERENCES public.workspaces(id) ON DELETE CASCADE,
    user_id           UUID NOT NULL,
    provider          TEXT NOT NULL CHECK (provider IN ('github','gitlab','bitbucket','azure_devops','forgejo')),
    account_login     TEXT NOT NULL DEFAULT '',
    external_user_id  TEXT NOT NULL DEFAULT '',
    access_token_enc  TEXT NOT NULL,
    scopes            TEXT NOT NULL DEFAULT '',
    expires_at        TIMESTAMPTZ,
    created_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (workspace_id, user_id, provider)
);

CREATE INDEX IF NOT EXISTS idx_user_scm_oauth_tokens_lookup
    ON public.user_scm_oauth_tokens (workspace_id, user_id, provider);

-- =============================================================================
-- 4.1 CodeRabbit Explain Workspace Tables
-- =============================================================================

-- 1. Immutable Review Snapshots (Max 25 resolved per PR)
CREATE TABLE IF NOT EXISTS public.explain_snapshots (
    id                      UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id            UUID NOT NULL REFERENCES public.workspaces(id) ON DELETE CASCADE,
    repository_id           UUID NOT NULL REFERENCES public.tracked_repositories(id) ON DELETE CASCADE,
    provider                TEXT NOT NULL CHECK (provider IN ('github','gitlab','bitbucket','azure_devops','forgejo')),
    pull_number             INT NOT NULL,
    review_run_id           UUID NOT NULL,
    head_sha                TEXT NOT NULL,
    base_sha                TEXT NOT NULL DEFAULT '',
    provenance              TEXT NOT NULL CHECK (provenance IN ('generated','generated_repaired','fallback_flat')),
    overview_summary_md     TEXT NOT NULL DEFAULT '',
    readiness_band          TEXT NOT NULL CHECK (readiness_band IN ('ready','caution','risky','blocked')),
    readiness_confidence    NUMERIC(4,3),
    readiness_drivers_json  JSONB NOT NULL DEFAULT '[]'::jsonb,
    attention_items_json    JSONB NOT NULL DEFAULT '[]'::jsonb,
    semantic_diff_json      JSONB NOT NULL DEFAULT '[]'::jsonb,
    semantic_diff_blob_key  TEXT NOT NULL DEFAULT '',
    raw_diff_blob_key       TEXT NOT NULL DEFAULT '',
    in_scope_file_count     INT NOT NULL DEFAULT 0,
    excluded_file_count     INT NOT NULL DEFAULT 0,
    is_public_repo          BOOLEAN NOT NULL DEFAULT false,
    created_at              TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (workspace_id, repository_id, pull_number, review_run_id, head_sha)
);

CREATE INDEX IF NOT EXISTS idx_explain_snapshots_ws_pr_created
    ON public.explain_snapshots (workspace_id, repository_id, pull_number, created_at DESC);

-- 2. Ordered Change Stack Layers
CREATE TABLE IF NOT EXISTS public.explain_layers (
    id                  UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id        UUID NOT NULL REFERENCES public.workspaces(id) ON DELETE CASCADE,
    snapshot_id         UUID NOT NULL REFERENCES public.explain_snapshots(id) ON DELETE CASCADE,
    layer_index         INT NOT NULL,
    cohort_name         TEXT NOT NULL,
    title               TEXT NOT NULL,
    summary_md          TEXT NOT NULL DEFAULT '',
    mermaid_diagram_md  TEXT,
    file_ranges_json    JSONB NOT NULL DEFAULT '[]'::jsonb,
    UNIQUE (snapshot_id, layer_index)
);

CREATE INDEX IF NOT EXISTS idx_explain_layers_snapshot
    ON public.explain_layers (workspace_id, snapshot_id, layer_index);

-- 3. Complexity-Scored Range Summaries
CREATE TABLE IF NOT EXISTS public.explain_range_summaries (
    id            UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id  UUID NOT NULL REFERENCES public.workspaces(id) ON DELETE CASCADE,
    snapshot_id   UUID NOT NULL REFERENCES public.explain_snapshots(id) ON DELETE CASCADE,
    layer_id      UUID NOT NULL REFERENCES public.explain_layers(id) ON DELETE CASCADE,
    file_path     TEXT NOT NULL,
    entity_name   TEXT NOT NULL DEFAULT '',
    line_start    INT NOT NULL,
    line_end      INT NOT NULL,
    complexity    TEXT NOT NULL CHECK (complexity IN ('low','medium','high')),
    summary_md    TEXT NOT NULL DEFAULT ''
);

CREATE INDEX IF NOT EXISTS idx_explain_range_summaries_layer
    ON public.explain_range_summaries (workspace_id, snapshot_id, layer_id);

-- 4. Snapshot-Pinned Range-Anchored Q&A Threads
CREATE TABLE IF NOT EXISTS public.explain_chat_threads (
    id                  UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id        UUID NOT NULL REFERENCES public.workspaces(id) ON DELETE CASCADE,
    repository_id       UUID NOT NULL REFERENCES public.tracked_repositories(id) ON DELETE CASCADE,
    pull_number         INT NOT NULL,
    snapshot_id         UUID NOT NULL REFERENCES public.explain_snapshots(id) ON DELETE CASCADE,
    anchor_kind         TEXT NOT NULL CHECK (anchor_kind IN ('overview','layer','file','range')),
    layer_id            UUID REFERENCES public.explain_layers(id) ON DELETE SET NULL,
    file_path           TEXT NOT NULL DEFAULT '',
    line_start          INT NOT NULL DEFAULT 0,
    line_end            INT NOT NULL DEFAULT 0,
    created_by_user_id  UUID NOT NULL,
    created_at          TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_explain_chat_threads_lookup
    ON public.explain_chat_threads (workspace_id, repository_id, pull_number, created_at DESC);

-- 5. Range-Anchored Q&A Messages w/ 3-Kind Execution Traces & 10m Lazy Stale Recovery Heartbeat
CREATE TABLE IF NOT EXISTS public.explain_chat_messages (
    id                        UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id              UUID NOT NULL REFERENCES public.workspaces(id) ON DELETE CASCADE,
    thread_id                 UUID NOT NULL REFERENCES public.explain_chat_threads(id) ON DELETE CASCADE,
    role                      TEXT NOT NULL CHECK (role IN ('user','assistant')),
    author_user_id            UUID,
    status                    TEXT NOT NULL CHECK (status IN ('generating','complete','stopped','error')),
    content_md                TEXT NOT NULL DEFAULT '',
    trace_steps_json          JSONB NOT NULL DEFAULT '[]'::jsonb,
    coding_action_offer_json  JSONB,
    last_heartbeat_at         TIMESTAMPTZ NOT NULL DEFAULT now(),
    created_at                TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_explain_chat_messages_thread
    ON public.explain_chat_messages (workspace_id, thread_id, created_at ASC);

-- 6. App-Held Draft Reviews (GitLab & Bitbucket 24h TTL; GitHub Pending Review ID sync)
CREATE TABLE IF NOT EXISTS public.explain_draft_reviews (
    id                  UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id        UUID NOT NULL REFERENCES public.workspaces(id) ON DELETE CASCADE,
    repository_id       UUID NOT NULL REFERENCES public.tracked_repositories(id) ON DELETE CASCADE,
    pull_number         INT NOT NULL,
    snapshot_id         UUID NOT NULL REFERENCES public.explain_snapshots(id) ON DELETE CASCADE,
    user_id             UUID NOT NULL,
    provider            TEXT NOT NULL CHECK (provider IN ('github','gitlab','bitbucket','forgejo')),
    external_review_id  TEXT NOT NULL DEFAULT '',
    comments_json       JSONB NOT NULL DEFAULT '[]'::jsonb,
    expires_at          TIMESTAMPTZ NOT NULL,
    updated_at          TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (workspace_id, repository_id, pull_number, user_id)
);

-- 7. Viewed File Progress Tracking (DB-backed for GitLab/Bitbucket/Forgejo + mirror for GitHub)
CREATE TABLE IF NOT EXISTS public.explain_viewed_files (
    workspace_id   UUID NOT NULL REFERENCES public.workspaces(id) ON DELETE CASCADE,
    user_id        UUID NOT NULL,
    repository_id  UUID NOT NULL REFERENCES public.tracked_repositories(id) ON DELETE CASCADE,
    pull_number    INT NOT NULL,
    file_path      TEXT NOT NULL,
    blob_sha       TEXT NOT NULL DEFAULT '',
    viewed_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (workspace_id, user_id, repository_id, pull_number, file_path)
);

-- 8. Explain Per-User Server-Side Workspace Preferences
CREATE TABLE IF NOT EXISTS public.explain_user_preferences (
    workspace_id         UUID NOT NULL REFERENCES public.workspaces(id) ON DELETE CASCADE,
    user_id              UUID NOT NULL,
    diff_mode            TEXT NOT NULL DEFAULT 'semantic' CHECK (diff_mode IN ('semantic','line')),
    diff_layout          TEXT NOT NULL DEFAULT 'split' CHECK (diff_layout IN ('split','unified')),
    collapse_complexity  TEXT NOT NULL DEFAULT 'low' CHECK (collapse_complexity IN ('none','low','low_and_medium')),
    ignore_whitespace    BOOLEAN NOT NULL DEFAULT false,
    preferences_json     JSONB NOT NULL DEFAULT '{}'::jsonb,
    updated_at           TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (workspace_id, user_id)
);

-- =============================================================================
-- 4.2 PR-to-Issue Validation & Issue Enrichment Tables
-- =============================================================================

-- 9. Issue Tracker Connections & Public-Repo Fail-Closed Safety Gate
CREATE TABLE IF NOT EXISTS public.issue_tracker_connections (
    id                    UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id          UUID NOT NULL REFERENCES public.workspaces(id) ON DELETE CASCADE,
    provider              TEXT NOT NULL CHECK (provider IN ('github','gitlab','azure_devops','jira','linear')),
    external_workspace_id TEXT NOT NULL DEFAULT '',
    credentials_enc       TEXT NOT NULL DEFAULT '',
    allow_on_public_repos BOOLEAN NOT NULL DEFAULT false,
    jira_custom_fields    TEXT[] NOT NULL DEFAULT '{}',
    jira_issue_template   TEXT NOT NULL DEFAULT '',
    project_key_allowlist TEXT[] NOT NULL DEFAULT '{}',
    status                TEXT NOT NULL DEFAULT 'active',
    created_at            TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at            TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (workspace_id, provider, external_workspace_id)
);

-- 10. Indexed Issues (Hybrid Dense Vector halfvec(1536) + BM25 tsvector, partitioned by repo_visibility)
CREATE TABLE IF NOT EXISTS public.indexed_issues (
    id                 UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id       UUID NOT NULL REFERENCES public.workspaces(id) ON DELETE CASCADE,
    repository_id      UUID REFERENCES public.tracked_repositories(id) ON DELETE CASCADE,
    repo_visibility    TEXT NOT NULL DEFAULT 'private' CHECK (repo_visibility IN ('public','private')),
    provider           TEXT NOT NULL,
    external_issue_key TEXT NOT NULL,
    external_issue_id  TEXT NOT NULL,
    title              TEXT NOT NULL,
    body_text          TEXT NOT NULL DEFAULT '',
    custom_fields_json JSONB NOT NULL DEFAULT '{}'::jsonb,
    state              TEXT NOT NULL DEFAULT 'open',
    priority           TEXT NOT NULL DEFAULT '',
    labels             TEXT[] NOT NULL DEFAULT '{}',
    author_handle      TEXT NOT NULL DEFAULT '',
    tsv                TSVECTOR GENERATED ALWAYS AS (to_tsvector('english', coalesce(title,'') || ' ' || coalesce(body_text,'') || ' ' || coalesce(external_issue_key,''))) STORED,
    embedding          halfvec(1536),
    content_sha256     TEXT NOT NULL,
    updated_at         TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (workspace_id, provider, external_issue_id)
);

CREATE INDEX IF NOT EXISTS idx_indexed_issues_ws_vis_repo
    ON public.indexed_issues (workspace_id, repo_visibility, repository_id, updated_at DESC);

CREATE INDEX IF NOT EXISTS idx_indexed_issues_tsv_gin
    ON public.indexed_issues USING gin (tsv);

CREATE INDEX IF NOT EXISTS idx_indexed_issues_embedding_hnsw
    ON public.indexed_issues USING hnsw (embedding halfvec_cosine_ops)
    WITH (m = 16, ef_construction = 64);

-- 11. Issue Enrichment Single Living Comment State (Debounced + SHA256 Dedup)
CREATE TABLE IF NOT EXISTS public.issue_enrichments (
    id                    UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id          UUID NOT NULL REFERENCES public.workspaces(id) ON DELETE CASCADE,
    indexed_issue_id      UUID NOT NULL REFERENCES public.indexed_issues(id) ON DELETE CASCADE,
    enrichment_comment_id TEXT NOT NULL DEFAULT '',
    duplicates_json       JSONB NOT NULL DEFAULT '[]'::jsonb,
    similar_issues_json   JSONB NOT NULL DEFAULT '[]'::jsonb,
    related_prs_json      JSONB NOT NULL DEFAULT '[]'::jsonb,
    suggested_assignees   JSONB NOT NULL DEFAULT '[]'::jsonb,
    applied_labels        TEXT[] NOT NULL DEFAULT '{}',
    create_plan_checked   BOOLEAN NOT NULL DEFAULT false,
    last_content_sha256   TEXT NOT NULL,
    debounce_until        TIMESTAMPTZ,
    updated_at            TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (indexed_issue_id)
);

-- 12. PR-to-Issue Validation Assessments (Commit-Bound 3-State Checklist)
CREATE TABLE IF NOT EXISTS public.pr_linked_issue_assessments (
    id                  UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id        UUID NOT NULL REFERENCES public.workspaces(id) ON DELETE CASCADE,
    repository_id       UUID NOT NULL REFERENCES public.tracked_repositories(id) ON DELETE CASCADE,
    pull_number         INT NOT NULL,
    commit_sha          TEXT NOT NULL,
    indexed_issue_id    UUID REFERENCES public.indexed_issues(id) ON DELETE SET NULL,
    external_issue_key  TEXT NOT NULL,
    provider            TEXT NOT NULL,
    link_role           TEXT NOT NULL CHECK (link_role IN ('direct_target','background_context')),
    link_source         TEXT NOT NULL CHECK (link_source IN ('pr_title','branch_name','closing_keyword','provider_link','description_ref')),
    gate_blocked        BOOLEAN NOT NULL DEFAULT false,
    gate_reason         TEXT NOT NULL DEFAULT '',
    objectives_json     JSONB NOT NULL DEFAULT '[]'::jsonb,
    overall_status      TEXT NOT NULL CHECK (overall_status IN ('addressed','partial','not_addressed','unclear','context_only','inaccessible')),
    evaluated_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (workspace_id, repository_id, pull_number, commit_sha, provider, external_issue_key)
);

CREATE INDEX IF NOT EXISTS idx_pr_linked_issue_assessments_lookup
    ON public.pr_linked_issue_assessments (workspace_id, repository_id, pull_number, evaluated_at DESC);

-- =============================================================================
-- 4.3 CodeRabbit Plan Tables
-- =============================================================================

-- 13. Auto-Planning Label & Tracker Rulesets (!exclude beats include)
CREATE TABLE IF NOT EXISTS public.auto_planning_rulesets (
    id                  UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id        UUID NOT NULL REFERENCES public.workspaces(id) ON DELETE CASCADE,
    repository_id       UUID REFERENCES public.tracked_repositories(id) ON DELETE CASCADE,
    provider            TEXT NOT NULL,
    enabled             BOOLEAN NOT NULL DEFAULT false,
    include_labels      TEXT[] NOT NULL DEFAULT '{}',
    exclude_labels      TEXT[] NOT NULL DEFAULT '{}',
    allow_bot_labels    BOOLEAN NOT NULL DEFAULT false,
    tracker_filter_json JSONB NOT NULL DEFAULT '{}'::jsonb,
    updated_by          UUID NOT NULL,
    updated_at          TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- 14. Coding Plans Header
CREATE TABLE IF NOT EXISTS public.coding_plans (
    id                    UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id          UUID NOT NULL REFERENCES public.workspaces(id) ON DELETE CASCADE,
    repository_id         UUID REFERENCES public.tracked_repositories(id) ON DELETE SET NULL,
    source_kind           TEXT NOT NULL CHECK (source_kind IN ('web_freeform','github_issue','gitlab_issue','ado_work_item','jira_issue','linear_issue','pr_plan')),
    indexed_issue_id      UUID REFERENCES public.indexed_issues(id) ON DELETE SET NULL,
    source_pull_number    INT NOT NULL DEFAULT 0,
    title                 TEXT NOT NULL,
    input_prompt          TEXT NOT NULL,
    attachments_json      JSONB NOT NULL DEFAULT '[]'::jsonb,
    repo_resolution_json  JSONB NOT NULL DEFAULT '{}'::jsonb,
    status                TEXT NOT NULL CHECK (status IN ('resolving_repo','generating','needs_review','approved','failed')),
    active_version_id     UUID,
    issue_comment_id      TEXT NOT NULL DEFAULT '',
    created_by_user_id    UUID,
    created_at            TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at            TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_coding_plans_ws_updated
    ON public.coding_plans (workspace_id, updated_at DESC);

-- 15. Immutable Coding Plan Versions (6-Section Structure + Sanitizer Output)
CREATE TABLE IF NOT EXISTS public.coding_plan_versions (
    id                     UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id           UUID NOT NULL REFERENCES public.workspaces(id) ON DELETE CASCADE,
    plan_id                UUID NOT NULL REFERENCES public.coding_plans(id) ON DELETE CASCADE,
    version_num            INT NOT NULL,
    base_commit_sha        TEXT NOT NULL DEFAULT '',
    summary_md             TEXT NOT NULL DEFAULT '',
    research_json          JSONB NOT NULL DEFAULT '{}'::jsonb,
    design_choices_json    JSONB NOT NULL DEFAULT '[]'::jsonb,
    phases_json            JSONB NOT NULL DEFAULT '[]'::jsonb,
    tasks_json             JSONB NOT NULL DEFAULT '[]'::jsonb,
    combined_agent_prompt  TEXT NOT NULL DEFAULT '',
    sanitizer_warnings_json JSONB NOT NULL DEFAULT '[]'::jsonb,
    context_sources_json   JSONB NOT NULL DEFAULT '[]'::jsonb,
    trigger_reason         TEXT NOT NULL CHECK (trigger_reason IN ('initial','chat_refinement','redo_replan')),
    created_by_user_id     UUID,
    created_at             TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (plan_id, version_num)
);

-- 16. Plan Collaborative Refinement Messages (Version-Locked)
CREATE TABLE IF NOT EXISTS public.coding_plan_messages (
    id                     UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id           UUID NOT NULL REFERENCES public.workspaces(id) ON DELETE CASCADE,
    plan_id                UUID NOT NULL REFERENCES public.coding_plans(id) ON DELETE CASCADE,
    plan_version_id        UUID NOT NULL REFERENCES public.coding_plan_versions(id) ON DELETE CASCADE,
    role                   TEXT NOT NULL CHECK (role IN ('user','assistant')),
    author_user_id         UUID,
    external_comment_id    TEXT NOT NULL DEFAULT '',
    body_md                TEXT NOT NULL,
    applied_in_version_id  UUID REFERENCES public.coding_plan_versions(id) ON DELETE SET NULL,
    created_at             TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_coding_plan_messages_plan
    ON public.coding_plan_messages (workspace_id, plan_id, created_at ASC);

-- 17. Phase-Selectable Plan Agent Handoffs
CREATE TABLE IF NOT EXISTS public.coding_plan_handoffs (
    id                       UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id             UUID NOT NULL REFERENCES public.workspaces(id) ON DELETE CASCADE,
    plan_version_id          UUID NOT NULL REFERENCES public.coding_plan_versions(id) ON DELETE CASCADE,
    selected_phase_ids       TEXT[] NOT NULL DEFAULT '{}',
    handoff_kind             TEXT NOT NULL CHECK (handoff_kind IN ('prompt_copy','mcp_fetch','coding_agent_task')),
    coding_agent_session_id  UUID,
    actor_user_id            UUID NOT NULL,
    created_at               TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- Apply uniform least-privilege grants and FORCE ROW LEVEL SECURITY across all Wave 4 tables.
DO $$
DECLARE
    tbl TEXT;
    pol TEXT;
BEGIN
    FOREACH tbl IN ARRAY ARRAY[
        'user_scm_oauth_tokens',
        'explain_snapshots',
        'explain_layers',
        'explain_range_summaries',
        'explain_chat_threads',
        'explain_chat_messages',
        'explain_draft_reviews',
        'explain_viewed_files',
        'explain_user_preferences',
        'issue_tracker_connections',
        'indexed_issues',
        'issue_enrichments',
        'pr_linked_issue_assessments',
        'auto_planning_rulesets',
        'coding_plans',
        'coding_plan_versions',
        'coding_plan_messages',
        'coding_plan_handoffs'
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
