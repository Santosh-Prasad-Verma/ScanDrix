-- ============================================================================
-- migrations/080_outbox_relay_index_repair.sql
-- Ensure the partial outbox relay polling index exists on public.outbox_events
-- so outbox polling uses idx_outbox_relay_pending rather than sequential scans.
-- ============================================================================
BEGIN;

ALTER TABLE IF EXISTS public.outbox_events
    ADD COLUMN IF NOT EXISTS next_attempt_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    ADD COLUMN IF NOT EXISTS dead_lettered_at TIMESTAMPTZ;

CREATE INDEX IF NOT EXISTS idx_outbox_relay_pending
    ON public.outbox_events (next_attempt_at ASC, id ASC)
    WHERE dead_lettered_at IS NULL;

ANALYZE public.outbox_events;

COMMIT;
