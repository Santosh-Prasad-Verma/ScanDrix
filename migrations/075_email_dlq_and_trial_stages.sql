-- ═══════════════════════════════════════════════════════════════
-- ScanDrix AI - Enterprise Code Review Platform
-- Copyright (c) 2026 ScanDrix AI. All rights reserved.
-- ═══════════════════════════════════════════════════════════════
-- Migration 075: Multi-stage trial & renewal email reminder tracking
-- plus persistent email dead-letter retry queue.

BEGIN;

-- 1. Multi-stage trial ending reminders (7d = stage 1, 3d = stage 2, 1d = stage 3)
DO $$
BEGIN
    IF EXISTS (
        SELECT 1
        FROM information_schema.tables
        WHERE table_schema = current_schema()
          AND table_name = 'workspace_trials'
    ) THEN
        ALTER TABLE workspace_trials
            ADD COLUMN IF NOT EXISTS trial_reminder_stage INT NOT NULL DEFAULT 0;

        UPDATE workspace_trials
        SET trial_reminder_stage = 3
        WHERE expiring_email_sent_at IS NOT NULL
          AND trial_reminder_stage = 0;
    END IF;
END $$;

-- 2. Multi-stage license pre-renewal / expiring reminders (7d = stage 1, 1d = stage 2)
ALTER TABLE organization_licenses
    ADD COLUMN IF NOT EXISTS renewal_reminder_stage INT NOT NULL DEFAULT 0;

UPDATE organization_licenses
SET renewal_reminder_stage = 2
WHERE expiring_email_sent_at IS NOT NULL
  AND renewal_reminder_stage = 0;

-- 3. Persistent dead-letter queue for retryable transactional & lifecycle emails
--    (Excludes single-use password reset / verification / OTP security tokens.)
CREATE TABLE IF NOT EXISTS email_dead_letters (
    id            UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    recipient     TEXT NOT NULL,
    subject       TEXT NOT NULL,
    html_body     TEXT NOT NULL,
    plain_body    TEXT NOT NULL DEFAULT '',
    category      VARCHAR(64) NOT NULL DEFAULT '',
    last_error    TEXT NOT NULL DEFAULT '',
    attempts      INT NOT NULL DEFAULT 1,
    max_attempts  INT NOT NULL DEFAULT 5,
    next_retry_at TIMESTAMPTZ NOT NULL DEFAULT NOW() + INTERVAL '5 minutes',
    status        VARCHAR(24) NOT NULL DEFAULT 'pending',
    created_at    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at    TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_email_dead_letters_due
    ON email_dead_letters (status, next_retry_at ASC)
    WHERE status = 'pending';

ALTER TABLE email_dead_letters ENABLE ROW LEVEL SECURITY;
ALTER TABLE email_dead_letters FORCE ROW LEVEL SECURITY;

DROP POLICY IF EXISTS system_worker_email_dead_letters ON email_dead_letters;
CREATE POLICY system_worker_email_dead_letters
    ON email_dead_letters
    FOR ALL
    USING (current_setting('app.is_system_worker', true) = 'true')
    WITH CHECK (current_setting('app.is_system_worker', true) = 'true');

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'anon') THEN
        REVOKE ALL ON email_dead_letters FROM anon;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'authenticated') THEN
        REVOKE ALL ON email_dead_letters FROM authenticated;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'scandrix_app') THEN
        GRANT SELECT, INSERT, UPDATE, DELETE ON email_dead_letters TO scandrix_app;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'scandrix_runtime') THEN
        GRANT SELECT, INSERT, UPDATE, DELETE ON email_dead_letters TO scandrix_runtime;
    END IF;
END $$;

COMMIT;
