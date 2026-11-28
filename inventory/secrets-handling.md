# ScanDrix Secrets Handling Inventory

- Encryption at Rest: AES-256-GCM applied to all third-party OAuth access tokens and webhooks secrets stored in PostgreSQL (`pkg/crypto`).
- Memory Scrubbing: Key material zeroed after use.
- Logging Filter: Sentry and corelog structured loggers strip `Authorization`, `Cookie`, `X-Hub-Signature`, and credentials.
- Rotation: KMS master key envelope encryption support.
