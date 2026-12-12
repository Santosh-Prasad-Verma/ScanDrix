-- migrations/062_team_invitations.sql
-- Persists workspace team invitation metadata for invite landing, acceptance, decline, and notifications.

BEGIN;

CREATE TABLE IF NOT EXISTS public.team_invitations (
    id             UUID PRIMARY KEY,
    workspace_id   UUID NOT NULL REFERENCES public.workspaces(id) ON DELETE CASCADE,
    team_id        UUID NOT NULL REFERENCES public.teams(id) ON DELETE CASCADE,
    team_member_id UUID REFERENCES public.team_members(id) ON DELETE CASCADE,
    email          VARCHAR(255) NOT NULL,
    role           VARCHAR(32) NOT NULL DEFAULT 'member',
    inviter_email  VARCHAR(255) NOT NULL DEFAULT '',
    status         VARCHAR(32) NOT NULL DEFAULT 'pending',
    expires_at     TIMESTAMPTZ NOT NULL DEFAULT (now() + INTERVAL '7 days'),
    responded_at   TIMESTAMPTZ,
    created_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT chk_team_invitations_status CHECK (status IN ('pending', 'accepted', 'declined', 'expired'))
);

CREATE INDEX IF NOT EXISTS idx_team_invitations_workspace
    ON public.team_invitations (workspace_id, status, created_at DESC);

CREATE UNIQUE INDEX IF NOT EXISTS uq_team_invitations_team_email
    ON public.team_invitations (team_id, LOWER(email));

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'anon') THEN
        REVOKE ALL ON public.team_invitations FROM anon;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'authenticated') THEN
        REVOKE ALL ON public.team_invitations FROM authenticated;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'scandrix_app') THEN
        GRANT SELECT, INSERT, UPDATE, DELETE ON public.team_invitations TO scandrix_app;
    END IF;
END $$;

ALTER TABLE public.team_invitations ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.team_invitations FORCE ROW LEVEL SECURITY;

DROP POLICY IF EXISTS team_invitations_tenant_isolation ON public.team_invitations;
CREATE POLICY team_invitations_tenant_isolation ON public.team_invitations
    FOR ALL
    USING (
        current_setting('app.is_system_worker', true) = 'true'
        OR workspace_id = NULLIF(current_setting('app.current_tenant_id', true), '')::uuid
    )
    WITH CHECK (
        current_setting('app.is_system_worker', true) = 'true'
        OR workspace_id = NULLIF(current_setting('app.current_tenant_id', true), '')::uuid
    );

COMMIT;
