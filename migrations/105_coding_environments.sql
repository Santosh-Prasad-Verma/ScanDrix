-- migrations/105_coding_environments.sql
-- Shared sandbox coding environments (Setup snapshot vs fast Startup restore + multi-port readiness config).

BEGIN;

CREATE TABLE IF NOT EXISTS public.coding_environments (
    id                    UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id          UUID NOT NULL REFERENCES public.workspaces(id) ON DELETE CASCADE,
    repository_id         UUID,
    name                  TEXT NOT NULL,
    provider              TEXT NOT NULL DEFAULT 'e2b',
    base_branch           TEXT NOT NULL DEFAULT 'main',
    setup_commands        JSONB NOT NULL DEFAULT '[]'::jsonb,
    startup_commands      JSONB NOT NULL DEFAULT '[]'::jsonb,
    snapshot_id           TEXT NOT NULL DEFAULT '',
    snapshot_hash         TEXT NOT NULL DEFAULT '',
    snapshot_status       TEXT NOT NULL DEFAULT 'pending' CHECK (snapshot_status IN ('pending', 'building', 'ready', 'failed')),
    snapshot_built_at     TIMESTAMPTZ,
    ports                 JSONB NOT NULL DEFAULT '[]'::jsonb,
    readiness_timeout_sec INTEGER NOT NULL DEFAULT 60 CHECK (readiness_timeout_sec BETWEEN 5 AND 600),
    created_at            TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at            TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE UNIQUE INDEX IF NOT EXISTS uq_coding_environments_ws_repo_name
    ON public.coding_environments (workspace_id, COALESCE(repository_id, '00000000-0000-0000-0000-000000000000'::uuid), name);

CREATE INDEX IF NOT EXISTS idx_coding_environments_ws_repo
    ON public.coding_environments (workspace_id, repository_id, updated_at DESC);

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'anon') THEN
        REVOKE ALL ON public.coding_environments FROM anon;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'authenticated') THEN
        REVOKE ALL ON public.coding_environments FROM authenticated;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'scandrix_app') THEN
        GRANT SELECT, INSERT, UPDATE, DELETE ON public.coding_environments TO scandrix_app;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'scandrix_runtime') THEN
        GRANT SELECT, INSERT, UPDATE, DELETE ON public.coding_environments TO scandrix_runtime;
    END IF;
END $$;

ALTER TABLE public.coding_environments ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.coding_environments FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS coding_environments_tenant_isolation ON public.coding_environments;
CREATE POLICY coding_environments_tenant_isolation ON public.coding_environments
    FOR ALL
    USING (current_setting('app.is_system_worker', true) = 'true' OR workspace_id = public.scandrix_current_tenant_id())
    WITH CHECK (current_setting('app.is_system_worker', true) = 'true' OR workspace_id = public.scandrix_current_tenant_id());

COMMIT;
