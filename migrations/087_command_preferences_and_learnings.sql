-- migrations/087_command_preferences_and_learnings.sql
-- Stores per-PR interactive command state (pause/resume/sticky summary debounce) and
-- conversation-derived team learnings under FORCE ROW LEVEL SECURITY.

BEGIN;

CREATE TABLE IF NOT EXISTS public.pr_review_preferences (
    id                        UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id              UUID NOT NULL REFERENCES public.workspaces(id) ON DELETE CASCADE,
    repository_id             VARCHAR(255) NOT NULL,
    pull_number               INTEGER NOT NULL CHECK (pull_number > 0),
    paused_all                BOOLEAN NOT NULL DEFAULT false,
    paused_paths              JSONB NOT NULL DEFAULT '[]'::jsonb,
    paused_until              TIMESTAMPTZ,
    sticky_summary_comment_id TEXT NOT NULL DEFAULT '',
    updated_by                TEXT NOT NULL DEFAULT '',
    created_at                TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at                TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT uq_pr_review_preferences_ws_repo_pr UNIQUE (workspace_id, repository_id, pull_number)
);

CREATE INDEX IF NOT EXISTS idx_pr_review_preferences_paused_until
    ON public.pr_review_preferences (paused_until)
    WHERE paused_until IS NOT NULL;

CREATE TABLE IF NOT EXISTS public.conversation_learnings (
    id            UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id  UUID NOT NULL REFERENCES public.workspaces(id) ON DELETE CASCADE,
    repository_id VARCHAR(255) NOT NULL DEFAULT '',
    pull_number   INTEGER NOT NULL DEFAULT 0,
    comment_id    TEXT NOT NULL DEFAULT '',
    learning_kind TEXT NOT NULL DEFAULT 'remember' CHECK (learning_kind IN ('remember', 'dismissal', 'feedback')),
    rule_text     TEXT NOT NULL,
    actor         TEXT NOT NULL DEFAULT '',
    rule_id       UUID,
    promoted_at   TIMESTAMPTZ,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at    TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_conversation_learnings_ws_repo_created
    ON public.conversation_learnings (workspace_id, repository_id, created_at DESC);

CREATE INDEX IF NOT EXISTS idx_conversation_learnings_unpromoted
    ON public.conversation_learnings (workspace_id, learning_kind, created_at DESC)
    WHERE promoted_at IS NULL;

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'anon') THEN
        REVOKE ALL ON public.pr_review_preferences FROM anon;
        REVOKE ALL ON public.conversation_learnings FROM anon;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'authenticated') THEN
        REVOKE ALL ON public.pr_review_preferences FROM authenticated;
        REVOKE ALL ON public.conversation_learnings FROM authenticated;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'scandrix_app') THEN
        GRANT SELECT, INSERT, UPDATE, DELETE ON public.pr_review_preferences TO scandrix_app;
        GRANT SELECT, INSERT, UPDATE, DELETE ON public.conversation_learnings TO scandrix_app;
    END IF;
END $$;

ALTER TABLE public.pr_review_preferences ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.pr_review_preferences FORCE ROW LEVEL SECURITY;

DROP POLICY IF EXISTS pr_review_preferences_tenant_isolation ON public.pr_review_preferences;
CREATE POLICY pr_review_preferences_tenant_isolation ON public.pr_review_preferences
    FOR ALL
    USING (
        current_setting('app.is_system_worker', true) = 'true'
        OR workspace_id = NULLIF(current_setting('app.current_tenant_id', true), '')::uuid
    )
    WITH CHECK (
        current_setting('app.is_system_worker', true) = 'true'
        OR workspace_id = NULLIF(current_setting('app.current_tenant_id', true), '')::uuid
    );

ALTER TABLE public.conversation_learnings ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.conversation_learnings FORCE ROW LEVEL SECURITY;

DROP POLICY IF EXISTS conversation_learnings_tenant_isolation ON public.conversation_learnings;
CREATE POLICY conversation_learnings_tenant_isolation ON public.conversation_learnings
    FOR ALL
    USING (
        current_setting('app.is_system_worker', true) = 'true'
        OR workspace_id = NULLIF(current_setting('app.current_tenant_id', true), '')::uuid
    )
    WITH CHECK (
        current_setting('app.is_system_worker', true) = 'true'
        OR workspace_id = NULLIF(current_setting('app.current_tenant_id', true), '')::uuid
    );

COMMIT;
