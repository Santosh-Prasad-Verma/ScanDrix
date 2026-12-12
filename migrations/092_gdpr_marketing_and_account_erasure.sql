-- Migration 092: GDPR Marketing Opt-In & Self-Serve Account Erasure Metadata
-- Note: Modifies existing RLS-protected `users` table cleanly without introducing non-RLS tables.

ALTER TABLE IF EXISTS users
    ADD COLUMN IF NOT EXISTS marketing_opt_in BOOLEAN NOT NULL DEFAULT FALSE,
    ADD COLUMN IF NOT EXISTS marketing_opt_in_at TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS deleted_at TIMESTAMPTZ;

COMMENT ON COLUMN users.marketing_opt_in IS 'Explicit GDPR opt-in for promotional/product update communications (must default FALSE).';
COMMENT ON COLUMN users.marketing_opt_in_at IS 'UTC timestamp when marketing_opt_in was explicitly consented.';
COMMENT ON COLUMN users.deleted_at IS 'UTC timestamp when self-serve GDPR erasure / anonymization completed.';
