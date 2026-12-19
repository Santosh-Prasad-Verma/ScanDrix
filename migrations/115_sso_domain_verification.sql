-- migrations/115_sso_domain_verification.sql
-- Persists enterprise SSO domain ownership challenges and verified domain state under strict workspace RLS.

BEGIN;

CREATE TABLE IF NOT EXISTS public.sso_domain_verifications (
    workspace_id        UUID NOT NULL REFERENCES public.workspaces(id) ON DELETE CASCADE,
    domain              TEXT NOT NULL,
    verified            BOOLEAN NOT NULL DEFAULT false,
    verified_by_email   TEXT NOT NULL DEFAULT '',
    verified_at         TIMESTAMPTZ,
    email_token_hash    TEXT NOT NULL DEFAULT '',
    txt_record_host     TEXT NOT NULL,
    txt_record_expected TEXT NOT NULL,
    expires_at          TIMESTAMPTZ NOT NULL,
    created_at          TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at          TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (workspace_id, domain)
);

CREATE INDEX IF NOT EXISTS idx_sso_domain_verif_token_hash
    ON public.sso_domain_verifications (workspace_id, email_token_hash)
    WHERE email_token_hash <> '';

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'anon') THEN
        EXECUTE 'REVOKE ALL ON public.sso_domain_verifications FROM anon';
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'authenticated') THEN
        EXECUTE 'REVOKE ALL ON public.sso_domain_verifications FROM authenticated';
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'scandrix_app') THEN
        EXECUTE 'GRANT SELECT, INSERT, UPDATE, DELETE ON public.sso_domain_verifications TO scandrix_app';
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'scandrix_runtime') THEN
        EXECUTE 'GRANT SELECT, INSERT, UPDATE, DELETE ON public.sso_domain_verifications TO scandrix_runtime';
    END IF;

    EXECUTE 'ALTER TABLE public.sso_domain_verifications ENABLE ROW LEVEL SECURITY';
    EXECUTE 'ALTER TABLE public.sso_domain_verifications FORCE ROW LEVEL SECURITY';
    EXECUTE 'DROP POLICY IF EXISTS app_tenant_isolation_policy ON public.sso_domain_verifications';
    EXECUTE $p$
        CREATE POLICY app_tenant_isolation_policy ON public.sso_domain_verifications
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
