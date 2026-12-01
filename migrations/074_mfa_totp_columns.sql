-- Migration 074: Per-user TOTP MFA columns on users
-- Stores AES-256-GCM encrypted TOTP seed, activation flag, enrollment timestamp,
-- and SHA-256 hashed single-use backup recovery codes.
-- Unqualified table name works identically across public and isolated test schemas.

ALTER TABLE "users"
    ADD COLUMN IF NOT EXISTS mfa_secret TEXT,
    ADD COLUMN IF NOT EXISTS mfa_enabled BOOLEAN NOT NULL DEFAULT false,
    ADD COLUMN IF NOT EXISTS mfa_backup_codes JSONB NOT NULL DEFAULT '[]'::jsonb,
    ADD COLUMN IF NOT EXISTS mfa_enrolled_at TIMESTAMPTZ;

CREATE INDEX IF NOT EXISTS idx_users_mfa_enabled
    ON "users"(uuid) WHERE mfa_enabled = true;
