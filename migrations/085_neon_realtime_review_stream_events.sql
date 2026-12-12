-- Migration 085: Neon Realtime live-query review stream event table
-- Mirrors review progress events asynchronously so edge/serverless dashboards
-- can subscribe over Neon Realtime (wss://...rt.neon.tech/) when direct Redis SSE is bypassed.

CREATE TABLE IF NOT EXISTS review_stream_events (
    id              BIGSERIAL PRIMARY KEY,
    review_id       UUID NOT NULL,
    organization_id UUID,
    event_type      TEXT NOT NULL,
    stage           TEXT NOT NULL DEFAULT '',
    payload         JSONB NOT NULL DEFAULT '{}'::jsonb,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_review_stream_events_review_id
    ON review_stream_events (review_id, id DESC);

CREATE INDEX IF NOT EXISTS idx_review_stream_events_org_created
    ON review_stream_events (organization_id, created_at DESC);

ALTER TABLE review_stream_events ENABLE ROW LEVEL SECURITY;
ALTER TABLE review_stream_events FORCE ROW LEVEL SECURITY;

DROP POLICY IF EXISTS tenant_isolation_review_stream_events ON review_stream_events;
CREATE POLICY tenant_isolation_review_stream_events ON review_stream_events
    FOR ALL
    USING (
        (SELECT pg_catalog.current_setting('app.is_system_worker', true)) = 'true'
        OR organization_id = (SELECT public.scandrix_current_tenant_id())
    )
    WITH CHECK (
        (SELECT pg_catalog.current_setting('app.is_system_worker', true)) = 'true'
        OR organization_id = (SELECT public.scandrix_current_tenant_id())
    );
