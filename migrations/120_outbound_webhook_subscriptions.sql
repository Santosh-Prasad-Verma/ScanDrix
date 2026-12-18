-- 120_outbound_webhook_subscriptions.sql
-- Enterprise customer outbound webhook subscriptions and delivery logs (PROD-005).
-- Every secret is stored AES-256-GCM encrypted at rest with a workspace-scoped KDF
-- and returned plaintext only once at creation or secret rotation.

CREATE TABLE IF NOT EXISTS public.outbound_webhook_subscriptions (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id UUID NOT NULL REFERENCES public.workspaces(id) ON DELETE CASCADE,
    name TEXT NOT NULL CHECK (char_length(trim(name)) BETWEEN 1 AND 80),
    url TEXT NOT NULL CHECK (url ~ '^https://'),
    description TEXT NOT NULL DEFAULT '' CHECK (char_length(description) <= 280),
    events TEXT[] NOT NULL DEFAULT ARRAY['*']::text[] CHECK (cardinality(events) BETWEEN 1 AND 32),
    secret_encrypted TEXT NOT NULL,
    secret_prefix VARCHAR(24) NOT NULL,
    enabled BOOLEAN NOT NULL DEFAULT true,
    failure_count INTEGER NOT NULL DEFAULT 0,
    last_delivery_at TIMESTAMPTZ,
    last_status_code INTEGER,
    created_by UUID REFERENCES public.users(uuid) ON DELETE SET NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_outbound_webhook_subs_ws_created
    ON public.outbound_webhook_subscriptions (workspace_id, created_at DESC);

CREATE INDEX IF NOT EXISTS idx_outbound_webhook_subs_ws_enabled
    ON public.outbound_webhook_subscriptions (workspace_id, enabled)
    WHERE enabled = true;

CREATE INDEX IF NOT EXISTS idx_fk_outbound_webhook_subs_created_by
    ON public.outbound_webhook_subscriptions (created_by)
    WHERE created_by IS NOT NULL;

CREATE TABLE IF NOT EXISTS public.outbound_webhook_deliveries (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id UUID NOT NULL REFERENCES public.workspaces(id) ON DELETE CASCADE,
    subscription_id UUID NOT NULL REFERENCES public.outbound_webhook_subscriptions(id) ON DELETE CASCADE,
    event_type TEXT NOT NULL,
    delivery_id TEXT NOT NULL,
    status VARCHAR(24) NOT NULL CHECK (status IN ('pending', 'delivered', 'failed')),
    http_status INTEGER,
    error_message TEXT,
    duration_ms INTEGER NOT NULL DEFAULT 0,
    attempt_count INTEGER NOT NULL DEFAULT 1,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_outbound_webhook_deliveries_sub_created
    ON public.outbound_webhook_deliveries (subscription_id, created_at DESC);

CREATE INDEX IF NOT EXISTS idx_outbound_webhook_deliveries_ws_created
    ON public.outbound_webhook_deliveries (workspace_id, created_at DESC);

DO $$
BEGIN
    REVOKE ALL ON public.outbound_webhook_subscriptions FROM anon;
    REVOKE ALL ON public.outbound_webhook_subscriptions FROM authenticated;
    REVOKE ALL ON public.outbound_webhook_deliveries FROM anon;
    REVOKE ALL ON public.outbound_webhook_deliveries FROM authenticated;
EXCEPTION WHEN undefined_object THEN
    NULL;
END
$$;

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'scandrix_runtime') THEN
        GRANT SELECT, INSERT, UPDATE, DELETE ON public.outbound_webhook_subscriptions TO scandrix_runtime;
        GRANT SELECT, INSERT, UPDATE, DELETE ON public.outbound_webhook_deliveries TO scandrix_runtime;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'scandrix_app') THEN
        GRANT SELECT, INSERT, UPDATE, DELETE ON public.outbound_webhook_subscriptions TO scandrix_app;
        GRANT SELECT, INSERT, UPDATE, DELETE ON public.outbound_webhook_deliveries TO scandrix_app;
    END IF;
END
$$;

ALTER TABLE public.outbound_webhook_subscriptions ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.outbound_webhook_subscriptions FORCE ROW LEVEL SECURITY;

DROP POLICY IF EXISTS outbound_webhook_subscriptions_tenant_isolation ON public.outbound_webhook_subscriptions;
CREATE POLICY outbound_webhook_subscriptions_tenant_isolation ON public.outbound_webhook_subscriptions
    USING (
        current_setting('app.is_system_worker', true) = 'true'
        OR workspace_id = scandrix_current_tenant_id()
    )
    WITH CHECK (
        current_setting('app.is_system_worker', true) = 'true'
        OR workspace_id = scandrix_current_tenant_id()
    );

ALTER TABLE public.outbound_webhook_deliveries ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.outbound_webhook_deliveries FORCE ROW LEVEL SECURITY;

DROP POLICY IF EXISTS outbound_webhook_deliveries_tenant_isolation ON public.outbound_webhook_deliveries;
CREATE POLICY outbound_webhook_deliveries_tenant_isolation ON public.outbound_webhook_deliveries
    USING (
        current_setting('app.is_system_worker', true) = 'true'
        OR workspace_id = scandrix_current_tenant_id()
    )
    WITH CHECK (
        current_setting('app.is_system_worker', true) = 'true'
        OR workspace_id = scandrix_current_tenant_id()
    );
