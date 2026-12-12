-- migrations/090_webhook_replay_idempotency.sql
-- Durable webhook delivery deduplication ledger backing fast Redis SET NX checks
-- across pod restarts and eviction events, enforced under FORCE ROW LEVEL SECURITY.

BEGIN;

CREATE TABLE IF NOT EXISTS public.webhook_idempotency_keys (
    provider       TEXT NOT NULL,
    delivery_id    TEXT NOT NULL,
    workspace_id   UUID REFERENCES public.workspaces(id) ON DELETE CASCADE,
    event_type     TEXT NOT NULL DEFAULT '',
    payload_sha256 TEXT NOT NULL DEFAULT '',
    seen_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
    expires_at     TIMESTAMPTZ NOT NULL DEFAULT (now() + interval '7 days'),
    PRIMARY KEY (provider, delivery_id)
);

CREATE INDEX IF NOT EXISTS idx_webhook_idempotency_expires_at
    ON public.webhook_idempotency_keys (expires_at);

CREATE INDEX IF NOT EXISTS idx_webhook_idempotency_ws_seen
    ON public.webhook_idempotency_keys (workspace_id, seen_at DESC)
    WHERE workspace_id IS NOT NULL;

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'anon') THEN
        REVOKE ALL ON public.webhook_idempotency_keys FROM anon;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'authenticated') THEN
        REVOKE ALL ON public.webhook_idempotency_keys FROM authenticated;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'scandrix_app') THEN
        GRANT SELECT, INSERT, UPDATE, DELETE ON public.webhook_idempotency_keys TO scandrix_app;
    END IF;
END $$;

ALTER TABLE public.webhook_idempotency_keys ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.webhook_idempotency_keys FORCE ROW LEVEL SECURITY;

DROP POLICY IF EXISTS webhook_idempotency_keys_tenant_isolation ON public.webhook_idempotency_keys;
CREATE POLICY webhook_idempotency_keys_tenant_isolation ON public.webhook_idempotency_keys
    FOR ALL
    USING (
        current_setting('app.is_system_worker', true) = 'true'
        OR (
            workspace_id IS NOT NULL
            AND workspace_id = NULLIF(current_setting('app.current_tenant_id', true), '')::uuid
        )
    )
    WITH CHECK (
        current_setting('app.is_system_worker', true) = 'true'
        OR (
            workspace_id IS NOT NULL
            AND workspace_id = NULLIF(current_setting('app.current_tenant_id', true), '')::uuid
        )
    );

COMMIT;
