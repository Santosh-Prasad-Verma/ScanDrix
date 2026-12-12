---
name: scandrix-playbook-bfla
description: Broken Function Level Authorization (BFLA) playbook for RBAC bypasses, header spoofing, verb drift, and privileged job triggers
---

# Broken Function Level Authorization (BFLA)

BFLA occurs when callers execute privileged, administrative, or billing/security actions without holding an authorized role or permission at the point of execution.

## High-Risk Code Patterns

- Admin/staff/destructive routes missing role/permission middleware (`RequireRole`, RBAC guard) while siblings on the same router enforce it.
- Authorization checked only in UI buttons, API gateway route tables, or client parameters (`isAdmin`, `role`), not in backend handlers/services.
- Handler trusting spoofable identity headers (`X-User-Id`, `X-Role`, `X-Forwarded-User`, `X-Organization-Id`) over verified session/JWT claims.
- Method override (`X-HTTP-Method-Override`, `_method`) or legacy/internal routes reaching the same privileged service with weaker checks.
- Webhook, scheduled job, or async worker endpoints performing state transitions (refunds, seat grants, role upgrades, key rotation) without signature verification or tenant-scoped authorization.

## Verification Checklist

1. Audit every state-changing endpoint (`POST`, `PUT`, `PATCH`, `DELETE`) for explicit server-side authentication + role/permission checks.
2. Ensure authorization fails closed on missing context, parse errors, or cache misses.
3. Verify background workers and webhooks bind actions to a verified workspace/actor before mutating state.
