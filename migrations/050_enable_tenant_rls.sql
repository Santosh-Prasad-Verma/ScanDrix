-- migrations/050_enable_tenant_rls.sql
-- Hardened Row-Level Security & Helper Functions

BEGIN;

-- 1. Create InitPlan-friendly helper functions for tenant and user context.
-- Returns NULL if the session variable is unset or empty, causing equality checks
-- (tenant_id = NULL) to fail closed with zero rows.
CREATE OR REPLACE FUNCTION scandrix_current_tenant_id()
RETURNS uuid
LANGUAGE sql
STABLE
PARALLEL SAFE
AS $$
    SELECT NULLIF(COALESCE(
        current_setting('scandrix.current_tenant', true),
        current_setting('app.current_tenant_id', true),
        current_setting('app.current_workspace_id', true)
    ), '')::uuid;
$$;

CREATE OR REPLACE FUNCTION scandrix_current_user_id()
RETURNS uuid
LANGUAGE sql
STABLE
PARALLEL SAFE
AS $$
    SELECT NULLIF(COALESCE(
        current_setting('scandrix.current_user', true),
        current_setting('app.current_user_id', true)
    ), '')::uuid;
$$;

-- 2. Force Row Level Security on core tenant tables
ALTER TABLE workspaces ENABLE ROW LEVEL SECURITY;
ALTER TABLE workspaces FORCE ROW LEVEL SECURITY;

ALTER TABLE pull_request_reviews ENABLE ROW LEVEL SECURITY;
ALTER TABLE pull_request_reviews FORCE ROW LEVEL SECURITY;

ALTER TABLE code_findings ENABLE ROW LEVEL SECURITY;
ALTER TABLE code_findings FORCE ROW LEVEL SECURITY;

-- 3. Update RLS policies using STABLE helper function to prevent per-row setting evaluation
DROP POLICY IF EXISTS tenant_isolation_workspaces ON workspaces;
CREATE POLICY tenant_isolation_workspaces ON workspaces
    FOR ALL
    USING (
        current_setting('app.is_system_worker', true) = 'true'
        OR id = scandrix_current_tenant_id()
    );

DROP POLICY IF EXISTS tenant_isolation_reviews ON pull_request_reviews;
CREATE POLICY tenant_isolation_reviews ON pull_request_reviews
    FOR ALL
    USING (
        current_setting('app.is_system_worker', true) = 'true'
        OR workspace_id = scandrix_current_tenant_id()
    );

DROP POLICY IF EXISTS tenant_isolation_findings ON code_findings;
CREATE POLICY tenant_isolation_findings ON code_findings
    FOR ALL
    USING (
        current_setting('app.is_system_worker', true) = 'true'
        OR workspace_id = scandrix_current_tenant_id()
    );

-- 4. Composite indexes to ensure partition pruning + RLS checks use Index Scans
CREATE INDEX IF NOT EXISTS idx_workspaces_id_status ON workspaces (id, status);
CREATE INDEX IF NOT EXISTS idx_pr_reviews_workspace_repo ON pull_request_reviews (workspace_id, repository_id, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_code_findings_review_line ON code_findings (review_id, start_line);

COMMIT;
