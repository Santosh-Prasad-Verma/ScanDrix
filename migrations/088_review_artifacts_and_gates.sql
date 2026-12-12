-- migrations/088_review_artifacts_and_gates.sql
-- Persists pre-merge gate evaluations, generated review artifacts (tests/docstrings/diagrams/walkthroughs),
-- last reviewed head SHAs for incremental reviews, and generated release notes under FORCE ROW LEVEL SECURITY.

BEGIN;

CREATE TABLE IF NOT EXISTS public.review_gate_evaluations (
    id            UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id  UUID NOT NULL REFERENCES public.workspaces(id) ON DELETE CASCADE,
    repository_id VARCHAR(255) NOT NULL,
    pull_number   INTEGER NOT NULL CHECK (pull_number > 0),
    head_sha      TEXT NOT NULL,
    gate_name     TEXT NOT NULL,
    mode          TEXT NOT NULL CHECK (mode IN ('dry-run', 'warn', 'enforce')),
    status        TEXT NOT NULL CHECK (status IN ('pass', 'warn', 'fail', 'skipped')),
    reason        TEXT NOT NULL DEFAULT '',
    metrics_json  JSONB NOT NULL DEFAULT '{}'::jsonb,
    evaluated_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_review_gate_evaluations_lookup
    ON public.review_gate_evaluations (workspace_id, repository_id, pull_number, evaluated_at DESC);

CREATE TABLE IF NOT EXISTS public.review_artifacts (
    id               UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id     UUID NOT NULL REFERENCES public.workspaces(id) ON DELETE CASCADE,
    repository_id    VARCHAR(255) NOT NULL,
    pull_number      INTEGER NOT NULL CHECK (pull_number > 0),
    head_sha         TEXT NOT NULL,
    artifact_kind    TEXT NOT NULL CHECK (artifact_kind IN ('sequence_diagram', 'unit_test', 'docstring', 'walkthrough', 'release_notes')),
    target_path      TEXT NOT NULL DEFAULT '',
    content          TEXT NOT NULL,
    sandbox_verified BOOLEAN NOT NULL DEFAULT false,
    created_at       TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_review_artifacts_ws_pr_kind
    ON public.review_artifacts (workspace_id, repository_id, pull_number, artifact_kind, created_at DESC);

CREATE TABLE IF NOT EXISTS public.pull_request_review_heads (
    id                UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id      UUID NOT NULL REFERENCES public.workspaces(id) ON DELETE CASCADE,
    repository_id     VARCHAR(255) NOT NULL,
    pull_number       INTEGER NOT NULL CHECK (pull_number > 0),
    reviewed_head_sha TEXT NOT NULL,
    review_id         UUID,
    updated_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT uq_pr_review_heads_ws_repo_pr UNIQUE (workspace_id, repository_id, pull_number)
);

CREATE TABLE IF NOT EXISTS public.pr_release_notes (
    id            UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id  UUID NOT NULL REFERENCES public.workspaces(id) ON DELETE CASCADE,
    repository_id VARCHAR(255) NOT NULL,
    tag_from      TEXT NOT NULL,
    tag_to        TEXT NOT NULL,
    title         TEXT NOT NULL DEFAULT '',
    markdown_body TEXT NOT NULL,
    commit_count  INTEGER NOT NULL DEFAULT 0,
    pr_numbers    JSONB NOT NULL DEFAULT '[]'::jsonb,
    generated_by  TEXT NOT NULL DEFAULT '',
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT uq_pr_release_notes_ws_repo_range UNIQUE (workspace_id, repository_id, tag_from, tag_to)
);

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'anon') THEN
        REVOKE ALL ON public.review_gate_evaluations FROM anon;
        REVOKE ALL ON public.review_artifacts FROM anon;
        REVOKE ALL ON public.pull_request_review_heads FROM anon;
        REVOKE ALL ON public.pr_release_notes FROM anon;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'authenticated') THEN
        REVOKE ALL ON public.review_gate_evaluations FROM authenticated;
        REVOKE ALL ON public.review_artifacts FROM authenticated;
        REVOKE ALL ON public.pull_request_review_heads FROM authenticated;
        REVOKE ALL ON public.pr_release_notes FROM authenticated;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'scandrix_app') THEN
        GRANT SELECT, INSERT, UPDATE, DELETE ON public.review_gate_evaluations TO scandrix_app;
        GRANT SELECT, INSERT, UPDATE, DELETE ON public.review_artifacts TO scandrix_app;
        GRANT SELECT, INSERT, UPDATE, DELETE ON public.pull_request_review_heads TO scandrix_app;
        GRANT SELECT, INSERT, UPDATE, DELETE ON public.pr_release_notes TO scandrix_app;
    END IF;
END $$;

ALTER TABLE public.review_gate_evaluations ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.review_gate_evaluations FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS review_gate_evaluations_tenant_isolation ON public.review_gate_evaluations;
CREATE POLICY review_gate_evaluations_tenant_isolation ON public.review_gate_evaluations
    FOR ALL
    USING (
        current_setting('app.is_system_worker', true) = 'true'
        OR workspace_id = NULLIF(current_setting('app.current_tenant_id', true), '')::uuid
    )
    WITH CHECK (
        current_setting('app.is_system_worker', true) = 'true'
        OR workspace_id = NULLIF(current_setting('app.current_tenant_id', true), '')::uuid
    );

ALTER TABLE public.review_artifacts ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.review_artifacts FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS review_artifacts_tenant_isolation ON public.review_artifacts;
CREATE POLICY review_artifacts_tenant_isolation ON public.review_artifacts
    FOR ALL
    USING (
        current_setting('app.is_system_worker', true) = 'true'
        OR workspace_id = NULLIF(current_setting('app.current_tenant_id', true), '')::uuid
    )
    WITH CHECK (
        current_setting('app.is_system_worker', true) = 'true'
        OR workspace_id = NULLIF(current_setting('app.current_tenant_id', true), '')::uuid
    );

ALTER TABLE public.pull_request_review_heads ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.pull_request_review_heads FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS pull_request_review_heads_tenant_isolation ON public.pull_request_review_heads;
CREATE POLICY pull_request_review_heads_tenant_isolation ON public.pull_request_review_heads
    FOR ALL
    USING (
        current_setting('app.is_system_worker', true) = 'true'
        OR workspace_id = NULLIF(current_setting('app.current_tenant_id', true), '')::uuid
    )
    WITH CHECK (
        current_setting('app.is_system_worker', true) = 'true'
        OR workspace_id = NULLIF(current_setting('app.current_tenant_id', true), '')::uuid
    );

ALTER TABLE public.pr_release_notes ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.pr_release_notes FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS pr_release_notes_tenant_isolation ON public.pr_release_notes;
CREATE POLICY pr_release_notes_tenant_isolation ON public.pr_release_notes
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
