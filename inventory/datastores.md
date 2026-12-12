# ScanDrix Datastores Inventory

## 1. Primary Relational Store: PostgreSQL 16 (pgvector/pgvector:pg16)
- **Port:** 5433 (mapped from 5432)
- **Database:** `scandrix`
- **Extensions:** `uuid-ossp`, `pgcrypto`, `vector`
- **Multi-Tenancy:** Row Level Security (RLS) forced on all tenant tables using `current_setting('app.current_tenant_id')`
- **Partitioning:** Monthly partitioned tables for `analytics_pull_request_events` (`analytics_pr_events_2026_01`...`12`)
- **Indexing:** HNSW indexes with `vector_cosine_ops` (dim: 1536) for semantic rules and memory embeddings; B-Tree indexes on `(workspace_id, id)`, `(tenant_id, created_at)`.

## 2. Distributed Cache & Rate Limiting: Redis 7.2-alpine
- **Port:** 6379
- **Authentication:** Protected mode with password authentication (`REDIS_PASSWORD`)
- **Key Namespaces:**
  - `ratelimit:{ip}:{minute}`: Sliding window / token bucket rate limits
  - `session:revoked:{userId}:{timestamp}`: Immediate JWT invalidation
  - `lock:review:{pr_id}`: Monotonic fencing tokens for concurrent review prevention
  - `cache:config:{workspace_id}`: Centralized rule and workspace parameter caching

## 3. Message Broker: RabbitMQ 3.13-management-alpine
- **Port:** 5672 (AMQP), 15672 (Management)
- **Exchanges & Queues:**
  - `scandrix.reviews`: Direct exchange routing to review worker queues
  - `scandrix.reviews.dlx`: Dead letter exchange with exponential backoff and DLQ
  - `scandrix.outbox`: Transactional outbox relay queue

## 4. Object Storage: S3 / Cloudflare R2 / LocalStack MinIO
- **Port:** 4566 (LocalStack S3)
- **Bucket:** `scandrix-artifacts`
- **Features:** Zstandard (zstd) compressed review traces, full AST artifacts, and patch diffs.
