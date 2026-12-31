-- migrations/127_credit_ledger_single_settle.sql
-- Enforce at most one terminal settle/release entry per (workspace_id, reservation_id).

BEGIN;

CREATE UNIQUE INDEX IF NOT EXISTS uq_credit_ledger_single_settle
    ON public.credit_ledger_entries (workspace_id, reservation_id)
    WHERE entry_kind IN ('settle', 'release');

COMMIT;
