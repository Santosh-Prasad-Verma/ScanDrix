# ScanDrix Multi-Tenancy Architecture

- **Tenancy Model:** Row-Level Security (RLS) forced across all PostgreSQL tenant tables using `tenant_id` / `workspace_id`.
- **Enforcement:** Every DB connection from runtime user runs `SET LOCAL app.current_tenant_id = '<uuid>'`.
- **Runtime User:** `scandrix_runtime` configured with `NOSUPERUSER` and `NOBYPASSRLS`.
- **Cache Isolation:** Redis keys prefixed with `{workspace_id}:`.
- **Storage Isolation:** S3 objects partitioned under `s3://scandrix-artifacts/{workspace_id}/{pr_id}/`.
- **Verification:** Tested by `test/integration/rls_tenant_isolation_test.go` and `migrations/050_enable_tenant_rls.sql`.
