-- Migration 118: Add reclaimable lease expiry on inbox_records and durable consumer_dead_letters persistence (REL-002).

BEGIN;

ALTER TABLE public.inbox_records
    ADD COLUMN IF NOT EXISTS lease_expires_at TIMESTAMPTZ;

CREATE INDEX IF NOT EXISTS idx_inbox_processing_lease
    ON public.inbox_records (status, lease_expires_at)
    WHERE status IN ('PROCESSING', 'RETRYING');

CREATE TABLE IF NOT EXISTS public.consumer_dead_letters (
    id                  UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    task_id             UUID NOT NULL,
    workspace_id        UUID NOT NULL,
    consumer_group_id   TEXT NOT NULL,
    queue_name          TEXT NOT NULL DEFAULT '',
    provider            TEXT NOT NULL DEFAULT '',
    repo_namespace      TEXT NOT NULL DEFAULT '',
    pull_request_number INT NOT NULL DEFAULT 0,
    attempt_count       INT NOT NULL DEFAULT 0,
    error_message       TEXT NOT NULL DEFAULT '',
    payload             JSONB NOT NULL DEFAULT '{}'::jsonb,
    dead_lettered_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (task_id, consumer_group_id)
);

CREATE INDEX IF NOT EXISTS idx_consumer_dead_letters_ws_time
    ON public.consumer_dead_letters (workspace_id, dead_lettered_at DESC);

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'anon') THEN
        REVOKE ALL ON public.consumer_dead_letters FROM anon;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'authenticated') THEN
        REVOKE ALL ON public.consumer_dead_letters FROM authenticated;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'scandrix_app') THEN
        GRANT SELECT, INSERT, UPDATE, DELETE ON public.consumer_dead_letters TO scandrix_app;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'scandrix_runtime') THEN
        GRANT SELECT, INSERT, UPDATE, DELETE ON public.consumer_dead_letters TO scandrix_runtime;
    END IF;
END $$;

ALTER TABLE public.consumer_dead_letters ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.consumer_dead_letters FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS consumer_dead_letters_tenant_or_system ON public.consumer_dead_letters;
CREATE POLICY consumer_dead_letters_tenant_or_system ON public.consumer_dead_letters
    AS PERMISSIVE FOR ALL
    USING (
        (SELECT pg_catalog.current_setting('app.is_system_worker', true)) = 'true'
        OR workspace_id = (SELECT public.scandrix_current_tenant_id())
    )
    WITH CHECK (
        (SELECT pg_catalog.current_setting('app.is_system_worker', true)) = 'true'
        OR workspace_id = (SELECT public.scandrix_current_tenant_id())
    );

COMMIT;
