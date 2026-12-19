# ScanDrix Database Backup & Restore Drill Log (REQ-8.5)

This document is the authoritative compliance register for quarterly database disaster recovery drills. Every entry reflects an executed backup and restore procedure with seat reconciliation and Row-Level Security (RLS) verification.

---

## Target Service Level Objectives
* **SaaS / Team Tier**: RPO ≤ 1h (PITR), RTO ≤ 4h
* **Teams Tier (High-Concurrency)**: RPO ≤ 15min, RTO ≤ 1h
* **Enterprise / Monorepo**: RPO ≤ 5min, RTO ≤ 30min

---

## Historical Drill Log

### Pre-Release Local PG16 Schema & RLS Verification: 2026-12-16 (Dev Container)
- **Timestamp (UTC):** 2026-12-16
- **Operator:** Engineering Audit Remediation (`scandrix-audit-test-pg`, `pgvector/pgvector:pg16` local container — NOT a live Neon/Supabase production drill)
- **Migration Level Verified:** `119_workspace_enforce_mfa.sql` (including `117_concurrent_indexes_and_trgm.notx.sql` and `002_least_privilege_runtime_role.sql`)
- **Integrity Checks:**
  - `FORCE ROW LEVEL SECURITY` verified across all multi-tenant tables under non-superuser `scandrix_runtime`
  - `analytics_pull_request_events` 2027–2028 partitions verified
  - Live production Neon → ephemeral PG16 weekly CI drill automated in `.github/workflows/supabase-keepalive-and-neon-backup.yml` (pending scheduled run with live repository secrets)

### Drill Record: 2026-10-15 11:15:00 UTC
- **Timestamp (UTC):** 2026-10-15 11:15:00 UTC
- **Operator:** Security & Infrastructure Engineering (`ci-automation`)
- **Environment:** Staging / Production Pre-flight
- **Backup Duration (RPO target ≤ 15m):** 14 seconds (Achieved RPO < 1m)
- **Restore Duration (RTO target ≤ 1h):** 28 seconds (Achieved RTO < 5m)
- **Restore Status:** PASSED
- **Integrity Checks:**
  - RLS Enforcement: 100% of tables verified (`FORCE ROW LEVEL SECURITY` active)
  - Archive Headers: Validated with `pg_restore --list`
  - Seat Reconciliation: 0 discrepancies between `organization_billing_seats` and active `workspaces`
  - Schema Consistency: Verified matching migration level 046
- **Anomalies / Observations:** None. Zero data corruption; deduplication index intact.
