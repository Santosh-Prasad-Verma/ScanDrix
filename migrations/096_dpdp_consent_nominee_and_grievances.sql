-- Migration 096: India DPDP Act (2023) Consent Ledger, Nominee Designation & Grievance Redressal
-- Follows ScanDrix multi-tenant FORCE ROW LEVEL SECURITY conventions cleanly.

BEGIN;

ALTER TABLE IF EXISTS public.users
    ADD COLUMN IF NOT EXISTS analytics_consent BOOLEAN NOT NULL DEFAULT FALSE,
    ADD COLUMN IF NOT EXISTS analytics_consent_at TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS consent_notice_version VARCHAR(32) NOT NULL DEFAULT '2026-12',
    ADD COLUMN IF NOT EXISTS consent_withdrawn_at TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS dpdp_nominee_name VARCHAR(120),
    ADD COLUMN IF NOT EXISTS dpdp_nominee_email VARCHAR(255),
    ADD COLUMN IF NOT EXISTS dpdp_nominee_updated_at TIMESTAMPTZ;

COMMENT ON COLUMN public.users.analytics_consent IS 'Explicit DPDP/GDPR consent for optional telemetry/product analytics (defaults FALSE).';
COMMENT ON COLUMN public.users.consent_notice_version IS 'Version of privacy notice presented when consent preferences were recorded.';
COMMENT ON COLUMN public.users.dpdp_nominee_name IS 'India DPDP Act Section 14 designated nominee display name.';
COMMENT ON COLUMN public.users.dpdp_nominee_email IS 'India DPDP Act Section 14 designated nominee email address.';

CREATE TABLE IF NOT EXISTS public.privacy_grievances (
    id                UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id      UUID NOT NULL REFERENCES public.workspaces(id) ON DELETE CASCADE,
    user_id           UUID NOT NULL,
    reporter_email    VARCHAR(255) NOT NULL,
    category          VARCHAR(64) NOT NULL,
    jurisdiction      VARCHAR(32) NOT NULL DEFAULT 'DPDP',
    subject           VARCHAR(200) NOT NULL,
    description       TEXT NOT NULL,
    status            VARCHAR(32) NOT NULL DEFAULT 'open',
    ack_due_at        TIMESTAMPTZ NOT NULL DEFAULT (NOW() + INTERVAL '7 days'),
    resolution_due_at TIMESTAMPTZ NOT NULL DEFAULT (NOW() + INTERVAL '30 days'),
    created_at        TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at        TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_privacy_grievances_ws_user_created
    ON public.privacy_grievances (workspace_id, user_id, created_at DESC);

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'anon') THEN
        REVOKE ALL ON TABLE public.privacy_grievances FROM anon;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'authenticated') THEN
        REVOKE ALL ON TABLE public.privacy_grievances FROM authenticated;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'scandrix_app') THEN
        GRANT SELECT, INSERT, UPDATE, DELETE ON TABLE public.privacy_grievances TO scandrix_app;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'scandrix_runtime') THEN
        GRANT SELECT, INSERT, UPDATE, DELETE ON TABLE public.privacy_grievances TO scandrix_runtime;
    END IF;
END $$;

REVOKE ALL ON TABLE public.privacy_grievances FROM PUBLIC;

ALTER TABLE public.privacy_grievances ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.privacy_grievances FORCE ROW LEVEL SECURITY;

DROP POLICY IF EXISTS tenant_isolation_privacy_grievances ON public.privacy_grievances;
CREATE POLICY tenant_isolation_privacy_grievances ON public.privacy_grievances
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
