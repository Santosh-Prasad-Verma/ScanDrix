# ScanDrix Database Schema Inventory

- Total Migrations: 54
- Total Public Tables: 71

### Critical Tables & Multi-Tenancy Architecture
1. `workspaces`: Tenant root entity (`id`, `name`, `status`, `plan_tier`)
2. `users`: Global accounts linked to organizations via `organization_id`
3. `pull_request_reviews`: Main review ledger (`id`, `workspace_id`, `repo_id`, `pr_number`, `status`)
4. `code_findings`: Individual AI findings (`id`, `review_id`, `workspace_id`, `file_path`, `line_start`, `severity`, `rule_id`)
5. `drixy_rules`: Custom rule catalog with vector embeddings (`id`, `workspace_id`, `embedding` vector(1536))
6. `security_memory`: Historical false-positive and fix memories (`embedding` vector(1536), HNSW indexed)
7. `outbox_events`: Transactional outbox pattern (`id`, `aggregate_type`, `payload`, `status`, `retry_count`)
8. `billing_transactions`: Razorpay transaction audit trail (`id`, `workspace_id`, `amount`, `status`)
9. `analytics_pull_request_events`: Partitioned high-throughput DORA metrics stream

### 100k User Scale Projections:
- `users`: ~100,000 rows (~50 MB)
- `workspaces`: ~15,000 rows (~10 MB)
- `pull_request_reviews`: ~5,000,000 rows/year (~3.5 GB)
- `code_findings`: ~25,000,000 rows/year (~18 GB)
- `analytics_pull_request_events`: ~50,000,000 rows/year (~25 GB, partitioned)
