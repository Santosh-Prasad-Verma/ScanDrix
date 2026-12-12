# ScanDrix Event Catalog

## 1. Topology & Multi-Tier Failover
- **Primary Broker:** RabbitMQ 3.13 with durable quorum queues (`DeliveryMode: amqp.Persistent`), dead-letter exchange (`scandrix.dlx`), and delayed exchange (`scandrix.delayed`).
- **Worker Failover Chain (`cmd/worker/main.go`):** Primary AMQP → Fallback AMQP (local Docker RabbitMQ) → AWS SQS FIFO → Cloudflare Queues → Upstash QStash → PostgreSQL In-Process Outbox Relay.
- **Transactional Outbox (`outbox_events`):** API and webhooks write work inside the same PostgreSQL transaction as business state changes; the worker outbox relay drains pending rows cleanly with `visibility_timeout` lease claims.

## 2. Canonical Queues & Event Streams

| Queue / Topic | Producer | Consumer | Payload Purpose |
| :--- | :--- | :--- | :--- |
| `scandrix.reviews.v1` | `webhooks` / `api` outbox relay | `worker` (`code-review` / `all`) | Full PR/MR review runs, diff parsing, AST enrichment, specialist verification |
| `scandrix.fast.commands.v1` | `webhooks` (`@drixy` mentions / slash commands) | `worker` (`code-review` / `all`) | Low-latency PR comment command responses (`/review`, `/fix`, Q&A) |
| `scandrix.billing.v1` | `webhooks` (Razorpay) / `api` | `worker` | Subscription, seat delta, and credit ledger reconciliation |
| `scandrix.sandbox.invalidate.v1` | `worker` / repo sync | `worker` | Repository cache / sandbox lease invalidation |
| `scandrix.dlx` / `scandrix.delayed` | RabbitMQ retry policy | Retry / DLQ inspection | Exponential retry & 5-attempt dead-letter parking |

## 3. Reliability & Idempotency Contracts
- **Ingress Deduplication:** SCM webhooks check HMAC/token signatures, Redis locks, and PostgreSQL `webhook_idempotency_keys` (`migrations/090`) to drop replayed deliveries.
- **Inbox Consumer Deduplication (`inbox_records`):** Consumers claim `repo:pr:sha` / message IDs idempotently so redeliveries become safe no-ops.
- **Zero Data Retention:** When `zeroDiffRetention` / `zero_retention_enabled` is active, raw diffs clear from worker memory post-execution, object storage uploads are skipped, and hourly `RetentionPurgeCron` scrubs artifacts and summaries.

## 4. Debugging Order
1. Webhook ingestion & signature verification logs (`scandrix-webhooks`, port `8081`).
2. `webhook_idempotency_keys` & `outbox_events` (`status = 'PENDING'`).
3. RabbitMQ queue depths (`scandrix.reviews.v1`, `scandrix.fast.commands.v1`, `scandrix.dlx`) or failover queue delivery logs.
4. Worker execution & `inbox_records` (`scandrix-worker`, health probe `:8082`).
