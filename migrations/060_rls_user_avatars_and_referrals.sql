-- migrations/060_rls_user_avatars_and_referrals.sql
-- Harden user_avatars and user_referrals created in 058 with FORCE ROW LEVEL SECURITY,
-- session-bound user/tenant isolation policies, and least-privilege scandrix_app grants.

BEGIN;

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'anon') THEN
        REVOKE ALL ON public.user_avatars, public.user_referrals FROM anon;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'authenticated') THEN
        REVOKE ALL ON public.user_avatars, public.user_referrals FROM authenticated;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'scandrix_app') THEN
        GRANT SELECT, INSERT, UPDATE, DELETE ON public.user_avatars, public.user_referrals TO scandrix_app;
    END IF;
END $$;

ALTER TABLE public.user_avatars ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.user_avatars FORCE ROW LEVEL SECURITY;

DROP POLICY IF EXISTS user_avatars_isolation ON public.user_avatars;
CREATE POLICY user_avatars_isolation ON public.user_avatars
    FOR ALL
    USING (
        current_setting('app.is_system_worker', true) = 'true'
        OR user_id = NULLIF(current_setting('app.current_user_id', true), '')::uuid
    )
    WITH CHECK (
        current_setting('app.is_system_worker', true) = 'true'
        OR user_id = NULLIF(current_setting('app.current_user_id', true), '')::uuid
    );

ALTER TABLE public.user_referrals ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.user_referrals FORCE ROW LEVEL SECURITY;

DROP POLICY IF EXISTS user_referrals_isolation ON public.user_referrals;
CREATE POLICY user_referrals_isolation ON public.user_referrals
    FOR ALL
    USING (
        current_setting('app.is_system_worker', true) = 'true'
        OR referrer_user_id = NULLIF(current_setting('app.current_user_id', true), '')::uuid
        OR workspace_id = NULLIF(current_setting('app.current_tenant_id', true), '')::uuid
    )
    WITH CHECK (
        current_setting('app.is_system_worker', true) = 'true'
        OR referrer_user_id = NULLIF(current_setting('app.current_user_id', true), '')::uuid
        OR workspace_id = NULLIF(current_setting('app.current_tenant_id', true), '')::uuid
    );

COMMIT;
