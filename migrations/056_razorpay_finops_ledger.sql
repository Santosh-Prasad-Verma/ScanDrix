-- migrations/056_razorpay_finops_ledger.sql
-- Razorpay Webhook Events Idempotency and Double-Entry Credit Ledger

BEGIN;

CREATE TABLE IF NOT EXISTS razorpay_webhook_events (
    event_id        varchar(128) PRIMARY KEY,
    payment_id      varchar(128) NOT NULL DEFAULT '',
    event_type      varchar(64)  NOT NULL DEFAULT '',
    received_at     timestamptz  NOT NULL DEFAULT NOW()
);

CREATE TABLE IF NOT EXISTS org_credit_ledger (
    id              uuid         PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id    uuid         NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    order_id        text         NOT NULL DEFAULT '',
    payment_id      text         UNIQUE,
    delta_credits   int          NOT NULL,
    reason          text         NOT NULL,
    created_at      timestamptz  NOT NULL DEFAULT NOW()
);

-- Force RLS on org_credit_ledger
ALTER TABLE org_credit_ledger ENABLE ROW LEVEL SECURITY;
ALTER TABLE org_credit_ledger FORCE ROW LEVEL SECURITY;

DROP POLICY IF EXISTS org_credit_ledger_tenant ON org_credit_ledger;
CREATE POLICY org_credit_ledger_tenant ON org_credit_ledger
    FOR ALL
    USING (
        current_setting('app.is_system_worker', true) = 'true'
        OR workspace_id = scandrix_current_tenant_id()
    );

CREATE INDEX IF NOT EXISTS idx_org_credit_ledger_workspace ON org_credit_ledger(workspace_id);
CREATE INDEX IF NOT EXISTS idx_org_credit_ledger_payment ON org_credit_ledger(payment_id);

-- Least privilege grant to scandrix_app
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'scandrix_app') THEN
        GRANT SELECT, INSERT, UPDATE, DELETE ON razorpay_webhook_events TO scandrix_app;
        GRANT SELECT, INSERT, UPDATE, DELETE ON org_credit_ledger TO scandrix_app;
    END IF;
END $$;

COMMIT;
