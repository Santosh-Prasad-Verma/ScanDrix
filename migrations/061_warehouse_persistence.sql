-- migrations/061_warehouse_persistence.sql
-- Persistent, RLS-isolated, encrypted BI Warehouse configurations and ELT run audit log.

BEGIN;

CREATE TABLE IF NOT EXISTS warehouse_configs (
    workspace_id UUID PRIMARY KEY REFERENCES workspaces(id) ON DELETE CASCADE,
    warehouse_type VARCHAR(32) NOT NULL DEFAULT 'snowflake',
    enabled BOOLEAN NOT NULL DEFAULT FALSE,
    auto_sync BOOLEAN NOT NULL DEFAULT FALSE,
    sync_interval_minutes INT NOT NULL DEFAULT 60,
    snowflake_account TEXT NOT NULL DEFAULT '',
    snowflake_warehouse TEXT NOT NULL DEFAULT 'COMPUTE_WH',
    snowflake_database TEXT NOT NULL DEFAULT 'SCANDRIX_ANALYTICS',
    snowflake_schema TEXT NOT NULL DEFAULT 'PUBLIC',
    snowflake_username TEXT NOT NULL DEFAULT '',
    encrypted_snowflake_password TEXT NOT NULL DEFAULT '',
    snowflake_role TEXT NOT NULL DEFAULT '',
    bigquery_project_id TEXT NOT NULL DEFAULT '',
    bigquery_dataset_id TEXT NOT NULL DEFAULT '',
    encrypted_bigquery_sa_json TEXT NOT NULL DEFAULT '',
    bigquery_location TEXT NOT NULL DEFAULT 'US',
    last_sync_at TIMESTAMPTZ,
    last_watermark TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE IF NOT EXISTS warehouse_ingestion_runs (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id UUID NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    warehouse_type VARCHAR(32) NOT NULL,
    status VARCHAR(32) NOT NULL,
    pr_count INT NOT NULL DEFAULT 0,
    findings_count INT NOT NULL DEFAULT 0,
    metrics_count INT NOT NULL DEFAULT 0,
    usage_count INT NOT NULL DEFAULT 0,
    total_records INT NOT NULL DEFAULT 0,
    payload_bytes BIGINT NOT NULL DEFAULT 0,
    error_message TEXT NOT NULL DEFAULT '',
    dry_run BOOLEAN NOT NULL DEFAULT FALSE,
    started_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    completed_at TIMESTAMPTZ
);

CREATE INDEX IF NOT EXISTS idx_warehouse_runs_ws_started
    ON warehouse_ingestion_runs (workspace_id, started_at DESC);

ALTER TABLE warehouse_configs ENABLE ROW LEVEL SECURITY;
ALTER TABLE warehouse_configs FORCE ROW LEVEL SECURITY;

ALTER TABLE warehouse_ingestion_runs ENABLE ROW LEVEL SECURITY;
ALTER TABLE warehouse_ingestion_runs FORCE ROW LEVEL SECURITY;

DROP POLICY IF EXISTS tenant_isolation_warehouse_configs ON warehouse_configs;
CREATE POLICY tenant_isolation_warehouse_configs ON warehouse_configs
    FOR ALL
    USING (
        current_setting('app.is_system_worker', true) = 'true'
        OR workspace_id = NULLIF(current_setting('app.current_tenant_id', true), '')::uuid
    );

DROP POLICY IF EXISTS tenant_isolation_warehouse_runs ON warehouse_ingestion_runs;
CREATE POLICY tenant_isolation_warehouse_runs ON warehouse_ingestion_runs
    FOR ALL
    USING (
        current_setting('app.is_system_worker', true) = 'true'
        OR workspace_id = NULLIF(current_setting('app.current_tenant_id', true), '')::uuid
    );

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'anon') THEN
        REVOKE ALL ON public.warehouse_configs, public.warehouse_ingestion_runs FROM anon;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'authenticated') THEN
        REVOKE ALL ON public.warehouse_configs, public.warehouse_ingestion_runs FROM authenticated;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'scandrix_app') THEN
        GRANT SELECT, INSERT, UPDATE, DELETE ON warehouse_configs TO scandrix_app;
        GRANT SELECT, INSERT, UPDATE, DELETE ON warehouse_ingestion_runs TO scandrix_app;
    END IF;
END $$;

COMMIT;
