-- Migration 093:
--   1. Create public.billing_subscriptions (FORCE RLS) + subscription_id
--      column on public.organization_licenses for durable Razorpay
--      subscription webhook tenant resolution & lifecycle tracking.
--   2. Create public.notification_deliveries, public.notification_routing_rules,
--      and public.user_notifications (FORCE RLS) so V2 notification
--      repositories and audit automation notifications run safely under
--      scandrix_runtime with zero missing-relation errors or RLS bypasses.

BEGIN;

-- 1. Recurring Billing Subscriptions Ledger
CREATE TABLE IF NOT EXISTS public.billing_subscriptions (
    id               UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id     UUID NOT NULL REFERENCES public.workspaces(id) ON DELETE CASCADE,
    subscription_id  VARCHAR(128) NOT NULL UNIQUE,
    plan_id          VARCHAR(128) NOT NULL DEFAULT '',
    plan_tier        VARCHAR(64)  NOT NULL DEFAULT 'TEAM',
    billing_interval VARCHAR(32)  NOT NULL DEFAULT 'monthly',
    seat_count       INT          NOT NULL DEFAULT 1,
    status           VARCHAR(32)  NOT NULL DEFAULT 'created',
    current_start    TIMESTAMPTZ,
    current_end      TIMESTAMPTZ,
    cancelled_at     TIMESTAMPTZ,
    created_at       TIMESTAMPTZ  NOT NULL DEFAULT NOW(),
    updated_at       TIMESTAMPTZ  NOT NULL DEFAULT NOW(),
    CONSTRAINT billing_subscriptions_seat_count_positive CHECK (seat_count >= 1)
);

CREATE INDEX IF NOT EXISTS idx_billing_subscriptions_ws_updated
    ON public.billing_subscriptions (workspace_id, updated_at DESC);

CREATE INDEX IF NOT EXISTS idx_billing_subscriptions_status
    ON public.billing_subscriptions (status);

ALTER TABLE public.organization_licenses
    ADD COLUMN IF NOT EXISTS subscription_id VARCHAR(128) NOT NULL DEFAULT '';

CREATE INDEX IF NOT EXISTS idx_organization_licenses_subscription_id
    ON public.organization_licenses (subscription_id)
    WHERE subscription_id <> '';

ALTER TABLE public.billing_subscriptions ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.billing_subscriptions FORCE ROW LEVEL SECURITY;

DROP POLICY IF EXISTS tenant_isolation_billing_subscriptions ON public.billing_subscriptions;
CREATE POLICY tenant_isolation_billing_subscriptions ON public.billing_subscriptions
    FOR ALL
    USING (
        current_setting('app.is_system_worker', true) = 'true'
        OR workspace_id = (SELECT public.scandrix_current_tenant_id())
    )
    WITH CHECK (
        current_setting('app.is_system_worker', true) = 'true'
        OR workspace_id = (SELECT public.scandrix_current_tenant_id())
    );

