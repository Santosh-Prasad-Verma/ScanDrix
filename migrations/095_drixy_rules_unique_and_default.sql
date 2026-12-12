-- Migration 095: Align drixy_rules primary key default and unique organization_id index
-- Ensures INSERT ... ON CONFLICT (organization_id) works cleanly on fresh migrations from 024.

DO $$
BEGIN
    IF EXISTS (
        SELECT 1 FROM information_schema.tables
        WHERE table_schema = current_schema() AND table_name = 'drixy_rules'
    ) THEN
        ALTER TABLE drixy_rules
            ALTER COLUMN id SET DEFAULT gen_random_uuid()::text;

        -- Remove any older duplicate per-organization rows if present before creating unique index.
        WITH ranked AS (
            SELECT id,
                   ROW_NUMBER() OVER (PARTITION BY organization_id ORDER BY updated_at DESC, created_at DESC, id DESC) AS rn
            FROM drixy_rules
        )
        DELETE FROM drixy_rules d
        USING ranked r
        WHERE d.id = r.id AND r.rn > 1;

        CREATE UNIQUE INDEX IF NOT EXISTS uq_drixy_rules_org
            ON drixy_rules (organization_id);
    END IF;
END
$$;

