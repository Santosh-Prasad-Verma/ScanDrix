-- ═══════════════════════════════════════════════════════════════
-- ScanDrix AI - User Avatars & Referral Invitations
-- ═══════════════════════════════════════════════════════════════

CREATE TABLE IF NOT EXISTS user_avatars (
    user_id     UUID PRIMARY KEY REFERENCES users("uuid") ON DELETE CASCADE,
    content_type VARCHAR(32) NOT NULL,
    image_data  BYTEA NOT NULL,
    sha256_hash VARCHAR(64) NOT NULL DEFAULT '',
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS user_referrals (
    id               UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    referrer_user_id UUID NOT NULL REFERENCES users("uuid") ON DELETE CASCADE,
    workspace_id     UUID REFERENCES workspaces(id) ON DELETE SET NULL,
    referral_code    VARCHAR(32) NOT NULL,
    invitee_email    VARCHAR(255) NOT NULL,
    status           VARCHAR(32) NOT NULL DEFAULT 'sent',
    created_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT uq_user_referrals_sender_email UNIQUE (referrer_user_id, invitee_email)
);

CREATE INDEX IF NOT EXISTS idx_user_referrals_code
    ON user_referrals (referral_code);

CREATE INDEX IF NOT EXISTS idx_user_referrals_sender
    ON user_referrals (referrer_user_id, created_at DESC);