-- 2. V2 Notification Deliveries Audit & Retry Queue
CREATE TABLE IF NOT EXISTS public.notification_deliveries (
    uuid               UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    organization_id    UUID NOT NULL REFERENCES public.workspaces(id) ON DELETE CASCADE,
    recipient_user_id  UUID,
    event              VARCHAR(128) NOT NULL,
    criticality        VARCHAR(32)  NOT NULL,
    channel            VARCHAR(32)  NOT NULL,
    title              TEXT         NOT NULL DEFAULT '',
    body               TEXT         NOT NULL DEFAULT '',
    cta_url            TEXT,
    category           VARCHAR(64)  NOT NULL DEFAULT '',
    recipient_email    TEXT,
    recipient_role     VARCHAR(64),
    delivery_status    VARCHAR(32)  NOT NULL DEFAULT 'pending',
    metadata           JSONB        NOT NULL DEFAULT '{}'::jsonb,
    correlation_id     VARCHAR(128) NOT NULL DEFAULT '',
    last_error         TEXT,
    delivered_at       TIMESTAMPTZ,
    attempts           INT          NOT NULL DEFAULT 0,
    next_attempt_at    TIMESTAMPTZ,
    locked_at          TIMESTAMPTZ,
    locked_by          VARCHAR(128),
    created_at         TIMESTAMPTZ  NOT NULL DEFAULT NOW(),
    updated_at         TIMESTAMPTZ  NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_notification_deliveries_org_created
    ON public.notification_deliveries (organization_id, created_at DESC);

CREATE INDEX IF NOT EXISTS idx_notification_deliveries_correlation
    ON public.notification_deliveries (correlation_id);

CREATE INDEX IF NOT EXISTS idx_notification_deliveries_retry_due
    ON public.notification_deliveries (delivery_status, next_attempt_at)
    WHERE delivery_status = 'pending' AND attempts > 0;

ALTER TABLE public.notification_deliveries ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.notification_deliveries FORCE ROW LEVEL SECURITY;

DROP POLICY IF EXISTS tenant_isolation_notification_deliveries ON public.notification_deliveries;
CREATE POLICY tenant_isolation_notification_deliveries ON public.notification_deliveries
    FOR ALL
    USING (
        current_setting('app.is_system_worker', true) = 'true'
        OR organization_id = (SELECT public.scandrix_current_tenant_id())
        OR (
            recipient_user_id IS NOT NULL
            AND recipient_user_id = NULLIF(current_setting('app.current_user_id', true), '')::uuid
        )
    )
    WITH CHECK (
        current_setting('app.is_system_worker', true) = 'true'
        OR organization_id = (SELECT public.scandrix_current_tenant_id())
    );

-- 3. V2 Notification Routing Matrix Rules
CREATE TABLE IF NOT EXISTS public.notification_routing_rules (
    uuid            UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    organization_id UUID NOT NULL REFERENCES public.workspaces(id) ON DELETE CASCADE,
    event           VARCHAR(128) NOT NULL,
    category        VARCHAR(64),
    role            VARCHAR(64)  NOT NULL,
    channels        JSONB        NOT NULL DEFAULT '{}'::jsonb,
    created_at      TIMESTAMPTZ  NOT NULL DEFAULT NOW(),
    updated_at      TIMESTAMPTZ  NOT NULL DEFAULT NOW(),
    CONSTRAINT uq_notification_routing_rules_org_event_role UNIQUE (organization_id, event, role)
);

CREATE INDEX IF NOT EXISTS idx_notification_routing_rules_org_event
    ON public.notification_routing_rules (organization_id, event, role);

ALTER TABLE public.notification_routing_rules ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.notification_routing_rules FORCE ROW LEVEL SECURITY;

DROP POLICY IF EXISTS tenant_isolation_notification_routing_rules ON public.notification_routing_rules;
CREATE POLICY tenant_isolation_notification_routing_rules ON public.notification_routing_rules
    FOR ALL
    USING (
        current_setting('app.is_system_worker', true) = 'true'
        OR organization_id = (SELECT public.scandrix_current_tenant_id())
    )
    WITH CHECK (
        current_setting('app.is_system_worker', true) = 'true'
        OR organization_id = (SELECT public.scandrix_current_tenant_id())
    );

-- 4. Unified User In-App Notifications Table (supports V2 UserNotificationRepository and PgNotificationRepository)
CREATE TABLE IF NOT EXISTS public.user_notifications (
    id           UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    uuid         UUID NOT NULL UNIQUE DEFAULT gen_random_uuid(),
    workspace_id UUID NOT NULL REFERENCES public.workspaces(id) ON DELETE CASCADE,
    user_id      UUID NOT NULL,
    delivery_id  UUID UNIQUE REFERENCES public.notification_deliveries(uuid) ON DELETE CASCADE,
    title        TEXT NOT NULL DEFAULT '',
    message      TEXT NOT NULL DEFAULT '',
    category     TEXT NOT NULL DEFAULT '',
    link_url     TEXT NOT NULL DEFAULT '',
    is_read      BOOLEAN NOT NULL DEFAULT false,
    read_at      TIMESTAMPTZ,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at   TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_user_notifications_user_created
    ON public.user_notifications (user_id, created_at DESC);

CREATE INDEX IF NOT EXISTS idx_user_notifications_user_unread
    ON public.user_notifications (user_id, created_at DESC)
    WHERE read_at IS NULL AND is_read = false;

CREATE INDEX IF NOT EXISTS idx_user_notifications_ws_user_unread
    ON public.user_notifications (workspace_id, user_id, created_at DESC)
    WHERE is_read = false;

ALTER TABLE public.user_notifications ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.user_notifications FORCE ROW LEVEL SECURITY;

DROP POLICY IF EXISTS tenant_isolation_user_notifications ON public.user_notifications;
CREATE POLICY tenant_isolation_user_notifications ON public.user_notifications
    FOR ALL
    USING (
        current_setting('app.is_system_worker', true) = 'true'
        OR workspace_id = (SELECT public.scandrix_current_tenant_id())
        OR user_id = NULLIF(current_setting('app.current_user_id', true), '')::uuid
    )
    WITH CHECK (
        current_setting('app.is_system_worker', true) = 'true'
        OR workspace_id = (SELECT public.scandrix_current_tenant_id())
        OR user_id = NULLIF(current_setting('app.current_user_id', true), '')::uuid
    );

-- 5. Least-Privilege Role Grants
DO $$
DECLARE
    tbl TEXT;
BEGIN
    FOREACH tbl IN ARRAY ARRAY[
        'billing_subscriptions',
        'notification_deliveries',
        'notification_routing_rules',
        'user_notifications'
    ]
    LOOP
        EXECUTE format('REVOKE ALL ON TABLE public.%I FROM PUBLIC', tbl);
        IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'anon') THEN
            EXECUTE format('REVOKE ALL ON TABLE public.%I FROM anon', tbl);
        END IF;
        IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'authenticated') THEN
            EXECUTE format('REVOKE ALL ON TABLE public.%I FROM authenticated', tbl);
        END IF;
        IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'scandrix_app') THEN
            EXECUTE format('GRANT SELECT, INSERT, UPDATE, DELETE ON TABLE public.%I TO scandrix_app', tbl);
        END IF;
        IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'scandrix_runtime') THEN
            EXECUTE format('GRANT SELECT, INSERT, UPDATE, DELETE ON TABLE public.%I TO scandrix_runtime', tbl);
        END IF;
    END LOOP;

    IF EXISTS (
        SELECT 1 FROM information_schema.tables
        WHERE table_schema = current_schema() AND table_name = 'users'
    ) THEN
        IF NOT EXISTS (
            SELECT 1 FROM information_schema.table_constraints
            WHERE table_schema = current_schema()
              AND table_name = 'notification_deliveries'
              AND constraint_name = 'fk_notification_deliveries_recipient_user'
        ) THEN
            ALTER TABLE public.notification_deliveries
                ADD CONSTRAINT fk_notification_deliveries_recipient_user
                FOREIGN KEY (recipient_user_id) REFERENCES public.users(uuid) ON DELETE SET NULL;
        END IF;

        IF NOT EXISTS (
            SELECT 1 FROM information_schema.table_constraints
            WHERE table_schema = current_schema()
              AND table_name = 'user_notifications'
              AND constraint_name = 'fk_user_notifications_user'
        ) THEN
            ALTER TABLE public.user_notifications
                ADD CONSTRAINT fk_user_notifications_user
                FOREIGN KEY (user_id) REFERENCES public.users(uuid) ON DELETE CASCADE;
        END IF;
    END IF;
END $$;

COMMIT;
