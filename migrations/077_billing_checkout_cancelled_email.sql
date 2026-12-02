-- Migration 077: Track abandoned/cancelled Razorpay checkouts and ensure at most
-- one reminder notification is sent per cancelled order.

ALTER TABLE public.billing_transactions
    ADD COLUMN IF NOT EXISTS cancelled_at TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS cancelled_reason TEXT,
    ADD COLUMN IF NOT EXISTS cancelled_notified_at TIMESTAMPTZ;

CREATE INDEX IF NOT EXISTS idx_billing_tx_ws_order_uncancelled_notice
    ON public.billing_transactions (workspace_id, order_id)
    WHERE cancelled_notified_at IS NULL;
