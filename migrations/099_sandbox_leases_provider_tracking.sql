-- Migration 099: Persist sandbox provider identity and external VM/session ID on sandbox_leases
-- Enables crash-safe multi-provider reaping across E2B, Vercel Sandbox, Upstash Box, Freestyle VMs, and Beam Cloud.

ALTER TABLE sandbox_leases
    ADD COLUMN IF NOT EXISTS provider_name VARCHAR(64),
    ADD COLUMN IF NOT EXISTS external_sandbox_id TEXT;

CREATE INDEX IF NOT EXISTS idx_sandbox_leases_provider_external_id
    ON sandbox_leases (provider_name, external_sandbox_id)
    WHERE external_sandbox_id IS NOT NULL;
