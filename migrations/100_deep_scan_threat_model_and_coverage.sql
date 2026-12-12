-- migrations/100_deep_scan_threat_model_and_coverage.sql
-- Adds threat_model snapshot column to security_scans and persists longitudinal
-- per-repository threat models & coverage ledgers with strict tenant RLS isolation.

BEGIN;

ALTER TABLE public.security_scans
    ADD COLUMN IF NOT EXISTS threat_model JSONB NOT NULL DEFAULT '{}'::jsonb;

CREATE TABLE IF NOT EXISTS public.repository_security_ledgers (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id UUID NOT NULL REFERENCES public.workspaces(id) ON DELETE CASCADE,
    repository_id UUID NOT NULL REFERENCES public.tracked_repositories(id) ON DELETE CASCADE,
    target_key TEXT NOT NULL DEFAULT '',
    last_scan_id UUID REFERENCES public.security_scans(id) ON DELETE SET NULL,
    threat_model JSONB NOT NULL DEFAULT '{}'::jsonb,
    coverage_ledger JSONB NOT NULL DEFAULT '{}'::jsonb,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT uq_repository_security_ledgers_ws_repo UNIQUE (workspace_id, repository_id)
);

CREATE INDEX IF NOT EXISTS idx_repo_security_ledgers_last_scan
    ON public.repository_security_ledgers (last_scan_id)
    WHERE last_scan_id IS NOT NULL;

CREATE INDEX IF NOT EXISTS idx_repo_security_ledgers_repo
    ON public.repository_security_ledgers (repository_id);

ALTER TABLE public.repository_security_ledgers ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.repository_security_ledgers FORCE ROW LEVEL SECURITY;

DROP POLICY IF EXISTS tenant_isolation_repository_security_ledgers ON public.repository_security_ledgers;
CREATE POLICY tenant_isolation_repository_security_ledgers ON public.repository_security_ledgers
    FOR ALL
    USING (
        (SELECT pg_catalog.current_setting('app.is_system_worker', true)) = 'true'
        OR workspace_id = (SELECT public.scandrix_current_tenant_id())
    )
    WITH CHECK (
        (SELECT pg_catalog.current_setting('app.is_system_worker', true)) = 'true'
        OR workspace_id = (SELECT public.scandrix_current_tenant_id())
    );

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'anon') THEN
        REVOKE ALL ON public.repository_security_ledgers FROM anon;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'authenticated') THEN
        REVOKE ALL ON public.repository_security_ledgers FROM authenticated;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'scandrix_app') THEN
        GRANT SELECT, INSERT, UPDATE, DELETE ON public.repository_security_ledgers TO scandrix_app;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'scandrix_runtime') THEN
        GRANT SELECT, INSERT, UPDATE, DELETE ON public.repository_security_ledgers TO scandrix_runtime;
    END IF;
END $$;

COMMIT;
