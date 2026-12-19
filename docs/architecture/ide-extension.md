---
title: "IDE Extension & CLI Architecture"
description: "Contributor guide to scandrix-vscode, PKCE S256 OAuth, /v1/ide backend routes, PostgreSQL FORCE RLS tables, Redis Streams SSE, and testing."
---

This guide documents the end-to-end architecture, security invariants, file layout, and verification workflow for contributors working on the **ScanDrix IDE Extension (`scandrix-vscode`)**, the **`scandrix` CLI (`cmd/scandrix`)**, and the **Go IDE control plane (`internal/ide`)**.

---

## 1. End-to-End Architecture

```mermaid
flowchart LR
    subgraph Editor["VS Code / Cursor / Windsurf / Antigravity / Kiro"]
        WV[Webview Sidebar + TreeViews]
        GIT[GitBridge + DiffCollector + SafetyFilter]
        AUTH[AuthManager + SecretStorage + URIHandler]
        SSE[SSE Client + CommentController]
    end

    subgraph Dashboard["scandrix-dashboard (Next.js)"]
        PKCE["/auth/ide (PKCE Approval + Workspace Switcher)"]
    end

    subgraph ControlPlane["Go Backend (scandrix-api / scandrix-server)"]
        AH["internal/ide/auth_handler.go (/v1/auth/ide/*)"]
        RH["internal/ide/review_handler.go (/v1/ide/*)"]
        STR["internal/ide/stream.go (SSE Replay + Live XRead)"]
    end

    subgraph Worker["Async Execution (scandrix-worker / monolith outbox loop)"]
        EX["internal/ide/worker_executor.go (Rules + Batched LLM)"]
    end

    subgraph State["Persistence & Stream"]
        PG[("PostgreSQL + FORCE RLS\n(ide_oauth_codes, ide_reviews,\nide_findings, ide_finding_feedback, outbox_events)")]
        RD[("Redis\n(Streams ide:review:stream:*, Cancel Flags, Rate Limit)")]
    end

    AUTH -- "1. Open browser w/ S256 challenge" --> PKCE
    PKCE -- "2. POST /v1/auth/ide/authorize" --> AH
    PKCE -- "3. Deep-link ?code=...&state=..." --> AUTH
    AUTH -- "4. POST /v1/auth/ide/exchange" --> AH

    GIT -- "5. Redacted diffs + rule files" --> WV
    WV -- "6. POST /v1/ide/reviews" --> RH
    RH -- "7. Tx: ide_reviews + outbox_events" --> PG
    RH -- "8. XADD queued" --> RD

    PG -. "9. SKIP LOCKED / RabbitMQ" .-> EX
    EX -- "10. Persist findings" --> PG
    EX -- "11. XADD progress/finding/complete" --> RD
    RD -- "12. XRange/XRead" --> STR
    STR -- "13. SSE w/ Last-Event-ID" --> SSE
```

---

## 2. Repository Module Map

### Extension (`scandrix-vscode/`)

