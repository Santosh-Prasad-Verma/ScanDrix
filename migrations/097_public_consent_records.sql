-- Migration 097: Verifiable Public Consent Ledger (Contact, Demo Scheduling & Signup Consents)
-- Stores hashed visitor/lead identifiers and explicit Privacy Policy / Terms consent metadata under FORCE ROW LEVEL SECURITY.

BEGIN;

CREATE TABLE IF NOT EXISTS public.public_consent_records (
    id                     UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    source                 VARCHAR(64) NOT NULL,
    inquiry_id             VARCHAR(64) NOT NULL DEFAULT '',
    email_sha256           VARCHAR(64) NOT NULL DEFAULT '',
    consent_privacy_terms  BOOLEAN NOT NULL DEFAULT TRUE,
    marketing_opt_in       BOOLEAN NOT NULL DEFAULT FALSE,
    consent_notice_version VARCHAR(32) NOT NULL DEFAULT '2026-12',
    ip_sha256              VARCHAR(64) NOT NULL DEFAULT '',
    user_agent_sha256      VARCHAR(64) NOT NULL DEFAULT '',
    consented_at           TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    created_at             TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_public_consent_records_email_created
    ON public.public_consent_records (email_sha256, created_at DESC)
    WHERE email_sha256 <> '';

CREATE INDEX IF NOT EXISTS idx_public_consent_records_source_created
    ON public.public_consent_records (source, created_at DESC);

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'anon') THEN
        REVOKE ALL ON TABLE public.public_consent_records FROM anon;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'authenticated') THEN
        REVOKE ALL ON TABLE public.public_consent_records FROM authenticated;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'scandrix_app') THEN
        GRANT SELECT, INSERT, UPDATE, DELETE ON TABLE public.public_consent_records TO scandrix_app;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'scandrix_runtime') THEN
        GRANT SELECT, INSERT, UPDATE, DELETE ON TABLE public.public_consent_records TO scandrix_runtime;
    END IF;
END $$;

REVOKE ALL ON TABLE public.public_consent_records FROM PUBLIC;

ALTER TABLE public.public_consent_records ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.public_consent_records FORCE ROW LEVEL SECURITY;

DROP POLICY IF EXISTS system_only_public_consent_records ON public.public_consent_records;
CREATE POLICY system_only_public_consent_records ON public.public_consent_records
    FOR ALL
    USING (current_setting('app.is_system_worker', true) = 'true')
    WITH CHECK (current_setting('app.is_system_worker', true) = 'true');

COMMIT;
