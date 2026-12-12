# Comprehensive Edge-Case Testing, Fuzzing & Security Hardening Plan

> **For Claude / Antigravity:** REQUIRED SUB-SKILL: Use TDD workflow to implement this plan package-by-package.

**Goal:** Remediate all hardcoded secret fallbacks and security bypasses, resolve panic/crash vulnerabilities in the queue worker and diff parser, and expand test coverage across the codebase with native Go fuzz testing (`testing.F`), high-concurrency race tests, and extensive edge-case permutation matrices.

**Architecture:**
- **Zero-Secret Baseline**: Remove in-code fallbacks in `internal/ci/ci_token_service.go` and `internal/config/config.go`. Enforce startup validation with descriptive errors.
- **SSRF Defenses**: Harden `internal/netguard/` to always block cloud metadata and private IP ranges across all schemes (including HTTPS), resolve hostnames to detect DNS rebinding/nip.io evasions, and handle IPv4-mapped IPv6 and alternative IP notations.
- **Queue Fault Tolerance**: Add panic recovery and idempotent channel closure (`sync.Once`) to `internal/queue/resilience.go`.
- **Fuzzing & Edge Cases**: Add Go native fuzzing (`testing.F`) to `internal/review/diff/`, `internal/netguard/`, `internal/pathguard/`, and `internal/ci/` capable of millions of executions per run.

**Tech Stack:** Go 1.24+, `testing`, `testing/fuzz`, `sync`, `net`, `net/http/httptest`.

---

## Task 1: Fix Hardcoded Secret Fallback in CI Token Service

**Files:**
- Modify: `internal/ci/ci_token_service.go:50-60`
- Modify: `internal/cli/cmd/ci.go:189-195`
- Test: `internal/ci/ci_token_service_test.go`

**Step 1: Write tests for empty/invalid signing keys and token fuzzing**
Add tests asserting that:
- `NewCITokenService("")` returns an error.
- `NewCITokenService("short")` (< 32 bytes) returns an error.
- `FuzzValidateCIToken(f *testing.F)` feeds mutated tokens to ensure no panics.
- Concurrent issuance and validation across 50 goroutines runs without race conditions.

**Step 2: Run test to verify failure**
Run: `go test -v ./internal/ci/...`
Expected: Fail because `NewCITokenService` currently returns `*CITokenService` without error checking.

**Step 3: Update `NewCITokenService` implementation**
Refactor `NewCITokenService(secretKey string) (*CITokenService, error)` to:
- Reject empty or whitespace-only keys.
- Enforce a minimum key length of 32 bytes.
- Update callers in `internal/cli/cmd/ci.go` to handle error properly.

**Step 4: Run tests to verify they pass**
Run: `go test -race -v ./internal/ci/...`
Expected: PASS

---

## Task 2: Remediate Config Default Credentials & Startup Checks

**Files:**
- Modify: `internal/config/config.go:300-305, 430-440`
- Test: `internal/config/config_test.go`

**Step 1: Write test for production configuration validation**
Verify that in `EnvProduction` or `EnvStaging`, missing `RABBITMQ_URL` or default guest credentials trigger validation failure.

**Step 2: Update `config.go`**
- In `internal/config/config.go`, ensure default guest credentials are only populated if `appEnv` is development or testing.
- In production/staging, fail validation if `RABBITMQ_URL` is empty or contains default guest credentials.

**Step 3: Run tests to verify**
Run: `go test -v ./internal/config/...`
Expected: PASS

---

## Task 3: Fix NetGuard SSRF Vulnerability & Add Fuzz Testing

**Files:**
- Modify: `internal/netguard/netguard.go`
- Test: `internal/netguard/netguard_test.go`

**Step 1: Write failing tests for HTTPS metadata and DNS rebinding**
- Test `https://169.254.169.254/` must be rejected by default.
- Test `https://metadata.google.internal/` must be rejected by default.
- Test IPv4-mapped IPv6 `https://[::ffff:127.0.0.1]/` must be rejected.
- Test `https://127.0.0.1.nip.io/` (DNS resolving to loopback) must be rejected when `BlockPrivateNetworks` is enabled.
- Add `FuzzNetGuardValidate(f *testing.F)`.

