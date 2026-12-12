-- migrations/065_onboarding_surveys_and_user_profile.sql
-- Adds display_name support to users and creates tenant-isolated onboarding_surveys table with RLS and grants.

BEGIN;

ALTER TABLE public."users"
    ADD COLUMN IF NOT EXISTS display_name VARCHAR(255) NOT NULL DEFAULT '';

CREATE TABLE IF NOT EXISTS public.onboarding_surveys (
    id           UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id UUID NOT NULL REFERENCES public.workspaces(id) ON DELETE CASCADE,
    user_id      UUID NOT NULL REFERENCES public."users"(uuid) ON DELETE CASCADE,
    survey_json  JSONB NOT NULL DEFAULT '{}'::jsonb,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT uq_onboarding_surveys_workspace_user UNIQUE (workspace_id, user_id)
);

CREATE INDEX IF NOT EXISTS idx_onboarding_surveys_workspace_updated
    ON public.onboarding_surveys (workspace_id, updated_at DESC);

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'anon') THEN
        REVOKE ALL ON public.onboarding_surveys FROM anon;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'authenticated') THEN
        REVOKE ALL ON public.onboarding_surveys FROM authenticated;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'scandrix_app') THEN
        GRANT SELECT, INSERT, UPDATE, DELETE ON public.onboarding_surveys TO scandrix_app;
    END IF;
END $$;

ALTER TABLE public.onboarding_surveys ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.onboarding_surveys FORCE ROW LEVEL SECURITY;

DROP POLICY IF EXISTS onboarding_surveys_tenant_isolation ON public.onboarding_surveys;
CREATE POLICY onboarding_surveys_tenant_isolation ON public.onboarding_surveys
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
