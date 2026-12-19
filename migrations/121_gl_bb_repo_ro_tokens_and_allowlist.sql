-- 121_gl_bb_repo_ro_tokens_and_allowlist.sql
-- P0-08: Per-workspace GitLab/Bitbucket sandbox allowlist + kill switch,
-- and per-repository read-only clone credentials sealed with (workspace_id, repo_id) KMS EncryptionContext.

ALTER TABLE public.workspaces
    ADD COLUMN IF NOT EXISTS gl_bb_sandbox_enabled BOOLEAN NOT NULL DEFAULT false,
    ADD COLUMN IF NOT EXISTS sandbox_paused BOOLEAN NOT NULL DEFAULT false,
    ADD COLUMN IF NOT EXISTS sandbox_paused_reason TEXT NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS sandbox_paused_at TIMESTAMPTZ;

ALTER TABLE public.tracked_repositories
    ADD COLUMN IF NOT EXISTS ro_clone_token_enc TEXT NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS ro_clone_token_provider VARCHAR(32) NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS ro_clone_token_scopes TEXT NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS ro_clone_token_rotated_at TIMESTAMPTZ;

CREATE INDEX IF NOT EXISTS idx_tracked_repositories_ws_ro_token
    ON public.tracked_repositories (workspace_id, id)
    WHERE ro_clone_token_enc <> '';