| Path | Responsibility |
| --- | --- |
| `scandrix-vscode/package.json` | Extension manifest, commands, sidebar views (`scandrix-sidebar`), `configuration`, `capabilities.untrustedWorkspaces`, menus |
| `scandrix-vscode/esbuild.mjs` | Bundles extension entrypoint (`dist/extension.js`) targeting Node / VS Code host |
| `scandrix-vscode/src/extension.ts` | Activation lifecycle, review orchestration, reload `PROCESSING` recovery, post-commit debounce/coalescing, command registration |
| `scandrix-vscode/src/types.ts` | Shared TypeScript interfaces (`DiffCandidate`, `IdeFinding`, `PersistedReviewSession`, `ReviewCheckpoint`, `AuthSessionMeta`) |
| `scandrix-vscode/src/config/settings.ts` | Region defaults (`us`/`eu`), trust-aware `readTrustAware()` config reader, Restricted Mode fallbacks |
| `scandrix-vscode/src/config/urlPolicy.ts` | `normalizeBaseUrl()` enforcing `https://` for remote hosts and allowing `http://` only for loopback hosts |
| `scandrix-vscode/src/auth/authManager.ts` | PKCE `S256` generator, `SecretStorage` token store, single-flight `refreshInFlight` rotation, sign-out revocation |
| `scandrix-vscode/src/auth/uriHandler.ts` | `vscode.UriHandler` handling `/auth?code=...&state=...` protocol callbacks |
| `scandrix-vscode/src/git/gitBridge.ts` | `vscode.git` adapter, multi-repo/worktree switching, unborn repo safety (`headSha === ""`), commit detection events |
| `scandrix-vscode/src/git/diffCollector.ts` | Bounded concurrent `git show` (`DIFF_COLLECT_CONCURRENCY = 6`), rename `oldPath` resolution, rule discovery, ticket extraction |
| `scandrix-vscode/src/git/safetyFilter.ts` | Path/symlink containment (`isContainedInRoot`), secret file blocks, lockfile/minified/binary skip, 13 regex redactors, byte caps |
| `scandrix-vscode/src/stream/sseClient.ts` | `fetch` SSE parser (`dispatchSseBlock`), `Last-Event-ID` resume, 401 refresh-and-retry, exponential backoff |
| `scandrix-vscode/src/store/sessionStore.ts` | `workspaceState` persistence for SHA-256 `ReviewCheckpoint`s and bounded session history (`MAX_SESSIONS_PER_REPO = 20`) |
| `scandrix-vscode/src/ui/reviewWebview.ts` & `src/webview/panel.ts` | CSP-hardened sidebar Review webview (base branch, scope, repo/worktree switchers, file filter/checkboxes) |
| `scandrix-vscode/src/ui/findingsTree.ts` | `Findings` and `Nitpicks` grouped TreeViews + `History` TreeView |
| `scandrix-vscode/src/ui/commentController.ts` | Collapsed read-only `vscode.CommentController` (`md.isTrusted = false`), deleted-file fallback, undoable `Apply Suggestion` |
| `scandrix-vscode/src/ui/lineAnchor.ts` | SHA-256 `hashLineRange` + `findMatchingLineWindow` (`±20` line drift window) |
| `scandrix-vscode/src/ui/reviewedDiffProvider.ts` | Virtual `scandrix-diff:` read-only document provider for side-by-side **Open Reviewed Diff** |
| `scandrix-vscode/src/handoff/agentRouter.ts` | Prompt formatting and dispatch to Native chat, extension agents (Cline/Roo/Kilo/Augment/Claude Code), terminal CLIs, or clipboard |
| `scandrix-vscode/src/handoff/safeTerminal.ts` | Exclusive `0o600` temp file creation (`wx`), `MAX_POSIX_INLINE_PROMPT_BYTES` (`64 KiB`) pipe fallback, `powershell.exe` / POSIX quoting |

### Backend, Dashboard, CLI & Database

| Path | Responsibility |
| --- | --- |
| `internal/api/router.go` | Mounts `/v1/auth/ide/*` (public + protected JWT groups) and `/v1/ide/*` (`ideReviewHandler.MountRoutes`) |
| `internal/ide/models.go` | `ConfigFromEnv()`, limits (`200` files, `32` rule files, `4 MiB` max body), request/SSE payload structs |
| `internal/ide/auth_handler.go` | `HandleAuthorize`, `HandleExchange`, `HandleRefresh`, `HandleLogout`, `HandleSession`, `HandleListWorkspaces` |
| `internal/ide/review_handler.go` | `HandleCreateReview`, `HandleStreamReview`, `HandleCancelReview`, `HandleFindingFeedback`, request sanitization & path validation |
| `internal/ide/stream.go` | Redis Stream helpers (`PublishStreamEvent`, `ServeRedisStreamSSE`, `replayStreamBacklog`, `MarkStreamCancelled`) |
| `internal/ide/worker_executor.go` | `WorkerExecutor`: consumes `ide.review.requested`, runs `rules.Evaluator` + batched `llm.Gateway` (`3` files / `60 KiB` batches, concurrency `3`) |
| `internal/database/ide_repository.go` | Tenant-scoped SQL queries (`WithTenant` / `ExecAsSystem`), atomic `CreateIDEReviewWithOutboxTx`, `ConsumeIDEOAuthCode` |
| `migrations/102_ide_extension_reviews.sql` | Tables `ide_oauth_codes`, `ide_reviews`, `ide_findings`, `ide_finding_feedback` with `ENABLE` + `FORCE ROW LEVEL SECURITY` |
| `cmd/worker/worker_lanes.go` & `queue_failover.go` | Routes `ide.review.requested` onto the fast worker lane |
| `cmd/scandrix/main.go` | Standalone Go CLI (`scandrix review`) sharing `/v1/ide/reviews` + SSE client parser |
| `scandrix-dashboard/src/app/auth/ide/page.tsx` | Browser PKCE approval page with silent cookie refresh, multi-workspace selector, deep-link redirect + manual code fallback |

