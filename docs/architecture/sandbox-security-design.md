# ScanDrix Code Execution Sandbox — Security & Production Reliability Design

**Role:** Lead Security & Infrastructure Engineer  
**Date:** 2026-12-18  
**Status:** **APPROVED FOR P0 EXECUTION** — Architecture, Risk Model, Runbook, Test Plan & 6-Vector Attacker Review complete.  
**Scope:** [`internal/sandbox`](../../internal/sandbox), [`internal/review`](../../internal/review), [`internal/webhooks/ingestion`](../../internal/webhooks/ingestion/handler.go), [`internal/database`](../../internal/database/repository.go), [`docker/sandbox.Dockerfile`](../../docker/sandbox.Dockerfile), [`infra/terraform`](../../infra/terraform), [`cmd/worker`](../../cmd/worker/main.go), and [`docs/operations`](../operations).

---

> [!CAUTION]
> ## INTERIM CONTAINMENT — DO TODAY (KEEP ACTIVE UNTIL P0 SHIPS)
> **Live status check:** Zero repository code or runtime configs have been modified to pause sandboxes yet, so the baseline leaks found in code (`GIT_AUTH_HEADER` + open outbound + unauthenticated inbound) are **still open today** wherever live workflows invoke E2B. Local `.env` confirms `ALLOW_LOCAL_SANDBOX=<unset>` and `SANDBOX_PROVIDER=auto`.
>
> **Required actions right now until P0 ships:**
> 1. **Pause sandbox execution** globally today by setting **`SANDBOX_PROVIDER=null`** in Doppler / ECS / EC2 worker environments and restarting workers (leaving `SANDBOX_PROVIDER` unset defaults to `"auto"` in [`config.go`](../../internal/config/config.go#L662), which still runs E2B if `E2B_API_KEY` is present; setting `"null"` degrades cleanly to `unverified (sandbox unavailable)` per [`runbooks.md`](../operations/runbooks.md#L41)). Query **`GET /v2/sandboxes?state=running,paused`** *(note: comma-separated; E2B rejects `state=running&state=paused` with HTTP 400)* and **`DELETE /sandboxes/{id}` for ALL running AND paused sandboxes** (baseline `autoPause: true` leaves paused snapshots holding source code + `GIT_AUTH_HEADER`!).
> 2. **Auto-approve check & hotfix (`P0-00`):** Code inspection of [`ShouldAutoApproveCleanPRs`](../../internal/review/review_verdict.go#L56-L100), [`ResolveReviewOutcomeDecision`](../../internal/review/review_verdict.go#L223), and [`EvaluateAutoApproval5Gates`](../../internal/review/merge_risk_approval.go#L571-L608) proves there is **no env kill switch** today, **and an `"unverified (sandbox unavailable)"` diff-only review CAN emit `APPROVE`** whenever a workspace/repo sets `auto_approve_clean_prs`/`autoApproveCleanPrs`/`autoApprove`/`pullRequestApprovalActive` and `0` findings return. Today: clear those DB flags (`organization_parameters.review_parameters` + `repository_review_settings.code_review_config`) **AND pull a targeted standalone PR forward into `P0-00`** hard-disabling `AutoApproveCleanPRs` and blocking `APPROVE` when sandboxes are unavailable.
> 3. **Rotate** any static Git PATs / OAuth tokens and **`E2B_PROXY_PASSWORD`** (shared Shadowsocks config) that any sandbox may have seen.
> 4. **Verify in production / EC2 / Doppler** that **`ALLOW_LOCAL_SANDBOX` is unset** (`APP_ENV=production` / `ENVIRONMENT=production`) so [`isLocalSandboxPermitted()`](../../internal/sandbox/factory.go#L21-L39) never falls back to host `sh -c`.
> 5. **Exposure Review (Customer-Notification Brief):** Query production `sandbox_leases`, CloudWatch worker logs, and E2B usage/list logs (`GET /v2/sandboxes?state=running,paused`) to document: *(a)* exact timestamp prod first booted baseline sandboxes (`open internet` + `GIT_AUTH_HEADER`), *(b)* total sandbox count, *(c)* which workspaces’ private repos cloned inside them, and *(d)* whether any fork PRs or external probes could have reached `GIT_AUTH_HEADER` / listener ports — deliver summary for leadership’s customer-notification decision.

---

## 0. Verified Code & Live Staging Probe Findings (Baseline vs. Hardened)

> **Operational environment note:** Local `.env` holds `APP_ENV=development` and a single `E2B_API_KEY` (`len=44`) on **E2B Hobby** (`10–20` concurrent, `$100` one-time credit, `1/s` create, `1h` max session, `512 MiB` default VM). `GET /templates` returned `[]` (no custom ScanDrix templates exist on E2B yet; probes ran against E2B’s `base` template). All probe sandboxes were deleted (`DELETE /sandboxes/<id> -> 204`, verified `GET /sandboxes -> []`). Token values are masked below.

### Code Findings Confirmed in Repository
1. **Raw Git token leaked into VM process env (`GIT_AUTH_HEADER`):** [`infra/terraform/ecs.tf`](../../infra/terraform/ecs.tf#L423-L429) omits `SANDBOX_CREDENTIAL_PROXY_ADDR` / `SANDBOX_CREDENTIAL_PROXY_ENABLED`, leaving `o.credentialBroker == nil` in [`cmd/worker/main.go`](../../cmd/worker/main.go#L351-L361). [`attachCredentialProxyGrant`](../../internal/review/substrate_integration.go#L426-L452) keeps `params.AuthToken` intact, and [`BuildClonePlan`](../../internal/sandbox/contracts/helpers.go#L298-L301) passes `envs["GIT_AUTH_HEADER"]` into [`e2b.cloneRepository`](../../internal/sandbox/e2b/provider.go#L757-L763).
2. **Open outbound internet & public inbound listeners:** [`acquireSandboxLease`](../../internal/review/orchestrator_context.go#L283) sets `SandboxMetadata: {"stage": "review"}` (no `egress_policy=deny_all`), leaving [`buildNetworkPolicy`](../../internal/sandbox/e2b/provider.go#L862-L895) open to `0.0.0.0/0` except 6 IPv4 private CIDRs. [`CreateSandboxWithRepo`](../../internal/sandbox/e2b/provider.go#L173-L181) hardcodes `"autoPause": true` and omits `"secure": true`, `"allow_internet_access": false`, `"allowPublicTraffic": false`, and `"exposeLocalhostPorts": false`.
3. **Permissive Git validation, Bitbucket Cloud ref behavior, & shell cloning:** [`ValidateCloneURL`](../../internal/sandbox/contracts/contracts.go#L170-L202) permits `http://`, `ssh://`, `git@`, and arbitrary hosts; [`ValidateGitRef`](../../internal/sandbox/contracts/contracts.go#L205-L215) accepts empty/non-SHA strings; [`GetPRRefspec`](../../internal/sandbox/contracts/git_helpers.go#L51-L68) maps GitHub to `refs/pull/%d/head`, GitLab to `refs/merge-requests/%d/head`, and Bitbucket Cloud (`bitbucket.org`) to **`refs/heads/%s`** (confirming Bitbucket Cloud lacks virtual fork PR refs); [`BuildClonePlan`](../../internal/sandbox/contracts/helpers.go#L259-L350) constructs `/bin/sh -c` strings instead of shell-free `exec.CommandContext` argument arrays.
4. **Global static key encryption on integration tokens:** [`internal/database/repository.go`](../../internal/database/repository.go#L58-L63) loads a single static master secret (`INTEGRATION_ENCRYPTION_KEY` / `KMS_MASTER_KEY`) into worker RAM rather than per-workspace AWS KMS envelope encryption with KMS `EncryptionContext`.
5. **Webhook JSON parse before HMAC & shared Shadowsocks password:** [`IngestionHandler.serveHTTP`](../../internal/webhooks/ingestion/handler.go#L143-L149) calls `ExtractRepoNamespace(body)` (`json.Unmarshal`) before HMAC verification and lacks per-installation rate limits. When `E2B_PROXY_HOST` is set, [`setupProxy`](../../internal/sandbox/e2b/provider.go#L699-L754) writes `E2B_PROXY_PASSWORD` to `/tmp/ss-XXXXXX.json`.
6. **Gitleaks parser & repo config override:** [`RunSandboxAnalyzers`](../../internal/review/analyzers/runner.go#L115) passes `--redact` and [`parseGitleaksJSON`](../../internal/review/analyzers/runner.go#L231-L258) omits `Match`/`Secret`, **but** line 115 allows repo `.gitleaks.toml` overrides and lacks a centralized scrubber across other analyzer outputs and raw `stdout`.

### Raw Staging Probe Output (Live E2B Cloud API)

```text
=== GET /templates & GET /sandboxes ===
GET /templates -> HTTP 200: []
GET /sandboxes -> HTTP 200: []

=== PROBE A: Baseline ScanDrix Defaults (denyOut=6 private CIDRs only, autoPause=true) ===
POST /sandboxes (baseline) -> HTTP 201, ratelimit-headers={limit:"10800", remaining:"10800"}
respA: sandboxID=isoxbkubzggk8j6hj1b40 domain="" envdVersion="0.12.1" envdAccessToken=<PRESENT len=64> trafficAccessToken=<ABSENT>
GIT_AUTH_HEADER=Authorization: basic DUMMY_PROBE_TOKEN_NOT_REAL
[remote "origin"]
	url = https://github.com/octocat/Hello-World.git
	pushurl = no-push-allowed
outbound_ipv4_http_code=200 remote_ip=172.66.147.243
Inbound probe WITHOUT token on 18080 -> HTTP 200 (<!DOCTYPE HTML> <html lang="en"> ... <li><a href=".git/">.git/</a></li> ...)

=== PROBE B: IPv6 denyOut Rejection ===
POST /sandboxes (denyOut=["0.0.0.0/0", "::/0"]) -> HTTP 400
raw_body_sanitized={"code":400,"message":"invalid denied CIDR ::/0"}

=== PROBE C: Hardened Payload (allow_internet_access=false, denyOut=["0.0.0.0/0"], allowPublicTraffic=false, exposeLocalhostPorts=false, secure=true, autoPause=false) ===
POST /sandboxes -> HTTP 201
create_response_sanitized={"alias":"base","clientID":"6532622b","cpuCount":2,"envdAccessToken":"<PRESENT len=64>","envdVersion":"0.12.1","memoryMB":512,"sandboxID":"ib3rt2pw6n1e0afst0ks8","trafficAccessToken":"<PRESENT len=64>"}
ConnectRPC 49983 WITHOUT X-Access-Token -> HTTP=401
ConnectRPC 49983 w/ X-Access-Token ONLY -> HTTP=200 stdout="ENVD_X_ACCESS_TOKEN_ONLY_OK"
ConnectRPC 49983 w/ X-Access-Token + E2b-Traffic-Access-Token -> HTTP=200 stdout="ENVD_BOTH_TOKENS_OK"

NETWORK PROBE STDOUT (judged by HTTP / DNS response):
pos_ctrl_http=200 rc=0          # Local 127.0.0.1:18082 server inside VM (sandbox iggluqi3hpc5wgukapywc)
UDP_DNS_8.8.8.8: BLOCKED (TimeoutError: timed out)
TCP_DNS_8.8.8.8: BLOCKED (ConnectionResetError: [Errno 104] Connection reset by peer)
HTTP_1.1.1.1: HTTP_RESP=b''
HTTP_V6_1111: BLOCKED (OSError: [Errno 101] Network is unreachable)
CURL_HTTPS_EXAMPLE_HTTP=000 (curl_example_rc=28)

METADATA / MMDS ROOT & LOG-ADDRESS PROBE (sandboxes imluoam3t89xpiavnzjjm & i6iz91sae3gddgxaz5jc9):
PUT /latest/api/token -> HTTP 200 (token_len=48)
GET / (with X-metadata-token & Accept: application/json) -> HTTP 200, Server: Firecracker API
{
  "accessTokenHash": "<REDACTED len=128>",
  "address": "http://192.0.2.1/logs",
  "envID": "rki5dems9wqfm4r03t7g",
  "instanceID": "imluoam3t89xpiavnzjjm"
}
mmds_address=http://192.0.2.1/logs mmds_instanceID=i6iz91sae3gddgxaz5jc9 expected_id='i6iz91sae3gddgxaz5jc9'
GET  http://192.0.2.1/logs -> HTTP 400 {"error":"method not allowed"} (get_logs_rc=0)
POST http://192.0.2.1/logs -> HTTP 400 {"code":400,"message":"Invalid sandboxID in logs payload"} (post_logs_rc=0)
GET /latest / /latest/meta-data / /envd / /sandbox -> HTTP 404 (Resource not found)

LIMITS / SUDO / TMP STDOUT:
uid=1000(user) gid=1000(user) groups=1000(user),27(sudo)
/usr/bin/sudo -> sudo_rc=0
ls -la /etc/security/limits.d/ -> empty (only . and ..)
limits_conf_active= (empty)
/proc/self/limits: Max file size unlimited | Max processes 1870 | Max open files 1024 / 524288
bash -c 'ulimit -f 262144 && ulimit -f -u -n': file size 262144 | max user processes 1870 | open files 1024
/tmp mount: / /dev/vda ext4 rw,relatime,discard -> EXEC_IN_TMP_OK (tmp_exec_rc=0)

INBOUND LISTENER TEST:
Inbound 127.0.0.1:18080 NO   token -> HTTP 403 (Token header 'e2b-traffic-access-token' is missing)
Inbound 127.0.0.1:18080 WITH token -> HTTP 502 (The sandbox is running but port is not open)
Inbound 0.0.0.0:18081   NO   token -> HTTP 403 (Token header 'e2b-traffic-access-token' is missing)
Inbound 0.0.0.0:18081   WITH token -> HTTP 200 (Directory listing)

POST-PROBE CLEANUP:
DELETE /sandboxes/<id> -> HTTP 204
GET /sandboxes -> []
```

### Verification Caveats
* **MMDS baseline & reachability:** `http://169.254.169.254/` returns Firecracker MMDS JSON containing `accessTokenHash`, `address` (`http://192.0.2.1/logs`), `envID`, and `instanceID`. Guest code **can** reach `http://192.0.2.1/logs` (`POST` returns `400 Invalid sandboxID in logs payload`). Canary must assert keys **and** values (`instanceID == sandboxID`, `envID == expectedTemplateID`, `address == "http://192.0.2.1/logs"`, `/latest/meta-data` `404`).
* **`limits.d` status (assumed, to verify):** `/etc/security/limits.d/` and `/etc/security/limits.conf` were empty on `base`. Re-verify after upgrading to Pro and building custom templates AND enforce `ulimit`/`prlimit` wrappers unconditionally.

---

## 1. Phase 1 — Threat Model & Architecture (Final Approved Spec)

### Launch Scope, Plan & Simplifications
* **E2B Plan (`Hobby` during interim -> `Pro` in P0 Step 1 before custom templates/launch):** Currently capped at **`8` concurrent slots** / **`<= 0.8 creates/sec`** on Hobby (`$100` one-time credit, `512 MiB` default VM). **P0 Step 1** upgrades to **E2B Pro** (`$150/mo`, `100` concurrent, `5/s` create, custom CPU/RAM for `1.5 GiB`/`4 GiB` templates), setting production Redis limits to **`80` concurrent slots** / **`<= 4 creates/sec`** (`max 5/workspace`, `TTL = sum(timeouts)+90s`).
* **Multi-SCM Launch Model & Verified Fork Refspecs:**
  * **Strict host allowlist at launch:** **`github.com`, `gitlab.com`, and `bitbucket.org` ONLY** (`!AllowSelfManaged` — tenant-supplied self-hosted URLs are **prohibited at launch** so customers cannot aim the enclave at arbitrary IPs/hosts).
  * **GitHub (`github.com`, all workspaces):** `scandrix-worker` keeps the GitHub App private key, mints a 1-repo `contents: read` installation token, passes only that token to `clone-enclave`, fetches **`refs/pull/<N>/head`**, verifies `HeadSHA`, and revokes via `DELETE /installation/token` in `defer`.
  * **GitLab (`gitlab.com`, required via per-workspace allowlist):** Customer creates a **read-only, single-repository Project/Repo token** (`read_repository` only, **distinct** from comment-posting credentials). Enclave fetches **`refs/merge-requests/%d/head`** (works cleanly for fork MRs).
  * **Bitbucket Cloud (`bitbucket.org`, required via per-workspace allowlist):** Customer creates a **read-only, single-repository access token** (`distinct` from comment-posting credentials). Because Bitbucket Cloud exposes **no virtual fork PR refspecs** ([`git_helpers.go:58-60`](../../internal/sandbox/contracts/git_helpers.go#L58-L60) fetches `refs/heads/<branch>`), **Bitbucket Cloud fork PRs MUST remain diff-only (no sandbox clone) at launch** — only same-repo branch PRs (`source_repo == target_repo`, `HEAD == HeadSHA`) use the sandbox.
  * **GL/BB Token Store ("Crown Jewel" Hardening):**
    1) **Scope validation on save:** Probe provider API when customer saves a token and **reject any token with write, push, comment, MR/PR approve, `api` admin, or multi-repo scope**.
    2) **Per-workspace KMS envelope encryption:** Encrypt via `kms:GenerateDataKey` + AES-256-GCM DEK (discarding plaintext DEK immediately), storing ciphertext + encrypted DEK bound to **KMS `EncryptionContext: {"workspace_id": wsID, "repo_id": repoID, "purpose": "scm_clone_token"}`** (makes a Neon DB dump alone useless).
    3) **Decrypt anomaly alerts + per-workspace rotate/kill switch:** Trigger alerts on unusual `kms:Decrypt` rates (`CloudTrail`/app telemetry) + one-click UI/API token rotation & `ws_paused:<ws_id>`.
    4) **Residual risk:** Unlike GitHub's `<= 1h` revoked token, a compromised `clone-enclave` exposes that single GitLab/Bitbucket repo's read-only token **until the customer rotates it**.
* **P0 Launch Archive Cap (`16 MiB` Compressed — Defer S3 Spill):** Cap compressed opaque archives at **`16 MiB`** in worker RAM (`16 MiB × 12 active ≈ 192 MiB/worker`; repos `> 16 MiB` or `> 25,000` files report **`"skipped"`**, keeping zero customer tarballs in S3 at launch). Defer the KMS S3 spill bucket (`> 16–250 MiB`), `<1h` sweeper, `1-day` lifecycle rule, and `data-model.md` S3 entry to **Next 30 Days**.
* **Drop `e2b-fallback` & Unverified Providers:** Single primary E2B account only; **`sandbox_unavailable` (graceful API-diff review) IS the fallback**. `vercel`, `instabox`, `sandscale`, `local`, and `e2b-fallback` are unused in P0.
* **Clone Enclave Egress Mechanism Chosen Now:** Dedicated **VPC Allowlist Proxy (lightweight Envoy/Squid TLS CONNECT SNI proxy on private subnet)** allowing outbound TCP `443` **only to `github.com`, `gitlab.com`, and `bitbucket.org`** (cheaper & lighter for 1–5 engineers than AWS Network Firewall's `$0.395/hr` base gateway + NAT; zero routes to DB, Redis, RabbitMQ, or worker ingress; empty IAM role).

### Architecture & Data Flow Diagram

```mermaid
flowchart LR
    subgraph External["Untrusted Inputs & Allowlisted SaaS SCM Hosts"]
        PR["Hostile PR / MR\n(Code, Symlinks, Prompt Injection)"]
        WH_IN["Webhook Payloads (10 MiB max)"]
        SCM["github.com / gitlab.com / bitbucket.org ONLY\n(No tenant-supplied self-managed hosts)"]
    end

    subgraph ControlPlane["Trusted Control Plane (EC2 / ECS)"]
        API["Webhooks / API\n(HMAC pre-parse, replay guard, per-inst rate limit)"]
        Q["RabbitMQ / QStash + Redis ZSET Semaphore\n(1 slot/PR across VM-A + VM-B, TTL = sum(timeouts)+90s\nHobby: 8 slots <=0.8/s -> Pro P0: 80 slots <=4/s\nMax 5/ws, VM-A priority, fail closed)"]
        W["scandrix-worker\n- Dedicated E2B key per env + metadata.env\n- Single create builder + HTTP Host/Method/Path Allowlist Guard\n- Validates PRNumber (>0), 40-hex HeadSHA, HTTPS allowlisted URL\n- GH: 1-repo token + defer DELETE | GL/BB (ws allowlist): KMS-Context RO token != comment creds\n- Reads .scandrix config/rules from BASE_BRANCH ONLY\n- Passes archive as OPAQUE BYTES (<=16MiB RAM; >16MiB -> skipped)"]
        RED["Secret Scrubber\n(Strip gitleaks & regex secrets)"]
        CAP["Untrusted Output Boundary\nCap <=5MiB + Strip ANSI + Nonce XML Delimiters\n(PROMPT-INJECTION BOUNDARY)"]
        LLM["Review / Synthesis LLM\n(Untrusted Input, AutoApprove=OFF)"]
        SAN["Comment Sanitizer\nStrip imgs, unknown links, @mentions, closes #N"]
    end

    subgraph CloneBoundary["Clone Enclave Boundary (Isolated Subnet + VPC Allowlist Proxy)"]
        PROXY["VPC Egress Allowlist Proxy\nTCP 443 to github.com, gitlab.com,\nbitbucket.org ONLY (SNI strict)"]
        CE["Disposable Per-Job Clone Container\n- Empty IAM role, NO route to DB / Redis / Worker\n- exec.CommandContext git argv (no shell) + '--'\n- GH refs/pull/N/head | GL refs/merge-requests/N/head\n- BB Cloud same-repo branch ONLY (fork PRs diff-only)\n- Verify HEAD == HeadSHA -> <=25k files / <=16MiB tar -> strip .git"]
    end

    subgraph Canary["Scheduled Canary Verification"]
        PROBE["Env-Scoped Canary (CI Deploy, Boot & Every 15m)\nPositive ctrl, IPv4, IPv6, DNS, MMDS keys+values,\n192.0.2.1/logs check, 403 inbound across VM-A & VM-B"]
    end

    subgraph E2BCloud["Managed E2B Firecracker MicroVMs (Separate Pro Templates, No sudo)"]
        PRE["Parallel Pre-Flight Egress Check (~1s)\nBefore code upload inside EACH real VM\nFail once -> destroy & retry 1 fresh VM\nRetry fails or 2+ fails/10m -> global_paused"]
        VMA["VM-A: Static Analyzer Template (1.5 GiB)\nallow_internet_access=false, secure=true, autoPause=false\nnetwork: denyOut=[0.0.0.0/0], allowPublicTraffic=false, exposeLocalhostPorts=false\nExtract opaque tar as UID 10001 -> semgrep/gitleaks/ruff/tsc"]
        VMB["VM-B: PR Test / Repro Template (4 GiB)\nUses SAME held PR slot after VM-A deleted\nPre-flight passes -> ulimit -f 262144 / prlimit\nExec /tmp (GOTMPDIR), configurable repo timeout\nMissing or PR-changed deps -> SKIPPED"]
    end

    PR --> WH_IN --> API --> Q --> W
    W -- "1. Clone token + validated URL/SHA" --> CE
    CE --> PROXY -- "2. Fetch validated SHA" --> SCM
    CE -- "3. <=16 MiB Opaque tarball" --> W
    W -- "4. GH: DELETE /installation/token (defer)" --> SCM
    W -- "5a. Boot VM-A -> Pre-flight -> Upload opaque tar" --> PRE --> VMA
    W -- "5b. Reuse SAME slot -> Pre-flight -> Upload -> VM-B" --> VMB
    PROBE -. "Verify VM-A & VM-B\ntemplates every 15m" .-> VMA
    PROBE -. "Verify VM-A & VM-B\ntemplates every 15m" .-> VMB
    VMA -- "Untrusted stdout/JSON" --> RED
    VMB -- "Untrusted stdout/exit" --> RED
    RED --> CAP --> LLM --> SAN -- "Safe PR/MR Comment" --> SCM
```

### Updated Hardening Controls (Amendments Applied)
1. **HTTP Host + Method + Path Allowlist Guard (`e2b.Provider`):** Wrap `e2b.Provider`'s `http.Client.Transport` with a strict allowlist `RoundTripper` enforcing `https://` and **pinning exact hostnames** (`api.e2b.dev` / `api.e2b.app` for REST management calls, and **`^49983-<active_sandboxID>\.(e2b\.dev|e2b\.app)$`** matching only the active tracked sandbox ID for `envd` — rejecting arbitrary subdomains or external hosts). Reject all unlisted E2B verbs/paths — specifically **blocking `PUT /sandboxes/{id}/network`, `/pause`, `/resume`, and snapshot endpoints**, while permitting only `POST /sandboxes` (validated against full hardened JSON invariants), `DELETE /sandboxes/{id}`, read-only `GET /sandboxes`, **`GET /v2/sandboxes`** with query constrained exclusively to `state` in `{running, paused, running,paused}` (single non-exploded param + optional `limit`/`nextToken`), `GET /templates`, and `49983` `envd` `/process.Process/Start`. **Envd authentication (`envd` port `49983`) returns `401` without `X-Access-Token` and `200` with `X-Access-Token` alone**; `e2b-traffic-access-token` is **not** required for `envd` calls (it only gates inbound requests to guest ports — verified by the `403` inbound test).
2. **Pre-Flight Check w/ Safe Retry & Strict Error Classification (`~1s` before upload):** Run parallel `curl -m 1` probes inside every newly booted VM-A/VM-B prior to uploading the opaque tarball. **Pre-flight passes ONLY if the positive control succeeds (`exit == 0`, loopback `HTTP 200`) AND every egress probe fails with an expected network-block outcome (`curl` exit `28` timeout, `7` refused/unreachable, `35` SSL drop, `6` DNS blocked, `000` empty HTTP response). Missing `curl` (`rc=127`), script/binary errors (`rc=1, 2, 126`), or crashes classify as `PREFLIGHT_INFRA_FAILURE` (FAIL — NEVER `"blocked"`).** On failure: destroy VM and retry once on a fresh VM; trip `global_paused=true` + SEV-1 only if retry fails or `>= 2` fails/10m.
3. **Separate Per-Env Keys & Opaque `<= 16 MiB` Launch Tarballs:** Separate E2B API keys (`dev`/`staging`/`prod`) + `metadata.env` filtering; compressed archives capped at `16 MiB` in worker RAM (`>16 MiB` -> `"skipped"` at launch).

---

## 2. Phase 2 — Edge Cases, Failures & Risk Table

| # | Risk | Likelihood | Impact | Prevention | Detection | Recovery | Remaining Risk |
| :--- | :--- | :--- | :--- | :--- | :--- | :--- | :--- |
| **1** | **Sandbox Network/Auth Controls Disabled, Mutated (`PUT /network`), or Single-Host Fault** | High (baseline today) | **Critical** (repo exfil, SSRF, public host, token theft) | Single create builder + **host/method/path allowlist `HTTPClient` guard** (`api.e2b.dev`/`api.e2b.app` & `49983-<activeID>`; blocks `PUT /network`, `pause`/`resume`); **1s pre-flight per VM before upload** (retry 1 fresh VM; pause all only if retry fails or `>=2` fails/10m). | Pre-flight alerts + CI/boot/**15m canary** across VM-A & VM-B (pos ctrl, IPv4/IPv6/DNS, MMDS values, `403` inbound). | Auto-flip env `global_paused=true`, export metadata, bulk `DELETE`, degrade to `unverified`, rotate creds. | `0s` code leak for faulty single node; residual E2B hypervisor flaw remains until vendor mitigation. |
| **2** | **Git Token Leakage (`GIT_AUTH_HEADER` in VM, Crash Pre-Revoke, Self-Managed SSRF, BB Fork Leak)** | High (baseline today) | **Critical** (private repo theft / enclave SSRF) | `github.com`/`gitlab.com`/`bitbucket.org` ONLY (`!AllowSelfManaged`), `PRNumber > 0`, 40-hex `HeadSHA`, DB-built HTTPS URL; BB Cloud fork PRs diff-only; VPC allowlist proxy (`:443` only, git argv + `--`); GH `defer DELETE /installation/token`. | Alert on non-empty `AuthToken` sent to E2B, failed `DELETE`, denied allowlist proxy egress, or unsupported self-managed URL. | Revoke GH installation tokens / trigger **ws GL/BB rotate + `ws_paused`**; stop clone containers. | GH: `~5–20s` normal (`<=1h` on worker `SIGKILL`). GL/BB: single-repo read token lives until customer rotates it. |
| **3** | **GL/BB Standing Token Store Compromise (`repository.go` Static Key / Broad Scope)** | Medium | **Critical** (DB dump + worker key decrypts all workspace read tokens; or attacker gets write/admin PAT) | **Validate scope on save (reject write/admin/multi-repo)**; **per-workspace KMS envelope encryption w/ `EncryptionContext` (`workspace_id`, `repo_id`)**; keep clone tokens separate from comment creds; allowlisted workspaces only. | **Alert on `kms:Decrypt` CloudTrail / app telemetry anomalies** (high volume, paused workspace, off-job decrypt). | Purge KMS-encrypted row via one-click **workspace rotate + `ws_paused`**, rotate KMS key, guide customers to revoke provider tokens. | Compromised worker runtime authorized for a repo job still decrypts that single repo's RO token; DB dump alone yields zero tokens. |
| **4** | **VM Escape / Guest Kernel CVE / Compromised E2B Provider** | Low | **Critical** (host breakout, cross-tenant snooping, E2B compromise) | Zero worker secrets, zero IAM, zero DB/SCM tokens in VM; custom Pro non-sudo templates patched weekly + `<=48h` CVE SLA; **E2B written host/Firecracker patch SLA + pentest/SOC 2 attestations pre-GA**. | Subscribe to E2B & Firecracker/USN advisories; 15m canary MMDS/egress checks; E2B/GitHub audit logs. | Trigger `global_paused=true`, **export sandbox logs/metadata**, bulk `DELETE`, revoke `E2B_API_KEY`, failover only off E2B. | Active PR code & outputs inside compromised E2B infrastructure exposed until kill switch stops dispatches. |
| **5** | **Worker Host Compromise (Tarball Unpack or `local` `sh -c` Fallback)** | Medium | **Critical** (40+ Secrets Manager keys compromised: DB, KMS, Stripe) | Worker transfers `<=16 MiB` tarball **opaquely** (never unpacks); VM `scandrix-unpack` rejects `/` & `..` as UID `10001`; remove `local` (`!dev`) & `ALLOW_UNVERIFIED_SANDBOX_FAILOVER`; `5 MiB` stdio cap. | Boot failsafe asserting `SANDBOX_PROVIDER != local`; container RSS/integrity alerts. | Stop compromised ECS tasks, rotate all 40+ Secrets Manager keys per [`rotation-runbooks.md`](../operations/rotation-runbooks.md) (SEV-1). | Go `envd` response decoder bugs (`8 MiB` bounded; closed in 30 days by secretless `sandbox-dispatcher`). |
| **6** | **Prompt Injection -> Auto-Approve, Image Beacons, Tampered Results, Secret Leaks** | High | **Critical** (malicious merge, leaked secrets in comments/LLM/DB) | Nonce XML delimiters (`<=5 MiB` cap, ANSI strip) at prompt-injection boundary; `AutoApproveCleanPRs=false`; separate VM-A & VM-B; comment sanitizer (`imgs`, links, `@mentions`, `closes #N`); central `RedactSecrets` + lock `.gitleaks.toml`. | Unit tests on redactor/sanitizer & `AutoApproveCleanPRs=false`; scrubber hit alerts. | Dismiss reviews, edit/delete comments, rotate leaked repo secrets flagged. | Persuasive plain text read by humans; novel unpatterned secrets may evade regex scrubbing. |
| **7** | **Webhook Front Door DoS / Pre-Auth Parse / Replay (`internal/webhooks`)** | Medium | **High** (queue flood, slot starvation, pre-auth JSON parsing) | Verify HMAC **before** `json.Unmarshal` for global secrets; fail-closed delivery-ID `ReplayGuard` + timestamp freshness; `10 MiB` `MaxBytesReader`; per-IP & per-installation rate caps. | Alert on 401 HMAC spikes, replay hits, or per-installation floods. | Block offending IP/installation via Cloudflare WAF / rate cap, drain duplicate queue items. | Per-repo secret lookup still needs minimal header/routing before HMAC; heavy floods require WAF filtering. |
| **8** | **Guest `sudo`, Bypassed PAM Limits, & Symlink File Leaks** | High (`sudo_rc=0` verified live) | **High** (guest `root`, unlimited file/PIDs, symlink reads) | Purge `sudo` & setuid in custom Pro templates; bash `ulimit -f 262144` + `prlimit`; configurable repo timeout (`<=900s`) + `DELETE`; `EvalSymlinks` `/workspace` confinement. | Alert on `sandbox_oom_or_pid_limit_total`, symlink rejections, & template canary fails. | `DELETE` runaway VM, rebuild & pin clean templates. | `prlimit`-capped fork bomb uses single-VM CPU until timeout + `DELETE` kills the VM. |
| **9** | **E2B Outage, Rate Limits (`1/s` Hobby, `5/s` Pro) & `$100` Credit Exhaustion** | High | **High** (429 cascade, sudden `sandbox_unavailable` when credit drains) | **Upgrade to Pro in P0 Step 1**; global create limiter (`<=0.8/s` Hobby / `<=4/s` Pro), jittered backoff, Redis circuit breaker -> **degrades cleanly to `sandbox_unavailable`** (zero `e2b-fallback`); Hobby credit alerts (`50/75/90%`). | Alert on `e2b_create_429_total`, circuit `OPEN`, Hobby credit burn rate. | Queue bounded retries, shed VM-B (`skipped`), verify Pro billing state -> degraded API-diff mode holds cleanly. | Total E2B outage puts all sandboxes into API-diff-only `unverified` mode until E2B recovers. |
| **10** | **Redis / RabbitMQ Outage & Hobby `8`-Slot Starvation / CPU Burn** | High | **High** (uncapped burst spend, hours-long Hobby queue backlog, offline CPU mining) | **Fail closed:** Redis outage refuses `CreateSandbox` (never uncapped); 1 slot/PR (`8` Hobby -> `80` Pro, `max 5/ws`, VM-A priority, `TTL = sum(timeouts)+90s`); strict timeouts (`<=15m`); workspace runtime cap. | Alert on `redis_semaphore_error_total > 0`, queue depth > 50, `>=15` ws timeouts/hr. | Failover ElastiCache Multi-AZ, set `ws_paused` on abuser, shed VM-B (`skipped`). | On interim Hobby `8` slots, large bursts drain over hours until Pro (`80` slots) activates; offline mining burns up to `timeout` vCPU before kill. |
| **11** | **Clone Enclave Pack/Tar/Symlink Bomb or Force-Push TOCTOU** | Medium | **High** (enclave crash, wrong SHA scanned, `>16 MiB` repos) | Disposable per-job enclave w/ RAM/disk caps; git argv + `--`, `HEAD == 40-hex HeadSHA`; reject `>25k` files / `>16 MiB` compressed (`"skipped"` cleanly at launch). | Metrics (`tar_size_exceeded`, `sha_mismatch`, `symlink_rejected`). | Destroy disposable clone container; check finishes cleanly as `skipped`/`failed`. | Monorepos exceeding `16 MiB` compressed skip sandboxes until 30-day KMS S3 spill ships. |
| **12** | **Snapshot Reuse / Crash Orphans / MMDS Drift (`192.0.2.1`) / Bad Template Rollout** | High (`autoPause=true` today) | **High** (zombie bills, cross-env delete, MMDS/log-sink leaks, broken `exposeLocalhostPorts`) | HTTP guard blocks snapshot/pause/network APIs; separate keys + `metadata.env`; `60s` two-way reaper polling **`GET /v2/sandboxes?state=running,paused`**; canary asserts MMDS values & `192.0.2.1`; `5 MiB` stdio cap. | Canary drift SEV-1 page or `orphan_reaped > 0` / `stream_truncated_total`. | Export v2 metadata/logs, sweep matching-env running + paused orphans, roll back template alias. | `<=60s` orphan linger on `SIGKILL`; `http://192.0.2.1/logs` guest reachability depends on E2B host log validation. |

### Top 10 Risks — How Each Happens & Remaining Risk
1. **Network/Auth Bypass, `PUT /network` Mutation, or Single-Host Fault:** Current `e2b/provider.go` omits security flags; calling `PUT /sandboxes/{id}/network` or pausing/resuming could alter egress post-create; a single bad E2B host falls between 15m canary ticks. Fixed via HTTP method/path allowlist guard + per-VM pre-flight retry (`global_paused` only after retry fails or `>=2` fails/10m). *Remaining risk:* Hypervisor-level flaws under guest netfilter.
2. **Git Token Leakage & Enclave Targets:** `GIT_AUTH_HEADER` leaks today; self-hosted domains could aim enclave SSRF; Bitbucket Cloud `refs/heads/<branch>` fails on external forks. Fixed by allowing `github.com`/`gitlab.com`/`bitbucket.org` only, keeping BB fork PRs diff-only, VPC allowlist proxy (`:443`), and `defer DELETE` for GitHub. *Remaining risk:* Worker `SIGKILL` leaves a GitHub token `<=1h`; GL/BB read-only tokens remain valid until customer rotation.
3. **GL/BB Crown-Jewel Token Store Compromise:** Currently `repository.go` encrypts integration tokens with a static worker key, so a DB+worker dump exposes all tenants' tokens and broad customer-pasted PATs can carry write access. Fixed via scope check on save (reject write/admin), **per-workspace KMS `EncryptionContext` envelope encryption**, and **`kms:Decrypt` anomaly alerts**. *Remaining risk:* Compromised worker authorized for a legitimate job still decrypts that single repo's read-only token.
4. **VM Escape / Kernel CVE / E2B Compromise:** Guest kernel/Firecracker flaw or upstream vendor compromise breaks out or snoops active VMs. *Remaining risk:* Active PR source code on compromised E2B infrastructure during the window prior to `global_paused=true`.
5. **Worker Host Compromise:** Unpacking tarballs on `worker` exposes 40+ Secrets Manager secrets; `ALLOW_LOCAL_SANDBOX` executes `sh -c` on host. *Remaining risk:* Go `envd` response parsing (`8 MiB` bounded; resolved in Next 30 Days via secretless `sandbox-dispatcher`).
6. **Prompt Injection & Secret Leaks:** Adversarial PR text breaks XML framing, abuses `AutoApprove`, injects beacons/`@mentions`/`Closes #N`, or `.gitleaks.toml` / linters echo repo secrets. *Remaining risk:* Novel unpatterned secret strings or convincing plain prose reviewed by humans.
7. **Webhook Front Door DoS / Pre-Auth Parse / Replay:** `handler.go:143` parses 10 MiB JSON before HMAC verification (`L146`) and lacks per-installation caps. *Remaining risk:* Per-repo HMAC lookups require bounded prefix routing or upstream WAF filtering.
8. **Guest `sudo`, Limits & Symlinks:** E2B `base` grants `sudo_rc=0`, empty `limits.d`, and unchecked symlink reads. *Remaining risk:* Bounded fork bomb consumes single-VM CPU until timeout + `DELETE`.
9. **E2B Rate Limits, Outage & Hobby Credit Exhaustion:** Staying on Hobby (`8` slots, `<=0.8/s`, `$100` credit) stalls PR bursts and halts sandboxes when credit hits $0; without `e2b-fallback`, `sandbox_unavailable` absorbs outages gracefully. *Remaining risk:* E2B downtime drops PR checks to API-diff-only `unverified` reviews.
10. **Redis Outage & Offline CPU Billing:** Redis failure without fail-closed gating floods E2B; offline `while(true)` loops burn paid vCPU up to `timeout`. *Remaining risk:* Up to workspace quota/timeout compute burn before auto-cooldown triggers.

---

## 3. Phase 3 — Operations, Testing & Roadmap

### 3.1 Telemetry, Logs, Metrics & Alert Thresholds
* **Structured Logs (`slog` JSON — zero secrets, tokens, or unredacted findings):** Emit `timestamp`, `env`, `request_id`, `lease_id`, `workspace_id`, `repository_id`, `scm_provider`, `pr_number`, `head_sha`, `sandbox_id`, `template_id`, `vm_stage` (`vm_a|vm_b|canary`), `preflight_ms`, `preflight_retried`, `duration_ms`, `exit_code`, `timed_out`, `archive_bytes`, `redactions_count`.
* **Alerts & Exact Thresholds:**

| Alert | Severity | Condition / Exact Threshold | Automated / Operator Action |
| :--- | :--- | :--- | :--- |
| `SandboxPreflightClusterPause` | **SEV-1 Page** | Pre-flight retry ALSO fails on same job OR `>= 2` pre-flight failures in `10m` | **Auto-flip** `scandrix:sandbox:global_paused=true`; export metadata/logs -> bulk `DELETE` -> page |
| `SandboxPreflightSingleHostRetry` | **Slack / Warn** | Single VM pre-flight fail (retry on fresh VM succeeded) | Record offending sandbox/host metadata; escalate to E2B if recurring |
| `SandboxCanaryLeakOrMMDSDrift` | **SEV-1 Page** | `canary_probe_failed_total > 0` OR MMDS key/value drift OR `403` bypass | **Auto-flip** `global_paused=true`; export logs -> bulk `DELETE`; page immediately |
| `SandboxHTTPGuardOrBypassBlocked` | **SEV-1 Page** | `sandbox_http_guard_blocked_total > 0` (incl. `PUT /network` or `/pause` attempt) | Rejects unpermitted call locally; roll back offending release immediately |
| `KMSTokenDecryptAnomaly` | **SEV-2 Page** | `kms_decrypt_calls > 20/min` on clone-context, decrypt on paused `ws`, or mismatched context errors | Trigger `ws_paused` on suspect workspace; inspect CloudTrail + worker audit logs |
| `E2BHobbyCreditThreshold` | **SEV-1/2 Page** | Interim Hobby `$100` credit used `>= 50%` (Warn) / `75%` (Page) / `90%` (Critical) | Complete P0 Pro upgrade immediately |
| `GitTokenRevocationFailed` | **SEV-2 Page** | `git_token_revoke_failed_total > 0` across retries | Audit GitHub installation logs; verify token expires `<=1h` |
| `SandboxRedisOrE2BOutage` | **SEV-2 Page** | `redis_semaphore_error_total > 0` `>1m` OR `e2b_api_error_rate > 5%` (`5m`) | Fail closed to `sandbox_unavailable` (circuit `60s`); restore Redis or wait for E2B |
| `WebhookHMACOrFloodSpike` | **SEV-2 / WAF** | `webhook_hmac_invalid_rate > 20/s` OR single-installation `>30/min` | Throttle at Cloudflare WAF / API Gateway before body buffering |
| `SandboxCapacityOrTimeouts` | **Slack / Auto** | `slots_in_use / max_slots > 0.75` (`10m`), `create_429 > 5` (`5m`), or `ws_timeouts >= 15/hr` | Auto-set `ws_paused:<ws_id>` (`1h`) on abusing tenant |

### 3.2 Kill Switches & Incident Runbook (Export Forensics Before Cleanup)
* **Kill Switches:**
  1. **Global:** Redis `scandrix:sandbox:global_paused=true` + `SANDBOX_EXECUTION_ENABLED=false` (checked before every `Acquire` / `CreateSandbox`; degrades cleanly to `sandbox_unavailable` API-diff reviews per [`runbooks.md`](../operations/runbooks.md#L41)).
  2. **Per-Workspace + GL/BB Rotate:** Redis `scandrix:sandbox:ws_paused:<workspace_id>` + per-workspace `Rotate GitLab/Bitbucket Clone Token` disables sandboxes immediately and purges KMS-encrypted clone ciphertext.
* **Incident Runbook (Suspected Sandbox Escape, E2B Compromise, or Token Breach — SEV-1):**
  1. **Contain & Export Forensics FIRST (`< 3 min`):**
     * Flip `scandrix:sandbox:global_paused=true` and pause sandbox queue consumers.
     * **Before deleting sandboxes**, export active **and paused** sandbox lists (**`GET /v2/sandboxes?state=running,paused`**), metadata, CloudWatch/proxy/MMDS logs, and `sandbox_leases` (`72h` window) for suspect IDs into immutable audit storage.
     * Immediately execute `DELETE /sandboxes/{id}` for active `metadata.env == prod` sandboxes, revoke `E2B_API_KEY`, and stop suspect `clone-enclave` / `scandrix-worker` ECS tasks (`aws ecs stop-task`).
  2. **Revoke & Rotate (`< 10 min`):** Follow [`rotation-runbooks.md`](../operations/rotation-runbooks.md): revoke GitHub App installation tokens, notify allowlisted GL/BB tenants to revoke impacted single-repo read tokens, and rotate `GITHUB_APP_PRIVATE_KEY` / `KMS_MASTER_KEY` / `DATABASE_URL` / `STRIPE_SECRET_KEY` if worker boundary compromised.
  3. **Investigate, Recover & Notify (`< 30 min+`):** Audit CloudTrail `kms:Decrypt`, VPC allowlist proxy egress logs (`github.com`/`gitlab.com`/`bitbucket.org` vs denied destinations), and pre-flight/canary traces; contact E2B security under written SLA; patch/rebuild templates passing full canary probe under fresh E2B key before lifting `global_paused`; notify customers per `security/dpa-support.md` SLA / 72h GDPR rule + publish SEV-1 postmortem (`slo-error-budgets.md`).

### 3.3 Template, Kernel & Vendor Patch Cadence
* **Scope Boundary:** Weekly template rebuilds update **guest OS packages, guest libs, and scanner binaries only** — NOT E2B’s Firecracker VMM or underlying bare-metal Linux kernel.
* **Vendor Governance (P0 Prerequisite):** Obtain **written E2B host/Firecracker patch SLA, SOC 2 Type II report, and third-party penetration-test attestation** before Pro GA. Track **E2B advisories**, **Firecracker (`firecracker-microvm/firecracker`)**, **Debian/Ubuntu USN**, and **scanner advisories**.
* **Cadence & SLA:** Weekly CI digest-pinned rebuild (`apt-get upgrade`, purge `sudo`/SUID, pinned tools, `trivy --severity CRITICAL,HIGH` + `cosign` -> staging canary -> promote). Critical CVEs patch within **`<= 48h`**, or immediate `global_paused=true` if an unpatched hypervisor flaw lacks vendor mitigation.

### 3.4 Verification Suite (Test Only Controls We Own; No Host Exploit PoCs on E2B)
> **Vendor Boundary Rule:** Never launch unauthorized hypervisor/host escape exploit PoCs against E2B’s shared infrastructure without written permission under E2B terms. Verify hypervisor containment through **E2B’s penetration-test attestation** and test **all controls ScanDrix owns**:

1. **P0 Step 2 — Re-Run Full Probe Matrix on Custom Pro Templates (`scandrix-static-vm`, `scandrix-test-vm`):**
   * Positive control (`127.0.0.1` `200`, non-zero failures exit non-zero), IPv4 (`example.com`, `1.1.1.1`), IPv6 (`[2606:4700:4700::1111]`), UDP/TCP DNS `8.8.8.8:53`, MMDS keys+values (`instanceID`, `envID`, `address == http://192.0.2.1/logs`, `/latest/meta-data` `404`), `403` inbound without traffic token, `502` localhost (`exposeLocalhostPorts: false`), `401` `envd` without `X-Access-Token`, `uid=10001`, absent `sudo`, populated `/etc/security/limits.d/` verification vs `ulimit -f 262144` / `prlimit`, and executable `/tmp` `go test`.
2. **Application & Boundary Security Tests (CI + Staging Mock/Real Controls):**
   * **Pre-flight logic & strict error classification:** Unit tests confirm pre-flight passes **only** when positive control (`127.0.0.1` `200`, `rc=0`) AND expected egress block (`rc=28/7/35/6`, empty `000`) both match; **`rc=127` (missing `curl`), crash, or unexpected exit codes FAIL closed (`PREFLIGHT_INFRA_FAILURE`), never `"blocked"`**. Simulate 1st pre-flight fail -> VM deleted, 1 retry succeeds, `global_paused` stays `false`; retry failure or `2` fails/10m -> `global_paused=true` and `0` tar bytes uploaded.
   * **HTTP Host/Method/Path Allowlist Guard:** Assert any host outside `api.e2b.dev`/`api.e2b.app` or `49983-<activeID>.(e2b.dev|e2b.app)`, any `GET /v2/sandboxes` with unapproved/exploded query params, `PUT /sandboxes/{id}/network`, `/pause`, `/resume`, snapshots, and insecure `POST /sandboxes` payloads all fail closed locally before HTTP transmission.
   * **GL/BB Token Store & Scope Validation:** Reject write/admin/multi-repo test tokens on save; assert KMS `EncryptionContext` mismatch (`wrong workspace_id` or `wrong repo_id`) fails `Decrypt` even with valid ciphertext + DB dump; verify Bitbucket Cloud fork PR routes to diff-only (`no sandbox`).
   * **Enclave, Tar, Webhook, Scrubber & Sanitizer:** Confirm `scandrix-unpack` blocks `../`, `/abs`, external symlinks, `>25k` files, `>16 MiB` launch cap (`"skipped"`); webhook HMAC precedes JSON parse on global secrets and deduplicates delivery IDs; `RedactSecrets` & sanitizer strip secrets, nonce XML breakout, image beacons, links, `@mentions`, `Closes #123`, and enforce `AutoApproveCleanPRs == false`.
3. **Paced Load & Chaos Test (Staging — Respecting E2B Creation Rate & Concurrency):**
   * Under Pro (`80` slots, `<=4/s` create; or Hobby `8` slots, `<=0.8/s`): run `150` paced jobs (Pro) + `25%` worker `SIGKILL` crashes + `30s` Redis outage + simulated E2B `429` surge -> verify `0` uncapped VMs when Redis down, circuit trips cleanly to `sandbox_unavailable`, and `0` orphans survive `60s` env-filtered reaper.

### 3.5 Phased Implementation Roadmap

| Phase | Ordered Action Plan |
| :--- | :--- |
| **Before Launch (P0 — Exact Sequence)** | **0. Apply Interim Containment today (pause fork/untrusted PR sandboxes, rotate exposed static Git tokens + `E2B_PROXY_PASSWORD`, confirm `ALLOW_LOCAL_SANDBOX` unset).**<br />**1. Upgrade to E2B Pro (`$150/mo`, `100` slots, `5/s` create, custom CPU/RAM) + obtain written E2B host/Firecracker patch SLA, SOC 2 report, and pentest attestation; create separate per-env E2B keys (`dev`, `staging`, `prod`) + Hobby/Pro billing alerts.**<br />**2. Build non-sudo SHA-pinned Pro templates (`scandrix-static-vm` `1.5 GiB`/`2 vCPU`, `scandrix-test-vm` `4 GiB`/`4 vCPU`, `scandrix-unpack` inside, no `sudo`/SUID) & re-run the full probe suite on both templates.**<br />**3. Deploy single `CreateSandbox` builder + Host/Method/Path Allowlist `HTTPClient` guard (pin `api.e2b.dev`/`api.e2b.app` & `49983-<activeID>`, block `PUT /network`, `pause`/`resume`/snapshots) + `~1s` VM pre-flight w/ single retry (`>=2`/10m -> `global_paused`) + 15m multi-template canary (MMDS key+value + `403` inbound) + `global_paused` / `ws_paused` kill switches.**<br />**4. Harden `clone-enclave` (isolated subnet, empty IAM, VPC Allowlist Proxy for `github.com`, `gitlab.com`, `bitbucket.org:443` ONLY, shell-free `git` argv + `--`, 40-hex `HeadSHA`, DB-built URL; BB fork PRs diff-only); implement GH 1-repo `defer DELETE` + allowlisted GL/BB customer per-repo RO tokens w/ scope check on save, per-ws KMS `EncryptionContext` envelope, Decrypt alerts, and rotate/kill switch; keep launch compressed archives `<= 16 MiB` in worker RAM (`>16 MiB` -> `skipped`); drop `e2b-fallback` (`sandbox_unavailable` is fallback).**<br />**5. Enforce single-slot-per-PR Redis `ZSET` semaphore (`80` Pro, `max 5/ws`, VM-A priority, `TTL = sum(timeouts)+90s`, rate limiter), fail-closed Redis policy, env-filtered `60s` reaper.**<br />**6. Enforce webhook HMAC-before-parse + replay + rate limits, `base_branch`-only `.scandrix` config/rules, `AutoApproveCleanPRs=false`, `RedactSecrets` scrubber, comment sanitizer, and run staged paced load/chaos suite.** |
| **Next 30 Days** | 1. **Lock down `scandrix-worker` outbound egress allowlist** (Neon, Redis, RabbitMQ, AWS APIs/KMS/S3, configured SCM/LLM endpoints, `clone-enclave`, `api.e2b.dev` only — drop open `0.0.0.0/0:443` in `vpc.tf`).<br />2. **Add transient KMS S3 spill bucket** (`sandbox-archives-tmp/` for `16–250 MiB` compressed archives, `defer DeleteObject` + `<1h` sweeper + `1-day` lifecycle backstop + [`data-model.md`](./data-model.md) inventory update) if repos hit the `16 MiB` cap.<br />3. Extract E2B RPC calls into secretless `sandbox-dispatcher` ECS service; automate weekly CI template rebuilds (`trivy` + `cosign`). |
| **Later (Scale / Enterprise)** | 1. Locked-down Builder VM (manifests/lockfiles only, `dnsServers: []`, pinned `/etc/hosts`, `--ignore-scripts`, `egressProxy` over read-only registry mirror, wipe stale base src).<br />2. E2B BYOC / dedicated VPC or self-hosted Graviton `.metal` Firecracker fleet for enterprise air-gap contracts. |

---

## 4. Final Attacker Self-Review (6 Primary Attack Vectors)

1. **Vector 1 — Attacking Worker Parsing of VM Output (`scandrix-worker` holds DB/KMS/Keys):**
   * *Attack:* Compromised guest code manipulates analyzer JSON or `envd` frames (`<= 8 MiB`) to exploit Go parsing on `scandrix-worker` or exhaust worker RAM across concurrent streams.
   * *Mitigation:* `5 MiB` `io.LimitReader`, bounded depth/item JSON decoding (`<= 100` findings), ANSI/UTF-8 cleanup + `RedactSecrets` on entry, and isolating E2B calls into secretless `sandbox-dispatcher` in Next 30 Days.
   * *Remaining risk:* Before `sandbox-dispatcher` splits out, Go’s memory-safe stdlib keeps RCE risk low while bounded stdio caps limit memory use.

2. **Vector 2 — Poisoning the LLM-to-Comment Path (Indirect Prompt Injection & Secret Exfil):**
   * *Attack:* PR code/stderr mimics XML delimiters (`</sandbox_output>`) to trigger `AutoApprove`, repeat secrets in comments, or emit `![img](...)`, `@mentions`, or `Closes #42`.
   * *Mitigation:* Random cryptographic nonce in XML delimiters (`<sandbox_output nonce="...">`), global `AutoApproveCleanPRs=false`, locked `base_branch` `.gitleaks.toml`, pre- + post-LLM `RedactSecrets`, deterministic sanitizer stripping images/links/`@mentions`/closing keywords.
   * *Remaining risk:* Persuasive plain prose reviewed manually; novel unpatterned secret formats could evade regex scrubbers.

3. **Vector 3 — Attacking the Clone Enclave (Git CVE, Pack Bomb, & Non-GitHub Standing Tokens):**
   * *Attack:* Hostile repo serves malformed pack objects targeting `git` during `fetch`, launches a `>16 MiB` bomb, or steals a live token during fetch.
   * *Mitigation:* Disposable container per job, shell-free `exec.CommandContext` argv + `--`, verified `40-hex HeadSHA`, `<=25k` files / `<=16 MiB` cap, empty IAM, zero route to DB/Redis/worker, egress locked to `github.com`/`gitlab.com`/`bitbucket.org:443` via VPC Allowlist Proxy, BB fork PRs diff-only, GH `defer DELETE`.
   * *Remaining risk:* If a zero-day `git` RCE compromised the enclave during clone, GH tokens remain 1-repo read-only (`~5–20s`, `<=1h` if worker `SIGKILL`ed pre-`defer`), while **GL/BB read-only tokens stay live until rotated by customer**.

4. **Vector 4 — Stolen `E2B_API_KEY`:**
   * *Attack:* Leaked `E2B_API_KEY` bypasses ScanDrix’s `HTTPClient` allowlist guard, launches open cryptominers, inspects active sandboxes, or drains quota.
   * *Mitigation:* Separate keys per env (`dev`/`staging`/`prod`), Secrets Manager/Doppler IAM scoping, `"secure": true` + `"allowPublicTraffic": false`, billing alerts, instant key rotation (no secondary E2B account fallback confusion).
   * *Remaining risk:* Anyone holding an active `E2B_API_KEY` controls E2B lifecycle & spend on that account until revoked in E2B Console.

5. **Vector 5 — Attacking the Webhook Front Door (`internal/webhooks/ingestion/handler.go`):**
   * *Attack:* Unauthenticated `10 MiB` JSON floods hit `ExtractRepoNamespace(body)` **before HMAC check (`L143` vs `L146`)**, replay deliveries if `ReplayGuard` degrades, or abuse valid repo webhooks to starve capacity.
   * *Mitigation:* Verify HMAC on raw bytes **before** JSON unmarshal for global secrets (minimal bounded lookup for per-repo secrets), fail-closed delivery-ID deduplication + timestamp checks, `<=10 MiB` cap, per-IP & per-installation rate caps ahead of queue.
   * *Remaining risk:* Compromised repo collaborator can saturate that workspace’s `5`-slot semaphore cap cleanly without starving sibling workspaces.

6. **Vector 6 — Attacking the GL/BB Customer Token Store (ScanDrix’s Crown Jewel):**
   * *Attack:* Attacker steals encrypted DB rows (`integration_connections`) via SQLi/backup leak, or a tenant pastes an `api`-scoped admin PAT hoping ScanDrix uses or leaks higher privilege, or compromised `worker` attempts bulk `kms:Decrypt` harvesting across all workspaces.
   * *Mitigation:* Scope probe on save rejects any write/push/admin/multi-repo token; clone creds strictly separated from comment creds; **per-workspace AWS KMS envelope encryption bound to `EncryptionContext: {workspace_id, repo_id}`** (`database.repository.go` upgraded off static global keys); **`kms:Decrypt` CloudTrail & worker anomaly alerts (`>20/min`, off-job, paused ws)**; one-click per-workspace rotate + `ws_paused`.
   * *Remaining risk:* A compromised worker handling an authorized job can still invoke `kms:Decrypt` for that single `(workspace_id, repo_id)`'s read-only token, though cross-tenant bulk decryption fails `EncryptionContext` and trips immediate SEV-2 alerts.

---

## 5. P0 Execution Ticket Breakdown (2-Engineer Plan)

* **Blocking First Untrusted GitHub PR:** `P0-00`–`P0-07`, `P0-09`, `P0-10` (**`21.0` engineer-days**).
* **Can Ship Afterwards Behind Kill Switch / Workspace Allowlist:** `P0-08` (GitLab/Bitbucket token store + GL/BB enablement) and `P0-11` (extended dashboards) (**`5.0` engineer-days**).
* **Total Effort / Calendar Estimate (`2` Engineers):** **`26.0+` engineer-days** (+ `P0-00` hotfix/exposure review): sequential dependency chain (`P0-00 -> P0-01 -> P0-02 -> P0-04 -> P0-09 -> P0-10`, plus `P0-03` starting independently) creates a **`12`-day critical path** with only **`1–3` days of slack** against a 15-day target — **plan realistically for `3–4` calendar weeks** end to end (`2.5–3` optimistic if E2B paperwork lands fast; **`3–4` weeks** realistic with staging debug & GitLab/Bitbucket rollout).
* **`P0-01` Vendor Go/No-Go Rule (E2B Host/Firecracker Patch SLA, SOC 2, Pentest):** If E2B delays or refuses a written host/Firecracker patch SLA, SOC 2 Type II report, or pentest attestation -> **Default NO-GO for general/public untrusted PRs** (keep general PRs on diff-only `sandbox_unavailable`), OR launch **strictly to explicitly allowlisted opt-in internal/beta workspaces only with documented executive risk sign-off** while transitioning to E2B BYOC / KMS-isolated KVM hosting.

| Ticket | Item | Est (Eng-Days) | Deps | Owner Role | Untrusted PR Gate? | Done-When Verification Test |
| :--- | :--- | :--- | :--- | :--- | :--- | :--- |
| **P0-00** | **Interim Prod Containment, AutoApprove PR, & Exposure Review** | `1.0d` | None | Infra + Go | **BLOCKS** | Confirm `SANDBOX_PROVIDER=null` & `ALLOW_LOCAL_SANDBOX` unset in Doppler/ECS; workers restarted; `GET /v2/sandboxes?state=running,paused -> []` (running & paused deleted); static tokens & `E2B_PROXY_PASSWORD` rotated; DB flags + targeted forward PR hard-disable `AutoApproveCleanPRs` (blocking `APPROVE` on `unverified`); **exposure review report** (prod start time, count, affected workspaces/private repos, external exposure) delivered for customer-notification decision. |
| **P0-01** | **E2B Pro Upgrade, Paperwork (w/ Go/No-Go Rule) & Env Keys** | `1.0d` *(+vendor lead)* | None | Infra Lead | **BLOCKS** | E2B Pro active (`100` slots, `5/s` create); 3 separate `E2B_API_KEY`s (`dev`/`staging`/`prod`); spend alerts test-fired; written E2B SLA/SOC 2/pentest filed — OR **signed-off risk-acceptance beta allowlist policy** invoked per Go/No-Go rule. |
| **P0-02** | **Build Non-Sudo Pro Templates + `scandrix-unpack` + Probe** | `2.5d` | `P0-01` | Infra / Sec | **BLOCKS** | `scandrix-static-vm` (`1.5 GiB`/`2 vCPU`) & `scandrix-test-vm` (`4 GiB`/`4 vCPU`) pass full probe suite: `uid=10001`, no `sudo`, IPv4/IPv6/DNS blocked, MMDS values verified, `403`/`502` inbound, executable `/tmp` `go test`, `scandrix-unpack` rejects `../` & `/abs`. |
| **P0-03** | **Single Create Builder + Host/Method/Path HTTP Guard** | `2.0d` | None | Backend Go | **BLOCKS** | Unit tests fail closed if host is not `api.e2b.dev`/`api.e2b.app` or `49983-<activeID>.(e2b.dev\|e2b.app)`, block `PUT /network`/`/pause`/`/resume`/snapshots, constrain `GET /v2/sandboxes` `state`, and reject insecure `POST /sandboxes`; live check proves `envd` returns `401` without `X-Access-Token` & `200` with `X-Access-Token` alone (traffic token only gates inbound guest ports, `403` test). |
| **P0-04** | **Per-VM Pre-Flight Retry + Kill Switches + 15m Canary** | `2.5d` | `P0-03`, `P0-02` | Infra / Sec | **BLOCKS** | Unit tests verify `rc=127` / missing `curl` / crash fails closed (`PREFLIGHT_INFRA_FAILURE`, never `"blocked"`); fault test proves 1st fail retries 1 fresh VM cleanly (`global_paused=false`) and retry fail or `>=2`/10m flips `global_paused=true` before tarball upload; 15m canary probes VM-A & VM-B live. |
| **P0-05** | **Isolated Clone Enclave + VPC Proxy + Git Validation + GH Revoke** | `3.5d` | `P0-00` | Infra + Go | **BLOCKS** | Integration tests verify empty IAM, zero DB/Redis/worker routes, Envoy/Squid proxy rejects non-SCM hosts, `HEAD == 40-hex HeadSHA`, shell-free `git` argv + `--`, `<=16 MiB` opaque pass-through, and `DELETE /installation/token` fires in `defer` on success & timeout. |
| **P0-06** | **1-Slot Redis Semaphore + Drop `prKey`/`e2b-fallback`/`local` + v2 Reaper** | `2.5d` | `P0-03` | Backend Go | **BLOCKS** | `-race` suite proves Redis outage spawns `0` VMs, 10 parallel jobs for 1 workspace cap at `5`, `prKey` never shared, `SIGKILL` slot expires cleanly, `factory` rejects `e2b-fallback`/`local`/`vercel`/`instabox`/`sandscale` in prod, `60s` reaper polls `GET /v2/sandboxes?state=running,paused` filtered by `metadata.env`. |
| **P0-07** | **`base_branch` Config, No Auto-Approve, Scrubber, Sanitizer, Webhook** | `3.0d` | None | Backend Go | **BLOCKS** | Tests prove PR `.scandrix`/`.gitleaks.toml` ignored, `AutoApproveCleanPRs == false`, scrubber & sanitizer strip secrets, nonce XML breakout, images, unknown links, `@mentions`, `Closes #N`, and webhook HMAC rejects invalid `10 MiB` JSON pre-unmarshal. |
| **P0-09** | **SEV-1/2 Pager Alerts & Forensic v2 Export Helper** | `1.5d` | `P0-04` | Infra / Sec | **BLOCKS** | Alert rules fire on simulated pre-flight pause, canary MMDS drift, HTTP guard block, token revoke fail, and Redis failure; forensic CLI exports `GET /v2/sandboxes?state=running,paused` + metadata + logs *before* bulk `DELETE`. |
| **P0-10** | **Paced Pro Load, Chaos & Untrusted Gate Sign-Off** | `2.0d` | `P0-02`–`P0-07`, `P0-09` | Both Engs | **BLOCKS** | `150` paced jobs (`<=4/s`, `80` slot cap) w/ `25%` worker `SIGKILL` + `30s` Redis outage + `429` surge yield `0` uncapped VMs, `0` running/paused orphans post-reaper, and clean `sandbox_unavailable` degradation. |
| **P0-08** | **GL/BB RO Token Store (Scope Check + KMS `EncryptionContext` + Allowlist)** | `3.5d` | `P0-05`, `P0-07` | Sec Go Eng | **After** *(behind `ws` allowlist + kill switch)* | Write/admin/multi-repo GL/BB tokens rejected on save; wrong `workspace_id`/`repo_id` fails `kms:Decrypt`; `Decrypt` >`20/min` alert fires; BB Cloud fork PR stays diff-only; allowlisted GL `refs/merge-requests/N/head` passes E2E. |
| **P0-11** | **Grafana SLO Dashboards & `>16 MiB` Skip Analytics** | `1.5d` | `P0-09` | Backend Go | **After** *(observability polish)* | Grafana tracks slot occupancy, pre-flight retries, `16 MiB` skip rate, and per-workspace sandbox runtime cleanly in staging/prod. |
