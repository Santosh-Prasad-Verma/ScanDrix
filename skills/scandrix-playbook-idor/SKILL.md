---
name: scandrix-playbook-idor
description: Object-level authorization (IDOR/BOLA) playbook covering horizontal, vertical, and cross-tenant data access checks
---

# IDOR & Broken Object Level Authorization (BOLA)

Treat every object identifier supplied by a client (path param, query param, JSON body, header, or webhook payload) as untrusted until ownership or tenant scope is proven on the server side inside the database query or policy gate.

## High-Risk Code Patterns

- Direct ID lookup without workspace/tenant/owner filter: e.g. `WHERE id = $1` instead of `WHERE workspace_id = $1 AND id = $2`.
- UUID/ULID/Snowflake lookup assumed safe simply because the identifier is unguessable.
- Composite keys (`{tenantId}:{userId}`) or client-supplied `ownerId` / `organizationId` / `teamId` trusted without matching against the authenticated principal's session.
- Batch, export, webhook-finalization, or child-resource endpoints checking parent ID only on `GET` while trusting raw child IDs on `PATCH` / `DELETE` / `POST`.
- RLS-protected tables queried over a pooled superuser connection without setting tenant context (`ExecWithTenant` / `SET LOCAL`).

## Verification Checklist

1. Trace identifier from HTTP/RPC input all the way into the SQL/ORM query or repository call.
2. Confirm authorization compares the authenticated caller's `user_id` / `workspace_id` / `role` against the target row on the server.
3. Verify nested resources enforce tenancy on the target record itself, not just a parent ID in the URL.
4. Check list/search endpoints for missing tenant filters or cache-key sharing across tenants.
