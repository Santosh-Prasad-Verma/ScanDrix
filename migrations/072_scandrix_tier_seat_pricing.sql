-- ═══════════════════════════════════════════════════════════════
-- ScanDrix AI - Enterprise Code Review Platform
-- Copyright (c) 2026 ScanDrix AI. All rights reserved.
-- ═══════════════════════════════════════════════════════════════
-- Migration 072: Align ScanDrix pricing & entitlements with strict 3-tier
-- BYOK + per-developer license seat model and 14-day / 5-review trial.
--
-- Changes:
-- 1. billing_transactions.quantity: per-developer license seat quantity (>= 1).
-- 2. workspace_trial_review_consumptions: idempotent per-usage-key deduction
--    ledger for complimentary trial PR reviews (with tenant RLS).
-- 3. workspace_trials.trial_review_credits_total default updated from 25 -> 5.
-- 4. plan_configurations: strict 3-tier catalog:
--      - COMMUNITY  (sort_order 10, self_serve true):  Free ($0 / ₹0), BYOK,
--                    unlimited PR reviews/members/repos, 10 custom rules, 3 plugins.
--      - TEAM       (sort_order 20, self_serve true):  $10/dev/mo (₹850/dev/mo),
--                    $96/dev/yr (₹8,160/dev/yr — 20% off), BYOK or ScanDrix Credits,
--                    unlimited custom rules & plugins, Advanced AI modes & Cockpit.
--      - ENTERPRISE (sort_order 30, self_serve false): Custom quoted, everything in
--                    Teams + SAML SSO, SCIM provisioning, Audit logs, Self-Hosted.
--    Removes withdrawn DEVELOPER and SCALE rows from public plan_configurations.
-- 5. Normalizes any lingering organization_licenses tiers ('DEVELOPER' -> 'TEAM',
--    'SCALE' -> 'ENTERPRISE').

BEGIN;

-- 1. Per-developer seat quantity on billing_transactions
ALTER TABLE billing_transactions
    ADD COLUMN IF NOT EXISTS quantity INT NOT NULL DEFAULT 1;

ALTER TABLE billing_transactions
    DROP CONSTRAINT IF EXISTS billing_transactions_quantity_positive;

ALTER TABLE billing_transactions
    ADD CONSTRAINT billing_transactions_quantity_positive
    CHECK (quantity >= 1);

-- 2. Idempotent trial review consumption table (1 credit = 1 complimentary PR review)
CREATE TABLE IF NOT EXISTS workspace_trial_review_consumptions (
    workspace_id UUID NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    usage_key    VARCHAR(255) NOT NULL,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (workspace_id, usage_key)
);

CREATE INDEX IF NOT EXISTS idx_trial_review_consumptions_ws_created
    ON workspace_trial_review_consumptions (workspace_id, created_at DESC);

ALTER TABLE workspace_trial_review_consumptions ENABLE ROW LEVEL SECURITY;
ALTER TABLE workspace_trial_review_consumptions FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS tenant_isolation_workspace_trial_review_consumptions
    ON workspace_trial_review_consumptions;
CREATE POLICY tenant_isolation_workspace_trial_review_consumptions
    ON workspace_trial_review_consumptions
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
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'anon') THEN
        REVOKE ALL ON workspace_trial_review_consumptions FROM anon;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'authenticated') THEN
        REVOKE ALL ON workspace_trial_review_consumptions FROM authenticated;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'scandrix_app') THEN
        GRANT SELECT, INSERT, UPDATE, DELETE ON workspace_trial_review_consumptions TO scandrix_app;
    END IF;
END $$;

-- 3. Update workspace_trials base complimentary PR reviews default (25 -> 5)
DO $$
BEGIN
    IF EXISTS (
        SELECT 1
        FROM information_schema.tables
        WHERE table_schema = current_schema()
          AND table_name = 'workspace_trials'
    ) THEN
        ALTER TABLE workspace_trials
            ALTER COLUMN trial_review_credits_total SET DEFAULT 5;
    END IF;
END $$;

-- 4. Purge withdrawn tiers and upsert the canonical 3-tier lineup
DELETE FROM plan_configurations
WHERE UPPER(tier) IN ('DEVELOPER', 'SCALE');

