-- GitHub App installation metadata on integration_connections
-- Enables workspace <-> GitHub App installation_id mapping, auth_type tracking ("app" | "oauth" | "pat" | "token"),
-- and reverse lookup from incoming GitHub App installation webhooks.

ALTER TABLE integration_connections
    ADD COLUMN IF NOT EXISTS installation_id BIGINT NOT NULL DEFAULT 0;

ALTER TABLE integration_connections
    ADD COLUMN IF NOT EXISTS auth_type VARCHAR(32) NOT NULL DEFAULT 'token';

CREATE INDEX IF NOT EXISTS idx_integration_connections_installation_id
    ON integration_connections (installation_id)
    WHERE installation_id > 0;
