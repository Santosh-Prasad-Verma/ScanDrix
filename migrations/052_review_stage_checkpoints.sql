-- migrations/052_review_stage_checkpoints.sql
-- Enables crash-durable, zero-token recovery for review pipeline stages in PostgreSQL

CREATE TABLE IF NOT EXISTS review_stage_checkpoints (
    tenant_id UUID NOT NULL,
    review_id UUID NOT NULL,
    commit_sha TEXT NOT NULL,
    stage_index SMALLINT NOT NULL,
    stage_name VARCHAR(64) NOT NULL,
    output_json JSONB NOT NULL,
    prompt_tokens INT NOT NULL DEFAULT 0,
    completion_tokens INT NOT NULL DEFAULT 0,
    duration_ms INT NOT NULL DEFAULT 0,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (tenant_id, review_id, commit_sha, stage_index)
);

CREATE INDEX IF NOT EXISTS idx_review_checkpoints_lookup 
    ON review_stage_checkpoints (review_id, commit_sha);

CREATE INDEX IF NOT EXISTS idx_review_checkpoints_tenant 
    ON review_stage_checkpoints (tenant_id, created_at DESC);

-- Master Rule 5.2 & Production Reality Hardening: Enforce Row-Level Security
ALTER TABLE review_stage_checkpoints ENABLE ROW LEVEL SECURITY;
ALTER TABLE review_stage_checkpoints FORCE ROW LEVEL SECURITY;

DROP POLICY IF EXISTS tenant_isolation_policy ON review_stage_checkpoints;
CREATE POLICY tenant_isolation_policy ON review_stage_checkpoints
    FOR ALL
    USING (
        tenant_id = NULLIF(current_setting('app.current_tenant_id', true), '')::uuid
        OR current_setting('app.is_system_worker', true) = 'true'
    )
    WITH CHECK (
        tenant_id = NULLIF(current_setting('app.current_tenant_id', true), '')::uuid
        OR current_setting('app.is_system_worker', true) = 'true'
    );

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'authenticated') THEN
        GRANT SELECT, INSERT, UPDATE, DELETE ON review_stage_checkpoints TO authenticated;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'service_role') THEN
        GRANT ALL ON review_stage_checkpoints TO service_role;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'scandrix_app') THEN
        GRANT ALL ON review_stage_checkpoints TO scandrix_app;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'scandrix_runtime') THEN
        GRANT ALL ON review_stage_checkpoints TO scandrix_runtime;
    END IF;
END $$;

