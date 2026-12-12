-- ═══════════════════════════════════════════════════════════════
-- ScanDrix AI - Cross-Workspace SCM Binding & Trial Anti-Abuse
-- Copyright (c) 2026 ScanDrix AI. All rights reserved.
-- ═══════════════════════════════════════════════════════════════
-- Migration 091:
--   1. Adds external_account_id to integration_connections so immutable provider
--      numeric/UUID account identifiers are persisted alongside mutable names.
--   2. Enforces single-active-workspace ownership across tenants for:
--        - Active GitHub App installations (provider, installation_id)
--        - Active external SCM accounts (provider, external_account_id)
--        - Active tracked repositories (provider, external_id)
--   3. Creates trial_scm_identities (FORCE RLS) — an immutable cross-workspace
--      claim ledger keyed on SHA-256 hashes of provider + identity_type + ID
--      that survives disconnects and workspace deletion to prevent multi-account
--      trial cycling.

BEGIN;

-- 1. Immutable provider account identifier on integration_connections
ALTER TABLE public.integration_connections
    ADD COLUMN IF NOT EXISTS external_account_id VARCHAR(128) NOT NULL DEFAULT '';

CREATE INDEX IF NOT EXISTS idx_integration_connections_ext_account
    ON public.integration_connections (provider, external_account_id)
    WHERE external_account_id <> '';

-- 2. Safely resolve any pre-existing active duplicate installation/account bindings
-- before adding cross-workspace unique indexes (keeps most recently updated active row).
WITH ranked_installs AS (
    SELECT id,
           ROW_NUMBER() OVER (
               PARTITION BY provider, installation_id
               ORDER BY updated_at DESC, created_at DESC, id DESC
           ) AS rn
    FROM public.integration_connections
    WHERE is_connected = true
      AND installation_id > 0
)
UPDATE public.integration_connections ic
SET is_connected = false,
    updated_at = NOW()
FROM ranked_installs r
WHERE ic.id = r.id
  AND r.rn > 1;

WITH ranked_accounts AS (
    SELECT id,
           ROW_NUMBER() OVER (
               PARTITION BY provider, external_account_id
               ORDER BY updated_at DESC, created_at DESC, id DESC
           ) AS rn
    FROM public.integration_connections
    WHERE is_connected = true
      AND external_account_id <> ''
)
UPDATE public.integration_connections ic
SET is_connected = false,
    updated_at = NOW()
FROM ranked_accounts r
WHERE ic.id = r.id
  AND r.rn > 1;

CREATE UNIQUE INDEX IF NOT EXISTS uq_integration_connections_active_installation
    ON public.integration_connections (provider, installation_id)
    WHERE is_connected = true AND installation_id > 0;

CREATE UNIQUE INDEX IF NOT EXISTS uq_integration_connections_active_ext_account
    ON public.integration_connections (provider, external_account_id)
    WHERE is_connected = true AND external_account_id <> '';

-- 3. Enforce single active workspace per tracked repository external_id
WITH ranked_repos AS (
    SELECT id,
           ROW_NUMBER() OVER (
               PARTITION BY provider, external_id
               ORDER BY updated_at DESC, created_at DESC, id DESC
           ) AS rn
    FROM public.tracked_repositories
    WHERE is_active = true
      AND external_id <> ''
      AND external_id <> 'manual-scan'
)
UPDATE public.tracked_repositories tr
SET is_active = false,
    updated_at = NOW()
FROM ranked_repos r
WHERE tr.id = r.id
  AND r.rn > 1;

CREATE UNIQUE INDEX IF NOT EXISTS uq_tracked_repositories_active_external
    ON public.tracked_repositories (provider, external_id)
    WHERE is_active = true AND external_id <> '' AND external_id <> 'manual-scan';

-- 4. Immutable cross-workspace trial SCM / user claim ledger
-- Note: first_workspace_id deliberately does NOT cascade on delete so deleting a
-- workspace never resets trial eligibility for a GitHub account, installation, or repo.
CREATE TABLE IF NOT EXISTS public.trial_scm_identities (
    id                      UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    provider                VARCHAR(32) NOT NULL,
    identity_type           VARCHAR(64) NOT NULL,
    identity_hash           VARCHAR(64) NOT NULL,
    first_workspace_id      UUID,
    first_claimed_at        TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    last_seen_workspace_id  UUID,
    last_seen_at            TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT uq_trial_scm_identities UNIQUE (provider, identity_type, identity_hash)
);

CREATE INDEX IF NOT EXISTS idx_trial_scm_identities_first_ws
    ON public.trial_scm_identities (first_workspace_id)
    WHERE first_workspace_id IS NOT NULL;

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'anon') THEN
        REVOKE ALL ON TABLE public.trial_scm_identities FROM anon;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'authenticated') THEN
        REVOKE ALL ON TABLE public.trial_scm_identities FROM authenticated;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'scandrix_app') THEN
        GRANT SELECT, INSERT, UPDATE, DELETE ON TABLE public.trial_scm_identities TO scandrix_app;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'scandrix_runtime') THEN
        GRANT SELECT, INSERT, UPDATE, DELETE ON TABLE public.trial_scm_identities TO scandrix_runtime;
    END IF;
END $$;

REVOKE ALL ON TABLE public.trial_scm_identities FROM PUBLIC;

ALTER TABLE public.trial_scm_identities ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.trial_scm_identities FORCE ROW LEVEL SECURITY;

DROP POLICY IF EXISTS p_trial_scm_identities_rls ON public.trial_scm_identities;
CREATE POLICY p_trial_scm_identities_rls ON public.trial_scm_identities
    FOR ALL
    USING (
        current_setting('app.is_system_worker', true) = 'true'
        OR (
            first_workspace_id IS NOT NULL
            AND first_workspace_id = NULLIF(current_setting('app.current_tenant_id', true), '')::uuid
        )
    )
    WITH CHECK (
        current_setting('app.is_system_worker', true) = 'true'
        OR (
            first_workspace_id IS NOT NULL
            AND first_workspace_id = NULLIF(current_setting('app.current_tenant_id', true), '')::uuid
        )
    );

COMMIT;
