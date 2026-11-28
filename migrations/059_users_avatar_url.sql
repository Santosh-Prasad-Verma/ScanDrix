-- ═══════════════════════════════════════════════════════════════
-- ScanDrix AI - Add users.avatar_url column for custom avatars
-- ═══════════════════════════════════════════════════════════════

ALTER TABLE users
    ADD COLUMN IF NOT EXISTS avatar_url TEXT;