---

## 3. HTTP & SSE API Contract

### Authentication Endpoints (`/v1/auth/ide/*`)

| Method & Path | Auth | Handler | Notes |
| --- | --- | --- | --- |
| `POST /v1/auth/ide/authorize` | Protected (JWT/Cookie) | `HandleAuthorize` | Validates S256 `code_challenge` (43–128 chars), checks `RedirectURI` allowlist, verifies `workspace_id` membership if switched, stores `SHA-256(code)` |
| `GET /v1/auth/ide/workspaces` | Protected | `HandleListWorkspaces` | Returns `{ active_workspace_id, workspaces }` for multi-org users |
| `GET /v1/auth/ide/session` | Protected | `HandleSession` | Returns `{ user, workspace, limits: { hourly_ide_limit, hourly_ide_used } }` |
| `POST /v1/auth/ide/exchange` | Public (Rate-limited) | `HandleExchange` | Atomically consumes one-time `code`, checks exact `redirect_uri`, constant-time compares `base64url(sha256(code_verifier))`, returns Ed25519 access JWT + 30d refresh token |
| `POST /v1/auth/ide/refresh` | Public (Rate-limited) | `HandleRefresh` | Rotates refresh token; reuse returns `401 token_reuse_detected` and revokes session family |
| `POST /v1/auth/ide/logout` | Public (Rate-limited) | `HandleLogout` | Revokes refresh token + active access tokens (`503 logout_incomplete` if revocation fails) |

### Review & Streaming Endpoints (`/v1/ide/*`)

All routes under `/v1/ide` require a valid Ed25519 JWT and enforce workspace + user scoping (`VIEWER` role is blocked with `403` on review creation and feedback).

| Method & Path | Handler | Behavior |
| --- | --- | --- |
| `POST /v1/ide/reviews` | `HandleCreateReview` | Enforces `MaxBodyBytes` (`4 MiB`), validates `scope`, rejects traversal/absolute paths, increments Redis hourly counter (`ratelimit:ide:{ws}:{user}:{YYYYMMDDHH}`), writes `ide_reviews` + `outbox_events` (`ide.review.requested`) atomically, seeds `progress: queued` in Redis Stream, returns `202 Accepted` |
| `GET /v1/ide/reviews/{reviewID}/stream` | `HandleStreamReview` | Verifies ownership (`VerifyIDEReviewOwnership`), clears `http.ResponseController` write deadline, replays `XRange` after `Last-Event-ID`, then tails `XRead` with 15s `: ping` heartbeats until `complete` or `error` |
| `POST /v1/ide/reviews/{reviewID}/cancel` | `HandleCancelReview` | Verifies ownership, updates DB state to `CANCELLED`, sets Redis `ide:review:cancel:{reviewID}`, emits SSE `error` event |
| `POST /v1/ide/findings/{findingID}/feedback` | `HandleFindingFeedback` | Validates `reason` (`incorrect`, `wrong_lines`, `not_helpful`, `other`), truncates comment at 2000 chars, writes `ide_finding_feedback` + audit log |

---

## 4. Database Schema, RLS & Configuration

### Tables (`migrations/102_ide_extension_reviews.sql`)

All four tables enforce `ALTER TABLE ... ENABLE ROW LEVEL SECURITY` **and** `FORCE ROW LEVEL SECURITY` using `workspace_id = public.scandrix_current_tenant_id()` (or `current_setting('app.is_system_worker', true) = 'true'` for worker/PKCE consumption transactions):

- `ide_oauth_codes` — PK `code_hash` (SHA-256), `user_id`, `workspace_id`, `code_challenge`, `redirect_uri`, `expires_at`, `consumed_at`
- `ide_reviews` — PK `id`, `workspace_id`, `user_id`, `scope` (`all | committed | uncommitted`), `state` (`QUEUED | PROCESSING | COMPLETED | FAILED | CANCELLED`), counts, timestamps
- `ide_findings` — PK `id`, `review_id`, `workspace_id`, `file_path`, line span, `severity`, `category`, `is_nitpick`, `fix_prompt`, `suggested_diff`, `before_hash`, `before_text`, `after_text`, `status` (`OPEN | DISMISSED`)
- `ide_finding_feedback` — PK `id`, `workspace_id`, `finding_id`, `user_id`, `reason`, `comment`

