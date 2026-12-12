-- 073_remediation_hardening.sql
-- Additive hardening for billing lifecycle (scheduled downgrades, cancellations,
-- dunning state, coupon redemptions), MFA backup codes, email unsubscribe
-- preferences, and canonical tier naming ('COMMUNITY' replacing legacy 'FREE').

BEGIN;

-- 1. Organization licenses lifecycle + dunning columns
ALTER TABLE organization_licenses
    ADD COLUMN IF NOT EXISTS scheduled_plan_tier VARCHAR(64),
    ADD COLUMN IF NOT EXISTS scheduled_effective_at TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS cancelled_at TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS dunning_state VARCHAR(32) NOT NULL DEFAULT 'good_standing',
    ADD COLUMN IF NOT EXISTS dunning_grace_end TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS dunning_attempts INT NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS expiring_email_sent_at TIMESTAMPTZ;

ALTER TABLE organization_licenses
    DROP CONSTRAINT IF EXISTS organization_licenses_dunning_state_valid;

ALTER TABLE organization_licenses
    ADD CONSTRAINT organization_licenses_dunning_state_valid
    CHECK (dunning_state IN ('good_standing', 'past_due', 'grace_expired', 'cancelled', 'warning', 'restricted', 'suspended'));

CREATE INDEX IF NOT EXISTS idx_organization_licenses_scheduled_effective
    ON organization_licenses (scheduled_effective_at)
    WHERE scheduled_plan_tier IS NOT NULL;

CREATE INDEX IF NOT EXISTS idx_organization_licenses_dunning_grace
    ON organization_licenses (dunning_grace_end)
    WHERE dunning_state IN ('past_due', 'restricted');

-- Normalize legacy 'FREE' tier labels to canonical 'COMMUNITY'.
UPDATE organization_licenses
SET plan_tier = 'COMMUNITY'
WHERE UPPER(TRIM(plan_tier)) = 'FREE';

UPDATE organization_licenses
SET scheduled_plan_tier = 'COMMUNITY'
WHERE UPPER(TRIM(COALESCE(scheduled_plan_tier, ''))) = 'FREE';

-- 2. MFA backup codes on auth + email unsubscribe categories on users (when present in active schema)
DO $$
BEGIN
    IF EXISTS (
        SELECT 1 FROM information_schema.tables
        WHERE table_schema = current_schema() AND table_name = 'auth'
    ) THEN
        ALTER TABLE "auth"
            ADD COLUMN IF NOT EXISTS mfa_backup_codes JSONB NOT NULL DEFAULT '[]'::jsonb;
    END IF;

    IF EXISTS (
        SELECT 1 FROM information_schema.tables
        WHERE table_schema = current_schema() AND table_name = 'users'
    ) THEN
        ALTER TABLE "users"
            ADD COLUMN IF NOT EXISTS email_unsubscribed_categories JSONB NOT NULL DEFAULT '[]'::jsonb;
    END IF;
END $$;

-- 3. Promo coupons catalog & per-workspace redemptions (RLS-enforced)
CREATE TABLE IF NOT EXISTS billing_coupons (
    code VARCHAR(64) PRIMARY KEY,
    discount_type VARCHAR(16) NOT NULL CHECK (discount_type IN ('percent', 'fixed')),
    discount_value BIGINT NOT NULL CHECK (discount_value > 0),
    currency VARCHAR(16) NOT NULL DEFAULT '',
    applicable_tiers JSONB NOT NULL DEFAULT '[]'::jsonb,
    max_redemptions INT NOT NULL DEFAULT 0 CHECK (max_redemptions >= 0),
    times_redeemed INT NOT NULL DEFAULT 0 CHECK (times_redeemed >= 0),
    max_per_workspace INT NOT NULL DEFAULT 1 CHECK (max_per_workspace >= 1),
    valid_from TIMESTAMPTZ NOT NULL DEFAULT now(),
    expires_at TIMESTAMPTZ,
    active BOOLEAN NOT NULL DEFAULT true,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

ALTER TABLE billing_coupons ENABLE ROW LEVEL SECURITY;
ALTER TABLE billing_coupons FORCE ROW LEVEL SECURITY;

DROP POLICY IF EXISTS billing_coupons_read_only ON billing_coupons;
CREATE POLICY billing_coupons_read_only ON billing_coupons
    FOR SELECT
    USING (true);

DROP POLICY IF EXISTS billing_coupons_system_write ON billing_coupons;
CREATE POLICY billing_coupons_system_write ON billing_coupons
    FOR ALL
    USING (current_setting('app.is_system_worker', true) = 'true')
    WITH CHECK (current_setting('app.is_system_worker', true) = 'true');

CREATE TABLE IF NOT EXISTS billing_coupon_redemptions (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    coupon_code VARCHAR(64) NOT NULL REFERENCES billing_coupons(code) ON DELETE CASCADE,
    workspace_id UUID NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    order_id VARCHAR(128) NOT NULL DEFAULT '',
    discount_amount BIGINT NOT NULL DEFAULT 0 CHECK (discount_amount >= 0),
    currency VARCHAR(16) NOT NULL DEFAULT 'INR',
    redeemed_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (coupon_code, workspace_id, order_id)
);

CREATE INDEX IF NOT EXISTS idx_billing_coupon_redemptions_ws_code
    ON billing_coupon_redemptions (workspace_id, coupon_code);

ALTER TABLE billing_coupon_redemptions ENABLE ROW LEVEL SECURITY;
ALTER TABLE billing_coupon_redemptions FORCE ROW LEVEL SECURITY;

DROP POLICY IF EXISTS tenant_isolation_billing_coupon_redemptions ON billing_coupon_redemptions;
CREATE POLICY tenant_isolation_billing_coupon_redemptions ON billing_coupon_redemptions
    FOR ALL
    USING (
        current_setting('app.is_system_worker', true) = 'true'
        OR workspace_id = NULLIF(current_setting('app.current_tenant_id', true), '')::uuid
    )
    WITH CHECK (
        current_setting('app.is_system_worker', true) = 'true'
        OR workspace_id = NULLIF(current_setting('app.current_tenant_id', true), '')::uuid
    );

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'scandrix_app') THEN
        GRANT SELECT ON billing_coupons TO scandrix_app;
        GRANT SELECT, INSERT, UPDATE, DELETE ON billing_coupon_redemptions TO scandrix_app;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'scandrix_runtime') THEN
        GRANT SELECT ON billing_coupons TO scandrix_runtime;
        GRANT SELECT, INSERT, UPDATE, DELETE ON billing_coupon_redemptions TO scandrix_runtime;
    END IF;
END $$;

COMMIT;
