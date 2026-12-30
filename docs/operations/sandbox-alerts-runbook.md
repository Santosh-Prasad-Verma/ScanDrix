# Sandbox Alerts & Incident Runbook

Companion runbook for `deploy/observability/sandbox-alerts.yml`, extracted from the retired `docs/architecture/sandbox-security-design.md` (Sections 3.1 and 3.2).

## Alert Thresholds

| Alert | Severity | Condition / Threshold | Operator Action |
| :--- | :--- | :--- | :--- |
| `SandboxPreflightClusterPause` | **SEV-1** | Pre-flight retry fails or `scandrix_sandbox_global_paused == 1` | Confirm `scandrix:sandbox:global_paused=true`; export metadata/logs before deleting sandboxes |
| `SandboxPreflightSingleHostRetry` | **Warning** | Single VM pre-flight failed and recovered on retry | Record sandbox/host metadata; escalate to provider if recurring |
| `SandboxCanaryLeakOrMMDSDrift` | **SEV-1** | `scandrix_sandbox_canary_probes_total{status!="pass"} > 0` (20m) | Pause dispatch via `global_paused=true`; export logs before cleanup |
| `SandboxHTTPGuardOrBypassBlocked` | **SEV-1** | `scandrix_sandbox_http_guard_blocked_total > 0` (5m) | Reject unpermitted call; roll back offending release |
| `KMSTokenDecryptAnomaly` | **SEV-2** | `scandrix_kms_decrypt_anomalies_total > 0` (5m) | Pause suspect workspace via `ws_paused:<workspace_id>`; audit decrypt logs |
| `GitTokenRevocationFailed` | **SEV-2** | `scandrix_git_token_revoke_failures_total > 0` (5m) | Audit GitHub App installation logs and confirm token TTL expiry |
| `E2BHobbyCreditThreshold` | **SEV-1/2** | `scandrix_sandbox_e2b_credit_used_ratio >= 0.75` | Top up or upgrade provider plan |
| `SandboxRedisOrE2BOutage` | **SEV-2** | Redis semaphore errors > 0 (1m) or E2B 5xx/err > 5% (5m) | Fail closed to `sandbox_unavailable`; restore Redis or wait for provider recovery |
| `WebhookHMACOrFloodSpike` | **Warning** | HMAC invalid > 20/s or rate-limited > 30/min per provider | Throttle at edge/WAF before body buffering |
| `SandboxCapacityOrTimeouts` | **Warning** | Slot utilization > 75% (10m) or E2B 429 > 5 (5m) | Throttle or pause abusing workspace via `ws_paused:<workspace_id>` |

## Kill Switches

1. **Global:** Set Redis `scandrix:sandbox:global_paused=true` and `SANDBOX_EXECUTION_ENABLED=false` (degrades gracefully to API-diff-only `sandbox_unavailable` reviews; see `docs/operations/runbooks.md`).
2. **Per-Workspace:** Set Redis `scandrix:sandbox:ws_paused:<workspace_id>` and rotate any affected GitLab/Bitbucket clone tokens to purge KMS-encrypted clone ciphertext.

## Incident Runbook (SEV-1)

1. **Contain & Export Forensics First (`< 3 min`):**
   - Flip `scandrix:sandbox:global_paused=true` and pause sandbox queue consumers.
   - Before deleting sandboxes, export active and paused sandbox metadata (`GET /v2/sandboxes?state=running,paused`), proxy/MMDS logs, and recent `sandbox_leases` (`72h` window) to immutable audit storage.
   - Delete active production sandboxes, revoke `E2B_API_KEY`, and stop suspect `clone-enclave` / `scandrix-worker` tasks.
2. **Revoke & Rotate (`< 10 min`):**
   - Follow `docs/operations/rotation-runbooks.md` to revoke GitHub App installation tokens, notify affected GitLab/Bitbucket tenants to revoke read tokens, and rotate worker secrets if the worker boundary was compromised.
3. **Investigate & Recover:**
   - Audit KMS decrypt telemetry, clone egress-proxy logs, and canary traces.
   - Rebuild templates and pass canary probes under a fresh API key before lifting `global_paused`.
   - Follow `docs/security/INCIDENT_RESPONSE.md` for disclosure timelines and postmortem steps.
