-- migrations/114_effect_oracle_consent.sql
-- Persists workspace-owner-only authorization for Dual-VM Effect Oracle exploitation per repository
-- and adds a short-lived cryptographic token registry for remote HTTP OOB verification callbacks.

BEGIN;

ALTER TABLE public.tracked_repositories
    ADD COLUMN IF NOT EXISTS effect_oracle_authorized BOOLEAN NOT NULL DEFAULT false,
    ADD COLUMN IF NOT EXISTS effect_oracle_authorized_by UUID REFERENCES public.users(uuid) ON DELETE SET NULL,
    ADD COLUMN IF NOT EXISTS effect_oracle_authorized_at TIMESTAMPTZ;

CREATE TABLE IF NOT EXISTS public.effect_oracle_oob_tokens (
    token_hash    TEXT PRIMARY KEY,
    workspace_id  UUID NOT NULL REFERENCES public.workspaces(id) ON DELETE CASCADE,
    repository_id UUID NOT NULL REFERENCES public.tracked_repositories(id) ON DELETE CASCADE,
    assertion_key TEXT NOT NULL DEFAULT '',
    expires_at    TIMESTAMPTZ NOT NULL,
    hit_at        TIMESTAMPTZ,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_effect_oracle_oob_expires
    ON public.effect_oracle_oob_tokens (expires_at);

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'anon') THEN
        EXECUTE 'REVOKE ALL ON public.effect_oracle_oob_tokens FROM anon';
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'authenticated') THEN
        EXECUTE 'REVOKE ALL ON public.effect_oracle_oob_tokens FROM authenticated';
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'scandrix_app') THEN
        EXECUTE 'GRANT SELECT, INSERT, UPDATE, DELETE ON public.effect_oracle_oob_tokens TO scandrix_app';
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'scandrix_runtime') THEN
        EXECUTE 'GRANT SELECT, INSERT, UPDATE, DELETE ON public.effect_oracle_oob_tokens TO scandrix_runtime';
    END IF;

    EXECUTE 'ALTER TABLE public.effect_oracle_oob_tokens ENABLE ROW LEVEL SECURITY';
    EXECUTE 'ALTER TABLE public.effect_oracle_oob_tokens FORCE ROW LEVEL SECURITY';
    EXECUTE 'DROP POLICY IF EXISTS app_tenant_isolation_policy ON public.effect_oracle_oob_tokens';
    EXECUTE $p$
        CREATE POLICY app_tenant_isolation_policy ON public.effect_oracle_oob_tokens
            AS PERMISSIVE FOR ALL
            USING (
                current_setting('app.bypass_rls', true) = 'true'
                OR (
                    NULLIF(current_setting('app.current_workspace_id', true), '') IS NOT NULL
                    AND workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
                )
            )
            WITH CHECK (
                current_setting('app.bypass_rls', true) = 'true'
                OR (
                    NULLIF(current_setting('app.current_workspace_id', true), '') IS NOT NULL
                    AND workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
                )
            )
    $p$;
END $$;

COMMIT;
