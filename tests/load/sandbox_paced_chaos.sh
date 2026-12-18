#!/usr/bin/env bash
# tests/load/sandbox_paced_chaos.sh
# Staging-only P0-10 paced E2B sandbox load & chaos verification runner.
# Enforces <=4 creates/sec pacing and refuses to target production environments.
#
# Required env (read from operator environment / Doppler; never printed or stored):
#   STAGING_API_URL        https://staging-api.example.com
#   GITHUB_WEBHOOK_SECRET  HMAC secret for staging webhook signing (or use STAGING_REVIEW_TOKEN)
#
# Optional env:
#   E2B_ENV                must be "staging" (refuses "production")
#   PR_BURST_COUNT         total webhook/sandbox dispatches (default: 150)
#   CREATE_PACE_PER_SEC    max dispatches per second <=4    (default: 4)
#   STAGING_REPO_FULLNAME  owner/repo for signed test dispatches
set -euo pipefail

E2B_ENV="${E2B_ENV:-staging}"
if [ "$E2B_ENV" = "production" ] || [ "$E2B_ENV" = "prod" ]; then
  echo "REFUSING to run sandbox chaos load test against production environment (E2B_ENV=$E2B_ENV)" >&2
  exit 2
fi

STAGING_API_URL="${STAGING_API_URL:-}"
if [ -z "$STAGING_API_URL" ]; then
  echo "Missing STAGING_API_URL (set staging API base URL; never point at production)" >&2
  exit 2
fi

case "$STAGING_API_URL" in
  *app.scandrix.dev*|*api.scandrix.dev*|*prod*)
    echo "REFUSING potentially production URL in STAGING_API_URL: $STAGING_API_URL" >&2
    exit 2
    ;;
esac

PR_BURST_COUNT="${PR_BURST_COUNT:-150}"
CREATE_PACE_PER_SEC="${CREATE_PACE_PER_SEC:-4}"
if [ "$CREATE_PACE_PER_SEC" -gt 4 ] || [ "$CREATE_PACE_PER_SEC" -lt 1 ]; then
  echo "CREATE_PACE_PER_SEC must be between 1 and 4 to respect E2B Pro 5/sec limit (got $CREATE_PACE_PER_SEC)" >&2
  exit 2
fi

command -v curl >/dev/null 2>&1 || { echo "curl required"; exit 2; }
command -v openssl >/dev/null 2>&1 || { echo "openssl required"; exit 2; }
command -v python3 >/dev/null 2>&1 || { echo "python3 required"; exit 2; }

if [ "${DRY_RUN:-0}" != "1" ]; then
  if [ -z "${GITHUB_WEBHOOK_SECRET:-}" ]; then
    echo "Missing GITHUB_WEBHOOK_SECRET (or set DRY_RUN=1 to validate harness without sending)" >&2
    exit 2
  fi
  if ! curl -fsS -m 5 "${STAGING_API_URL%/}/livez" >/dev/null; then
    echo "Staging API unreachable at ${STAGING_API_URL%/}/livez" >&2
    exit 2
  fi
fi

delay_sec="$(python3 -c "print(f'{1.0/float(${CREATE_PACE_PER_SEC}):.4f}')")"
repo_name="${STAGING_REPO_FULLNAME:-acme-staging/sandbox-canary}"
sha="aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
base_sha="bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"

echo "P0-10 Staging Sandbox Chaos Plan:"
echo "  target=${STAGING_API_URL%/} env=$E2B_ENV count=$PR_BURST_COUNT pace=${CREATE_PACE_PER_SEC}/s (${delay_sec}s interval)"

accepted=0
rejected=0
for i in $(seq 1 "$PR_BURST_COUNT"); do
  delivery_id="p0-10-${E2B_ENV}-$(date +%s)-${i}"
  payload="$(printf '{"action":"opened","number":%d,"installation":{"id":999999},"pull_request":{"title":"P0-10 chaos probe %d","head":{"sha":"%s","ref":"chaos-%d"},"base":{"sha":"%s","ref":"main"},"user":{"login":"staging-bot"}},"repository":{"full_name":"%s","private":false}}' "$i" "$i" "$sha" "$i" "$base_sha" "$repo_name")"

  if [ "${DRY_RUN:-0}" = "1" ]; then
    accepted=$((accepted + 1))
    continue
  fi

  sig="sha256=$(printf '%s' "$payload" | openssl dgst -sha256 -hmac "$GITHUB_WEBHOOK_SECRET" -hex | awk '{print $NF}')"
  code="$(curl -sS -m 5 -o /dev/null -w '%{http_code}' \
    -X POST "${STAGING_API_URL%/}/webhooks/github" \
    -H "Content-Type: application/json" \
    -H "X-GitHub-Event: pull_request" \
    -H "X-GitHub-Delivery: ${delivery_id}" \
    -H "X-Hub-Signature-256: ${sig}" \
    --data "$payload" || echo "000")"

  if [ "$code" = "202" ] || [ "$code" = "200" ]; then
    accepted=$((accepted + 1))
  else
    rejected=$((rejected + 1))
  fi
  sleep "$delay_sec"
done

echo "Completed dispatch burst: accepted=$accepted rejected=$rejected"
if [ "${DRY_RUN:-0}" != "1" ] && [ "$accepted" -eq 0 ]; then
  echo "ERROR: zero dispatches accepted" >&2
  exit 1
fi
