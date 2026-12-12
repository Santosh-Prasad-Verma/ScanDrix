---
title: "DPA & GDPR Compliance"
description: "Enterprise Data Processing Addendum support, zero data retention controls, EU residency routing, and India DPDP Act safeguards."
---

# Data Processing Addendum (DPA) & GDPR Compliance

ScanDrix supports enterprise Data Processing Addendums (DPA), Standard Contractual Clauses (SCCs), and regional data isolation controls.

## Executed Compliance & Privacy Controls
- **Zero Model Training:** Customer repositories, diffs, and prompts are excluded from AI foundation model training.
- **Configurable Zero Data Retention (ZDR):** When `zeroDiffRetention` / `zero_retention_enabled` is enabled on a workspace, diff artifact uploads are skipped during PR reviews (`internal/review/orchestrator_dedup.go`), worker memory is cleared on completion, and the hourly `RetentionPurgeCron` (`internal/enterprise/retention/purger.go`) removes `review_artifacts` and scrubs `pull_request_reviews.summary` to `'[PURGED_ZERO_RETENTION]'`.
- **EU Data Residency Lock (`strictGdpr`):** Enforces fail-closed AI routing within EU regions (`eu-*` Bedrock / `europe-*` Vertex / EU private endpoints) via `internal/llm/sovereignty.go`.
- **Tenant Data Isolation:** `FORCE ROW LEVEL SECURITY` enforced across **106 multi-tenant PostgreSQL tables** under the non-superuser `scandrix_runtime` role, paired with optional Enterprise CMEK (`aws_kms`, `gcp_kms`, `azure_kv`, `vault_transit`).
- **Workspace Deletion & Automated 30-Day Hard Erasure:** Deleting a workspace via API/UI (`DELETE /api/v1/org`) immediately suspends it (`SUSPENDED`) and unbinds workspace members; `RetentionPurgeCron` (`internal/enterprise/retention/purger.go`) automatically purges remaining storage artifacts and hard-deletes suspended workspaces after **30 days**. Individual account erasure (`DELETE /api/v1/user`) runs immediately using deterministic HMAC pseudonymization (`GDPR_PSEUDONYM_SECRET`).
- **India DPDP Act (2023) Safeguards:** Provides itemized consent preferences (`GET/PUT /api/v1/user/privacy-consent`), one-click consent withdrawal (`POST /api/v1/user/privacy-consent/withdraw`), Section 14 nominee designation, tracked Grievance Officer redressal (`POST/GET /api/v1/user/grievances`), and `ap-south-1` (Mumbai) AWS Bedrock residency option.

## Requesting a DPA & Grievance Contacts
To execute our standard DPA or request SCC documentation:
- Contact `privacy@scandrix.dev` with your organization name, billing email, and workspace slug.
- India DPDP Grievance Officer & GDPR Data Protection contact: `privacy@scandrix.dev` (configurable via `PRIVACY_GRIEVANCE_OFFICER_EMAIL`, 7-day acknowledgment SLA target / 30-day statutory resolution window).
- Enterprise plans include custom DPA execution and advance [Subprocessor Registry](./SUBPROCESSORS.md) change notifications.
