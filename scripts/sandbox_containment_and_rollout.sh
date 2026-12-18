#!/usr/bin/env bash
set -euo pipefail

# P0-00 / P0-01 / P0-02 Operator Containment, E2B Pro Upgrade, & Template Rollout Checklist
# Safe by design: prints masked status only, NEVER prints secret values, and requires explicit flags
# before executing destructive cleanup or Terraform apply against live environments.

DOPPLER_PROJECT="${DOPPLER_PROJECT:-scandrix}"
TARGET_ENV="${TARGET_ENV:-prd}"
OUT_DIR="${OUT_DIR:-./forensics-$(date -u +%Y%m%dT%H%M%SZ)}"

echo "=== ScanDrix Sandbox Security Rollout Check (project=${DOPPLER_PROJECT}, config=${TARGET_ENV}) ==="

echo "[1/6] Checking Doppler presence (keys only — never values)..."
if command -v doppler >/dev/null 2>&1; then
  for key in SANDBOX_PROVIDER ALLOW_LOCAL_SANDBOX E2B_API_KEY E2B_PLAN E2B_TEMPLATE_STATIC_ID E2B_TEMPLATE_TEST_ID CLONE_ENCLAVE_URL CLONE_ENCLAVE_SHARED_SECRET SCANDRIX_ALLOWED_LINK_HOSTS DATABASE_URL; do
    if doppler secrets get "${key}" --project "${DOPPLER_PROJECT}" --config "${TARGET_ENV}" --plain --no-check-version </dev/null >/dev/null 2>&1; then
      echo "  - ${key}: SET"
    else
      echo "  - ${key}: MISSING"
    fi
  done
else
  echo "  ! doppler CLI not installed; inspect AWS ECS task definitions / secret manager directly."
fi

echo
echo "[2/6] P0-00 Interim Containment & Exposure Review (Run before unpausing untrusted/fork PRs):"
echo "  a) Confirm SANDBOX_PROVIDER=null and ALLOW_LOCAL_SANDBOX is UNSET in prod/stg Doppler + running ECS task defs."
echo "  b) Run read-only DB exposure report (requires DATABASE_URL):"
echo "       go run ./cmd/sandbox-forensics -exposure-report"
echo "  c) Export running & paused E2B /v2/sandboxes + leases BEFORE deleting:"
echo "       go run ./cmd/sandbox-forensics -env=production -include-leases -out-dir=\"${OUT_DIR}\""
echo "     Then purge ALL running & paused legacy sandboxes:"
echo "       go run ./cmd/sandbox-forensics -env=production -include-leases -out-dir=\"${OUT_DIR}\" -confirm-delete"
echo "  d) Rotate any static PATs/OAuth secrets previously injected into legacy sandboxes + E2B_PROXY_PASSWORD."

echo
echo "[3/6] P0-01 E2B Pro Upgrade & Per-Env Keys:"
echo "  - Upgrade E2B Dashboard Billing from Hobby -> Pro (100 concurrent slots, 5 creates/s, custom CPU/RAM)."
echo "  - Issue 3 isolated E2B_API_KEYs (dev / stg / prd) and configure monthly credit spend alerts."
echo "  - Obtain written E2B host/Firecracker patch SLA, SOC 2 report, and pentest attestation."
echo "  - In Doppler (${TARGET_ENV}): set E2B_PLAN=pro, ENVIRONMENT=production (or staging)."

echo
echo "[4/6] P0-02 Non-Sudo Hardened VM-A (scandrix-static-vm) & VM-B (scandrix-test-vm) Build:"
echo "  - Ensure e2b SDK / E2B_API_KEY for the target Pro account is active, then run (with e2b + tsx):"
echo "      npx --yes tsx e2b-sandbox/build.ts"
echo "    (Also verify container builds: docker build -f docker/sandbox.Dockerfile . && docker build -f docker/test-vm.Dockerfile .)"
echo "  - Set returned IDs into Doppler + GitHub Secrets:"
echo "      E2B_TEMPLATE_STATIC_ID=<scandrix-static-vm ID>"
echo "      E2B_TEMPLATE_TEST_ID=<scandrix-test-vm ID>"
echo "      E2B_TEMPLATE_ID=<scandrix-static-vm ID>"
echo "  - Probe BOTH custom templates end-to-end (positive control, IPv4/DNS/IPv6 egress, MMDS, uid=10001, no sudo, exec /tmp, ulimit -f 262144):"
echo "      go run ./cmd/canary -probe-templates"

echo
echo "[5/6] P0-05 Enclave + Infra Deploy & Verification:"
echo "  - Build & push clone-enclave image via .github/workflows/ci.yml or clone-enclave workflow."
echo "  - Validate & apply Terraform with proxy allowlist task enabled:"
echo "      terraform -chdir=infra/terraform fmt -check -recursive"
echo "      terraform -chdir=infra/terraform validate"
echo "      terraform -chdir=infra/terraform plan"
echo "  - Set CLONE_ENCLAVE_URL, CLONE_ENCLAVE_SHARED_SECRET, AWS_KMS_KEY_ID, SCANDRIX_ALLOWED_LINK_HOSTS in Doppler."

echo
echo "[6/6] P0-06/07/08/10 Unpausing Gate:"
echo "  - Verify GitLab/Bitbucket customer workspaces remain diff-only by default (gl_bb_sandbox_enabled=false)"
echo "    and opted-in workspaces configure per-repo KMS-bound read-only tokens via Settings -> Git."
echo "  - Run staging chaos & 150-job paced test before flipping SANDBOX_PROVIDER=e2b:"
echo "      ./tests/load/sandbox_paced_chaos.sh"
