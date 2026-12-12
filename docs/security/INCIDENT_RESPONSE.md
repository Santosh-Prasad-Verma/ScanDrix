# Incident Response Plan — ScanDrix Security Team

_Last Updated: December 6, 2026_

This runbook guides ScanDrix engineering and security responders during suspected security incidents, tenant boundary issues, or key/credential compromises.

## 1. Severity Classification

| Severity | Definition | Initial Triage SLA | Customer Notice Target |
| :--- | :--- | :--- | :--- |
| **SEV-0 (Critical)** | Suspected compromise of customer source code, RLS boundary failure, exposure of master encryption keys (`SCANDRIX_ENCRYPTION_KEY`, `KMS_MASTER_KEY`, `PROVENANCE_SIGNING_KEY`), or sandbox breakout. | ≤ 30 minutes | ≤ 24 hours (under GDPR/contractual rules) |
| **SEV-1 (High)** | Unauthorized access to non-code metadata, leaked SCM webhook secret, or active DoS degrading API/worker availability. | ≤ 1 hour | ≤ 48 hours |
| **SEV-2 (Medium)** | Single-tenant misconfiguration, isolated credential revocation request, or dependency CVE requiring patch rollout. | ≤ 4 hours | Direct customer notice if impacted |
| **SEV-3 (Low)** | Informational finding, hardened defense-in-depth improvement, or noisy rate-limit event. | ≤ 1 business day | Changelog / release notes |

## 2. Immediate Containment Actions

### A. Suspected Session / Token Hijack
Invalidate active sessions and API keys immediately in PostgreSQL (`revoked_access_tokens` + `revoked_tokens`):
```sql
-- Block compromised user JWT jti until expiry and log revocation
INSERT INTO revoked_access_tokens (jti, user_id, expires_at)
VALUES ('<token-jti>', '<user-uuid>', now() + interval '24 hours')
ON CONFLICT (jti) DO NOTHING;
```

### B. Suspected Master Key, BYOK Key, or Signing Key Exposure
1. Rotate `JWT_SECRET`, `SCANDRIX_ENCRYPTION_KEY` / `KMS_MASTER_KEY`, `PROVENANCE_SIGNING_KEY`, or affected `SCANDRIX_WEBHOOK_SECRET` values in the cluster secret manager immediately.
2. For workspaces using Customer-Managed Keys (`aws_kms`, `gcp_kms`, `azure_kv`, `vault_transit`), rotate the key version in the customer KMS and trigger key version rotation in `workspace_kms_bindings`.
3. Restart `scandrix-api`, `scandrix-webhooks`, `scandrix-worker`, and `scandrix-mcp-manager` pods cleanly so zero stale key material remains in memory.
4. Notify affected workspace Owners via email to regenerate connected BYOK API keys and Git provider secrets.

### C. Suspected Tenant Data Spill or Unauthorized Webhook
1. Pause affected review queue consumers in RabbitMQ (`scandrix.reviews.v1`, `scandrix.fast.commands.v1`) and verify `pg_stat_activity` for any non-`scandrix_runtime` connections.
2. Re-run `go test -race ./internal/database -run "TestNoNewRLSBypass|TestRLSTableInventoryIsCurrent"` to confirm zero missing policies across all **99** `RLS_TABLES`.

## 3. Forensic Investigation & Audit Log Queries
Audit trail events persist in **`audit_logs`** (`migrations/005_teams_parameters_audit_and_integrations.sql`):
```sql
SELECT id, workspace_id, actor_id, actor_email, ip_address, action, target_type, target_id, metadata, created_at
  FROM audit_logs
 WHERE workspace_id = '<workspace-uuid>'
   AND created_at >= now() - interval '72 hours'
 ORDER BY created_at DESC;
```
Export formal Evidence Packs directly via `GET /workspaces/{workspaceId}/audit-logs/evidence-pack?format=pdf` for Enterprise audit preservation.

## 4. Communication & Vulnerability Reporting
- **Security Contacts:** `security@scandrix.dev` / `privacy@scandrix.dev`
- **Public Advisory:** [security.txt](./security.txt)
