# ScanDrix Background & Scheduled Jobs Inventory

| Job Name | Schedule | Handler / Component | Failure Mode & Recovery |
|---|---|---|---|
| Outbox Relay Sweeper | Every 500ms - 5s | `internal/queue/relay/outbox.go` (`cmd/worker`) | Idempotent scan, updates `sent_at` or increments retry |
| Sandbox Lease Reaper | Every 60s | `internal/sandbox/lease/reaper.go` | Frees abandoned sandbox VMs and releases locks |
| SSO & Session Cleanup | Periodic | `internal/cron/sso_session_cleanup.go` | Deletes expired SSO/revoked session state |
| DORA Rollup Aggregator | Every 6h | `internal/cron/dora_aggregator.go` | Re-computes materialized daily DORA rollups (`materialized_dora_daily_rollups`) |
| Retention Purge Cron | Hourly | `internal/enterprise/retention/purger.go` | Purges `review_artifacts` & scrubs ZDR review summaries |
| Payment Reconciliation | Every 30m | `internal/cron/payment_reconciliation.go` | Reconciles Razorpay subscriptions & credit top-ups idempotently |
| Monthly Partition Creator | 1st of month | `migrations/038_partitioned_analytics_dora.sql` | Automated schema partition creation |
