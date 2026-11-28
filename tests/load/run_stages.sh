#!/usr/bin/env bash
# tests/load/run_stages.sh
# Runs the per-service k6 scenarios at increasing request rates and stops at the
# first stage whose thresholds breach (k6 exits non-zero on a threshold breach).
#
#   STAGES="1000 5000 10000 20000 50000" tests/load/run_stages.sh
#
# Required env (never hardcoded, never printed):
#   GITHUB_WEBHOOK_SECRET   signs the webhook scenario
#   RAZORPAY_WEBHOOK_SECRET signs the billing scenario
# Optional env:
#   STAGES           space separated req/s per service   (default: 1000 5000 10000 20000 50000)
#   STAGE_DURATION   steady-state time per stage          (default: 60s)
#   STAGE_RAMP       ramp-up time per stage                (default: 15s)
#   SERVICES         api,webhooks,billing,worker,db,mail   (default: all)
#   COOLDOWN         seconds between stages                (default: 30)
#   K6_CLOUD=1       run on k6 Cloud / distributed runners via `k6 cloud`
#   CONTINUE_ON_FAIL=1  keep stepping up after a breach (default: stop)
#   ALLOWED_HOSTS    hosts the script may target          (default: localhost,127.0.0.1)
set -uo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
RESULTS_DIR="${RESULTS_DIR:-$HERE/results}"
STAGES="${STAGES:-1000 5000 10000 20000 50000}"
COOLDOWN="${COOLDOWN:-30}"
mkdir -p "$RESULTS_DIR"

command -v k6 >/dev/null 2>&1 || { echo "k6 is not installed (https://grafana.com/docs/k6/latest/set-up/install-k6/)"; exit 2; }

need() {
  if [ -z "${!1:-}" ]; then
    echo "Missing required env var: $1 (set it in your shell or .env; not read or printed by this script)"
    missing=1
  fi
}
missing=0
case ",${SERVICES:-api,webhooks,billing,worker,db,mail}," in *,webhooks,*) need GITHUB_WEBHOOK_SECRET ;; esac
case ",${SERVICES:-api,webhooks,billing,worker,db,mail}," in *,billing,*) need RAZORPAY_WEBHOOK_SECRET ;; esac
[ "$missing" = 1 ] && exit 2

# Pre-flight: every target must answer before we start pushing load.
API="${API_BASE_URL:-http://localhost:8080}"
if ! curl -fsS -m 5 "$API/livez" >/dev/null; then
  echo "API not reachable at $API/livez - start the stack first (see tests/load/README.md)"
  exit 2
fi

summary="$RESULTS_DIR/summary.txt"
: > "$summary"
echo "stage_rps  result   k6_exit" | tee -a "$summary"

last_ok=0
for rate in $STAGES; do
  echo
  echo "=== Stage: ${rate} req/s per service (duration ${STAGE_DURATION:-60s}) ==="
  export STAGE_RATE="$rate" RESULTS_DIR
  if [ "${K6_CLOUD:-0}" = 1 ]; then
    k6 cloud run "$HERE/k6/scenarios.js"
  else
    k6 run "$HERE/k6/scenarios.js"
  fi
  code=$?
  if [ "$code" -eq 0 ]; then
    echo "$rate  PASS  $code" | tee -a "$summary"
    last_ok="$rate"
  else
    echo "$rate  FAIL  $code" | tee -a "$summary"
    if [ "${CONTINUE_ON_FAIL:-0}" != 1 ]; then
      echo
      echo "Thresholds breached at ${rate} req/s. Highest passing stage: ${last_ok} req/s."
      echo "Details: $RESULTS_DIR/stage-${rate}.json / .html"
      exit 1
    fi
  fi
  echo "Cooling down ${COOLDOWN}s so queues/connection pools drain before the next stage..."
  sleep "$COOLDOWN"
done

echo
echo "All stages passed. Highest stage: ${last_ok} req/s per service."
