-- migrations/102_ide_extension_reviews.sql
-- IDE extension PKCE authorization codes, local diff reviews, and streamed findings with strict tenant FORCE RLS.

BEGIN;

CREATE TABLE IF NOT EXISTS public.ide_oauth_codes (
    code_hash       TEXT PRIMARY KEY,
    user_id         UUID NOT NULL,
    workspace_id    UUID NOT NULL REFERENCES public.workspaces(id) ON DELETE CASCADE,
    user_email      TEXT NOT NULL DEFAULT '',
    user_role       TEXT NOT NULL DEFAULT 'MEMBER',
    code_challenge  TEXT NOT NULL,
    redirect_uri    TEXT NOT NULL,
    expires_at      TIMESTAMPTZ NOT NULL,
    consumed_at     TIMESTAMPTZ,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_ide_oauth_codes_workspace_expires
    ON public.ide_oauth_codes (workspace_id, expires_at DESC);

CREATE TABLE IF NOT EXISTS public.ide_reviews (
    id              UUID PRIMARY KEY,
    workspace_id    UUID NOT NULL REFERENCES public.workspaces(id) ON DELETE CASCADE,
    user_id         UUID NOT NULL,
    user_email      TEXT NOT NULL DEFAULT '',
    repo_remote     TEXT NOT NULL DEFAULT '',
    branch          TEXT NOT NULL DEFAULT '',
    base_ref        TEXT NOT NULL DEFAULT '',
    base_sha        TEXT NOT NULL DEFAULT '',
    head_sha        TEXT NOT NULL DEFAULT '',
    scope           TEXT NOT NULL CHECK (scope IN ('all', 'committed', 'uncommitted')),
    state           TEXT NOT NULL CHECK (state IN ('QUEUED', 'PROCESSING', 'COMPLETED', 'FAILED', 'CANCELLED')),
    files_count     INTEGER NOT NULL DEFAULT 0,
    findings_count  INTEGER NOT NULL DEFAULT 0,
    nitpicks_count  INTEGER NOT NULL DEFAULT 0,
    error_message   TEXT NOT NULL DEFAULT '',
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    completed_at    TIMESTAMPTZ
);

CREATE INDEX IF NOT EXISTS idx_ide_reviews_workspace_user_created
    ON public.ide_reviews (workspace_id, user_id, created_at DESC);

CREATE TABLE IF NOT EXISTS public.ide_findings (
    id              UUID PRIMARY KEY,
    review_id       UUID NOT NULL REFERENCES public.ide_reviews(id) ON DELETE CASCADE,
    workspace_id    UUID NOT NULL REFERENCES public.workspaces(id) ON DELETE CASCADE,
    file_path       TEXT NOT NULL,
    start_line      INTEGER NOT NULL,
    end_line        INTEGER NOT NULL,
    severity        TEXT NOT NULL,
    category        TEXT NOT NULL DEFAULT '',
    is_nitpick      BOOLEAN NOT NULL DEFAULT false,
    title           TEXT NOT NULL,
    body_markdown   TEXT NOT NULL DEFAULT '',
    fix_prompt      TEXT NOT NULL DEFAULT '',
    suggested_diff  TEXT NOT NULL DEFAULT '',
    before_hash     TEXT NOT NULL DEFAULT '',
    before_text     TEXT NOT NULL DEFAULT '',
    after_text      TEXT NOT NULL DEFAULT '',
    status          TEXT NOT NULL DEFAULT 'OPEN' CHECK (status IN ('OPEN', 'DISMISSED')),
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_ide_findings_review_id
    ON public.ide_findings (review_id, created_at ASC);

CREATE INDEX IF NOT EXISTS idx_ide_findings_workspace_id
    ON public.ide_findings (workspace_id, created_at DESC);

CREATE TABLE IF NOT EXISTS public.ide_finding_feedback (
    id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id    UUID NOT NULL REFERENCES public.workspaces(id) ON DELETE CASCADE,
    finding_id      UUID NOT NULL REFERENCES public.ide_findings(id) ON DELETE CASCADE,
    user_id         UUID NOT NULL,
    reason          TEXT NOT NULL CHECK (reason IN ('incorrect', 'wrong_lines', 'not_helpful', 'other')),
    comment         TEXT NOT NULL DEFAULT '',
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_ide_finding_feedback_finding_id
    ON public.ide_finding_feedback (finding_id, created_at DESC);

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'anon') THEN
        REVOKE ALL ON public.ide_oauth_codes FROM anon;
        REVOKE ALL ON public.ide_reviews FROM anon;
        REVOKE ALL ON public.ide_findings FROM anon;
        REVOKE ALL ON public.ide_finding_feedback FROM anon;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'authenticated') THEN
        REVOKE ALL ON public.ide_oauth_codes FROM authenticated;
        REVOKE ALL ON public.ide_reviews FROM authenticated;
        REVOKE ALL ON public.ide_findings FROM authenticated;
        REVOKE ALL ON public.ide_finding_feedback FROM authenticated;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'scandrix_app') THEN
        GRANT SELECT, INSERT, UPDATE, DELETE ON public.ide_oauth_codes TO scandrix_app;
        GRANT SELECT, INSERT, UPDATE, DELETE ON public.ide_reviews TO scandrix_app;
        GRANT SELECT, INSERT, UPDATE, DELETE ON public.ide_findings TO scandrix_app;
        GRANT SELECT, INSERT, UPDATE, DELETE ON public.ide_finding_feedback TO scandrix_app;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'scandrix_runtime') THEN
        GRANT SELECT, INSERT, UPDATE, DELETE ON public.ide_oauth_codes TO scandrix_runtime;
        GRANT SELECT, INSERT, UPDATE, DELETE ON public.ide_reviews TO scandrix_runtime;
        GRANT SELECT, INSERT, UPDATE, DELETE ON public.ide_findings TO scandrix_runtime;
        GRANT SELECT, INSERT, UPDATE, DELETE ON public.ide_finding_feedback TO scandrix_runtime;
    END IF;
