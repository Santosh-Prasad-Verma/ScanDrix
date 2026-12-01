-- migrations/063_normalized_seat_assignments.sql
-- Normalizes developer Git ID seat assignments out of organization_parameters JSON blobs
-- with strict tenant isolation, FORCE ROW LEVEL SECURITY, and scandrix_app least privilege.

BEGIN;

CREATE TABLE IF NOT EXISTS public.license_seat_assignments (
    id               UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id     UUID NOT NULL REFERENCES public.workspaces(id) ON DELETE CASCADE,
    git_id           VARCHAR(255) NOT NULL,
    git_tool         VARCHAR(32) NOT NULL DEFAULT 'github',
    license_status   VARCHAR(32) NOT NULL DEFAULT 'active',
    auto_retain      BOOLEAN NOT NULL DEFAULT true,
    assigned_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    last_activity_at TIMESTAMPTZ,
    created_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT chk_license_seat_status CHECK (license_status IN ('active', 'inactive')),
    CONSTRAINT uq_license_seat_ws_tool_git UNIQUE (workspace_id, git_tool, git_id)
);

CREATE INDEX IF NOT EXISTS idx_license_seat_assignments_ws
    ON public.license_seat_assignments (workspace_id, license_status, assigned_at DESC);

-- Backfill legacy JSON array entries persisted in organization_parameters.
DO $$
DECLARE
    rec RECORD;
    elem JSONB;
    parsed_id UUID;
BEGIN
    IF EXISTS (
        SELECT 1 FROM information_schema.tables
        WHERE table_schema = 'public' AND table_name = 'organization_parameters'
    ) THEN
        FOR rec IN
            SELECT workspace_id, config_value
            FROM public.organization_parameters
            WHERE config_key = 'license_assigned_git_ids'
              AND jsonb_typeof(config_value) = 'array'
        LOOP
            FOR elem IN SELECT value FROM jsonb_array_elements(rec.config_value)
            LOOP
                CONTINUE WHEN COALESCE(TRIM(elem->>'gitId'), '') = '';
                BEGIN
                    parsed_id := NULLIF(elem->>'id', '')::uuid;
                EXCEPTION WHEN OTHERS THEN
                    parsed_id := gen_random_uuid();
                END;
                INSERT INTO public.license_seat_assignments (
                    id, workspace_id, git_id, git_tool, license_status, auto_retain, assigned_at, last_activity_at
                )
                VALUES (
                    COALESCE(parsed_id, gen_random_uuid()),
                    rec.workspace_id,
                    TRIM(elem->>'gitId'),
                    COALESCE(NULLIF(LOWER(TRIM(elem->>'gitTool')), ''), 'github'),
                    CASE WHEN LOWER(COALESCE(elem->>'licenseStatus', '')) = 'inactive' THEN 'inactive' ELSE 'active' END,
                    COALESCE((elem->>'autoRetain')::boolean, true),
                    COALESCE(NULLIF(elem->>'assignedAt', '')::timestamptz, now()),
                    NULLIF(elem->>'lastActivityAt', '')::timestamptz
                )
                ON CONFLICT (workspace_id, git_tool, git_id) DO NOTHING;
            END LOOP;
        END LOOP;
    END IF;
END $$;

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'anon') THEN
        REVOKE ALL ON public.license_seat_assignments FROM anon;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'authenticated') THEN
        REVOKE ALL ON public.license_seat_assignments FROM authenticated;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'scandrix_app') THEN
        GRANT SELECT, INSERT, UPDATE, DELETE ON public.license_seat_assignments TO scandrix_app;
    END IF;
END $$;

ALTER TABLE public.license_seat_assignments ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.license_seat_assignments FORCE ROW LEVEL SECURITY;

DROP POLICY IF EXISTS license_seat_assignments_tenant_isolation ON public.license_seat_assignments;
CREATE POLICY license_seat_assignments_tenant_isolation ON public.license_seat_assignments
    FOR ALL
    USING (
        current_setting('app.is_system_worker', true) = 'true'
        OR workspace_id = NULLIF(current_setting('app.current_tenant_id', true), '')::uuid
    )
    WITH CHECK (
        current_setting('app.is_system_worker', true) = 'true'
        OR workspace_id = NULLIF(current_setting('app.current_tenant_id', true), '')::uuid
    );

COMMIT;
