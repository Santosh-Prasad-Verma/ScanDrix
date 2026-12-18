-- migrations/113_chatops_bindings_and_idempotency_locks.sql
-- Adds multi-platform ChatOps workspace bindings (Slack/Teams/Discord tenant or guild -> workspace_id)
-- and atomic in-flight idempotency state + response Content-Type replay columns.

BEGIN;

-- 1. ChatOps Workspace Bindings (resolves Teams tenant IDs & Discord guild IDs cleanly)
CREATE TABLE IF NOT EXISTS public.chat_workspace_bindings (
    id                UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id      UUID NOT NULL REFERENCES public.workspaces(id) ON DELETE CASCADE,
    provider          TEXT NOT NULL CHECK (provider IN ('slack', 'teams', 'discord')),
    team_or_guild_id  TEXT NOT NULL,
    display_name      TEXT NOT NULL DEFAULT '',
    linked_by_user_id UUID NOT NULL,
    created_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (provider, team_or_guild_id)
);

CREATE INDEX IF NOT EXISTS idx_chat_ws_bindings_ws
    ON public.chat_workspace_bindings (workspace_id, provider);

-- 2. Extend api_idempotency_keys for atomic concurrent locking and Content-Type fidelity
ALTER TABLE public.api_idempotency_keys
    ADD COLUMN IF NOT EXISTS status TEXT NOT NULL DEFAULT 'completed'
        CHECK (status IN ('in_progress', 'completed'));

ALTER TABLE public.api_idempotency_keys
    ADD COLUMN IF NOT EXISTS content_type TEXT NOT NULL DEFAULT 'application/json';

-- 3. Strict FORCE ROW LEVEL SECURITY on chat_workspace_bindings
DO $$
BEGIN
    EXECUTE 'ALTER TABLE public.chat_workspace_bindings ENABLE ROW LEVEL SECURITY';
    EXECUTE 'ALTER TABLE public.chat_workspace_bindings FORCE ROW LEVEL SECURITY';
    EXECUTE 'DROP POLICY IF EXISTS app_tenant_isolation_policy ON public.chat_workspace_bindings';
    EXECUTE $p$
        CREATE POLICY app_tenant_isolation_policy ON public.chat_workspace_bindings
            AS PERMISSIVE FOR ALL
            USING (
                current_setting('app.bypass_rls', true) = 'true'
                OR (
                    NULLIF(current_setting('app.current_workspace_id', true), '') IS NOT NULL
                    AND workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
                )
            )
            WITH CHECK (
                current_setting('app.bypass_rls', true) = 'true'
                OR (
                    NULLIF(current_setting('app.current_workspace_id', true), '') IS NOT NULL
                    AND workspace_id = NULLIF(current_setting('app.current_workspace_id', true), '')::uuid
                )
            )
    $p$;
END $$;

COMMIT;
