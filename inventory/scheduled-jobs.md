# ScanDrix Background & Scheduled Jobs Inventory

| Job Name | Schedule | Handler / Component | Failure Mode & Recovery |
|---|---|---|---|
| Outbox Relay Sweeper | Every 500ms - 5s | `internal/outbox/sweeper.go` | Idempotent scan, updates `sent_at` or increments retry |
| Sandbox Lease Reaper | Every 60s | `internal/sandbox/lease/reaper.go` | Frees abandoned sandbox VMs and releases locks |
| Access Token Cleanup | Hourly | `internal/auth/token_cleanup.go` | Deletes expired revoked token records |
| DORA Daily Rollup | Daily at 00:00 UTC | `internal/analytics/dora_rollup.go` | Re-computes materialized view for workspace productivity |
| Monthly Partition Creator | 1st of month | `migrations/038_partitioned_analytics_dora.sql` | Automated schema partition creation |
