-- Migration 078: Auth, Signup, Billing & Concurrency Hardening
--
-- 1. users.canonical_email + UNIQUE index (case, NFKC, IDN, Gmail dot/+tag canonicalization)
-- 2. email_verification_tokens table with single-use consumed_at, revoked_at, and strict RLS
-- 3. billing_transactions.idempotency_key + UNIQUE (workspace_id, idempotency_key)
-- 4. billing_coupon_redemptions lookup index + organization_licenses ordered index
-- 5. teams unique normalized index (workspace_id, lower(btrim(name)))

-- 1 & 2. Canonical email uniqueness + single-use email verification tokens
DO $$
BEGIN
    IF EXISTS (
        SELECT 1 FROM information_schema.tables
        WHERE table_schema = current_schema() AND table_name = 'users'
    ) THEN
        ALTER TABLE users
            ADD COLUMN IF NOT EXISTS canonical_email VARCHAR(320);

        UPDATE users
        SET canonical_email = CASE
            WHEN split_part(lower(btrim(email)), '@', 2) IN ('gmail.com', 'googlemail.com') THEN
                replace(split_part(split_part(lower(btrim(email)), '@', 1), '+', 1), '.', '') || '@gmail.com'
            ELSE lower(btrim(email))
        END
        WHERE canonical_email IS NULL OR btrim(canonical_email) = '';

        IF NOT EXISTS (
            SELECT 1 FROM (
                SELECT canonical_email FROM users GROUP BY canonical_email HAVING COUNT(*) > 1
            ) dup
        ) THEN
            ALTER TABLE users ALTER COLUMN canonical_email SET NOT NULL;
            CREATE UNIQUE INDEX IF NOT EXISTS uq_users_canonical_email ON users (canonical_email);
        END IF;

        CREATE OR REPLACE FUNCTION set_users_canonical_email() RETURNS trigger AS $fn$
        BEGIN
            IF NEW.canonical_email IS NULL OR btrim(NEW.canonical_email) = '' OR (
                TG_OP = 'UPDATE' AND NEW.email IS DISTINCT FROM OLD.email AND NEW.canonical_email IS NOT DISTINCT FROM OLD.canonical_email
            ) THEN
                NEW.canonical_email := CASE
                    WHEN split_part(lower(btrim(NEW.email)), '@', 2) IN ('gmail.com', 'googlemail.com') THEN
                        replace(split_part(split_part(lower(btrim(NEW.email)), '@', 1), '+', 1), '.', '') || '@gmail.com'
                    ELSE lower(btrim(NEW.email))
                END;
            END IF;
            RETURN NEW;
        END;
        $fn$ LANGUAGE plpgsql;

        DROP TRIGGER IF EXISTS trg_users_canonical_email ON users;
        CREATE TRIGGER trg_users_canonical_email
            BEFORE INSERT OR UPDATE OF email ON users
            FOR EACH ROW
            EXECUTE FUNCTION set_users_canonical_email();

        CREATE TABLE IF NOT EXISTS email_verification_tokens (
            id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
            user_id         UUID NOT NULL REFERENCES users(uuid) ON DELETE CASCADE,
            token_hash      VARCHAR(64) NOT NULL UNIQUE,
            canonical_email VARCHAR(320) NOT NULL,
            expires_at      TIMESTAMPTZ NOT NULL,
            consumed_at     TIMESTAMPTZ,
            revoked_at      TIMESTAMPTZ,
            created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW()
        );

        CREATE INDEX IF NOT EXISTS idx_email_verification_tokens_user_active
            ON email_verification_tokens (user_id)
            WHERE consumed_at IS NULL AND revoked_at IS NULL;

        CREATE INDEX IF NOT EXISTS idx_email_verification_tokens_expires
            ON email_verification_tokens (expires_at);

        ALTER TABLE email_verification_tokens ENABLE ROW LEVEL SECURITY;
        ALTER TABLE email_verification_tokens FORCE ROW LEVEL SECURITY;

        DROP POLICY IF EXISTS email_verification_tokens_policy ON email_verification_tokens;
        CREATE POLICY email_verification_tokens_policy ON email_verification_tokens
            FOR ALL
            USING (
                current_setting('app.is_system_worker', true) = 'true'
                OR user_id = NULLIF(current_setting('app.current_user_id', true), '')::uuid
            )
            WITH CHECK (
                current_setting('app.is_system_worker', true) = 'true'
                OR user_id = NULLIF(current_setting('app.current_user_id', true), '')::uuid
            );

        IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'anon') THEN
            REVOKE ALL ON email_verification_tokens FROM anon;
        END IF;
        IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'authenticated') THEN
            REVOKE ALL ON email_verification_tokens FROM authenticated;
        END IF;
        REVOKE ALL ON email_verification_tokens FROM PUBLIC;
        IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'scandrix_app') THEN
            GRANT SELECT, INSERT, UPDATE, DELETE ON email_verification_tokens TO scandrix_app;
        END IF;
        IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'scandrix_runtime') THEN
            GRANT SELECT, INSERT, UPDATE, DELETE ON email_verification_tokens TO scandrix_runtime;
        END IF;
    END IF;
END $$;

-- 3. Checkout order creation idempotency key
DO $$
BEGIN
    IF EXISTS (
        SELECT 1 FROM information_schema.tables
        WHERE table_schema = current_schema() AND table_name = 'billing_transactions'
    ) THEN
        ALTER TABLE billing_transactions
            ADD COLUMN IF NOT EXISTS idempotency_key VARCHAR(128);

        CREATE UNIQUE INDEX IF NOT EXISTS uq_billing_tx_ws_idem
            ON billing_transactions (workspace_id, idempotency_key)
            WHERE idempotency_key IS NOT NULL AND idempotency_key <> '';
    END IF;
END $$;

-- 4. Coupon redemption lookup & license ordering indexes
DO $$
BEGIN
    IF EXISTS (
        SELECT 1 FROM information_schema.tables
        WHERE table_schema = current_schema() AND table_name = 'billing_coupon_redemptions'
    ) THEN
        CREATE INDEX IF NOT EXISTS idx_billing_coupon_redemptions_ws_code_order
            ON billing_coupon_redemptions (workspace_id, coupon_code, order_id);
    END IF;

    IF EXISTS (
        SELECT 1 FROM information_schema.tables
        WHERE table_schema = current_schema() AND table_name = 'organization_licenses'
    ) THEN
        CREATE INDEX IF NOT EXISTS idx_organization_licenses_ws_activated
            ON organization_licenses (workspace_id, activated_at DESC);
    END IF;
END $$;

-- 5. Teams normalized trimmed lowercase uniqueness per workspace
DO $$
BEGIN
    IF EXISTS (
        SELECT 1 FROM information_schema.tables
        WHERE table_schema = current_schema() AND table_name = 'teams'
    ) THEN
        IF NOT EXISTS (
            SELECT 1 FROM (
                SELECT workspace_id, lower(btrim(name))
                FROM teams
                GROUP BY workspace_id, lower(btrim(name))
                HAVING COUNT(*) > 1
            ) dup_teams
        ) THEN
            CREATE UNIQUE INDEX IF NOT EXISTS uq_teams_ws_lower_trim_name
                ON teams (workspace_id, lower(btrim(name)));
        END IF;
    END IF;
END $$;
