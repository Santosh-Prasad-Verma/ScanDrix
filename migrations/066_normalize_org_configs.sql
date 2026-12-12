-- migrations/066_normalize_org_configs.sql
-- Normalizes cockpit metrics visibility and analytics filter preferences out of
-- organization_parameters JSON blobs into a typed per-workspace table with
-- FORCE ROW LEVEL SECURITY and least-privilege scandrix_app grants.

BEGIN;

CREATE TABLE IF NOT EXISTS public.organization_configs (
    id                      UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id            UUID NOT NULL REFERENCES public.workspaces(id) ON DELETE CASCADE,
    show_metrics            BOOLEAN NOT NULL DEFAULT true,
    overall_dora_metrics    BOOLEAN NOT NULL DEFAULT true,
    deployment_frequency    BOOLEAN NOT NULL DEFAULT true,
    lead_time_for_changes   BOOLEAN NOT NULL DEFAULT true,
    change_failure_rate     BOOLEAN NOT NULL DEFAULT true,
    time_to_restore         BOOLEAN NOT NULL DEFAULT true,
    pr_velocity             BOOLEAN NOT NULL DEFAULT true,
    pr_size_metrics         BOOLEAN NOT NULL DEFAULT true,
    drixy_impact_metrics    BOOLEAN NOT NULL DEFAULT true,
    bot_patterns            TEXT[] NOT NULL DEFAULT ARRAY[]::text[],
    excluded_authors        TEXT[] NOT NULL DEFAULT ARRAY[]::text[],
    target_cycle_time_hours INTEGER CHECK (target_cycle_time_hours IS NULL OR target_cycle_time_hours >= 0),
    created_at              TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at              TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT uq_organization_configs_workspace UNIQUE (workspace_id)
);

CREATE INDEX IF NOT EXISTS idx_organization_configs_workspace
    ON public.organization_configs (workspace_id);

-- Backfill legacy JSONB cockpit_metrics_visibility rows from organization_parameters.
DO $$
DECLARE
    rec RECORD;
    bots TEXT[];
    excluded TEXT[];
    cycle_hours INTEGER;
BEGIN
    IF EXISTS (
        SELECT 1 FROM information_schema.tables
        WHERE table_schema = 'public' AND table_name = 'organization_parameters'
    ) THEN
        FOR rec IN
            SELECT workspace_id, config_value, created_at, updated_at
            FROM public.organization_parameters
            WHERE config_key = 'cockpit_metrics_visibility'
              AND is_active = true
              AND jsonb_typeof(config_value) = 'object'
        LOOP
            bots := ARRAY(
                SELECT jsonb_array_elements_text(rec.config_value->'botPatterns')
                WHERE jsonb_typeof(rec.config_value->'botPatterns') = 'array'
            );
            excluded := ARRAY(
                SELECT jsonb_array_elements_text(rec.config_value->'excludedAuthors')
                WHERE jsonb_typeof(rec.config_value->'excludedAuthors') = 'array'
            );
            cycle_hours := NULL;
            IF (rec.config_value ? 'targetCycleTimeHours')
               AND COALESCE(rec.config_value->>'targetCycleTimeHours', '') ~ '^[0-9]+$' THEN
                BEGIN
                    cycle_hours := (rec.config_value->>'targetCycleTimeHours')::integer;
                EXCEPTION WHEN OTHERS THEN
                    cycle_hours := NULL;
                END;
            END IF;

            INSERT INTO public.organization_configs (
                workspace_id,
                show_metrics,
                overall_dora_metrics,
                deployment_frequency,
                lead_time_for_changes,
                change_failure_rate,
                time_to_restore,
                pr_velocity,
                pr_size_metrics,
                drixy_impact_metrics,
                bot_patterns,
                excluded_authors,
                target_cycle_time_hours,
                created_at,
                updated_at
            )
            VALUES (
                rec.workspace_id,
                COALESCE((rec.config_value->>'showMetrics')::boolean, true),
                COALESCE((rec.config_value->>'overallDoraMetrics')::boolean, true),
                COALESCE((rec.config_value->>'deploymentFrequency')::boolean, true),
                COALESCE((rec.config_value->>'leadTimeForChanges')::boolean, true),
                COALESCE((rec.config_value->>'changeFailureRate')::boolean, true),
                COALESCE((rec.config_value->>'timeToRestore')::boolean, true),
                COALESCE((rec.config_value->>'prVelocity')::boolean, true),
                COALESCE((rec.config_value->>'prSizeMetrics')::boolean, true),
                COALESCE((rec.config_value->>'drixyImpactMetrics')::boolean, true),
                COALESCE(bots, ARRAY[]::text[]),
                COALESCE(excluded, ARRAY[]::text[]),
                cycle_hours,
                COALESCE(rec.created_at, now()),
                COALESCE(rec.updated_at, now())
            )
            ON CONFLICT (workspace_id) DO NOTHING;
        END LOOP;
    END IF;
END $$;

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'anon') THEN
        REVOKE ALL ON public.organization_configs FROM anon;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'authenticated') THEN
        REVOKE ALL ON public.organization_configs FROM authenticated;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'scandrix_app') THEN
        GRANT SELECT, INSERT, UPDATE, DELETE ON public.organization_configs TO scandrix_app;
    END IF;
END $$;

ALTER TABLE public.organization_configs ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.organization_configs FORCE ROW LEVEL SECURITY;

DROP POLICY IF EXISTS organization_configs_tenant_isolation ON public.organization_configs;
CREATE POLICY organization_configs_tenant_isolation ON public.organization_configs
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