END $$;

ALTER TABLE public.ide_oauth_codes ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.ide_oauth_codes FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS ide_oauth_codes_tenant_isolation ON public.ide_oauth_codes;
CREATE POLICY ide_oauth_codes_tenant_isolation ON public.ide_oauth_codes
    FOR ALL
    USING (
        current_setting('app.is_system_worker', true) = 'true'
        OR workspace_id = public.scandrix_current_tenant_id()
    )
    WITH CHECK (
        current_setting('app.is_system_worker', true) = 'true'
        OR workspace_id = public.scandrix_current_tenant_id()
    );

ALTER TABLE public.ide_reviews ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.ide_reviews FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS ide_reviews_tenant_isolation ON public.ide_reviews;
CREATE POLICY ide_reviews_tenant_isolation ON public.ide_reviews
    FOR ALL
    USING (
        current_setting('app.is_system_worker', true) = 'true'
        OR workspace_id = public.scandrix_current_tenant_id()
    )
    WITH CHECK (
        current_setting('app.is_system_worker', true) = 'true'
        OR workspace_id = public.scandrix_current_tenant_id()
    );

ALTER TABLE public.ide_findings ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.ide_findings FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS ide_findings_tenant_isolation ON public.ide_findings;
CREATE POLICY ide_findings_tenant_isolation ON public.ide_findings
    FOR ALL
    USING (
        current_setting('app.is_system_worker', true) = 'true'
        OR workspace_id = public.scandrix_current_tenant_id()
    )
    WITH CHECK (
        current_setting('app.is_system_worker', true) = 'true'
        OR workspace_id = public.scandrix_current_tenant_id()
    );

ALTER TABLE public.ide_finding_feedback ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.ide_finding_feedback FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS ide_finding_feedback_tenant_isolation ON public.ide_finding_feedback;
CREATE POLICY ide_finding_feedback_tenant_isolation ON public.ide_finding_feedback
    FOR ALL
    USING (
        current_setting('app.is_system_worker', true) = 'true'
        OR workspace_id = public.scandrix_current_tenant_id()
    )
    WITH CHECK (
        current_setting('app.is_system_worker', true) = 'true'
        OR workspace_id = public.scandrix_current_tenant_id()
    );

COMMIT;
