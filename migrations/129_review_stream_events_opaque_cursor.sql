-- Forward migration: expose an opaque UUID cursor (`event_id`) on
-- `review_stream_events` so clients never observe the sequential BIGSERIAL `id`.
-- Leaves already-applied migration `085_neon_realtime_review_stream_events.sql` intact.
DO $mig129$
BEGIN
    IF to_regclass('public.review_stream_events') IS NOT NULL THEN
        ALTER TABLE public.review_stream_events
            ADD COLUMN IF NOT EXISTS event_id UUID NOT NULL DEFAULT gen_random_uuid();

        CREATE UNIQUE INDEX IF NOT EXISTS idx_review_stream_events_event_id
            ON public.review_stream_events (event_id);
    END IF;
END $mig129$;