### Environment Variables (`internal/ide/models.go`)

| Variable | Default | Description |
| --- | --- | --- |
| `IDE_OAUTH_ALLOWED_REDIRECT_URIS` | Built-in list (`vscode://`, `vscode-insiders://`, `cursor://`, `windsurf://`, `vscodium://`, `antigravity://`, `kiro://`, `trae://`) | Comma-separated exact redirect URI allowlist |
| `IDE_OAUTH_CODE_TTL_SECONDS` | `300` (5 min) | Lifetime of one-time PKCE authorization codes |
| `IDE_REFRESH_TOKEN_TTL_HOURS` | `720` (30 days) | Refresh token TTL |
| `IDE_REVIEW_HOURLY_LIMIT` | `20` | Per-user hourly IDE review cap (isolated from PR quotas) |
| `IDE_REVIEW_MAX_BODY_BYTES` | `4194304` (4 MiB) | Max HTTP body size for `POST /v1/ide/reviews` |
| `IDE_STREAM_TTL_SECONDS` | `3600` (1 hour) | Redis Stream retention per `review_id` |

---

## 5. Security & Reliability Invariants for Contributors

When modifying any part of the extension or IDE backend, preserve these non-negotiable guarantees:

1. **No tokens in workspace files or plain HTTP:** Store tokens only in `vscode.SecretStorage`; validate custom URLs with `normalizeBaseUrl()` (`https://` or loopback `http://` only).
2. **Untrusted workspaces stay sandboxed:** Route every sensitive setting through `readTrustAware(..., true)` in `settings.ts` and block terminal execution, custom API URLs, auto-review, and `Apply Suggestion` when `!vscode.workspace.isTrusted`.
3. **Never inject untrusted LLM output into shells or trusted Markdown:** Always set `MarkdownString.isTrusted = false` on findings, and write agent handoff prompts to `wx` (`O_CREAT | O_EXCL`, `0o600`) temp files via `safeTerminal.ts`.
4. **Prevent symlink escapes and secret leaks client-side:** Keep `isContainedInRoot()` and `scrubSecretsFromText()` ahead of any diff serialization, and preserve server-side path validation in `validateReviewRequest()`.
5. **Preserve tenant isolation (`FORCE RLS`):** Never query `ide_*` tables outside `WithTenant` / tenant-scoped transactions unless explicitly operating as a system worker (`ExecAsSystem`) for PKCE code consumption or outbox dispatch.
6. **Never fabricate metrics or fallback tokens:** Follow project rules in `AGENTS.md`—absent usage metrics return `null` rather than invented defaults, and failed requests reject cleanly.

---

## 6. Local Build, Test & Packaging Workflow

### Extension (`scandrix-vscode/`)

```bash
cd scandrix-vscode
npm install
npm run typecheck    # tsc --noEmit
npm run build        # node esbuild.mjs -> dist/extension.js
npm test             # node --experimental-strip-types --test test/*.test.ts
npx @vscode/vsce package --no-dependencies
```

Launch an interactive Extension Development Host by opening `scandrix-vscode/` in VS Code / Antigravity and pressing `F5`, or install the built `.vsix` directly.

### Go Backend & CLI

```bash
# Apply Neon/PostgreSQL schema including migration 102
go run ./cmd/migrate

# Unit tests (Redis Stream replay, WorkerExecutor deterministic rules, validation)
go test -race -v ./internal/ide/...

# Live PostgreSQL + FORCE RLS end-to-end integration test (under NOBYPASSRLS role)
SCANDRIX_E2E_RUNTIME_DSN="postgres://scandrix_runtime:...@localhost:5432/scandrix?sslmode=disable" \
  go test -race -v -run TestIDEFlowEndToEndWithLivePostgresRLS ./internal/ide/...

# Build backend binaries + standalone CLI
go vet ./...
go build ./cmd/api ./cmd/worker ./cmd/server ./cmd/scandrix
```
