# Option B Runbook: Multi-AZ EC2 + Doppler HA & Environment Isolation

This runbook documents the EC2 + Doppler production topology (Option B), separate from the optional ECS/Terraform files in `infra/terraform/`.

## 1. Current Verified State (2026-12-16)

- **Repository:** 499 uncommitted local changes on `main` (including `migrations/116–120`, `ai-evals.yml`, `jetbrains-plugin.yml`, and this runbook). Push via PR before relying on GitHub Actions.
- **Neon (Production DB):** Confirmed `PostgreSQL 18.7` and `pgvector 0.8.7` (clears CVE-2026-3172 / CVE-2026-103484).
- **Backup Drill:** Last run (`2026-12-13`, `run 49154679075`) failed only because `public.stripe_webhook_events` lacked RLS on live Neon — fixed locally in `migrations/116_db_hardening_rls_vectors_indexes_partitions.sql` (not yet pushed/applied). Supabase has been removed in favor of Neon-only backup/restore verification (`.github/workflows/neon-backup-restore.yml`).
- **Doppler:** Project is **`scandrix`** (not `scandrix-backend`) with configs `dev`, `stg`, and `prd`. Under the local CLI session (`CodeHound`), `scandrix/dev` has 14 custom secrets, while **`scandrix/stg` and `scandrix/prd` currently show 0 custom secrets** (verify whether GitHub's `DOPPLER_SERVICE_TOKEN` targets another workplace).
- **EC2 `52.65.252.224`:** TCP port `22` timed out from local CLI; local `aws` CLI has no credentials configured yet.

## 2. Step 1 — Restore Access & Confirm Topology for `52.65.252.224`

In **AWS Console → EC2** (using the region hosting `52.65.252.224`):
1. Confirm **Instance state** is `running` and confirm the public IP is an **Elastic IP** (otherwise a stop/start changes the IP).
2. Confirm **Security Group** inbound rules:
   - Restrict TCP `22` to your IP (`/32`) or switch to **AWS Systems Manager (SSM) Session Manager** so port `22` does not stay open to `0.0.0.0/0`.
   - Do not expose ports `8080`, `8081`, or `6379` publicly to `0.0.0.0/0` once placed behind an ALB / Cloudflare Tunnel / host TLS proxy.
3. Capture the host SSH key fingerprint once reachable and store it in GitHub secret `EC2_SSH_KNOWN_HOSTS`:
   ```bash
   ssh-keyscan -T 5 -H <EC2_HOST>
   ```
4. Once `52.65.252.224` is reachable, verify running containers and current `.env` key names (never print values):
   ```bash
   ssh -i ~/Downloads/scandrix-key.pem ubuntu@52.65.252.224 "docker ps && cut -d= -f1 /home/ubuntu/ScanDrix/.env | sort"
   ```

## 3. Step 2 — Separate Staging from Production (HA Topology)

| Layer | Staging | Production (HA) |
|---|---|---|
| **Compute** | 1 dedicated staging EC2 instance (`/home/ubuntu/ScanDrix-staging`) | **2+ EC2 instances in separate AZs** behind an AWS ALB or Cloudflare Load Balancer |
| **Database** | Dedicated Neon staging branch or separate staging Postgres (never prod) | Neon production (`PostgreSQL 18.7`, `pgvector 0.8.7`) |
| **Redis** | Local Redis container (`docker-compose.prod.yml`) or dedicated staging managed Redis | **Managed Multi-AZ Redis** (ElastiCache replication group or Upstash) via `REDIS_URL` |
| **RabbitMQ** | Dedicated staging RabbitMQ | Shared HA RabbitMQ reachable by all prod EC2 nodes via `RABBITMQ_URL` |
| **Doppler config** | `scandrix/stg` (separate keys, test-mode Stripe/Razorpay) | `scandrix/prd` (live keys, distinct `JWT_SECRET`/`KMS_MASTER_KEY`/`PROVENANCE_SIGNING_KEY`) |
| **Compose stack** | `-f docker-compose.prod.yml` | `-f docker-compose.prod.yml -f docker-compose.lb.yml -f docker-compose.ha.yml` |
| **Deploy workflow** | `.github/workflows/deploy-ec2-staging.yml` (`staging`/`develop`) | `.github/workflows/deploy-ec2.yml` (`main`, rolling 1 host at a time) |

### Compose notes verified locally
- `docker-compose.prod.yml` now honors an external `REDIS_URL` instead of overwriting it with `@redis:6379/0`.
- `docker-compose.lb.yml` disables the duplicate single `scandrix-api` container so only `scandrix-api-1` and `scandrix-api-2` run behind `nginx-lb`.
- `docker-compose.ha.yml` disables local single-node `redis`, requires `REDIS_URL`, and binds `8080`/`8081` to `${API_BIND_ADDR:-127.0.0.1}` (set `API_BIND_ADDR=0.0.0.0` only when restricted by an ALB security group).
- `cmd/migrate` now holds a session-level PostgreSQL advisory lock (`pg_try_advisory_lock(7284910384712041)`) so two EC2 hosts booting concurrently cannot race migrations. Always point `MIGRATION_DATABASE_URL` / `DIRECT_URL` at an unpooled direct connection.

## 4. Step 3 — Populate Doppler (`scandrix/stg` & `scandrix/prd`) and GitHub Secrets

Populate these key **names** directly in Doppler (never commit or paste real values in chat):

- **Core / DB / Bus:** `DATABASE_URL`, `DIRECT_URL`, `MIGRATION_DATABASE_URL`, `REDIS_URL` (required for `docker-compose.ha.yml`), `RABBITMQ_URL`, `APP_BASE_URL`, `API_PUBLIC_URL`
- **Crypto / Auth:** `JWT_SECRET`, `JWT_PRIVATE_KEY`, `JWT_PUBLIC_KEYS`, `KMS_MASTER_KEY`, `PROVENANCE_SIGNING_KEY`, `GDPR_PSEUDONYM_SECRET`, `INTEGRATION_ENCRYPTION_KEY`, `API_CLOUD_MODE=true`, `REQUIRE_EMAIL_VERIFICATION=true`, `TURNSTILE_SECRET_KEY`
- **Billing / Mail / Storage / AI:** `STRIPE_SECRET_KEY`, `STRIPE_WEBHOOK_SECRET`, `RAZORPAY_KEY_ID`, `RAZORPAY_KEY_SECRET`, `RAZORPAY_WEBHOOK_SECRET`, `RESEND_API_KEY`, `S3_BUCKET`, `S3_REGION`, `S3_ENDPOINT`, `E2B_API_KEY`, `ANTHROPIC_API_KEY`/`OPENAI_API_KEY`/`GEMINI_API_KEY`, `SENTRY_DSN`
- **SCM / Enterprise:** `GITHUB_APP_ID`, `GITHUB_APP_PRIVATE_KEY`, `GITHUB_OAUTH_CLIENT_ID`, `GITHUB_OAUTH_CLIENT_SECRET`, `SCIM_BEARER_TOKEN`

Configure GitHub **Secrets** & **Variables**:

| Scope | Name | Purpose |
|---|---|---|
| Prod secret | `DOPPLER_SERVICE_TOKEN` | Service token scoped to `scandrix/prd` (read-only) |
| Prod secret | `EC2_HOSTS` | Space/comma-separated prod EC2 hostnames/IPs (2+ AZs; falls back to `EC2_HOST`) |
| Prod secret | `EC2_SSH_KEY`, `EC2_USER`, `EC2_SSH_KNOWN_HOSTS` | SSH deploy key, user (`ubuntu`), pinned host keys |
| Prod variable | `EC2_COMPOSE_FILES` | `-f docker-compose.prod.yml -f docker-compose.lb.yml -f docker-compose.ha.yml` |
| Staging secret | `DOPPLER_STAGING_SERVICE_TOKEN` | Service token scoped to `scandrix/stg` (read-only) |
| Staging secret | `STAGING_EC2_HOST`, `STAGING_EC2_SSH_KEY`, `STAGING_EC2_USER`, `STAGING_EC2_SSH_KNOWN_HOSTS` | Isolated staging host (workflow refuses to deploy if it equals `EC2_HOST`) |
| Staging variable | `STAGING_COMPOSE_FILES` | `-f docker-compose.prod.yml` (or add `lb`/`ha` to mirror prod) |

## 5. Step 4 — Backup Drill & Staging Load Test

1. Push changes via PR, wait for CI green, and apply `migrations/116–120` on Neon.
2. Dispatch `.github/workflows/neon-backup-restore.yml` with `mode=backup-restore` (runs `pg_dump` from Neon → restores into ephemeral `pgvector/pgvector:pg16`), confirm green restore, and log measured RPO/RTO in `docs/operations/backup-restore-log.md`.
3. Run load tests **only against isolated staging** (start low — default `STAGES` reaches 50,000 req/s):
   ```bash
   STAGES="10 25 50" \
   API_BASE_URL="https://staging-api.scandrix.dev" \
   GITHUB_WEBHOOK_SECRET="<staging-secret>" \
   RAZORPAY_WEBHOOK_SECRET="<staging-secret>" \
   ./tests/load/run_stages.sh
   ```
   Escalate gradually (`100 250 500`) until a k6 threshold breaches, and record the measured breaking point, p95/p99, and error rate in `audit/REPORT.md`.
