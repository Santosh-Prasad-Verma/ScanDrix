-- migrations/104_credit_ledger_and_stripe.sql
-- Unified double-entry credit reservation & settlement ledger plus Stripe global billing columns.

BEGIN;

ALTER TABLE public.billing_subscriptions
    ADD COLUMN IF NOT EXISTS provider VARCHAR(32) NOT NULL DEFAULT 'razorpay',
    ADD COLUMN IF NOT EXISTS currency VARCHAR(8) NOT NULL DEFAULT 'INR',
    ADD COLUMN IF NOT EXISTS stripe_customer_id TEXT NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS collection_method VARCHAR(32) NOT NULL DEFAULT 'charge_automatically',
    ADD COLUMN IF NOT EXISTS purchase_order_number TEXT NOT NULL DEFAULT '';

CREATE INDEX IF NOT EXISTS idx_billing_subscriptions_stripe_customer
    ON public.billing_subscriptions (stripe_customer_id)
    WHERE stripe_customer_id <> '';

CREATE TABLE IF NOT EXISTS public.workspace_credit_balances (
    workspace_id         UUID PRIMARY KEY REFERENCES public.workspaces(id) ON DELETE CASCADE,
    available_credits    BIGINT NOT NULL DEFAULT 0 CHECK (available_credits >= 0),
    reserved_credits     BIGINT NOT NULL DEFAULT 0 CHECK (reserved_credits >= 0),
    monthly_allowance    BIGINT NOT NULL DEFAULT 0 CHECK (monthly_allowance >= 0),
    alert_75_sent_period TEXT NOT NULL DEFAULT '',
    alert_90_sent_period TEXT NOT NULL DEFAULT '',
    updated_at           TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS public.credit_ledger_entries (
    id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id    UUID NOT NULL REFERENCES public.workspaces(id) ON DELETE CASCADE,
    idempotency_key TEXT NOT NULL,
    reservation_id  UUID NOT NULL,
    operation_type  TEXT NOT NULL CHECK (operation_type IN ('pr_review', 'ide_cli_review', 'deep_scan', 'coding_agent_turn', 'verify_run', 'billing_grant')),
    entry_kind      TEXT NOT NULL CHECK (entry_kind IN ('grant', 'reserve', 'settle', 'release', 'refund', 'adjustment')),
    credits_delta   BIGINT NOT NULL,
    reserved_delta  BIGINT NOT NULL DEFAULT 0,
    weighted_units  DOUBLE PRECISION NOT NULL DEFAULT 0,
    unit_weight     DOUBLE PRECISION NOT NULL DEFAULT 1,
    metadata        JSONB NOT NULL DEFAULT '{}'::jsonb,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT uq_credit_ledger_idempotency UNIQUE (workspace_id, idempotency_key)
);

CREATE INDEX IF NOT EXISTS idx_credit_ledger_entries_ws_res
    ON public.credit_ledger_entries (workspace_id, reservation_id, created_at DESC);

CREATE TABLE IF NOT EXISTS public.stripe_webhook_events (
    event_id     TEXT PRIMARY KEY,
    event_type   TEXT NOT NULL,
    workspace_id UUID,
    received_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'anon') THEN
        REVOKE ALL ON public.workspace_credit_balances FROM anon;
        REVOKE ALL ON public.credit_ledger_entries FROM anon;
        REVOKE ALL ON public.stripe_webhook_events FROM anon;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'authenticated') THEN
        REVOKE ALL ON public.workspace_credit_balances FROM authenticated;
        REVOKE ALL ON public.credit_ledger_entries FROM authenticated;
        REVOKE ALL ON public.stripe_webhook_events FROM authenticated;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'scandrix_app') THEN
        GRANT SELECT, INSERT, UPDATE, DELETE ON public.workspace_credit_balances TO scandrix_app;
        GRANT SELECT, INSERT, UPDATE, DELETE ON public.credit_ledger_entries TO scandrix_app;
        GRANT SELECT, INSERT, UPDATE, DELETE ON public.stripe_webhook_events TO scandrix_app;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'scandrix_runtime') THEN
        GRANT SELECT, INSERT, UPDATE, DELETE ON public.workspace_credit_balances TO scandrix_runtime;
        GRANT SELECT, INSERT, UPDATE, DELETE ON public.credit_ledger_entries TO scandrix_runtime;
        GRANT SELECT, INSERT, UPDATE, DELETE ON public.stripe_webhook_events TO scandrix_runtime;
    END IF;
END $$;

ALTER TABLE public.workspace_credit_balances ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.workspace_credit_balances FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS workspace_credit_balances_tenant_isolation ON public.workspace_credit_balances;
CREATE POLICY workspace_credit_balances_tenant_isolation ON public.workspace_credit_balances
    FOR ALL
    USING (current_setting('app.is_system_worker', true) = 'true' OR workspace_id = public.scandrix_current_tenant_id())
    WITH CHECK (current_setting('app.is_system_worker', true) = 'true' OR workspace_id = public.scandrix_current_tenant_id());

ALTER TABLE public.credit_ledger_entries ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.credit_ledger_entries FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS credit_ledger_entries_tenant_isolation ON public.credit_ledger_entries;
CREATE POLICY credit_ledger_entries_tenant_isolation ON public.credit_ledger_entries
    FOR ALL
    USING (current_setting('app.is_system_worker', true) = 'true' OR workspace_id = public.scandrix_current_tenant_id())
    WITH CHECK (current_setting('app.is_system_worker', true) = 'true' OR workspace_id = public.scandrix_current_tenant_id());

COMMIT;
