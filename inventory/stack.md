# ScanDrix Stack & Build Inventory

## 1. Core Languages & Runtime
- **Backend Language:** Go 1.25.3 (`go.mod` module: `github.com/scandrix/backend`)
- **Frontend Dashboard:** TypeScript 5.4+, React 18, Next.js 14.2+ (App Router)
- **Marketing Site:** TypeScript, Next.js 14, TailwindCSS
- **Browser Extension:** JavaScript / WebExtensions API (Manifest V3)

## 2. Frameworks & Key Libraries
- **HTTP Routing:** `github.com/go-chi/chi/v5`
- **Database Driver:** `github.com/jackc/pgx/v5` (pgxpool)
- **Vector Storage:** PostgreSQL `pgvector` (1536-dimension HNSW indexes)
- **Cache & Limiting:** `github.com/redis/go-redis/v9` (Distributed Token Bucket via Lua)
- **Message Broker:** `github.com/rabbitmq/amqp091-go` (RabbitMQ Quorum Queues & DLX)
- **CLI Framework:** `github.com/spf13/cobra` + `github.com/charmbracelet/bubbletea`
- **Authentication:** Custom JWT (`golang-jwt/jwt/v5`), Argon2id / bcrypt, SAML 2.0 (`etree`, `goxmldsig`), SCIM 2.0
- **Observability:** Prometheus (`client_golang`), Sentry (`getsentry/sentry-go`)
- **Cloud Storage:** AWS SDK Go v2 (S3 / R2)

## 3. Monorepo Layout
- `/cmd/`: 11 Go binaries (api, server, webhooks, worker, cli, mcp-manager, ast-cli, analytics-cli, try, migrate, scandrix-keygen)
- `/internal/`: Domain modules (auth, review, rules, sandbox, llm, database, cache, webhooks, queue, billing)
- `/pkg/`: Reusable packages (`crypto`, `models`)
- `/migrations/`: 54 PostgreSQL migration scripts
- `/scandrix-dashboard/`: Next.js web application
- `/ScanDrix-website/`: Next.js landing site & documentation
- `/hunk-extension/`: Chrome browser extension
- `/test/`: E2E, benchmark, matrix, and integration test suites
- `/docker/`: Production & cluster container deployment definitions

## 4. Build & Test Commands
- `make build`: Compiles all 10+ Go binaries into `./bin/`
- `make test`: Runs `go test -v ./...`
- `make test-race`: Runs test suite with `-race`
- `make bench`: Microbenchmarks via `go test -bench=. -benchmem ./test/benchmark/...`
- `cd scandrix-dashboard && npm test`: Vitest dashboard suite
- `cd ScanDrix-website && npm test`: Vitest website suite
