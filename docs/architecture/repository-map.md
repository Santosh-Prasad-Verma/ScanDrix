# Repository & Module Map

50+ packages under `internal/`, 2 under `pkg/`, 19 under `cmd/`. Purpose line + anchor file each, so you extend the right package instead of creating a neighbour (see `decisions/ADR-0005-no-parallel-trees.md`).

## Binary matrix

| `cmd/` | Built into images | Composition root | Notes |
|---|---|---|---|
| `api` | ✅ | API + webhooks controllers, no crons | Only binary that loads the license manager today |
| `server` | ✅ (ENTRYPOINT) | API + sandbox pool + 12 crons | Monolith; full license & SCIM wiring |
| `webhooks` | ✅ | Ingestion + billing webhooks | Fire-and-forget by design |
| `worker` | ✅ | Consumers + relay + crons | `WORKER_ROLE=all\|code-review\|analytics` |
| `migrate` | ✅ | schema runner | Transactional, ordered |
| `mcp-manager` | ✅ | MCP registry | separate schema |
| `scandrix` | ✅ | IDE/agent CLI | `scandrix review` local diff + SSE client |
| `ast-cli`, `analytics-cli` | ✅ | local tools | no server role |
| `try` | ✅ | playground | public CORS `*` |
| `devserver`, `envcheck`, `kms-backfill` | ❌ | dev/ops | not in server container images (`kms-backfill` re-encrypts legacy ciphertexts onto tenant CMEK) |
| `scandrix-keygen` | ✅ | license authority CLI | Keypair generation, signing, and verification |

## `internal/` map

| Package | Purpose | Anchor |
|---|---|---|
| `api` | chi router, ~50 controllers, middleware, SSE | `router.go` |
| `api/controllers` | HTTP handlers grouped by domain | `license_controller.go`, `sso_config_controller.go` |
| `api/middleware` | feature gate (entitlement), tier rate limit, security headers, CORS | `feature_gate.go` |
| `api/dtos` | request/response payloads | `governance_dto.go` |
| `auth` | Ed25519 (EdDSA) JWT + JWKS (optional legacy HS256), OAuth, SAML/OIDC SSO, helpdesk tokens, mailer | `auth.go`, `sso.go`, `jwks.go` |
| `auth/{sso,oauth,mailer}` | SSO protocol engine, providers, SMTP | `sso/` |
| `enterprise/license` | Ed25519 licensing, entitlement resolution, plan quotas, model gating | `validator.go`, `entitlement.go`, `resolver.go` |
| `enterprise/rbac` | canonical role matrix, chi policy middleware, per-repo assignments | `policy.go`, `middleware.go` |
| `enterprise/audit` | audit envelope, async listener, SIEM (CEF/syslog) export, Evidence Pack PDF (`evidence_pdf.go`) | `events.go`, `siem_exporter.go` |
| `enterprise/scim` | RFC 7644 SCIM server, deprovisioning | `handler.go` |
| `enterprise/classification` | conventional-commit PR classifier for DORA | `pr_classifier.go` |
| `billing` | provider-agnostic types, dunning, idempotency, webhooks | `types.go` |
| `billing/razorpay` | Razorpay client/service/verifier | `service.go` |
| `database` | pgx pool + repository façade over ~20 repos | `repository.go` |
| `queue` | AMQP broker (quorum/DLX/delayed), consumer pool, resilience | `rabbitmq.go`, `resilience.go` |
| `queue/relay` | outbox store/publisher, inbox dedup, dispatcher | `outbox.go`, `inbox.go` |
| `queue/consumer` | review task payload, consumer, worker pool | `models.go` |
| `review` | orchestrator (`orchestrator*.go`), diff handling, stream hub (SSE), fix commits, gates, release notes | `orchestrator.go` |
| `review/orchestrator` | multi-agent coordinator, sharded judge, deliberation synthesizer, diff boundary validator | `review_orchestrator.go` |
| `ide` | IDE extension & CLI PKCE OAuth (`auth_handler.go`), `/v1/ide/*` review API (`review_handler.go`), Redis Streams SSE (`stream.go`), batched worker (`worker_executor.go`) | `auth_handler.go`, `worker_executor.go` |
| `rules` | rule catalog + evaluator | `evaluator` |
| `rules/drixy` | Drixy rules engine, rule library, likes, embeddings | `infrastructure/adapters/services/` |
| `llm` | gateway, routing, budget limiter, embeddings | `gateway` |
| `llm/byok` | per-workspace encrypted keys, managed slot resolution | `byok/` |
| `codeanalysis` | AST analysis | `ast/` |
| `codeowners`, `security` | CODEOWNERS logic, security helpers | — |
| `organization` | workspace/team/member/BYOK use-cases, org parameters | `module.go` |
| `identity` | signup/auth/profile use-cases (**secondary RBAC — converging, ADR-0004**) | `application/auth_usecases.go` |
| `analytics` | pricing catalog, token usage, spend limits | `pricing/`, `usage/`, `spendlimit/` |
| `cockpit` | DORA/quality metrics, tier policy for self-hosted | `domain/tier_policy.go` |
| `cron` | 15 scheduled jobs (watchdog, seat pruner, DORA, sandbox reaper…) | `scheduler.go` |
| `featuregate` | release-track/audience/rollout flags, snapshot, cloud decision path | `engine.go`, `service.go` |
| `integrations` | notifiers: Jira, Linear, Slack, Discord, Teams, Zoho | — |
| `issues` | issue tracking + auto-ticket manager (`integrations/pm`) | — |
| `platform` | SCM adapters: github, gitlab, bitbucket, azure, forgejo + factory | `factory/` |
| `scm` | diff fetch router | — |
| `platformdata` | PR warehouse repositories/use-cases | — |
| `centralizedconfig` | config tree, PR service, storage adapters | `infrastructure/` |
| `sandbox` | sandbox providers, lease manager, reaper | `provider.go`, `lease/` |
| `mcp`, `mcp/manager` | MCP server + manager service | — |
| `agent*` (`agentharness`, `agents`) | agent run contracts, business-rules + conversation agents | `agentharness/runner` |
| `telemetry` | metrics, tracing, product analytics, self-hosted beacon | `beacon/` |
| `storage` | artifact & avatar client (Backblaze B2 / S3 / R2 / Neon Object Storage) | — |
| `provenance`, `blueprint`, `finetuning`, `diagnostics`, `usecases`, `shared`, `common`, `config`, `core`, `ci`, `try`, `worker`, `notifications`, `scandrix` | supporting domains: run contracts, prompts/email templates, env loading, domain entities+migrations mirror, CI integration, playground, worker role/health, notification channels, misc | `common/`, `config/config.go` |

## `pkg/` (shared, importable from anywhere)

| Package | Purpose | Anchor |
|---|---|---|
| `models` | cross-domain DB/JSON structs: `AccountProfile`, `UserRole`, `OrganizationLicense`, `AuditLogRecord`, billing records | `models.go` |
| `crypto` | AES-256-GCM + key rotator | `crypto.go`, `rotator.go` |

## Where to put new code (decision rule)

1. Feature belongs to an existing domain → extend that package.
2. Feature needs its own table + RLS policy → new migration in the owning domain's area, not a new schema.
3. Feature is cross-cutting infrastructure (queue, crypto, telemetry) → `pkg/` if import-agnostic, else `internal/common`.
4. New top-level `internal/` package needs a one-paragraph ADR citing why the neighbour couldn't carry it (ADR-0005).