INSERT INTO plan_configurations (
    tier, display_name, amount_inr, amount_usd,
    annual_amount_inr, annual_amount_usd,
    monthly_tokens, burst_limit_per_min,
    max_seats, max_repositories, max_concurrent_reviews,
    byok_allowed, sort_order, self_serve,
    allocated_models, features_enabled, updated_at
) VALUES
(
    'COMMUNITY',
    'Free',
    0,
    0,
    NULL,
    NULL,
    0,
    0,
    0,
    0,
    3,
    true,
    10,
    true,
    '["gemini-2.5-flash-lite", "gemini-3.1-flash-lite", "gemini-2.5-flash", "minimax/minimax-m3:free", "glm-5.3-flash", "thinkingmachines/inkling:free", "nvidia/nemotron-3-ultra-550b-a55b:free"]'::jsonb,
    '["automated_reviews", "custom_rules_10", "plugins_3", "unlimited_repos", "unlimited_users", "byok_encryption", "unconditional_auto_approve", "issues_tracker"]'::jsonb,
    NOW()
),
(
    'TEAM',
    'Teams',
    85000,
    1000,
    816000,
    9600,
    0,
    0,
    1,
    0,
    15,
    true,
    20,
    true,
    '["claude-sonnet-5", "gpt-5.6-terra", "gpt-5.6-luna", "gemini-3.7-flash", "gemini-3.6-flash", "gemini-3.5-flash", "gemini-3.1-pro", "qwen3.8-max", "kimi-k3", "deepseek-chat", "grok-3", "mistral-large-3", "gemini-2.5-flash-lite", "gemini-3.1-flash-lite"]'::jsonb,
    '["automated_reviews", "custom_rules", "global_rule_sources", "plugins_unlimited", "unlimited_repos", "unlimited_users", "byok_encryption", "scandrix_credits", "conditional_approval", "risk_assessment", "custom_agents", "business_logic_validation", "heavy_mode", "ultra_review", "linked_repositories", "fixed_egress_ip", "cockpit", "dora_metrics", "code_hotspots", "priority_ai_router"]'::jsonb,
    NOW()
),
(
    'ENTERPRISE',
    'Enterprise',
    0,
    0,
    NULL,
    NULL,
    0,
    0,
    0,
    0,
    50,
    true,
    30,
    false,
    '["claude-opus-5", "claude-fable-5", "claude-sonnet-5", "gpt-5.6-sol", "gpt-5.6-terra", "gpt-5.6-luna", "gemini-3.7-flash", "gemini-3.6-flash", "gemini-3.5-flash", "gemini-3.1-pro", "qwen3.8-max", "kimi-k3", "deepseek-chat", "grok-3", "mistral-large-3", "gemini-2.5-flash-lite", "gemini-3.1-flash-lite"]'::jsonb,
    '["automated_reviews", "custom_rules", "global_rule_sources", "plugins_unlimited", "unlimited_repos", "unlimited_users", "byok_encryption", "scandrix_credits", "conditional_approval", "risk_assessment", "custom_agents", "business_logic_validation", "heavy_mode", "ultra_review", "linked_repositories", "fixed_egress_ip", "cockpit", "dora_metrics", "code_hotspots", "priority_ai_router", "saml_sso", "scim_provisioning", "rbac_guards", "audit_log_cef", "data_warehouse_exports", "soc2_controls", "air_gapped", "self_hosted", "dedicated_sla", "managed_llm_agreement"]'::jsonb,
    NOW()
)
ON CONFLICT (tier) DO UPDATE SET
    display_name           = EXCLUDED.display_name,
    amount_inr             = EXCLUDED.amount_inr,
    amount_usd             = EXCLUDED.amount_usd,
    annual_amount_inr      = EXCLUDED.annual_amount_inr,
    annual_amount_usd      = EXCLUDED.annual_amount_usd,
    monthly_tokens         = EXCLUDED.monthly_tokens,
    burst_limit_per_min    = EXCLUDED.burst_limit_per_min,
    max_seats              = EXCLUDED.max_seats,
    max_repositories       = EXCLUDED.max_repositories,
    max_concurrent_reviews = EXCLUDED.max_concurrent_reviews,
    byok_allowed           = EXCLUDED.byok_allowed,
    sort_order             = EXCLUDED.sort_order,
    self_serve             = EXCLUDED.self_serve,
    allocated_models       = EXCLUDED.allocated_models,
    features_enabled       = EXCLUDED.features_enabled,
    updated_at             = NOW();

-- 5. Normalize any lingering organization_licenses legacy tiers
DO $$
BEGIN
    IF EXISTS (
        SELECT 1
        FROM information_schema.tables
        WHERE table_schema = current_schema()
          AND table_name = 'organization_licenses'
    ) THEN
        UPDATE organization_licenses
        SET plan_tier = 'TEAM', updated_at = NOW()
        WHERE UPPER(plan_tier) = 'DEVELOPER';

        UPDATE organization_licenses
        SET plan_tier = 'ENTERPRISE', updated_at = NOW()
        WHERE UPPER(plan_tier) = 'SCALE';
    END IF;
END $$;

COMMIT;
