# ScanDrix staged load test

Staged, per-service load test: **1k, 5k, 10k, 20k, 50k requests per second per
service**, stopping at the first stage whose thresholds breach.

> Target the **local** stack only. The runner refuses non-local hosts unless you
> set `ALLOWED_HOSTS`. Mail is captured by Mailpit; Razorpay and email provider
> keys are blanked by `docker-compose.loadtest.yml`.

## What is covered

| Service | Scenario | Notes |
|---|---|---|
| API gateway | `/livez`, `/billing/plans`, `/auth/me`, `/auth/login` | 40/20/30/10 mix |
| Webhooks intake (:8081) | signed GitHub `pull_request` | HMAC from `GITHUB_WEBHOOK_SECRET` |
| Billing | signed Razorpay webhook (API) | HMAC from `RAZORPAY_WEBHOOK_SECRET`, local only, no provider call |
| Worker (:8082) | `/livez` | liveness under load |
| Database | authenticated `/teams` and `/auth/me` | Postgres + RLS path |
| Mail | `/auth/register` (welcome email) | **bounded** to `MAIL_RATE` (default RATE/20) |

Not covered: Razorpay order/verify (calls the real provider), and queue
throughput measured directly (observe RabbitMQ at http://localhost:15672 while
the webhook stage runs).

## Run

```bash
# 1. Start the local stack with the load-test overlay
docker compose -f docker-compose.yml -f docker-compose.loadtest.yml up -d --build

# 2. Secrets come from your environment (names only here)
set -a; source .env; set +a      # must provide GITHUB_WEBHOOK_SECRET, RAZORPAY_WEBHOOK_SECRET

# 3. Step through the stages
tests/load/run_stages.sh

# Single stage / subset
STAGES="1000" SERVICES="api,webhooks" tests/load/run_stages.sh
```

Results land in `tests/load/results/stage-<rate>.json|html` and `summary.txt`.

## Reading the results

- `dropped_iterations` > 0 means the **generator or target** could not sustain
  the rate. One machine usually tops out well below 20k req/s; use distributed
  runners (`K6_CLOUD=1`, or the k6 operator) for 20k/50k.
- `throttled_429` > 0 means a rate limiter answered, not capacity. Raise
  `LOAD_AUTH_RATE` / `LOAD_REGISTER_RATE`.
- Compose caps (API 2 CPU, webhooks 1 CPU, Postgres 2 CPU/2 GB, Redis 512 MB)
  bound this stack. A breach shows where those limits bite, not production
  capacity.
- While a stage runs, watch `docker stats`, Postgres `pg_stat_activity`,
  RabbitMQ queue depth, and the Mailpit message count at
  http://localhost:8025 (each registration should produce one email).
