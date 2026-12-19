-- 119_workspace_enforce_mfa.sql
-- Workspace-level mandatory MFA enforcement policy (PROD-005).

ALTER TABLE public.workspaces
    ADD COLUMN IF NOT EXISTS enforce_mfa BOOLEAN NOT NULL DEFAULT false;
