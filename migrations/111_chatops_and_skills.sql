-- migrations/111_chatops_and_skills.sql
-- Canonical ChatOps (Slack, MS Teams, Discord) conversation state, channel approval gates,
-- interactive/automation spend accounting, and reusable SHA-256 verified SKILL.md artifacts.

BEGIN;

-- 1. Persistent Conversation References (Teams ConversationReference, Slack Threads, Discord Auto-Threads)
CREATE TABLE IF NOT EXISTS public.chat_conversation_refs (
    id                    UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id          UUID NOT NULL REFERENCES public.workspaces(id) ON DELETE CASCADE,
    provider              TEXT NOT NULL CHECK (provider IN ('slack', 'teams', 'discord')),
    team_or_guild_id      TEXT NOT NULL DEFAULT '',
    channel_id            TEXT NOT NULL,
    thread_id             TEXT NOT NULL DEFAULT '',
    service_url           TEXT NOT NULL DEFAULT '',
    conversation_ref_json JSONB NOT NULL DEFAULT '{}'::jsonb,
    external_user_id      TEXT NOT NULL DEFAULT '',
    linked_user_id        UUID,
    is_guest_external     BOOLEAN NOT NULL DEFAULT false,
    updated_at            TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (workspace_id, provider, channel_id, thread_id)
);

CREATE INDEX IF NOT EXISTS idx_chat_conv_refs_ws_provider
    ON public.chat_conversation_refs (workspace_id, provider, updated_at DESC);

-- 2. ChatOps Command Audit & Split Spend Tracking (interactive vs automation budgets)
CREATE TABLE IF NOT EXISTS public.chat_command_audit (
    id               UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id     UUID NOT NULL REFERENCES public.workspaces(id) ON DELETE CASCADE,
    provider         TEXT NOT NULL CHECK (provider IN ('slack', 'teams', 'discord')),
    external_user_id TEXT NOT NULL,
    linked_user_id   UUID,
    command          TEXT NOT NULL,
    scope_kind       TEXT NOT NULL CHECK (scope_kind IN ('interactive', 'automation')),
    tokens_used      INT NOT NULL DEFAULT 0,
    cost_usd         NUMERIC(10, 6) NOT NULL DEFAULT 0,
    status           TEXT NOT NULL CHECK (status IN ('accepted', 'completed', 'denied', 'failed')),
    denial_reason    TEXT NOT NULL DEFAULT '',
    created_at       TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_chat_command_audit_ws_created
    ON public.chat_command_audit (workspace_id, scope_kind, created_at DESC);

-- 3. Channel & Maintainer Approval Gates (blocks untrusted public Discord/Slack Connect channels)
CREATE TABLE IF NOT EXISTS public.chat_channel_approvals (
    id                   UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id         UUID NOT NULL REFERENCES public.workspaces(id) ON DELETE CASCADE,
    provider             TEXT NOT NULL CHECK (provider IN ('slack', 'teams', 'discord')),
    team_or_guild_id     TEXT NOT NULL,
    channel_id           TEXT NOT NULL,
    allow_public_channel BOOLEAN NOT NULL DEFAULT false,
    approved_by_user_id  UUID NOT NULL,
    created_at           TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at           TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (workspace_id, provider, team_or_guild_id, channel_id)
);

-- 4. Reusable Chat-Authored & Synced SKILL.md Registry (`scandrix skills install`)
CREATE TABLE IF NOT EXISTS public.chat_skill_artifacts (
    id               UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id     UUID NOT NULL REFERENCES public.workspaces(id) ON DELETE CASCADE,
    slug             TEXT NOT NULL CHECK (slug ~ '^[a-z0-9][a-z0-9_-]{1,63}$'),
    name             TEXT NOT NULL,
    description      TEXT NOT NULL DEFAULT '',
    visibility_scope TEXT NOT NULL DEFAULT 'private' CHECK (visibility_scope IN ('public', 'private')),
    skill_markdown   TEXT NOT NULL,
    sha256_digest    TEXT NOT NULL,
    author_user_id   UUID NOT NULL,
    created_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (workspace_id, slug)
);

CREATE INDEX IF NOT EXISTS idx_chat_skill_artifacts_ws_vis
    ON public.chat_skill_artifacts (workspace_id, visibility_scope, updated_at DESC);

DO $$
DECLARE
    tbl TEXT;
    pol TEXT;
BEGIN
    FOREACH tbl IN ARRAY ARRAY[
        'chat_conversation_refs',
        'chat_command_audit',
        'chat_channel_approvals',
        'chat_skill_artifacts'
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
