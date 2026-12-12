-- 071_storage_buckets_and_trial_emails.sql
-- Ensures private Supabase Storage buckets required by the review orchestrator
-- ('review-artifacts' and 'attestations') exist, and adds idempotent email
-- tracking + status lifecycle columns to workspace_trials.

DO $$
BEGIN
    IF EXISTS (
        SELECT 1
        FROM information_schema.tables
        WHERE table_schema = 'storage'
          AND table_name = 'buckets'
    ) THEN
        INSERT INTO storage.buckets (id, name, public)
        VALUES
            ('review-artifacts', 'review-artifacts', false),
            ('attestations', 'attestations', false)
        ON CONFLICT (id) DO NOTHING;
    END IF;
END $$;

ALTER TABLE public.workspace_trials
    ADD COLUMN IF NOT EXISTS status VARCHAR(32) NOT NULL DEFAULT 'trial',
    ADD COLUMN IF NOT EXISTS started_email_sent_at TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS expiring_email_sent_at TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS ended_email_sent_at TIMESTAMPTZ;

CREATE INDEX IF NOT EXISTS idx_workspace_trials_status_ends_at
    ON public.workspace_trials (status, ends_at);
