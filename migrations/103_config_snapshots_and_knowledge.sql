-- migrations/103_config_snapshots_and_knowledge.sql
-- 7-step hierarchical config policies, immutable per-run config snapshots, connected knowledge repos,
-- SQL visibility firewall for private knowledge chunks, and cross-repo guidelines.

BEGIN;

CREATE TABLE IF NOT EXISTS public.workspace_config_policies (
    id                       UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id             UUID NOT NULL REFERENCES public.workspaces(id) ON DELETE CASCADE,
    scope                    TEXT NOT NULL CHECK (scope IN ('WORKSPACE_LOCK', 'ORG_OVERRIDE', 'REPO_UI', 'CENTRAL_CONFIG')),
    repository_id            UUID,
    sparse_patch             JSONB NOT NULL DEFAULT '{}'::jsonb,
    locked_keys              JSONB NOT NULL DEFAULT '[]'::jsonb,
    enforce_protected_branch BOOLEAN NOT NULL DEFAULT true,
    protected_branch         TEXT NOT NULL DEFAULT 'main',
    updated_by               UUID,
    created_at               TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at               TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE UNIQUE INDEX IF NOT EXISTS idx_workspace_config_policies_unique_scope
    ON public.workspace_config_policies (workspace_id, scope, COALESCE(repository_id, '00000000-0000-0000-0000-000000000000'::uuid));

CREATE TABLE IF NOT EXISTS public.review_run_config_snapshots (
    id                 UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id       UUID NOT NULL REFERENCES public.workspaces(id) ON DELETE CASCADE,
    repository_id      UUID,
    review_id          UUID,
    ide_review_id      UUID,
    config_hash        TEXT NOT NULL,
    effective_config   JSONB NOT NULL,
    audit_trail        JSONB NOT NULL,
    locked_keys        JSONB NOT NULL DEFAULT '[]'::jsonb,
    subdir_rules_count INTEGER NOT NULL DEFAULT 0,
    source_branch      TEXT NOT NULL DEFAULT '',
    protected_branch   TEXT NOT NULL DEFAULT '',
    created_at         TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_review_run_config_snapshots_ws_created
    ON public.review_run_config_snapshots (workspace_id, created_at DESC);

CREATE INDEX IF NOT EXISTS idx_review_run_config_snapshots_review
    ON public.review_run_config_snapshots (review_id)
    WHERE review_id IS NOT NULL;

CREATE TABLE IF NOT EXISTS public.knowledge_repositories (
    id             UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id   UUID NOT NULL REFERENCES public.workspaces(id) ON DELETE CASCADE,
    repo_slug      TEXT NOT NULL,
    provider       TEXT NOT NULL DEFAULT 'github',
    branch         TEXT NOT NULL DEFAULT 'main',
    is_private     BOOLEAN NOT NULL DEFAULT true,
    visibility     TEXT NOT NULL DEFAULT 'private' CHECK (visibility IN ('private', 'internal', 'public')),
    status         TEXT NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'indexed', 'failed')),
    files_indexed  INTEGER NOT NULL DEFAULT 0 CHECK (files_indexed >= 0 AND files_indexed <= 96),
    total_bytes    INTEGER NOT NULL DEFAULT 0 CHECK (total_bytes >= 0),
    last_synced_at TIMESTAMPTZ,
    created_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT uq_knowledge_repositories_ws_provider_slug UNIQUE (workspace_id, provider, repo_slug)
);

CREATE TABLE IF NOT EXISTS public.knowledge_repo_chunks (
    id                UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    knowledge_repo_id UUID NOT NULL REFERENCES public.knowledge_repositories(id) ON DELETE CASCADE,
    workspace_id      UUID NOT NULL REFERENCES public.workspaces(id) ON DELETE CASCADE,
    file_path         TEXT NOT NULL,
    chunk_index       INTEGER NOT NULL DEFAULT 0,
    content           TEXT NOT NULL,
    byte_size         INTEGER NOT NULL CHECK (byte_size >= 0 AND byte_size <= 24576),
    is_private_source BOOLEAN NOT NULL DEFAULT true,
    sha256            TEXT NOT NULL,
    created_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT uq_knowledge_repo_chunk_path_idx UNIQUE (knowledge_repo_id, file_path, chunk_index)
);

CREATE INDEX IF NOT EXISTS idx_knowledge_repo_chunks_ws_repo
    ON public.knowledge_repo_chunks (workspace_id, knowledge_repo_id, is_private_source);

