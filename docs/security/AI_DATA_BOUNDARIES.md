# AI Data Boundaries & Isolation Architecture

This document describes exactly how ScanDrix isolates tenant data and constrains what leaves your environment during automated reviews and Enterprise CMEK/ZDR operation.

## 1. Pre-LLM Redaction & Prompt Injection Controls
Before any diff or file context is sent to an inference backend:
1. **`RedactSecrets(diff)` (`internal/llm/gateway.go`):** Scans outgoing diff lines and masks recognized API tokens, private keys, and high-risk secrets prior to prompt construction.
2. **`PromptGuard` Nonce Fencing:** Wraps untrusted repository metadata (`<title>`, `<repository>`) and `<diff_content>` in dynamically generated cryptographic XML nonce tags (`<untrusted_diff_<nonce>>`) to isolate untrusted code from system directives.
3. **Structured Error Sanitization:** Error trackers (`Sentry`), structured logs (`Axiom`), and UI payloads strip sensitive tokens and secrets before serialization.

## 2. Supported Inference & BYOK Routing Boundaries
ScanDrix supports **12 BYOK provider modes** (`internal/llm/byok/config.go`) across **6 independent task routes** (`codeReview`, `drixyRulesReview`, `ruleGeneration`, `businessValidation`, `prSummary`, `conversation`):
- **Cloud Providers:** `openai`, `anthropic`, `google_gemini`, `google_vertex`, `amazon_bedrock`, `azure`, `open_router`, `novita`, `moonshot`, `zai`
- **Custom / Local Endpoints:** `openai_compatible` (Ollama, vLLM, LM Studio, Mistral, Groq, Cohere, internal gateways) and `anthropic_compatible`

### Workspace Sovereignty Enforcement (`internal/llm/sovereignty.go`)
Workspaces can enforce machine-checked policies under `data_sovereignty_config`:
- **Regional Pinning (`region`):** Pins AWS Bedrock regions and Google Vertex AI locations (fail-closed on mismatch; fallback slots across mismatched jurisdictions are automatically dropped).
- **Strict EU GDPR Lock (`strictGdpr: true`):** Rejects any model slot, fallback, Bedrock region, Vertex location, or custom endpoint that does not enforce an EU jurisdiction.
- **Private VPC Only (`privateVpcOnly: true`):** Blocks public SaaS AI endpoints unless routed through AWS Bedrock VPC endpoints, Vertex AI, or private/VPC endpoints.
- **Air-Gap Mode (`AIR_GAPPED=true`):** Runtime security gate (`internal/platform/security/airgap.go`) blocking outbound public LLM and telemetry egress in air-gapped self-hosted installations.

## 3. Storage, Key Encryption & Multi-Tenant Boundaries
- **Key Encryption:** Platform credentials encrypt via AES-256-GCM using key precedence `SCANDRIX_ENCRYPTION_KEY`, `SCANDRIX_MASTER_ENCRYPTION_KEY`, `DATABASE_ENCRYPTION_KEY`, `INTEGRATION_ENCRYPTION_KEY`, and `KMS_MASTER_KEY` (`internal/llm/byok/encryption.go`).
- **Customer-Managed Encryption Keys (CMEK):** Enterprise workspaces can bind external KMS providers (`aws_kms`, `gcp_kms`, `azure_kv`, `vault_transit`) in `workspace_kms_bindings`.
- **Database Isolation:** PostgreSQL 16 enforces `FORCE ROW LEVEL SECURITY` across **105 tenant-scoped tables** running under the non-superuser `scandrix_runtime` database role (`0` known bypasses verified in `internal/database/rls_bypass_test.go`).

## 4. Zero Data Retention (ZDR)
When enabled via `zeroDiffRetention` or `zero_retention_enabled`:
1. Raw diffs are cleared in worker memory immediately after review completion (`internal/review/orchestrator.go`).
2. Review artifact uploads to object storage are skipped (`internal/review/orchestrator_dedup.go`).
3. The hourly `RetentionPurgeCron` (`internal/enterprise/retention/purger.go`) deletes `review_artifacts` rows and scrubs `pull_request_reviews.summary` to `'[PURGED_ZERO_RETENTION]'`.
