-- migrations/069_custom_agents_business_logic_and_notifications.sql
-- Adds persistence for Custom Agent runs/try traces, Business Logic validation
-- runs & previews, directory-scoped code review configs, in-app notifications,
-- and notification routing rules.

BEGIN;

-- 1. Directory scopes & per-directory review settings on tracked_repositories
ALTER TABLE public.tracked_repositories
    ADD COLUMN IF NOT EXISTS directory_scopes JSONB NOT NULL DEFAULT '[]'::jsonb,
    ADD COLUMN IF NOT EXISTS directory_code_review_configs JSONB NOT NULL DEFAULT '{}'::jsonb;

ALTER TABLE public.token_usage_records
    ADD COLUMN IF NOT EXISTS model VARCHAR(255) NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS area VARCHAR(64) NOT NULL DEFAULT 'review',
    ADD COLUMN IF NOT EXISTS is_byok BOOLEAN NOT NULL DEFAULT FALSE;

-- 2. Custom Agent execution health & Try-It trace persistence
CREATE TABLE IF NOT EXISTS public.custom_agent_runs (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id UUID NOT NULL REFERENCES public.workspaces(id) ON DELETE CASCADE,
    repository_id UUID REFERENCES public.tracked_repositories(id) ON DELETE CASCADE,
    agent_id VARCHAR(128) NOT NULL,
    pr_number INT NOT NULL DEFAULT 0,
    status VARCHAR(32) NOT NULL DEFAULT 'ran'
        CHECK (status IN ('ran', 'failed', 'incomplete')),
    reason TEXT,
    posted_count INT NOT NULL DEFAULT 0,
    dropped_count INT NOT NULL DEFAULT 0,
    unfollowed_citations JSONB NOT NULL DEFAULT '[]'::jsonb,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_custom_agent_runs_ws_agent
    ON public.custom_agent_runs (workspace_id, agent_id, created_at DESC);

CREATE TABLE IF NOT EXISTS public.custom_agent_try_runs (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id UUID NOT NULL REFERENCES public.workspaces(id) ON DELETE CASCADE,
    repository_id UUID REFERENCES public.tracked_repositories(id) ON DELETE CASCADE,
    agent_id VARCHAR(128) NOT NULL,
    pr_number INT NOT NULL DEFAULT 0,
    status VARCHAR(32) NOT NULL DEFAULT 'running'
        CHECK (status IN ('running', 'completed', 'incomplete', 'skipped', 'failed')),
    trace JSONB NOT NULL DEFAULT '{}'::jsonb,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    completed_at TIMESTAMPTZ
);

CREATE INDEX IF NOT EXISTS idx_custom_agent_try_runs_ws_created
    ON public.custom_agent_try_runs (workspace_id, created_at DESC);

-- 3. Business Logic Validation runs & preview tokens
CREATE TABLE IF NOT EXISTS public.business_logic_runs (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id UUID NOT NULL REFERENCES public.workspaces(id) ON DELETE CASCADE,
    team_id UUID REFERENCES public.teams(id) ON DELETE SET NULL,
    repository_id UUID REFERENCES public.tracked_repositories(id) ON DELETE CASCADE,
    pr_number INT NOT NULL DEFAULT 0,
    author VARCHAR(255) NOT NULL DEFAULT '',
    tracker VARCHAR(128) NOT NULL DEFAULT '',
    task_id VARCHAR(255) NOT NULL DEFAULT '',
    verdict_status VARCHAR(32) NOT NULL DEFAULT 'skipped'
        CHECK (verdict_status IN ('compliant', 'issues_found', 'skipped', 'task_too_thin', 'task_missing', 'task_required')),
    met_count INT NOT NULL DEFAULT 0,
    partial_count INT NOT NULL DEFAULT 0,
    missing_count INT NOT NULL DEFAULT 0,
    out_of_scope_count INT NOT NULL DEFAULT 0,
    agreed BOOLEAN,
    couldnt_read_reason TEXT,
    missed_topics JSONB NOT NULL DEFAULT '[]'::jsonb,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_business_logic_runs_ws_created
    ON public.business_logic_runs (workspace_id, created_at DESC);

CREATE TABLE IF NOT EXISTS public.business_logic_previews (
    token VARCHAR(128) PRIMARY KEY,
    workspace_id UUID NOT NULL REFERENCES public.workspaces(id) ON DELETE CASCADE,
    repository_id UUID REFERENCES public.tracked_repositories(id) ON DELETE CASCADE,
    pr_number INT NOT NULL DEFAULT 0,
    pr_url TEXT NOT NULL DEFAULT '',
    comment_body TEXT NOT NULL DEFAULT '',
    payload JSONB NOT NULL DEFAULT '{}'::jsonb,
    posted BOOLEAN NOT NULL DEFAULT FALSE,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    expires_at TIMESTAMPTZ NOT NULL DEFAULT (NOW() + INTERVAL '2 hours')
);

CREATE INDEX IF NOT EXISTS idx_business_logic_previews_ws_exp
    ON public.business_logic_previews (workspace_id, expires_at);

-- 4. In-App Notifications & Routing Rules
CREATE TABLE IF NOT EXISTS public.in_app_notifications (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id UUID NOT NULL REFERENCES public.workspaces(id) ON DELETE CASCADE,
    user_id UUID REFERENCES public.users(uuid) ON DELETE CASCADE,
    category VARCHAR(64) NOT NULL DEFAULT 'system',
    severity VARCHAR(32) NOT NULL DEFAULT 'info',
    title VARCHAR(512) NOT NULL,
    body TEXT NOT NULL DEFAULT '',
    link_url TEXT,
    metadata JSONB NOT NULL DEFAULT '{}'::jsonb,
    read_at TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_in_app_notifications_ws_created
    ON public.in_app_notifications (workspace_id, created_at DESC);

CREATE TABLE IF NOT EXISTS public.workspace_notification_routing_rules (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id UUID NOT NULL REFERENCES public.workspaces(id) ON DELETE CASCADE,
    event_key VARCHAR(128) NOT NULL,
    channel VARCHAR(64) NOT NULL,
    enabled BOOLEAN NOT NULL DEFAULT TRUE,
    config JSONB NOT NULL DEFAULT '{}'::jsonb,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT uq_workspace_notification_routing_rules_ws_event_ch UNIQUE (workspace_id, event_key, channel)
);

-- 5. Enable & Force RLS across all new tables
DO $$
DECLARE
    tbl TEXT;
BEGIN
    FOREACH tbl IN ARRAY ARRAY[
        'custom_agent_runs',
        'custom_agent_try_runs',
        'business_logic_runs',
        'business_logic_previews',
        'in_app_notifications',
        'workspace_notification_routing_rules'
    ]
    LOOP
        EXECUTE format('ALTER TABLE public.%I ENABLE ROW LEVEL SECURITY', tbl);
        EXECUTE format('ALTER TABLE public.%I FORCE ROW LEVEL SECURITY', tbl);
        EXECUTE format('DROP POLICY IF EXISTS tenant_isolation_%I ON public.%I', tbl, tbl);
        EXECUTE format(
            'CREATE POLICY tenant_isolation_%I ON public.%I FOR ALL USING (current_setting(''app.is_system_worker'', true) = ''true'' OR workspace_id = NULLIF(current_setting(''app.current_tenant_id'', true), '''')::uuid) WITH CHECK (current_setting(''app.is_system_worker'', true) = ''true'' OR workspace_id = NULLIF(current_setting(''app.current_tenant_id'', true), '''')::uuid)',
            tbl, tbl
        );
        IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'anon') THEN
            EXECUTE format('REVOKE ALL ON public.%I FROM anon', tbl);
        END IF;
        IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'authenticated') THEN
            EXECUTE format('REVOKE ALL ON public.%I FROM authenticated', tbl);
        END IF;
        IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'scandrix_app') THEN
            EXECUTE format('GRANT SELECT, INSERT, UPDATE, DELETE ON public.%I TO scandrix_app', tbl);
        END IF;
    END LOOP;
END $$;

COMMIT;
