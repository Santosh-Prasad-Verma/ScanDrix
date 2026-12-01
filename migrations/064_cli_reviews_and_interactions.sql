-- migrations/064_cli_reviews_and_interactions.sql
-- Persists CLI review execution summaries, coding-agent session captures/events, and AI interaction analytics with strict tenant RLS.

BEGIN;

CREATE TABLE IF NOT EXISTS public.cli_review_runs (
    id              VARCHAR(128) PRIMARY KEY,
    workspace_id    UUID NOT NULL REFERENCES public.workspaces(id) ON DELETE CASCADE,
    correlation_id  VARCHAR(128) NOT NULL DEFAULT '',
    summary         TEXT NOT NULL DEFAULT '',
    issues_count    INTEGER NOT NULL DEFAULT 0,
    files_analyzed  INTEGER NOT NULL DEFAULT 0,
    duration_ms     BIGINT NOT NULL DEFAULT 0,
    status          VARCHAR(32) NOT NULL DEFAULT 'COMPLETED',
    user_email      VARCHAR(255) NOT NULL DEFAULT '',
    branch          VARCHAR(255) NOT NULL DEFAULT '',
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_cli_review_runs_workspace_created
    ON public.cli_review_runs (workspace_id, created_at DESC, id ASC);

CREATE TABLE IF NOT EXISTS public.cli_session_captures (
    capture_id                VARCHAR(128) PRIMARY KEY,
    workspace_id              UUID NOT NULL REFERENCES public.workspaces(id) ON DELETE CASCADE,
    team_id                   VARCHAR(128) NOT NULL DEFAULT '',
    event                     VARCHAR(64) NOT NULL DEFAULT '',
    summary                   TEXT NOT NULL DEFAULT '',
    signals_json              JSONB NOT NULL DEFAULT '{}'::jsonb,
    status                    VARCHAR(32) NOT NULL DEFAULT 'pending',
    classified_decisions_json JSONB NOT NULL DEFAULT '[]'::jsonb,
    classification_source     VARCHAR(64) NOT NULL DEFAULT '',
    error_message             TEXT NOT NULL DEFAULT '',
    created_at                TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at                TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_cli_session_captures_workspace
    ON public.cli_session_captures (workspace_id, team_id, created_at DESC);

CREATE TABLE IF NOT EXISTS public.cli_session_events (
    id                    VARCHAR(128) PRIMARY KEY,
    workspace_id          UUID NOT NULL REFERENCES public.workspaces(id) ON DELETE CASCADE,
    team_id               VARCHAR(128) NOT NULL DEFAULT '',
    session_id            VARCHAR(128) NOT NULL,
    event_type            VARCHAR(64) NOT NULL DEFAULT '',
    branch                VARCHAR(255) NOT NULL DEFAULT '',
    payload_json          JSONB NOT NULL DEFAULT '{}'::jsonb,
    classification_status VARCHAR(32) NOT NULL DEFAULT '',
    decisions_json        JSONB NOT NULL DEFAULT '[]'::jsonb,
    classification_source VARCHAR(64) NOT NULL DEFAULT '',
    classification_error  TEXT NOT NULL DEFAULT '',
    classified_at         TIMESTAMPTZ,
    event_timestamp       TIMESTAMPTZ NOT NULL DEFAULT now(),
    created_at            TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at            TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_cli_session_events_session
    ON public.cli_session_events (workspace_id, session_id, event_timestamp ASC);

CREATE TABLE IF NOT EXISTS public.interaction_executions (
    id                  UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id        UUID NOT NULL REFERENCES public.workspaces(id) ON DELETE CASCADE,
    team_id             VARCHAR(128) NOT NULL DEFAULT '',
    platform_user_id    VARCHAR(255) NOT NULL DEFAULT '',
    interaction_type    VARCHAR(128) NOT NULL,
    interaction_command VARCHAR(255) NOT NULL DEFAULT '',
    button_label        VARCHAR(255) NOT NULL DEFAULT '',
    interaction_date    TIMESTAMPTZ NOT NULL DEFAULT now(),
    created_at          TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_interaction_executions_workspace_date
    ON public.interaction_executions (workspace_id, interaction_date DESC);

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'anon') THEN
        REVOKE ALL ON public.cli_review_runs FROM anon;
        REVOKE ALL ON public.cli_session_captures FROM anon;
        REVOKE ALL ON public.cli_session_events FROM anon;
        REVOKE ALL ON public.interaction_executions FROM anon;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'authenticated') THEN
        REVOKE ALL ON public.cli_review_runs FROM authenticated;
        REVOKE ALL ON public.cli_session_captures FROM authenticated;
        REVOKE ALL ON public.cli_session_events FROM authenticated;
        REVOKE ALL ON public.interaction_executions FROM authenticated;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'scandrix_app') THEN
        GRANT SELECT, INSERT, UPDATE, DELETE ON public.cli_review_runs TO scandrix_app;
        GRANT SELECT, INSERT, UPDATE, DELETE ON public.cli_session_captures TO scandrix_app;
        GRANT SELECT, INSERT, UPDATE, DELETE ON public.cli_session_events TO scandrix_app;
        GRANT SELECT, INSERT, UPDATE, DELETE ON public.interaction_executions TO scandrix_app;
    END IF;
END $$;

ALTER TABLE public.cli_review_runs ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.cli_review_runs FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS cli_review_runs_tenant_isolation ON public.cli_review_runs;
CREATE POLICY cli_review_runs_tenant_isolation ON public.cli_review_runs
    FOR ALL
    USING (
        current_setting('app.is_system_worker', true) = 'true'
        OR workspace_id = NULLIF(current_setting('app.current_tenant_id', true), '')::uuid
    )
    WITH CHECK (
        current_setting('app.is_system_worker', true) = 'true'
        OR workspace_id = NULLIF(current_setting('app.current_tenant_id', true), '')::uuid
    );

ALTER TABLE public.cli_session_captures ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.cli_session_captures FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS cli_session_captures_tenant_isolation ON public.cli_session_captures;
CREATE POLICY cli_session_captures_tenant_isolation ON public.cli_session_captures
    FOR ALL
    USING (
        current_setting('app.is_system_worker', true) = 'true'
        OR workspace_id = NULLIF(current_setting('app.current_tenant_id', true), '')::uuid
    )
    WITH CHECK (
        current_setting('app.is_system_worker', true) = 'true'
        OR workspace_id = NULLIF(current_setting('app.current_tenant_id', true), '')::uuid
    );

ALTER TABLE public.cli_session_events ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.cli_session_events FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS cli_session_events_tenant_isolation ON public.cli_session_events;
CREATE POLICY cli_session_events_tenant_isolation ON public.cli_session_events
    FOR ALL
    USING (
        current_setting('app.is_system_worker', true) = 'true'
        OR workspace_id = NULLIF(current_setting('app.current_tenant_id', true), '')::uuid
    )
    WITH CHECK (
        current_setting('app.is_system_worker', true) = 'true'
        OR workspace_id = NULLIF(current_setting('app.current_tenant_id', true), '')::uuid
    );

ALTER TABLE public.interaction_executions ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.interaction_executions FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS interaction_executions_tenant_isolation ON public.interaction_executions;
CREATE POLICY interaction_executions_tenant_isolation ON public.interaction_executions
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
