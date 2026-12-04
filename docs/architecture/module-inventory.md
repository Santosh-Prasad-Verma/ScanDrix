# ScanDrix Backend Module Inventory

This document catalogs every top-level module in `cmd/`, `internal/`, and `pkg/`, distinguishing **production core** services from **opt-in / experimental R&D** modules.

---

## 1. Runnable Binaries (`cmd/`)

| Binary | Entrypoint | Classification | Responsibility |
| :--- | :--- | :--- | :--- |
| `scandrix-api` | [`cmd/api`](../../cmd/api) | **Production Core** | Primary REST API server (auth, JWKS, cockpit analytics, billing, RBAC, PR views). |
| `scandrix-webhooks` | [`cmd/webhooks`](../../cmd/webhooks) | **Production Core** | High-throughput SCM, billing, PM, and bot webhook receiver + transactional outbox writer. |
| `scandrix-worker` | [`cmd/worker`](../../cmd/worker) | **Production Core** | Asynchronous code review worker executing AST/rules/LLM review pipelines and publishing PR comments. |
| `scandrix-mcp-manager` | [`cmd/mcp-manager`](../../cmd/mcp-manager) | **Production Core** | Isolated MCP connector host for enterprise external tool integrations. |
| `scandrix-server` | [`cmd/server`](../../cmd/server) | **Self-Hosted All-in-One** | Unified single-binary runtime embedding API, webhook ingestion, and background relay. |
| `scandrix` (`cli`) | [`cmd/cli`](../../cmd/cli) | **Production CLI** | Developer terminal client for local AI code review, trace inspection, rules validation, and device login. |
| `scandrix-migrate` | [`cmd/migrate`](../../cmd/migrate) | **Ops Tooling** | Forward-only PostgreSQL/Supabase migration runner (`migrations/001` through `084`). |
| `scandrix-envcheck` | [`cmd/envcheck`](../../cmd/envcheck) | **CI / Release Gate** | AST-generated environment contract verifier (`go generate ./cmd/envcheck`). |
| `scandrix-canary` | [`cmd/canary`](../../cmd/canary) | **Reliability Gate** | Synthetic probe validating `/healthz`, `/readyz`, EdDSA `/.well-known/jwks.json`, HMAC webhooks, and dashboard headers. |
| `scandrix-keygen` | [`cmd/scandrix-keygen`](../../cmd/scandrix-keygen) | **Licensing Tooling** | Offline Ed25519 key and signed enterprise license generator. |
| `scandrix-try` | [`cmd/try`](../../cmd/try) | **Dev / Sandbox** | Public unauthenticated trial CLI entrypoint. |
| `scandrix-ast-cli` | [`cmd/ast-cli`](../../cmd/ast-cli) | **Internal CLI** | Standalone AST / call-graph inspection diagnostic tool. |
| `scandrix-analytics-cli` | [`cmd/analytics-cli`](../../cmd/analytics-cli) | **Internal CLI** | Workspace token and analytics aggregation inspection CLI. |
| `devserver` / `e2e-setup` / `loadtest` / `covmerge` | [`cmd/`](../../cmd) | **Dev / CI Utilities** | Local development orchestrator, E2E test seeding, staged load testing, and cross-package coverage merger. |

---

## 2. Production Domain & Platform Modules (`internal/` & `pkg/`)

