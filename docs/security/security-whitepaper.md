---
title: "Security Whitepaper"
description: "Technical overview of ScanDrix security architecture, PostgreSQL Force RLS isolation, envelope encryption, CMEK, and DSSE provenance."
---

# ScanDrix Enterprise Security Whitepaper

_Updated December 29, 2026_

## 1. Architecture Overview
ScanDrix is built with Go services (`cmd/api`, `cmd/worker`, `cmd/mcp-manager`, `cmd/migrate`) and Next.js web apps (`scandrix-dashboard`, `ScanDrix-website`), deployed on **Hostless Cloud** (`hel1`, Helsinki, Finland) and **Cloudflare Workers** in Cloud SaaS or on customer-managed infrastructure for self-hosted Enterprise deployments:
- **Database Isolation:** PostgreSQL 16 + `pgvector` across migrations `001`–`095`, enforcing `FORCE ROW LEVEL SECURITY` on **105 tenant-scoped tables** running as non-superuser `scandrix_runtime` (`0` unguarded bypasses verified in `internal/database/rls_bypass_test.go`).
- **Queue & Ephemeral State:** Redis 7.2 for distributed locks, token-bucket rate limiters, SSE review streams, and webhook replay protection; RabbitMQ 3.13 quorum queues with optional failover adapters.
- **Artifact Storage:** Dual-rail zstd-compressed S3-compatible object storage (AWS S3, Cloudflare R2, Backblaze B2, MinIO, Neon Object Storage), bypassed automatically when ZDR is enabled.

## 2. Cryptographic Key Management & Provenance
- **Envelope Encryption (AES-256-GCM):** BYOK keys, SCM installation secrets, and tokens encrypt at rest via `SCANDRIX_ENCRYPTION_KEY`, `SCANDRIX_MASTER_ENCRYPTION_KEY`, `DATABASE_ENCRYPTION_KEY`, `INTEGRATION_ENCRYPTION_KEY`, or `KMS_MASTER_KEY`.
- **Customer-Managed Keys (CMEK):** Enterprise tenants can bind external KMS providers (`aws_kms`, `gcp_kms`, `azure_kv`, `vault_transit`) in `workspace_kms_bindings`.
- **Cryptographic Provenance (`PROVENANCE_SIGNING_KEY`):** Review attestations and generated fix commits produce in-toto DSSE envelopes signed with Ed25519 keys.

## 3. AI Pipeline & Sandbox Safeguards
- **Pre-LLM Secret Redaction (`RedactSecrets`)** strips secrets before prompts leave ScanDrix.
- **Prompt Injection Defense (`PromptGuard`)** isolates PR metadata and diffs inside random per-request XML nonce fences.
- **Isolated Execution:** Rule checks and scans execute inside ephemeral sandboxes (`E2B`, `Vercel Sandbox`, Podman/Docker, or non-prod local fallback) configured via `internal/sandbox/factory.go`.
- **Air-Gap Support:** `AIR_GAPPED=true` restricts outbound public AI and telemetry connections in self-hosted environments.

## 4. Identity, Webhook Defense & Retention
- **Authentication & Instant Revocation:** Short-lived JWTs paired with `revoked_access_tokens` immediate revocation tracking; Enterprise **SAML 2.0** (strict XMLDSig verification requiring IdP certificates — unsigned assertions are rejected), **OIDC**, and persistent relational **SCIM** groups.
- **Webhook Security:** HMAC-SHA256 / token verification across GitHub, GitLab, Bitbucket, Azure DevOps, and Forgejo plus `webhook_idempotency_keys` replay defense.
- **Zero Data Retention:** `RetentionPurgeCron` runs hourly (`internal/enterprise/retention/purger.go`) to delete `review_artifacts` and scrub `pull_request_reviews.summary` (`[PURGED_ZERO_RETENTION]`).

## 5. Compliance Alignment & Evidence Export
ScanDrix technical controls are designed with **SOC 2 CC6.1**, **ISO 27001 A.8**, and **HIPAA 164.312** control areas in mind, supported by immutable `audit_logs`, an API compliance snapshot without fabricated scores, and **Evidence Pack PDF export** (`/workspaces/{workspaceId}/audit-logs/evidence-pack?format=pdf`). **Independent SOC 2, ISO 27001, and HIPAA audits/certifications have not yet been completed.**

Security inquiries and vulnerability disclosures: `security@scandrix.dev`.
