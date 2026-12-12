---
name: scandrix-playbook-race
description: Concurrency & race condition playbook for TOCTOU bugs, quota/credit double-spend, idempotency bypass, and locking defects
---

# Race Conditions, TOCTOU & Double-Spend

Non-atomic check-then-act sequences allow concurrent requests or webhook deliveries to exhaust quotas, issue duplicate credits/licenses, bypass single-use tokens, or corrupt shared state.

## High-Risk Code Patterns

- Check balance/quota/usage in one query, then update in a separate non-transactional query ("read-modify-write" without atomic `UPDATE ... WHERE balance >= $2` or `SELECT ... FOR UPDATE`).
- Uniqueness checked via `SELECT` before `INSERT` instead of enforcing a `UNIQUE` index with `ON CONFLICT DO NOTHING / DO UPDATE`.
- In-memory locks (`sync.Mutex`, map caches) protecting resources modified across horizontally scaled API/worker pods without Redis/DB locks.
- Idempotency keys stored after committing side effects, scoped only by request key without binding `(workspace_id, route, idempotency_key)`, or ignoring concurrent in-flight requests.
- Webhook handlers lacking transactional deduplication, allowing parallel replay deliveries to double-provision subscriptions or trigger duplicate PR actions.

## Verification Checklist

1. Verify financial, quota, trial, token consumption, and webhook handlers execute atomically inside a DB transaction with row locks (`FOR UPDATE`) or atomic conditional `UPDATE` + `UNIQUE` constraints.
2. Verify idempotency claims insert a lock/pending row BEFORE external side effects execute.
3. Check shared Go maps/caches across goroutines for unsynchronized concurrent read/write races (`go test -race`).
