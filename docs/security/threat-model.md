# ScanDrix Threat Model & Trust Boundaries

This threat model outlines trust boundaries, adversary vectors, and concrete code-level mitigations verified in the ScanDrix codebase.

## 1. Trust Boundaries

| Boundary | Components Crossed | Enforced Controls |
| :--- | :--- | :--- |
| **Public Internet → Webhooks (`:8081`)** | SCM webhooks (GitHub, GitLab, Bitbucket, Azure DevOps, Forgejo) | Per-provider HMAC-SHA256 / token verification + Redis & PostgreSQL `webhook_idempotency_keys` replay defense (`migrations/090`). |
| **Client → API Server (`:8080`)** | Dashboard (`:3000`), MCP Manager (`:3101`) | JWT verification + `revoked_access_tokens` lookup, workspace role RBAC, strict tenant UUID extraction, per-endpoint rate limiting. |
| **API / Worker → PostgreSQL 16** | `scandrix-api`, `scandrix-webhooks`, `scandrix-worker` | Non-superuser `scandrix_runtime` role enforcing `FORCE ROW LEVEL SECURITY` on **105 tables** (`0` known bypasses in `internal/database/rls_bypass_test.go`). |
| **Worker → AI Providers** | Outgoing PR diff & AST review prompts | `RedactSecrets` key scrubbing, `PromptGuard` cryptographic XML nonces, `SovereigntyPolicy` enforcement (`StrictGDPR`, `PrivateVPCOnly`), and `AIR_GAPPED=true` egress block. |
| **Worker → Execution Sandbox** | Dynamic rule verification / scan commands | Pluggable isolated sandboxes (`E2B`, `Vercel Sandbox`, or Podman/Docker) managed via lease TTLs (`sandbox_leases`). |

## 2. Mitigated Attack Vectors

1. **Cross-Tenant Data Access (IDOR / SQL Injection):**
   - Parameterized `pgx` queries throughout Go repositories plus mandatory `app.current_tenant_id` session setting under `FORCE ROW LEVEL SECURITY` on all 105 tenant-scoped tables.
2. **Prompt Injection in Untrusted Diffs & PR Titles:**
   - `internal/llm/gateway.go` (`RedactSecrets` + random per-request `<untrusted_diff_<nonce>>` XML fencing) and `internal/agents/prompt_guard.go` sanitize tag breakouts and filter high-risk override strings before LLM calls.
3. **Authentication Bypass via Unsigned SAML or Rotated OIDC Keys:**
   - `internal/auth/sso/saml_handler.go` rejects any SAML assertion when no IdP certificate is configured or XMLDSig fails (`refusing unsigned authentication`). `internal/auth/sso/oidc_handler.go` requires verified signatures against active JWKS keys with rotation invalidation (`ErrUnsignedToken`).
4. **Diff Retention Leaks:**
   - `ZeroDiffRetention` skips S3/R2/B2 artifact uploads and clears worker memory; `RetentionPurgeCron` runs hourly to remove `review_artifacts` and mask `pull_request_reviews.summary`.
