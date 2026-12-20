-- Migration 123: Add token family tracking inside auth."authDetails" for RFC 6819 scoped reuse revocation
-- Zero-downtime: auth."authDetails" already exists as nullable jsonb in production;
-- ensures parity for minimal test schemas and indexes ("userUuid", family_id) lookups.

ALTER TABLE "auth"
    ADD COLUMN IF NOT EXISTS "authDetails" jsonb;

CREATE INDEX IF NOT EXISTS "idx_auth_user_family"
    ON "auth" ("userUuid", ("authDetails"->>'family_id'))
    WHERE ("authDetails"->>'family_id') IS NOT NULL;