| Module | Owner Area | Classification | Notes |
| :--- | :--- | :--- | :--- |
| `internal/auth` | Identity & Security | **Production Core** | Ed25519 (`EdDSA`) JWT signing + RFC 7517 JWKS (`jwks.go`), constant-time API key hashes, MFA/TOTP, OAuth, SAML SSO, email/password resets. |
| `internal/api` | HTTP Surface | **Production Core** | Chi router, split domain controllers (`auth_controller`, `auth_password_controller`, `auth_token_controller`, `auth_registration_controller`, `pull_request_controller`, `cockpit_controller`), auth token/verification services (`internal/api/services/auth`), OpenAPI parity suite (`openapi_contract_test.go`). |
| `internal/enterprise` | Licensing & Governance | **Production Core** | Signed Ed25519 + plan-based entitlements (`license`), RBAC policy engine (`rbac`), immutable audit log (`audit`), SCIM 2.0 provisioning (`scim`), data sovereignty classification (`classification`). |
| `internal/review` | Review Orchestration | **Production Core** | Modular PR pipeline (`orchestrator.go`, `orchestrator_context.go`, `orchestrator_llm.go`, `orchestrator_dedup.go`, `orchestrator_publisher.go`), AST callgraphs, deduplication, feedback, verifier. |
| `internal/rules` & `internal/drixy` | Policy Engine | **Production Core** | Custom rule authoring, regex/semantic matchers, community packs, dry-run validation. |
| `internal/analytics` & `internal/cockpit` | Observability & BI | **Production Core** | Null-honest KPI/DORA metrics (`pkg/models/analytics.go`), token spend/quota accounting, warehouse export (Snowflake/BigQuery/ClickHouse). |
| `internal/llm` | Model Gateway | **Production Core** | Multi-provider routing, BYOK encrypted credentials, context-window adaptive compaction, failover chains, token metering. |
| `internal/sandbox` | Execution Isolation | **Production Core** | E2B remote microVM execution, lease manager, syntax verification, Fail-closed `ALLOW_LOCAL_SANDBOX` guard. |
| `internal/webhooks` & `internal/queue` | Ingestion & Async Relay | **Production Core** | HMAC-verified provider webhooks (`github`, `gitlab`, `bitbucket`, `azure-repos`, `forgejo`, `jira`, `linear`, `slack`, `teams`) and transactional Postgres outbox relay to RabbitMQ. |
| `internal/database` & `internal/cache` | Storage & State | **Production Core** | Postgres tenant-scoped RLS transactions, Redis distributed lockouts/replay defense/caching (`internal/cache/redis.go`). |
| `internal/telemetry` | Observability | **Production Core** | OpenTelemetry OTLP traces, Axiom log export, Prometheus `/metrics` & Grafana remote-write, Better Stack heartbeats, Sentry error capture. |
| `internal/config` | Runtime Configuration | **Production Core** | Boot-validated config (`config.go`) and centralized experimental toggles (`feature_flags.go`). |
| `internal/billing` & `internal/organization` | Tenancy & Commerce | **Production Core** | Razorpay subscriptions, credit packs, seat/team management, organization parameters. |
| `internal/platform` & `internal/scm` & `internal/integrations` | SCM & Tool Connectors | **Production Core** | GitHub App, GitLab, Bitbucket, Azure DevOps, Slack, Teams, Jira, Linear, Zoho adapters. |
| `internal/clireview` | CLI Execution Engine | **Production Core** | Server-side CLI session state, trial rate limiting, CLI review history. |
| `internal/mcp` | Model Context Protocol | **Production Core (Opt-in)** | Authenticated Streamable HTTP MCP server (`SCANDRIX_MCP_SERVER_ENABLED`) & manager gateway. |
| `internal/security`, `internal/netguard`, `internal/pathguard`, `internal/provenance` | Hardening | **Production Core** | KMS envelope encryption, SSRF CIDR egress filter, archive/path traversal guards, SLSA/in-toto build & review attestations. |
| `pkg/models`, `pkg/crypto` | Shared Contracts | **Production Core** | Canonical API DTO structs, null-honest analytics models, Ed25519/AES-GCM helpers. |

---

## 3. Experimental & Research Modules (Flag-Gated)

All experimental R&D pipelines default to `false` across production environments and are centrally managed in [`internal/config/feature_flags.go`](../../internal/config/feature_flags.go) and exposed on `GET /api/v1/capabilities` under `experimental`.

| Module | Experimental Flag Env Var | JSON Key (`capabilities.experimental`) | Default | Status |
| :--- | :--- | :--- | :---: | :--- |
| [`internal/scandrix/proofoffix`](../../internal/scandrix/proofoffix) | `SCANDRIX_FEATURE_PROOF_OF_FIX` | `proof_of_fix` | `false` | Sandbox patch verification prototype |
| [`internal/scandrix/riskvector`](../../internal/scandrix/riskvector) | `SCANDRIX_FEATURE_RISK_VECTOR` | `risk_vector` | `false` | Multi-dimensional PR risk scoring prototype |
| [`internal/scandrix/dag`](../../internal/scandrix/dag) | `SCANDRIX_FEATURE_DAG` | `dag` | `false` | Directed acyclic pipeline planner prototype |
| [`internal/scandrix/securitytwin`](../../internal/scandrix/securitytwin) | `SCANDRIX_FEATURE_SECURITY_TWIN` | `security_twin` | `false` | Security digital-twin adversarial simulation |
| [`internal/agents/deliberation`](../../internal/agents/deliberation) & [`internal/scandrix/agentfirewall`](../../internal/scandrix/agentfirewall) | `SCANDRIX_FEATURE_MULTI_AGENT_REVIEW` (legacy alias `API_AGENT_REVIEW_ENABLED`) | `multi_agent_review` | `false` | Multi-agent specialist review deliberation & firewall |
