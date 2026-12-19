-- Migration 122: Lock down billing_coupons reads to system worker context only.
-- Previously billing_coupons_read_only allowed any tenant connection to enumerate
-- all promo/partner coupon codes via FOR SELECT USING (true).
-- ValidateCoupon and RedeemCoupon now run via ExecAsSystem with explicit code lookup.

ALTER TABLE IF EXISTS billing_coupons ENABLE ROW LEVEL SECURITY;
ALTER TABLE IF EXISTS billing_coupons FORCE ROW LEVEL SECURITY;

DROP POLICY IF EXISTS billing_coupons_read_only ON billing_coupons;
DROP POLICY IF EXISTS billing_coupons_system_read ON billing_coupons;
CREATE POLICY billing_coupons_system_read ON billing_coupons
    FOR SELECT
    USING (current_setting('app.is_system_worker', true) = 'true');
