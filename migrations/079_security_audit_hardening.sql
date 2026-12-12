-- Migration 079: Security Audit Hardening (Email Change Tokens, Trial Extension Cooldowns, Trial Fingerprints)
-- Ensures atomic single-use email change confirmation tokens, DB-persisted trial extension rate cooldowns,
-- and cross-workspace trial payment fingerprint deduplication with strict RLS.

-- 1. Single-use email change confirmation tokens
CREATE TABLE IF NOT EXISTS email_change_tokens (
    id                  UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id             UUID NOT NULL REFERENCES users(uuid) ON DELETE CASCADE,
    workspace_id        UUID NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    token_hash          VARCHAR(64) NOT NULL UNIQUE,
    old_email           VARCHAR(320) NOT NULL,
    new_email           VARCHAR(320) NOT NULL,
    canonical_new_email VARCHAR(320) NOT NULL,
    expires_at          TIMESTAMPTZ NOT NULL,
    consumed_at         TIMESTAMPTZ,
    revoked_at          TIMESTAMPTZ,
    created_at          TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_email_change_tokens_user_active
    ON email_change_tokens (user_id)
    WHERE consumed_at IS NULL AND revoked_at IS NULL;

CREATE INDEX IF NOT EXISTS idx_email_change_tokens_expires
    ON email_change_tokens (expires_at);

ALTER TABLE email_change_tokens ENABLE ROW LEVEL SECURITY;
ALTER TABLE email_change_tokens FORCE ROW LEVEL SECURITY;

REVOKE ALL ON TABLE email_change_tokens FROM PUBLIC;
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'anon') THEN
        REVOKE ALL ON TABLE email_change_tokens FROM anon;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'authenticated') THEN
        REVOKE ALL ON TABLE email_change_tokens FROM authenticated;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'scandrix_app') THEN
        GRANT SELECT, INSERT, UPDATE, DELETE ON TABLE email_change_tokens TO scandrix_app;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'scandrix_runtime') THEN
        GRANT SELECT, INSERT, UPDATE, DELETE ON TABLE email_change_tokens TO scandrix_runtime;
    END IF;
END $$;

DROP POLICY IF EXISTS p_email_change_tokens_rls ON email_change_tokens;
CREATE POLICY p_email_change_tokens_rls ON email_change_tokens
    USING (
        current_setting('app.is_system_worker', true) = 'true'
        OR workspace_id = NULLIF(current_setting('app.current_tenant_id', true), '')::uuid
    )
    WITH CHECK (
        current_setting('app.is_system_worker', true) = 'true'
        OR workspace_id = NULLIF(current_setting('app.current_tenant_id', true), '')::uuid
    );

-- 2. Trial extension request persistence & per-workspace cooldown ledger
CREATE TABLE IF NOT EXISTS trial_extension_requests (
    id           UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id UUID NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    requested_by UUID REFERENCES users(uuid) ON DELETE SET NULL,
    team_id      TEXT NOT NULL DEFAULT '',
    team_size    INT NOT NULL DEFAULT 0,
    message      TEXT NOT NULL DEFAULT '',
    created_at   TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_trial_extension_requests_ws_created
    ON trial_extension_requests (workspace_id, created_at DESC);

ALTER TABLE trial_extension_requests ENABLE ROW LEVEL SECURITY;
ALTER TABLE trial_extension_requests FORCE ROW LEVEL SECURITY;

REVOKE ALL ON TABLE trial_extension_requests FROM PUBLIC;
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'anon') THEN
        REVOKE ALL ON TABLE trial_extension_requests FROM anon;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'authenticated') THEN
        REVOKE ALL ON TABLE trial_extension_requests FROM authenticated;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'scandrix_app') THEN
        GRANT SELECT, INSERT, UPDATE, DELETE ON TABLE trial_extension_requests TO scandrix_app;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'scandrix_runtime') THEN
        GRANT SELECT, INSERT, UPDATE, DELETE ON TABLE trial_extension_requests TO scandrix_runtime;
    END IF;
END $$;

DROP POLICY IF EXISTS p_trial_extension_requests_rls ON trial_extension_requests;
CREATE POLICY p_trial_extension_requests_rls ON trial_extension_requests
    USING (
        current_setting('app.is_system_worker', true) = 'true'
        OR workspace_id = NULLIF(current_setting('app.current_tenant_id', true), '')::uuid
    )
    WITH CHECK (
        current_setting('app.is_system_worker', true) = 'true'
        OR workspace_id = NULLIF(current_setting('app.current_tenant_id', true), '')::uuid
    );

-- 3. Cross-workspace trial payment method / card fingerprint deduplication
CREATE TABLE IF NOT EXISTS trial_payment_fingerprints (
    id               UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    provider         TEXT NOT NULL DEFAULT 'razorpay',
    fingerprint_hash VARCHAR(64) NOT NULL,
    workspace_id     UUID NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    created_at       TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT uq_trial_payment_fp UNIQUE (provider, fingerprint_hash)
);

CREATE INDEX IF NOT EXISTS idx_trial_payment_fingerprints_ws
    ON trial_payment_fingerprints (workspace_id);

ALTER TABLE trial_payment_fingerprints ENABLE ROW LEVEL SECURITY;
ALTER TABLE trial_payment_fingerprints FORCE ROW LEVEL SECURITY;

REVOKE ALL ON TABLE trial_payment_fingerprints FROM PUBLIC;
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'anon') THEN
        REVOKE ALL ON TABLE trial_payment_fingerprints FROM anon;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'authenticated') THEN
        REVOKE ALL ON TABLE trial_payment_fingerprints FROM authenticated;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'scandrix_app') THEN
        GRANT SELECT, INSERT, UPDATE, DELETE ON TABLE trial_payment_fingerprints TO scandrix_app;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'scandrix_runtime') THEN
        GRANT SELECT, INSERT, UPDATE, DELETE ON TABLE trial_payment_fingerprints TO scandrix_runtime;
    END IF;
END $$;

DROP POLICY IF EXISTS p_trial_payment_fingerprints_rls ON trial_payment_fingerprints;
CREATE POLICY p_trial_payment_fingerprints_rls ON trial_payment_fingerprints
    USING (
        current_setting('app.is_system_worker', true) = 'true'
        OR workspace_id = NULLIF(current_setting('app.current_tenant_id', true), '')::uuid
    )
    WITH CHECK (
        current_setting('app.is_system_worker', true) = 'true'
        OR workspace_id = NULLIF(current_setting('app.current_tenant_id', true), '')::uuid
    );
