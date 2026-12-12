# ScanDrix Documentation & Setup Friction Log

- Health probe port alignment: `scandrix-webhooks` listens on 8081, `scandrix-worker` on 8082, `scandrix-api` on 8080.
- Migration role separation: `scandrix-migrate` requires elevated privileges for `CREATE EXTENSION` (`pgvector`, `uuid-ossp`, `pgcrypto`), while application runtime runs as `scandrix_runtime` (least-privilege).
- Docker compose port 5433 mapped to Postgres 5432 to avoid conflict with local host PostgreSQL.
