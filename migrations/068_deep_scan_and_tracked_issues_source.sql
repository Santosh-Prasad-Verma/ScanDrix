-- migrations/068_deep_scan_and_tracked_issues_source.sql
-- Persists whole-repository security scans (Deep Scan), scheduled scan policies,
-- and links security scan findings stored in tracked_issues.

BEGIN;

CREATE TABLE IF NOT EXISTS public.security_scans (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id UUID NOT NULL REFERENCES public.workspaces(id) ON DELETE CASCADE,
    team_id UUID REFERENCES public.teams(id) ON DELETE SET NULL,
    repository_id UUID NOT NULL REFERENCES public.tracked_repositories(id) ON DELETE CASCADE,
    status VARCHAR(32) NOT NULL DEFAULT 'queued'
        CHECK (status IN ('queued', 'running', 'completed', 'stopped_by_budget', 'failed', 'cancelled')),
    mode VARCHAR(32) NOT NULL DEFAULT 'incremental'
        CHECK (mode IN ('incremental', 'full')),
    model_id TEXT,
    max_usd NUMERIC(12, 6),
    max_tokens BIGINT,
    spend_usd NUMERIC(12, 6) NOT NULL DEFAULT 0,
    input_tokens BIGINT NOT NULL DEFAULT 0,
    output_tokens BIGINT NOT NULL DEFAULT 0,
    requests INT NOT NULL DEFAULT 0,
    commit_sha VARCHAR(128),
    coverage JSONB NOT NULL DEFAULT '{}'::jsonb,
    outcome JSONB NOT NULL DEFAULT '{}'::jsonb,
    error_message TEXT,
    started_at TIMESTAMPTZ,
    completed_at TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_security_scans_ws_created
    ON public.security_scans (workspace_id, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_security_scans_repo_status
    ON public.security_scans (workspace_id, repository_id, status);

CREATE TABLE IF NOT EXISTS public.security_scan_schedules (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id UUID NOT NULL REFERENCES public.workspaces(id) ON DELETE CASCADE,
    team_id UUID REFERENCES public.teams(id) ON DELETE SET NULL,
    repository_id UUID NOT NULL REFERENCES public.tracked_repositories(id) ON DELETE CASCADE,
    cadence VARCHAR(32) NOT NULL DEFAULT 'weekly'
        CHECK (cadence IN ('daily', 'weekly')),
    mode VARCHAR(32) NOT NULL DEFAULT 'incremental'
        CHECK (mode IN ('incremental', 'full')),
    model_id TEXT,
    max_usd NUMERIC(12, 6),
    max_tokens BIGINT,
    enabled BOOLEAN NOT NULL DEFAULT TRUE,
    next_run_at TIMESTAMPTZ NOT NULL,
    last_run_at TIMESTAMPTZ,
    last_scan_id UUID REFERENCES public.security_scans(id) ON DELETE SET NULL,
    last_error TEXT,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT uq_security_scan_schedules_ws_repo UNIQUE (workspace_id, repository_id)
);

CREATE INDEX IF NOT EXISTS idx_security_scan_schedules_ws_next
    ON public.security_scan_schedules (workspace_id, enabled, next_run_at);

ALTER TABLE public.tracked_issues
    ADD COLUMN IF NOT EXISTS source VARCHAR(64) NOT NULL DEFAULT 'code_review',
    ADD COLUMN IF NOT EXISTS security_scan_id UUID REFERENCES public.security_scans(id) ON DELETE SET NULL,
    ADD COLUMN IF NOT EXISTS metadata JSONB NOT NULL DEFAULT '{}'::jsonb;

CREATE INDEX IF NOT EXISTS idx_tracked_issues_ws_source
    ON public.tracked_issues (workspace_id, source, created_at DESC);

ALTER TABLE public.security_scans ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.security_scans FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS tenant_isolation_security_scans ON public.security_scans;
CREATE POLICY tenant_isolation_security_scans ON public.security_scans
    FOR ALL
    USING (
        current_setting('app.is_system_worker', true) = 'true'
        OR workspace_id = NULLIF(current_setting('app.current_tenant_id', true), '')::uuid
    )
    WITH CHECK (
        current_setting('app.is_system_worker', true) = 'true'
        OR workspace_id = NULLIF(current_setting('app.current_tenant_id', true), '')::uuid
    );

ALTER TABLE public.security_scan_schedules ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.security_scan_schedules FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS tenant_isolation_security_scan_schedules ON public.security_scan_schedules;
CREATE POLICY tenant_isolation_security_scan_schedules ON public.security_scan_schedules
    FOR ALL
    USING (
        current_setting('app.is_system_worker', true) = 'true'
        OR workspace_id = NULLIF(current_setting('app.current_tenant_id', true), '')::uuid
    )
    WITH CHECK (
        current_setting('app.is_system_worker', true) = 'true'
        OR workspace_id = NULLIF(current_setting('app.current_tenant_id', true), '')::uuid
    );

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'anon') THEN
        REVOKE ALL ON public.security_scans, public.security_scan_schedules FROM anon;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'authenticated') THEN
        REVOKE ALL ON public.security_scans, public.security_scan_schedules FROM authenticated;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'scandrix_app') THEN
        GRANT SELECT, INSERT, UPDATE, DELETE ON public.security_scans TO scandrix_app;
        GRANT SELECT, INSERT, UPDATE, DELETE ON public.security_scan_schedules TO scandrix_app;
    END IF;
END $$;

COMMIT;
