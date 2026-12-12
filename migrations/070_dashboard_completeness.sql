-- migrations/070_dashboard_completeness.sql
-- Adds persistence for connection access/review toggles, repository selection config,
-- prepaid credit auto top-up & checkout orders, and workspace trial state & unlocks.

BEGIN;

-- 1. Connection-level metadata & member access restriction list on integration_connections
ALTER TABLE public.integration_connections
    ADD COLUMN IF NOT EXISTS review_enabled BOOLEAN NOT NULL DEFAULT TRUE,
    ADD COLUMN IF NOT EXISTS allowed_user_ids JSONB NOT NULL DEFAULT '[]'::jsonb;

-- 2. Prepaid credit auto top-up configuration & saved payment state
CREATE TABLE IF NOT EXISTS public.billing_credit_auto_topup (
    workspace_id         UUID PRIMARY KEY REFERENCES public.workspaces(id) ON DELETE CASCADE,
    enabled              BOOLEAN NOT NULL DEFAULT FALSE,
    threshold_usd        NUMERIC(12, 2),
    amount_usd           NUMERIC(12, 2),
    monthly_limit_usd    NUMERIC(12, 2),
    payment_method_label TEXT,
    razorpay_customer_id TEXT,
    razorpay_token_id    TEXT,
    pending_order_id     TEXT,
    last_at              TIMESTAMPTZ,
    last_error           TEXT,
    updated_at           TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

-- 3. Prepaid credit Razorpay orders / payment links
CREATE TABLE IF NOT EXISTS public.billing_credit_checkout_orders (
    order_id        TEXT PRIMARY KEY,
    workspace_id    UUID NOT NULL REFERENCES public.workspaces(id) ON DELETE CASCADE,
    credit_usd      NUMERIC(12, 2) NOT NULL,
    charge_usd      NUMERIC(12, 2) NOT NULL,
    markup_pct      NUMERIC(6, 2) NOT NULL DEFAULT 0,
    currency        VARCHAR(16) NOT NULL DEFAULT 'USD',
    status          VARCHAR(32) NOT NULL DEFAULT 'created'
        CHECK (status IN ('created', 'paid', 'failed', 'expired')),
    payment_id      TEXT,
    payment_link_id TEXT,
    checkout_url    TEXT,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    completed_at    TIMESTAMPTZ
);

CREATE INDEX IF NOT EXISTS idx_billing_credit_orders_ws_created
    ON public.billing_credit_checkout_orders (workspace_id, created_at DESC);

-- 4. Workspace trial tracking & milestone unlocks
CREATE TABLE IF NOT EXISTS public.workspace_trials (
    workspace_id               UUID PRIMARY KEY REFERENCES public.workspaces(id) ON DELETE CASCADE,
    plan_tier                  VARCHAR(64) NOT NULL DEFAULT 'TEAM',
    started_at                 TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    ends_at                    TIMESTAMPTZ NOT NULL,
    trial_review_credits_total NUMERIC(12, 2) NOT NULL DEFAULT 25,
    trial_review_credits_used  NUMERIC(12, 2) NOT NULL DEFAULT 0,
    trial_credit_tier          VARCHAR(32) NOT NULL DEFAULT 'base',
    unlocks                    JSONB NOT NULL DEFAULT '[]'::jsonb,
    byok                       BOOLEAN NOT NULL DEFAULT FALSE,
    updated_at                 TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

-- 5. Enable & Force RLS across all new tables
DO $$
DECLARE
    tbl TEXT;
BEGIN
    FOREACH tbl IN ARRAY ARRAY[
        'billing_credit_auto_topup',
        'billing_credit_checkout_orders',
        'workspace_trials'
    ]
    LOOP
        EXECUTE format('ALTER TABLE public.%I ENABLE ROW LEVEL SECURITY', tbl);
        EXECUTE format('ALTER TABLE public.%I FORCE ROW LEVEL SECURITY', tbl);
        EXECUTE format('DROP POLICY IF EXISTS tenant_isolation_%I ON public.%I', tbl, tbl);
        EXECUTE format(
            'CREATE POLICY tenant_isolation_%I ON public.%I FOR ALL USING (current_setting(''app.is_system_worker'', true) = ''true'' OR workspace_id = NULLIF(current_setting(''app.current_tenant_id'', true), '''')::uuid) WITH CHECK (current_setting(''app.is_system_worker'', true) = ''true'' OR workspace_id = NULLIF(current_setting(''app.current_tenant_id'', true), '''')::uuid)',
            tbl, tbl
        );
        IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'anon') THEN
            EXECUTE format('REVOKE ALL ON public.%I FROM anon', tbl);
        END IF;
        IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'authenticated') THEN
            EXECUTE format('REVOKE ALL ON public.%I FROM authenticated', tbl);
        END IF;
        IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'scandrix_app') THEN
            EXECUTE format('GRANT SELECT, INSERT, UPDATE, DELETE ON public.%I TO scandrix_app', tbl);
        END IF;
    END LOOP;
END $$;

COMMIT;
