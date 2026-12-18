-- migrations/112_enterprise_platform_analytics.sql
-- Idempotency-Key ledger for mutating /v1 APIs, Hosted MCP OAuth 2.0 DCR+PKCE,
-- Natural-Language Scheduled Reports, and Outbound WSS Reverse Tunnel agents.

BEGIN;

-- 1. Distributed /v1 API Idempotency Keys
CREATE TABLE IF NOT EXISTS public.api_idempotency_keys (
    workspace_id    UUID NOT NULL REFERENCES public.workspaces(id) ON DELETE CASCADE,
    idempotency_key TEXT NOT NULL,
    request_method  TEXT NOT NULL,
    request_path    TEXT NOT NULL,
    request_hash    TEXT NOT NULL,
    response_status INT NOT NULL,
    response_body   BYTEA NOT NULL DEFAULT ''::bytea,
    expires_at      TIMESTAMPTZ NOT NULL DEFAULT (now() + interval '24 hours'),
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (workspace_id, idempotency_key, request_method, request_path)
);

CREATE INDEX IF NOT EXISTS idx_api_idempotency_expires
    ON public.api_idempotency_keys (expires_at);

-- 2. MCP OAuth 2.0 Dynamic Client Registration (DCR) Clients
CREATE TABLE IF NOT EXISTS public.mcp_oauth_clients (
    id             UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id   UUID NOT NULL REFERENCES public.workspaces(id) ON DELETE CASCADE,
    client_id      TEXT NOT NULL UNIQUE,
    client_name    TEXT NOT NULL,
    redirect_uris  TEXT[] NOT NULL,
    allowed_scopes TEXT[] NOT NULL DEFAULT '{}',
    created_at     TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- 3. MCP OAuth 2.0 PKCE Authorization Codes
CREATE TABLE IF NOT EXISTS public.mcp_oauth_codes (
    code_hash             TEXT PRIMARY KEY,
    workspace_id          UUID NOT NULL REFERENCES public.workspaces(id) ON DELETE CASCADE,
    client_id             TEXT NOT NULL,
    user_id               UUID NOT NULL,
    redirect_uri          TEXT NOT NULL,
    code_challenge        TEXT NOT NULL,
    code_challenge_method TEXT NOT NULL CHECK (code_challenge_method = 'S256'),
    granted_scopes        TEXT[] NOT NULL DEFAULT '{}',
    expires_at            TIMESTAMPTZ NOT NULL,
    used_at               TIMESTAMPTZ,
    created_at            TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- 4. Natural-Language Scheduled Reports
CREATE TABLE IF NOT EXISTS public.scheduled_reports (
    id                     UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id           UUID NOT NULL REFERENCES public.workspaces(id) ON DELETE CASCADE,
    title                  TEXT NOT NULL,
    nl_prompt              TEXT NOT NULL,
    compiled_spec_json     JSONB NOT NULL DEFAULT '{}'::jsonb,
    group_by               TEXT NOT NULL DEFAULT 'repository',
    subgroup_by            TEXT NOT NULL DEFAULT '',
    cron_expr              TEXT NOT NULL,
    timezone               TEXT NOT NULL DEFAULT 'UTC',
    month_end_day          INT CHECK (month_end_day IS NULL OR (month_end_day BETWEEN 1 AND 31)),
    delivery_channels_json JSONB NOT NULL DEFAULT '[]'::jsonb,
    enabled                BOOLEAN NOT NULL DEFAULT true,
    next_run_at            TIMESTAMPTZ,
    last_run_at            TIMESTAMPTZ,
    created_by             UUID NOT NULL,
    created_at             TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at             TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_scheduled_reports_due
    ON public.scheduled_reports (enabled, next_run_at)
    WHERE enabled = true;

-- 5. Scheduled Report Runs & Signed Export Artifacts
CREATE TABLE IF NOT EXISTS public.report_runs (
    id                UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id      UUID NOT NULL REFERENCES public.workspaces(id) ON DELETE CASCADE,
    report_id         UUID NOT NULL REFERENCES public.scheduled_reports(id) ON DELETE CASCADE,
    status            TEXT NOT NULL CHECK (status IN ('queued', 'running', 'completed', 'failed')),
    row_count         INT NOT NULL DEFAULT 0,
    summary_markdown  TEXT NOT NULL DEFAULT '',
    signed_export_key TEXT NOT NULL DEFAULT '',
    error_message     TEXT,
    started_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
    completed_at      TIMESTAMPTZ,
    created_at        TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_report_runs_ws_report
    ON public.report_runs (workspace_id, report_id, created_at DESC);

-- 6. Outbound WSS/mTLS Reverse Tunnel Gateways (Air-walled SCM / MCP proxy)
CREATE TABLE IF NOT EXISTS public.tunnel_agents (
    id                UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id      UUID NOT NULL REFERENCES public.workspaces(id) ON DELETE CASCADE,
    name              TEXT NOT NULL,
    target_provider   TEXT NOT NULL CHECK (target_provider IN ('github_enterprise', 'gitlab_self_managed', 'bitbucket_datacenter', 'mcp_private', 'custom')),
    target_base_url   TEXT NOT NULL,
    token_hash        TEXT NOT NULL,
    status            TEXT NOT NULL DEFAULT 'offline' CHECK (status IN ('online', 'offline', 'revoked')),
    last_heartbeat_at TIMESTAMPTZ,
    created_by        UUID NOT NULL,
    created_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (workspace_id, name)
);

DO $$
DECLARE
    tbl TEXT;
    pol TEXT;
BEGIN
    FOREACH tbl IN ARRAY ARRAY[
        'api_idempotency_keys',
        'mcp_oauth_clients',
        'mcp_oauth_codes',
        'scheduled_reports',
        'report_runs',
        'tunnel_agents'
    ]
    LOOP
        IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'anon') THEN
            EXECUTE format('REVOKE ALL ON public.%I FROM anon', tbl);
        END IF;
        IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'authenticated') THEN
            EXECUTE format('REVOKE ALL ON public.%I FROM authenticated', tbl);
        END IF;
        IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'scandrix_app') THEN
            EXECUTE format('GRANT SELECT, INSERT, UPDATE, DELETE ON public.%I TO scandrix_app', tbl);
        END IF;
        IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'scandrix_runtime') THEN
            EXECUTE format('GRANT SELECT, INSERT, UPDATE, DELETE ON public.%I TO scandrix_runtime', tbl);
        END IF;

        EXECUTE format('ALTER TABLE public.%I ENABLE ROW LEVEL SECURITY', tbl);
        EXECUTE format('ALTER TABLE public.%I FORCE ROW LEVEL SECURITY', tbl);
        pol := tbl || '_tenant_isolation';
        EXECUTE format('DROP POLICY IF EXISTS %I ON public.%I', pol, tbl);
        EXECUTE format(
            'CREATE POLICY %I ON public.%I FOR ALL USING (current_setting(''app.is_system_worker'', true) = ''true'' OR workspace_id = public.scandrix_current_tenant_id()) WITH CHECK (current_setting(''app.is_system_worker'', true) = ''true'' OR workspace_id = public.scandrix_current_tenant_id())',
            pol, tbl
        );
    END LOOP;
END $$;

COMMIT;
