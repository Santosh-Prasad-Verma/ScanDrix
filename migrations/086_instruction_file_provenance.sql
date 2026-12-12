-- migrations/086_instruction_file_provenance.sql
-- Tracks discovered in-repo coding-agent and IDE instruction files (AGENTS.md, CLAUDE.md,
-- .cursorrules, .github/copilot-instructions.md, etc.) with SHA-256 content hashes, subtree globs,
-- extraction confidence, and admin approval status under FORCE ROW LEVEL SECURITY.

BEGIN;

CREATE TABLE IF NOT EXISTS public.instruction_file_sources (
    id                    UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id          UUID NOT NULL REFERENCES public.workspaces(id) ON DELETE CASCADE,
    repository_id         VARCHAR(255) NOT NULL,
    source_path           TEXT NOT NULL,
    source_kind           TEXT NOT NULL CHECK (source_kind IN ('native', 'ide', 'agent_doc', 'copilot', 'windsurf')),
    subdir                TEXT NOT NULL DEFAULT '',
    content_hash          TEXT NOT NULL,
    extraction_confidence NUMERIC(4,3) NOT NULL DEFAULT 1.000,
    approval_status       TEXT NOT NULL DEFAULT 'PENDING' CHECK (approval_status IN ('AUTO', 'PENDING', 'APPROVED', 'REJECTED')),
    approved_by           UUID,
    approved_at           TIMESTAMPTZ,
    scoped_path_globs     JSONB NOT NULL DEFAULT '[]'::jsonb,
    extracted_rules       JSONB NOT NULL DEFAULT '[]'::jsonb,
    created_at            TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at            TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT uq_instruction_file_sources_repo_path UNIQUE (workspace_id, repository_id, source_path)
);

CREATE INDEX IF NOT EXISTS idx_instruction_sources_ws_repo
    ON public.instruction_file_sources (workspace_id, repository_id, source_path);

CREATE INDEX IF NOT EXISTS idx_instruction_sources_pending
    ON public.instruction_file_sources (workspace_id, approval_status, updated_at DESC)
    WHERE approval_status = 'PENDING';

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'anon') THEN
        REVOKE ALL ON public.instruction_file_sources FROM anon;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'authenticated') THEN
        REVOKE ALL ON public.instruction_file_sources FROM authenticated;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'scandrix_app') THEN
        GRANT SELECT, INSERT, UPDATE, DELETE ON public.instruction_file_sources TO scandrix_app;
    END IF;
END $$;

ALTER TABLE public.instruction_file_sources ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.instruction_file_sources FORCE ROW LEVEL SECURITY;

DROP POLICY IF EXISTS instruction_file_sources_tenant_isolation ON public.instruction_file_sources;
CREATE POLICY instruction_file_sources_tenant_isolation ON public.instruction_file_sources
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
