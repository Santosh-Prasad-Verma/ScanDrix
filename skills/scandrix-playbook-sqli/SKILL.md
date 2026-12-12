---
name: scandrix-playbook-sqli
description: SQL and query-builder injection playbook covering raw formatting, identifier splicing, JSONB operators, and ORDER BY bypasses
---

# SQL & Query-Builder Injection

Even when primary queries use parameterized placeholders (`$1`, `?`), injection frequently enters through dynamic identifiers (`ORDER BY`, table/column names), `fmt.Sprintf`/template literals inside helpers, or raw ORM escapes.

## High-Risk Code Patterns

- `fmt.Sprintf`, `+` concatenation, or template strings building SQL fragments passed into `Query`, `Exec`, `Where`, `Order`, `Raw`, or `queryRawUnsafe`.
- Dynamic sort fields, sort directions (`ASC`/`DESC`), filter columns, or limit/offset interpolated directly into SQL strings.
- Multi-value `IN (...)` clauses formatted by joining user strings instead of passing driver array parameters (`ANY($1)` / bound slices).
- Dynamic SQL built inside `LIKE` / `ILIKE` patterns without escaping wildcards (`%`, `_`, `\`) where strict filtering matters, or unsafe JSONB path interpolation.
- Stored procedures or triggers concatenating arguments into `EXECUTE`.

## Verification Checklist

1. Confirm every value binding uses driver placeholders (`$1`, `?`, `:name`), never string interpolation.
2. Verify any dynamic column name, table name, or sort direction is resolved through a strict `switch` / map allowlist returning static literals.
3. Reject raw SQL fragments supplied in API filters or sort payloads.
4. Confirm tenant scoping predicates (`workspace_id = $1`) remain strictly bound and cannot be bypassed by OR precedence (`WHERE a = $1 AND x OR y`).
