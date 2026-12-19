---
title: "Privacy Policy"
description: "ScanDrix privacy policy explaining multi-tenant data isolation, retention rules, GDPR, CCPA, and India DPDP Act rights."
---

# Privacy Policy — ScanDrix

_Effective Date: December 8, 2026 (Notice Version `2026-12`)_

ScanDrix is built with privacy-first multi-tenant isolation. This policy explains exactly what data ScanDrix stores, how it flows during code review execution, how GDPR/CCPA/India DPDP Act rights work, and how data is purged.

## 1. What Data ScanDrix Stores & Where It Lives

| Store | Purpose & Data Held |
| :--- | :--- |
| **PostgreSQL 16 + `pgvector`** | Account profiles, workspace memberships, SSO/SCIM configs, encrypted BYOK & SCM credentials, pull request review metadata, findings, pre-merge gate evaluations, fix commit records, AST symbols/chunks, custom rules, billing/credit ledgers (`org_credit_ledger`), DPDP consent & grievance records (`privacy_grievances`), public form consent proofs (`public_consent_records` using SHA-256 hashed identifiers), and immutable audit logs (`audit_logs`). |
| **Redis 7.2** | Short-lived operational state: token-bucket rate limiters, distributed worker locks, SSE review progress channels, token quotas, and webhook replay guards. |
| **RabbitMQ 3.13** *(or configured queue failover)* | Review job envelopes (`scandrix.reviews.v1`, `scandrix.fast.commands.v1`, `scandrix.billing.v1`, `scandrix.sandbox.invalidate.v1`, DLQ/delayed queues). |
| **Object Storage (S3 / Cloudflare R2 / Backblaze B2 / MinIO / Neon Object Storage)** | zstd-compressed review diff artifacts (`review_artifacts`) when Zero Data Retention is disabled, plus optional profile avatars. |

## 2. How Source Code & Diffs Are Protected

- **Pre-LLM Secret Redaction (`RedactSecrets`):** Before any diff reaches an external LLM provider, `internal/llm/gateway.go` scans and masks matched API keys, private keys, and secrets.
- **Prompt Injection Fencing (`PromptGuard`):** PR titles, repository identifiers, and diffs are wrapped in cryptographic per-request XML nonces so untrusted code cannot override system instructions.
- **No Foundation Model Training:** ScanDrix never sells personal data or customer source code, and never uses customer diffs, review outputs, or chat assistant prompts to train foundation AI models.
- **Tenant Isolation (`FORCE ROW LEVEL SECURITY`):** Every workspace query runs under the non-superuser `scandrix_runtime` PostgreSQL role with tenant-scoped RLS enforced continuously across multi-tenant and operational tables (`internal/database/rls_bypass_test.go`, zero bypasses).
- **Sanitized Observability:** Structured logs and error trackers scrub API keys, credentials, and raw diff content before transmission.

## 3. Zero Data Retention (ZDR), BYOK & Automated Deletion

- **Zero Data Retention (`zeroDiffRetention` / `zero_retention_enabled`):**
  1. During review execution, raw diffs are cleared from worker memory once processing completes (`internal/review/orchestrator.go`).
  2. Object storage diff artifact uploads are skipped (`internal/review/orchestrator_dedup.go`).
  3. An hourly `RetentionPurgeCron` job (`internal/enterprise/retention/purger.go`, scheduled in `cmd/worker/main.go` and `cmd/server/main.go`) deletes `review_artifacts` rows and scrubs `pull_request_reviews.summary` to `'[PURGED_ZERO_RETENTION]'` for ZDR-enabled workspaces or expired `data_retention_days` policies.
- **BYOK & Regional Pinning:** Organizations can configure their own keys across 12 supported provider modes (OpenAI, Anthropic, Google Gemini, Google Vertex AI, Amazon Bedrock, Azure OpenAI, OpenRouter, Novita, Moonshot, Z.ai, OpenAI-Compatible, Anthropic-Compatible) and enforce `StrictGDPR` (EU residency fail-closed) or `PrivateVPCOnly`.
- **Self-Hosted Local Inference:** In Self-Hosted deployments, teams can run local inference engines (`Ollama`, `vLLM`, `LM Studio` via `openai_compatible`) or enable `AIR_GAPPED=true` so code never leaves their private network.
- **Website & Public Form Consent Records (`POST /api/v1/public/consent`):** Explicit Privacy Policy and Terms consent checkboxes on public inquiry, demo scheduling, and signup forms are recorded with timestamps, notice version (`2026-12`), and one-way SHA-256 digests (`email_sha256`, `ip_sha256`, `user_agent_sha256`) in `public_consent_records` and purged automatically upon GDPR Article 17 account erasure.
- **Account Erasure & Automated 30-Day Workspace Hard Deletion:** Individual users can export a JSON copy of personal records (`GET /api/v1/user/export`) or erase and HMAC-pseudonymize their account directly (`DELETE /api/v1/user`, backed by `GDPR_PSEUDONYM_SECRET` fail-closed enforcement in production/staging). Triggering workspace deletion (`DELETE /api/v1/org`) immediately suspends the workspace (`workspaces.status = 'SUSPENDED'`) and detaches workspace member accounts; `RetentionPurgeCron` then automatically purges backing object storage artifacts and hard-deletes workspaces suspended for more than 30 days.

## 4. India Digital Personal Data Protection Act, 2023 (DPDP Act), GDPR & CCPA

ScanDrix supports Data Principal and Data Subject rights under GDPR, CCPA/CPRA, and India's Digital Personal Data Protection Act, 2023 (Notice Version `2026-12`):

- **Itemized Notice & Granular Consent (`GET/PUT /api/v1/user/privacy-consent`):** Essential contract delivery is separated from optional analytics (`analytics_consent`, defaults `false`) and marketing communications (`marketing_opt_in`, defaults `false`) with explicit consent timestamps and notice versions. Product analytics only initialize after explicit consent and honor browser Do Not Track (`DNT`).
- **One-Click Consent Withdrawal (`POST /api/v1/user/privacy-consent/withdraw`):** Users can review, update, or withdraw optional consents at any time in Account Profile settings or cookie preferences with the same ease as granting consent, without degrading core repository review functionality.
- **Right to Access, Correction, Erasure & Nomination (`Section 14`):** Data Principals can export records (`GET /api/v1/user/export`), update account details, erase personal data (`DELETE /api/v1/user`), and designate or update an authorized **DPDP Nominee** (`dpdpNomineeName`, `dpdpNomineeEmail`) in Account Profile Privacy settings.
- **Grievance Redressal (`POST/GET /api/v1/user/grievances`, `Section 13`):** Users can submit and monitor privacy grievances in Account Profile settings or contact our **Grievance & Data Protection Officer** at `privacy@scandrix.dev`, with a 7-day acknowledgment SLA target, 30-day resolution window, and escalation rights to a supervisory authority or the **Data Protection Board of India**.
- **Consent Manager Interoperability:** ScanDrix maintains verifiable consent ledgers ready to interoperate with registered Consent Managers as technical specifications are notified under DPDP Rules.

## 5. Subprocessors

See [SUBPROCESSORS.md](./SUBPROCESSORS.md) and the live web directory at `https://www.scandrix.dev/subprocessors` for the complete list of authorized Cloud subprocessors.

## 6. Privacy Inquiries, Grievance Officer & Data Protection Officer

Contact `privacy@scandrix.dev` (or file a request in-product under **Account Profile -> Privacy & Grievance Redressal**) for Data Processing Addendums (`https://www.scandrix.dev/legal/dpa`), subprocessor notifications, GDPR/CCPA rights, or India DPDP Act grievance escalation.