**Step 2: Run test to verify failures**
Run: `go test -v ./internal/netguard/`
Expected: Fail on `https://169.254.169.254/` and DNS resolving to loopback.

**Step 3: Update `netguard.go` implementation**
- Always block known cloud metadata IPs (`169.254.169.254`, `100.100.100.200`, `fd00:ec2::254`, `metadata.google.internal`) regardless of scheme.
- When `BlockPrivateNetworks` is set, perform hostname DNS lookup (`net.LookupIP`) and verify all returned addresses against private, loopback, and link-local ranges.
- Normalize and parse IPv4-mapped IPv6 addresses.

**Step 4: Run tests and fuzzing**
Run: `go test -race -v ./internal/netguard/...`
Run: `go test -fuzz=FuzzNetGuardValidate -fuzztime=5s ./internal/netguard/`
Expected: PASS

---

## Task 4: Fix Queue Worker Panic Crashes & Double Stop Deadlock

**Files:**
- Modify: `internal/queue/resilience.go:15-35, 95-130`
- Test: `internal/queue/resilience_test.go`

**Step 1: Write failing tests for handler panic and double stop**
- `TestResilientConsumer_HandlerPanic`: Handler throws `panic("unexpected memory corruption")`. Consumer must recover, log error, NACK the delivery without crashing.
- `TestResilientConsumer_DoubleStop`: Calling `consumer.Stop()` twice concurrently or sequentially must not panic.
- `TestResilientConsumer_PoisonPill`: Deliveries exceeding max retry threshold must be routed to DLQ.

**Step 2: Run test to verify failures**
Run: `go test -v ./internal/queue/ -run TestResilientConsumer_HandlerPanic`
Expected: FAIL / Panic crash.

**Step 3: Update `resilience.go`**
- Add `recover()` inside worker goroutine to safely catch panics and NACK the message.
- Use `sync.Once` for `consumer.Stop()` to ensure `close(rc.stopChan)` happens exactly once.
- Protect worker dispatch state with mutex.

**Step 4: Run tests with race detection**
Run: `go test -race -v ./internal/queue/...`
Expected: PASS

---

## Task 5: Add Fuzz Testing & Malformed Edge-Case Tests to Diff Parser

**Files:**
- Modify: `internal/review/diff/parser.go`
- Test: `internal/review/diff/parser_test.go`

**Step 1: Write test cases for malformed diffs and native fuzzing**
- Add `FuzzParseUnifiedDiff(f *testing.F)` with a corpus of standard diffs, empty diffs, binary diffs, and malformed chunks.
- Add `TestParseUnifiedDiff_EdgeCases`:
  - Enormous line numbers (integer overflow test).
  - Truncated diffs (EOF mid-hunk).
  - Malformed hunk lines missing `+`, `-`, or ` `.
  - Binary files with null bytes.
  - CRLF vs LF mixed line endings.
  - Diffs exceeding `MaxDiffLines` and `MaxTotalHunks`.

**Step 2: Update `parser.go` for robust integer parsing**
- Ensure `strconv.Atoi` checks bounds and handles potential integer overflow or negative numbers gracefully.
- Ensure state reset on EOF or corrupted headers.

**Step 3: Run tests and fuzzing**
Run: `go test -race -v ./internal/review/diff/...`
Run: `go test -fuzz=FuzzParseUnifiedDiff -fuzztime=10s ./internal/review/diff/`
Expected: PASS

---

## Task 6: Add Fuzz Testing & Unicode/Symlink Edge Cases to PathGuard

**Files:**
- Test: `internal/pathguard/pathguard_test.go`

**Step 1: Add `FuzzPathGuard(f *testing.F)` and edge-case suites**
- Test null byte injection in paths (`foo\x00bar`).
- Test deeply nested directory traversals.
- Test Unicode normalization and multi-byte paths.
- Test Windows backslash path separators on Linux.

**Step 2: Run tests and fuzzing**
Run: `go test -race -v ./internal/pathguard/...`
Run: `go test -fuzz=FuzzPathGuard -fuzztime=5s ./internal/pathguard/`
Expected: PASS

---

## Task 7: Run Full Test Suite & Validation
- Run `go test -race ./...` on all modified packages.
- Run secret scanner verification to confirm zero hardcoded secrets remain.