CREATE TABLE IF NOT EXISTS public.cross_repo_guidelines (
    id             UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id   UUID NOT NULL REFERENCES public.workspaces(id) ON DELETE CASCADE,
    source_repo    TEXT NOT NULL,
    file_path      TEXT NOT NULL,
    apply_to_globs JSONB NOT NULL DEFAULT '["**/*"]'::jsonb,
    content        TEXT NOT NULL,
    sha256         TEXT NOT NULL,
    soft_opted_out BOOLEAN NOT NULL DEFAULT false,
    opted_out_by   UUID,
    opted_out_at   TIMESTAMPTZ,
    created_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT uq_cross_repo_guidelines_ws_repo_path UNIQUE (workspace_id, source_repo, file_path)
);

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'anon') THEN
        REVOKE ALL ON public.workspace_config_policies FROM anon;
        REVOKE ALL ON public.review_run_config_snapshots FROM anon;
        REVOKE ALL ON public.knowledge_repositories FROM anon;
        REVOKE ALL ON public.knowledge_repo_chunks FROM anon;
        REVOKE ALL ON public.cross_repo_guidelines FROM anon;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'authenticated') THEN
        REVOKE ALL ON public.workspace_config_policies FROM authenticated;
        REVOKE ALL ON public.review_run_config_snapshots FROM authenticated;
        REVOKE ALL ON public.knowledge_repositories FROM authenticated;
        REVOKE ALL ON public.knowledge_repo_chunks FROM authenticated;
        REVOKE ALL ON public.cross_repo_guidelines FROM authenticated;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'scandrix_app') THEN
        GRANT SELECT, INSERT, UPDATE, DELETE ON public.workspace_config_policies TO scandrix_app;
        GRANT SELECT, INSERT, UPDATE, DELETE ON public.review_run_config_snapshots TO scandrix_app;
        GRANT SELECT, INSERT, UPDATE, DELETE ON public.knowledge_repositories TO scandrix_app;
        GRANT SELECT, INSERT, UPDATE, DELETE ON public.knowledge_repo_chunks TO scandrix_app;
        GRANT SELECT, INSERT, UPDATE, DELETE ON public.cross_repo_guidelines TO scandrix_app;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'scandrix_runtime') THEN
        GRANT SELECT, INSERT, UPDATE, DELETE ON public.workspace_config_policies TO scandrix_runtime;
        GRANT SELECT, INSERT, UPDATE, DELETE ON public.review_run_config_snapshots TO scandrix_runtime;
        GRANT SELECT, INSERT, UPDATE, DELETE ON public.knowledge_repositories TO scandrix_runtime;
        GRANT SELECT, INSERT, UPDATE, DELETE ON public.knowledge_repo_chunks TO scandrix_runtime;
        GRANT SELECT, INSERT, UPDATE, DELETE ON public.cross_repo_guidelines TO scandrix_runtime;
    END IF;
END $$;

ALTER TABLE public.workspace_config_policies ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.workspace_config_policies FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS workspace_config_policies_tenant_isolation ON public.workspace_config_policies;
CREATE POLICY workspace_config_policies_tenant_isolation ON public.workspace_config_policies
    FOR ALL
    USING (current_setting('app.is_system_worker', true) = 'true' OR workspace_id = public.scandrix_current_tenant_id())
    WITH CHECK (current_setting('app.is_system_worker', true) = 'true' OR workspace_id = public.scandrix_current_tenant_id());

ALTER TABLE public.review_run_config_snapshots ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.review_run_config_snapshots FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS review_run_config_snapshots_tenant_isolation ON public.review_run_config_snapshots;
CREATE POLICY review_run_config_snapshots_tenant_isolation ON public.review_run_config_snapshots
    FOR ALL
    USING (current_setting('app.is_system_worker', true) = 'true' OR workspace_id = public.scandrix_current_tenant_id())
    WITH CHECK (current_setting('app.is_system_worker', true) = 'true' OR workspace_id = public.scandrix_current_tenant_id());

ALTER TABLE public.knowledge_repositories ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.knowledge_repositories FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS knowledge_repositories_tenant_isolation ON public.knowledge_repositories;
CREATE POLICY knowledge_repositories_tenant_isolation ON public.knowledge_repositories
    FOR ALL
    USING (current_setting('app.is_system_worker', true) = 'true' OR workspace_id = public.scandrix_current_tenant_id())
    WITH CHECK (current_setting('app.is_system_worker', true) = 'true' OR workspace_id = public.scandrix_current_tenant_id());

ALTER TABLE public.knowledge_repo_chunks ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.knowledge_repo_chunks FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS knowledge_repo_chunks_tenant_isolation ON public.knowledge_repo_chunks;
-- SQL visibility firewall: block private knowledge chunks whenever target_repo_is_public = 'true',
-- even during system worker runs.
CREATE POLICY knowledge_repo_chunks_tenant_isolation ON public.knowledge_repo_chunks
    FOR ALL
    USING (
        (current_setting('app.is_system_worker', true) = 'true' OR workspace_id = public.scandrix_current_tenant_id())
        AND (
            COALESCE(current_setting('app.target_repo_is_public', true), '') <> 'true'
            OR is_private_source = false
        )
    )
    WITH CHECK (
        current_setting('app.is_system_worker', true) = 'true' OR workspace_id = public.scandrix_current_tenant_id()
    );

ALTER TABLE public.cross_repo_guidelines ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.cross_repo_guidelines FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS cross_repo_guidelines_tenant_isolation ON public.cross_repo_guidelines;
CREATE POLICY cross_repo_guidelines_tenant_isolation ON public.cross_repo_guidelines
    FOR ALL
    USING (current_setting('app.is_system_worker', true) = 'true' OR workspace_id = public.scandrix_current_tenant_id())
    WITH CHECK (current_setting('app.is_system_worker', true) = 'true' OR workspace_id = public.scandrix_current_tenant_id());

COMMIT;
