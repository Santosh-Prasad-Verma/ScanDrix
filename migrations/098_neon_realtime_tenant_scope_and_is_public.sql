-- Migration 098: Enforce strict tenant scoping and explicit is_public isolation on review_stream_events.
-- Fixes B-P0-5 where organization_id was omitted on insert (leaving NULL rows exposed to public queries).

ALTER TABLE review_stream_events
    ADD COLUMN IF NOT EXISTS is_public BOOLEAN NOT NULL DEFAULT FALSE;

CREATE INDEX IF NOT EXISTS idx_review_stream_events_public_review_id
    ON review_stream_events (review_id, id ASC)
    WHERE is_public = TRUE;

-- Enforce invariant for all new/updated rows without breaking legacy rows pre-098 (NOT VALID).
ALTER TABLE review_stream_events
    DROP CONSTRAINT IF EXISTS chk_review_stream_events_tenant_or_public;

ALTER TABLE review_stream_events
    ADD CONSTRAINT chk_review_stream_events_tenant_or_public
    CHECK (
        (is_public = TRUE AND organization_id IS NULL)
        OR (is_public = FALSE AND organization_id IS NOT NULL)
    ) NOT VALID;

DROP POLICY IF EXISTS tenant_isolation_review_stream_events ON review_stream_events;
CREATE POLICY tenant_isolation_review_stream_events ON review_stream_events
    FOR ALL
    USING (
        (SELECT pg_catalog.current_setting('app.is_system_worker', true)) = 'true'
        OR (is_public = FALSE AND organization_id = (SELECT public.scandrix_current_tenant_id()))
    )
    WITH CHECK (
        (SELECT pg_catalog.current_setting('app.is_system_worker', true)) = 'true'
        OR (is_public = FALSE AND organization_id = (SELECT public.scandrix_current_tenant_id()))
    );

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'scandrix_app') THEN
        GRANT SELECT, INSERT, UPDATE, DELETE ON public.review_stream_events TO scandrix_app;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'scandrix_runtime') THEN
        GRANT SELECT, INSERT, UPDATE, DELETE ON public.review_stream_events TO scandrix_runtime;
    END IF;
END
$$;
