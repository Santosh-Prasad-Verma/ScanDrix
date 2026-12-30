-- migrations/125_ide_refresh_workspace_binding.sql
-- Bind IDE refresh tokens to the authorized workspace/role and allow PARTIAL IDE review state.

BEGIN;

ALTER TABLE public.auth
    ADD COLUMN IF NOT EXISTS workspace_id UUID REFERENCES public.workspaces(id) ON DELETE CASCADE,
    ADD COLUMN IF NOT EXISTS workspace_role TEXT NOT NULL DEFAULT '';

CREATE INDEX IF NOT EXISTS idx_ide_oauth_codes_expires_at
    ON public.ide_oauth_codes (expires_at);

CREATE INDEX IF NOT EXISTS idx_ide_reviews_created_at
    ON public.ide_reviews (created_at);

DO $$
DECLARE
    con_name text;
BEGIN
    SELECT c.conname INTO con_name
    FROM pg_constraint c
    JOIN pg_class t ON t.oid = c.conrelid
    JOIN pg_namespace n ON n.oid = t.relnamespace
    WHERE n.nspname = 'public'
      AND t.relname = 'ide_reviews'
      AND c.contype = 'c'
      AND pg_get_constraintdef(c.oid) LIKE '%state%';
    IF con_name IS NOT NULL THEN
        EXECUTE format('ALTER TABLE public.ide_reviews DROP CONSTRAINT %I', con_name);
    END IF;
    ALTER TABLE public.ide_reviews
        ADD CONSTRAINT ide_reviews_state_check
        CHECK (state IN ('QUEUED', 'PROCESSING', 'COMPLETED', 'PARTIAL', 'FAILED', 'CANCELLED'));
END $$;

COMMIT;
