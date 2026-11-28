-- ============================================================================
-- migrations/054_outbox_relay_schema_and_rls.sql
-- Transactional Outbox Relay Schema, RLS Policies & Performance Indexing
-- Engineered for Supabase Supavisor (:6543) & Redis Coalesced Pub/Sub Wake-Up
-- ============================================================================
BEGIN;

-- 1. Ensure Table Structure & Missing Columns Exist
CREATE TABLE IF NOT EXISTS public.outbox_events (
    id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id       UUID NOT NULL,
    provider        VARCHAR(32) NOT NULL,          -- 'github', 'gitlab', 'bitbucket', etc.
    delivery_id     VARCHAR(128) NOT NULL,         -- SCM idempotency key (e.g. X-GitHub-Delivery)
    routing_key     VARCHAR(128) NOT NULL,         -- e.g. 'review.webhook.github'
    headers_json    JSONB NOT NULL DEFAULT '{}'::jsonb,
    payload         BYTEA NOT NULL,                -- Raw verified webhook body
    attempts        SMALLINT NOT NULL DEFAULT 0,
    max_attempts    SMALLINT NOT NULL DEFAULT 10,
    next_attempt_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    last_error      TEXT,
    dead_lettered_at TIMESTAMPTZ,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

-- In case outbox_events pre-existed from migration 001 with older schema:
ALTER TABLE public.outbox_events ADD COLUMN IF NOT EXISTS tenant_id UUID;
ALTER TABLE public.outbox_events ADD COLUMN IF NOT EXISTS provider VARCHAR(32);
ALTER TABLE public.outbox_events ADD COLUMN IF NOT EXISTS delivery_id VARCHAR(128);
ALTER TABLE public.outbox_events ADD COLUMN IF NOT EXISTS routing_key VARCHAR(128);
ALTER TABLE public.outbox_events ADD COLUMN IF NOT EXISTS headers_json JSONB NOT NULL DEFAULT '{}'::jsonb;
ALTER TABLE public.outbox_events ADD COLUMN IF NOT EXISTS attempts SMALLINT NOT NULL DEFAULT 0;
ALTER TABLE public.outbox_events ADD COLUMN IF NOT EXISTS max_attempts SMALLINT NOT NULL DEFAULT 10;
ALTER TABLE public.outbox_events ADD COLUMN IF NOT EXISTS next_attempt_at TIMESTAMPTZ NOT NULL DEFAULT NOW();
ALTER TABLE public.outbox_events ADD COLUMN IF NOT EXISTS dead_lettered_at TIMESTAMPTZ;

-- Drop NOT NULL constraints on legacy columns if present
ALTER TABLE public.outbox_events ALTER COLUMN workspace_id DROP NOT NULL;
ALTER TABLE public.outbox_events ALTER COLUMN event_type DROP NOT NULL;
ALTER TABLE public.outbox_events ALTER COLUMN event_type SET DEFAULT 'webhook';

-- Backfill tenant_id from workspace_id if needed
DO $$
BEGIN
    IF EXISTS (
        SELECT 1 FROM information_schema.columns 
        WHERE table_name = 'outbox_events' AND column_name = 'workspace_id'
    ) THEN
        UPDATE public.outbox_events SET tenant_id = workspace_id WHERE tenant_id IS NULL;
    END IF;

    -- Alter payload type to BYTEA if it was JSONB
    IF EXISTS (
        SELECT 1 FROM information_schema.columns 
        WHERE table_name = 'outbox_events' AND column_name = 'payload' AND data_type = 'jsonb'
    ) THEN
        ALTER TABLE public.outbox_events ALTER COLUMN payload TYPE BYTEA USING payload::text::bytea;
    END IF;
END $$;

-- 2. Deduplication Constraint
ALTER TABLE public.outbox_events DROP CONSTRAINT IF EXISTS uq_outbox_provider_delivery;
ALTER TABLE public.outbox_events ADD CONSTRAINT uq_outbox_provider_delivery UNIQUE (provider, delivery_id);

-- 3. Enforce Mandatory Row-Level Security
ALTER TABLE public.outbox_events ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.outbox_events FORCE ROW LEVEL SECURITY;

-- 4. Policy 1: Standard Tenant-Scoped Access (used by scandrix-webhooks & scandrix-api)
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'scandrix_app') THEN
        DROP POLICY IF EXISTS outbox_tenant_isolation_policy ON public.outbox_events;
        CREATE POLICY outbox_tenant_isolation_policy ON public.outbox_events
            FOR ALL
            TO scandrix_app, public
            USING (
                tenant_id = NULLIF(current_setting('app.current_tenant_id', true), '')::uuid
            )
            WITH CHECK (
                tenant_id = NULLIF(current_setting('app.current_tenant_id', true), '')::uuid
            );

        -- 5. Policy 2: Cross-Tenant Relay Worker Policy (requires explicit transaction-local flag)
        DROP POLICY IF EXISTS outbox_relay_worker_policy ON public.outbox_events;
        CREATE POLICY outbox_relay_worker_policy ON public.outbox_events
            FOR ALL
            TO scandrix_app, public
            USING (
                current_setting('app.outbox_relay_mode', true) = 'true'
            )
            WITH CHECK (
                current_setting('app.outbox_relay_mode', true) = 'true'
            );
    ELSE
        DROP POLICY IF EXISTS outbox_tenant_isolation_policy ON public.outbox_events;
        CREATE POLICY outbox_tenant_isolation_policy ON public.outbox_events
            FOR ALL
            USING (
                tenant_id = NULLIF(current_setting('app.current_tenant_id', true), '')::uuid
            )
            WITH CHECK (
                tenant_id = NULLIF(current_setting('app.current_tenant_id', true), '')::uuid
            );

        DROP POLICY IF EXISTS outbox_relay_worker_policy ON public.outbox_events;
        CREATE POLICY outbox_relay_worker_policy ON public.outbox_events
            FOR ALL
            USING (
                current_setting('app.outbox_relay_mode', true) = 'true'
            )
            WITH CHECK (
                current_setting('app.outbox_relay_mode', true) = 'true'
            );
    END IF;
END $$;

-- 6. Tiny Partial Index Covering ONLY Active Pending Rows (excludes dead-lettered rows)
DROP INDEX IF EXISTS public.idx_outbox_unprocessed;
DROP INDEX IF EXISTS public.idx_outbox_relay_pending;
CREATE INDEX idx_outbox_relay_pending
    ON public.outbox_events (next_attempt_at ASC, id ASC)
    WHERE dead_lettered_at IS NULL;

COMMIT;
