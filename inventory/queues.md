# ScanDrix Queues, Workers & Schedulers Inventory

## 1. Message Queues (RabbitMQ AMQP 0.9.1)
- **Queue:** `scandrix.review.tasks`
  - Durability: Quorum Queue (replicated, durable)
  - Pre-fetch: 10 per worker
  - Payload: `models.ReviewJobPayload` (WorkspaceID, RepoID, PRNumber, CommitSHA, Priority)
  - Retry Strategy: 3 attempts with exponential backoff (5s, 30s, 120s)
  - Dead Letter Queue: `scandrix.review.tasks.dlq`

- **Queue:** `scandrix.outbox.relay`
  - Purpose: Guaranteed at-least-once publishing of webhooks and domain events
  - Batching: 50 events per flush, 500ms maximum linger

## 2. Worker Concurrency Model
- Worker pool size: Configurable via `WORKER_CONCURRENCY` (default: 8 goroutines per process)
- Concurrency Gate: Distributed monotonic fencing lock per PR (`internal/review/workflow/concurrency_gate.go`) preventing duplicate parallel reviews of the same commit.

## 3. Background Cron & Schedulers
- Outbox sweeper: every 5 seconds (`internal/outbox/sweeper.go`)
- Token bucket refill: real-time in Redis Lua script
- License expiration validator: hourly (`internal/enterprise/license`)
- Sandbox lease reaper: every 60 seconds (`internal/sandbox/lease/reaper.go`)
- Partition maintenance: monthly cron for analytics tables
