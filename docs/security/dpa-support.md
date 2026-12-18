---
title: "DPA & GDPR Compliance"
description: "Enterprise Data Processing Addendum support, zero data retention controls, EU residency routing, and India DPDP Act safeguards."
---

# Data Processing Addendum (DPA) & GDPR Compliance

ScanDrix supports enterprise Data Processing Addendums (DPA), Standard Contractual Clauses (SCCs), and regional data isolation controls.

## Executed Compliance & Privacy Controls
- **Zero Model Training:** Customer repositories, diffs, and prompts are excluded from AI foundation model training.
- **Configurable Zero Data Retention (ZDR):** Disabled by default (`zero_retention_enabled = false`). When enabled on a workspace via **Data Sovereignty & ZDR** (`zeroDiffRetention` / `zero_retention_enabled`), diff artifact uploads are skipped during PR reviews (`internal/review/orchestrator_dedup.go`), worker memory is cleared on completion, and the hourly `RetentionPurgeCron` (`internal/enterprise/retention/purger.go`) removes `review_artifacts` and scrubs `pull_request_reviews.summary` to `'[PURGED_ZERO_RETENTION]'`.
- **EU Data Residency Lock (`strictGdpr`) vs. Control-Plane Hosting Scope:** Enabling `strictGdpr` enforces fail-closed **AI inference routing** within EU regions (`eu-*` Bedrock / `europe-*` Vertex / EU private endpoints) via `internal/llm/sovereignty.go`. In the standard multi-tenant hosted SaaS deployment, the primary PostgreSQL metadata database (Neon), object storage bucket (S3/B2/R2), and compute cluster run in the deployment's primary configured cloud region (`AWS_REGION`, default `us-east-1` / `ap-south-1`); customers requiring strict regional metadata residency or zero cross-region persistence outside inference must request a single-tenant **Dedicated** or **Self-hosted VPC** deployment.
- **Tenant Data Isolation & Enforced Workspace MFA:** `FORCE ROW LEVEL SECURITY` enforced across all multi-tenant PostgreSQL tables under the non-superuser `scandrix_runtime` role, paired with optional Enterprise CMEK (`aws_kms`, `gcp_kms`, `azure_kv`, `vault_transit`), workspace-wide mandatory TOTP MFA (`enforce_mfa` via `/api/v1/organization/security-policy`), and scoped SHA-256 CLI API keys (`/api/v1/api-keys`).
- **Workspace Deletion & Automated 30-Day Hard Erasure:** Deleting a workspace via API/UI (`DELETE /api/v1/org`) immediately suspends it (`SUSPENDED`) and unbinds workspace members; `RetentionPurgeCron` (`internal/enterprise/retention/purger.go`) automatically purges remaining storage artifacts and hard-deletes suspended workspaces after **30 days**. Individual account erasure (`DELETE /api/v1/user`) runs immediately using deterministic HMAC pseudonymization (`GDPR_PSEUDONYM_SECRET`).
- **India DPDP Act (2023) Safeguards:** Provides itemized consent preferences (`GET/PUT /api/v1/user/privacy-consent`), one-click consent withdrawal (`POST /api/v1/user/privacy-consent/withdraw`), Section 14 nominee designation, tracked Grievance Officer redressal (`POST/GET /api/v1/user/grievances`), and `ap-south-1` (Mumbai) AWS Bedrock residency option.

## Requesting a DPA & Grievance Contacts
To execute our standard DPA or request SCC documentation:
- Contact `privacy@scandrix.dev` with your organization name, billing email, and workspace slug.
- India DPDP Grievance Officer & GDPR Data Protection contact: `privacy@scandrix.dev` (configurable via `PRIVACY_GRIEVANCE_OFFICER_EMAIL`, 7-day acknowledgment SLA target / 30-day statutory resolution window).
- Enterprise plans include custom DPA execution and advance [Subprocessor Registry](./SUBPROCESSORS.md) change notifications.
