-- migrations/089_cmek_bindings_and_fix_commits.sql
-- Adds per-tenant Cloud KMS / CMEK bindings, zero-retention workspace policy columns,
-- and automated fix commit provenance ledger under FORCE ROW LEVEL SECURITY.

BEGIN;

ALTER TABLE public.workspaces
    ADD COLUMN IF NOT EXISTS zero_retention_enabled BOOLEAN NOT NULL DEFAULT false,
    ADD COLUMN IF NOT EXISTS data_retention_days INTEGER NOT NULL DEFAULT 365 CHECK (data_retention_days >= 0);

CREATE TABLE IF NOT EXISTS public.workspace_kms_bindings (
    id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id    UUID NOT NULL REFERENCES public.workspaces(id) ON DELETE CASCADE,
    provider        TEXT NOT NULL CHECK (provider IN ('aws_kms', 'gcp_kms', 'azure_kv', 'vault_transit', 'local_env')),
    key_uri         TEXT NOT NULL,
    region          TEXT NOT NULL DEFAULT '',
    endpoint        TEXT NOT NULL DEFAULT '',
    key_version     INTEGER NOT NULL DEFAULT 1 CHECK (key_version > 0),
    active          BOOLEAN NOT NULL DEFAULT true,
    last_rotated_at TIMESTAMPTZ,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT uq_workspace_kms_bindings_ws UNIQUE (workspace_id)
);

CREATE INDEX IF NOT EXISTS idx_workspace_kms_bindings_active
    ON public.workspace_kms_bindings (workspace_id, active)
    WHERE active = true;

CREATE TABLE IF NOT EXISTS public.fix_commits (
    id                UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id      UUID NOT NULL REFERENCES public.workspaces(id) ON DELETE CASCADE,
    repository_id     VARCHAR(255) NOT NULL,
    pull_number       INTEGER NOT NULL CHECK (pull_number > 0),
    finding_id        TEXT NOT NULL DEFAULT '',
    mode              TEXT NOT NULL CHECK (mode IN ('dry_run', 'new_branch', 'commit_to_pr')),
    target_branch     TEXT NOT NULL,
    file_path         TEXT NOT NULL,
    commit_sha        TEXT NOT NULL DEFAULT '',
    revert_commit_sha TEXT NOT NULL DEFAULT '',
    status            TEXT NOT NULL CHECK (status IN ('preview', 'applied', 'reverted', 'rejected')),
    sandbox_verified  BOOLEAN NOT NULL DEFAULT false,
    attestation_json  JSONB NOT NULL DEFAULT '{}'::jsonb,
    actor             TEXT NOT NULL DEFAULT '',
    created_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at        TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_fix_commits_ws_repo_pr
    ON public.fix_commits (workspace_id, repository_id, pull_number, created_at DESC);

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'anon') THEN
        REVOKE ALL ON public.workspace_kms_bindings FROM anon;
        REVOKE ALL ON public.fix_commits FROM anon;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'authenticated') THEN
        REVOKE ALL ON public.workspace_kms_bindings FROM authenticated;
        REVOKE ALL ON public.fix_commits FROM authenticated;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'scandrix_app') THEN
        GRANT SELECT, INSERT, UPDATE, DELETE ON public.workspace_kms_bindings TO scandrix_app;
        GRANT SELECT, INSERT, UPDATE, DELETE ON public.fix_commits TO scandrix_app;
    END IF;
END $$;

ALTER TABLE public.workspace_kms_bindings ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.workspace_kms_bindings FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS workspace_kms_bindings_tenant_isolation ON public.workspace_kms_bindings;
CREATE POLICY workspace_kms_bindings_tenant_isolation ON public.workspace_kms_bindings
    FOR ALL
    USING (
        current_setting('app.is_system_worker', true) = 'true'
        OR workspace_id = NULLIF(current_setting('app.current_tenant_id', true), '')::uuid
    )
    WITH CHECK (
        current_setting('app.is_system_worker', true) = 'true'
        OR workspace_id = NULLIF(current_setting('app.current_tenant_id', true), '')::uuid
    );

ALTER TABLE public.fix_commits ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.fix_commits FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS fix_commits_tenant_isolation ON public.fix_commits;
CREATE POLICY fix_commits_tenant_isolation ON public.fix_commits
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
