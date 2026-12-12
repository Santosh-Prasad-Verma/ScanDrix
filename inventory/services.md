# ScanDrix Services & Processes Inventory

| Service Name | Binary / Directory | Port | Local Execution Command | Docker Compose Service | Responsibilities |
|---|---|---|---|---|---|
| `scandrix-api` | `cmd/api` | 8080 | `go run ./cmd/api` | `scandrix-api` | REST API, RBAC, Auth, User Management, Billing |
| `scandrix-webhooks` | `cmd/webhooks` | 8081 | `go run ./cmd/webhooks` | `scandrix-webhooks` | Fire-and-forget Git webhook ingestion, signature validation, Outbox writes |
| `scandrix-worker` | `cmd/worker` | 8082 | `go run ./cmd/worker` | `scandrix-worker` | Queue consumption, Review Pipeline, Multi-agent debate, Suggestion checking |
| `scandrix-server` | `cmd/server` | 8080 | `go run ./cmd/server` | N/A (unified mode) | Monolithic single-process mode running API + Webhooks + Outbox Relay |
| `scandrix-mcp` | `cmd/mcp-manager` | 8083 | `go run ./cmd/mcp-manager` | Optional daemon | Model Context Protocol streamable server |
| `scandrix-cli` | `cmd/cli` | N/A | `go run ./cmd/cli` | N/A | Developer local CLI (code review, rules, test generation) |
| `scandrix-dashboard` | `scandrix-dashboard` | 3001 | `npm run dev` | `scandrix-dashboard` | Next.js Web UI for PR analytics, rules editor, seat management |
| `scandrix-website` | `ScanDrix-website` | 3000 | `npm run dev` | N/A | Landing page, documentation, and product showcase |
| `scandrix-migrate` | `cmd/migrate` | N/A | `go run ./cmd/migrate ./migrations` | `scandrix-migrate` | PostgreSQL schema migration init container |
| `scandrix-keygen` | `cmd/scandrix-keygen` | N/A | `go run ./cmd/scandrix-keygen` | N/A | Cryptographic key & secret generator |
| `scandrix-try` | `cmd/try` | N/A | `go run ./cmd/try` | N/A | Public trial code review sandbox executor |
