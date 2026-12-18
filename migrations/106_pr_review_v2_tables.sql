-- migrations/106_pr_review_v2_tables.sql
-- PR Review v2 harness tables: living walkthrough docs, tracked findings, slop assessments,
-- custom pre-merge check overrides, merge risk & 5-gate approval state, and formal verification runs.

BEGIN;

-- 1. Modular Living Walkthrough state (single live comment per PR + optimistic sticky checkboxes)
CREATE TABLE IF NOT EXISTS public.walkthrough_documents (
    id                  UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id        UUID NOT NULL REFERENCES public.workspaces(id) ON DELETE CASCADE,
    repository_id       UUID,
    repo_namespace      TEXT NOT NULL,
    pull_number         INT NOT NULL,
    provider            TEXT NOT NULL DEFAULT 'github',
    sticky_comment_id   BIGINT NOT NULL DEFAULT 0,
    external_comment_id TEXT NOT NULL DEFAULT '',
    head_sha            TEXT NOT NULL DEFAULT '',
    version             INT NOT NULL DEFAULT 1,
    content_hash        TEXT NOT NULL DEFAULT '',
    markdown_body       TEXT NOT NULL DEFAULT '',
    checkbox_states     JSONB NOT NULL DEFAULT '{}'::jsonb,
    sections_json       JSONB NOT NULL DEFAULT '{}'::jsonb,
    mermaid_valid       BOOLEAN NOT NULL DEFAULT true,
    truncated_bytes     INT NOT NULL DEFAULT 0,
    updated_by_lock     TEXT NOT NULL DEFAULT '',
    created_at          TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at          TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE UNIQUE INDEX IF NOT EXISTS uq_walkthrough_documents_ws_pr
    ON public.walkthrough_documents (workspace_id, repo_namespace, pull_number);

CREATE INDEX IF NOT EXISTS idx_walkthrough_documents_lookup
    ON public.walkthrough_documents (workspace_id, updated_at DESC);

-- 2. Tracked PR findings backed by @scandrix track / @scandrix fixed
CREATE TABLE IF NOT EXISTS public.tracked_findings (
    id                  UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id        UUID NOT NULL REFERENCES public.workspaces(id) ON DELETE CASCADE,
    repo_namespace      TEXT NOT NULL,
    pull_number         INT NOT NULL,
    finding_fingerprint TEXT NOT NULL,
    finding_id          TEXT NOT NULL DEFAULT '',
    file_path           TEXT NOT NULL DEFAULT '',
    line_number         INT NOT NULL DEFAULT 0,
    title               TEXT NOT NULL DEFAULT '',
    status              TEXT NOT NULL DEFAULT 'tracked' CHECK (status IN ('tracked', 'fixed', 'wont_fix')),
    tracked_by          TEXT NOT NULL DEFAULT '',
    resolved_by         TEXT NOT NULL DEFAULT '',
    comment_id          BIGINT NOT NULL DEFAULT 0,
    metadata_json       JSONB NOT NULL DEFAULT '{}'::jsonb,
    created_at          TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at          TIMESTAMPTZ NOT NULL DEFAULT now(),
    resolved_at         TIMESTAMPTZ
);

CREATE UNIQUE INDEX IF NOT EXISTS uq_tracked_findings_ws_pr_fp
    ON public.tracked_findings (workspace_id, repo_namespace, pull_number, finding_fingerprint);

CREATE INDEX IF NOT EXISTS idx_tracked_findings_ws_status
    ON public.tracked_findings (workspace_id, repo_namespace, pull_number, status);

-- 3. Slop detection assessments (deterministic heuristics + optional LLM classifier + bot/maintainer exemption)
CREATE TABLE IF NOT EXISTS public.pr_slop_assessments (
    id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id    UUID NOT NULL REFERENCES public.workspaces(id) ON DELETE CASCADE,
    review_id       UUID,
    repo_namespace  TEXT NOT NULL,
    pull_number     INT NOT NULL,
    head_sha        TEXT NOT NULL DEFAULT '',
    author_username TEXT NOT NULL DEFAULT '',
    exempt_reason   TEXT NOT NULL DEFAULT '',
    slop_detected   BOOLEAN NOT NULL DEFAULT false,
    confidence      DOUBLE PRECISION,
    signals_json    JSONB NOT NULL DEFAULT '[]'::jsonb,
    banner_markdown TEXT NOT NULL DEFAULT '',
    label_name      TEXT NOT NULL DEFAULT '',
    label_applied   BOOLEAN NOT NULL DEFAULT false,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE UNIQUE INDEX IF NOT EXISTS uq_pr_slop_assessments_ws_pr_sha
    ON public.pr_slop_assessments (workspace_id, repo_namespace, pull_number, head_sha);

-- 4. Custom AI pre-merge check overrides ([IGNORED] / [ACKNOWLEDGED])
CREATE TABLE IF NOT EXISTS public.pr_check_overrides (
    id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id    UUID NOT NULL REFERENCES public.workspaces(id) ON DELETE CASCADE,
    repo_namespace  TEXT NOT NULL,
    pull_number     INT NOT NULL,
    check_name      TEXT NOT NULL,
    override_status TEXT NOT NULL DEFAULT 'IGNORED' CHECK (override_status IN ('IGNORED', 'ACKNOWLEDGED')),
    reason          TEXT NOT NULL DEFAULT '',
    actor           TEXT NOT NULL,
    head_sha        TEXT NOT NULL DEFAULT '',
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE UNIQUE INDEX IF NOT EXISTS uq_pr_check_overrides_ws_pr_check
    ON public.pr_check_overrides (workspace_id, repo_namespace, pull_number, check_name);

-- 5. Whole-PR merge risk assessments (holistic Reconcile stage + team/path override audit)
CREATE TABLE IF NOT EXISTS public.pr_risk_assessments (
    id                    UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id          UUID NOT NULL REFERENCES public.workspaces(id) ON DELETE CASCADE,
    review_id             UUID,
    repo_namespace        TEXT NOT NULL,
    pull_number           INT NOT NULL,
    head_sha              TEXT NOT NULL DEFAULT '',
    risk_level            TEXT NOT NULL CHECK (risk_level IN ('low', 'medium', 'high', 'critical', 'unavailable')),
    risk_score            INT,
    security_risk         TEXT NOT NULL DEFAULT 'low',
    instructions_applied  TEXT NOT NULL DEFAULT '',
    factors_json          JSONB NOT NULL DEFAULT '[]'::jsonb,
    matched_overrides     JSONB NOT NULL DEFAULT '[]'::jsonb,
    file_list_truncated   BOOLEAN NOT NULL DEFAULT false,
    fail_closed_reason    TEXT NOT NULL DEFAULT '',
    evaluated_at          TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE UNIQUE INDEX IF NOT EXISTS uq_pr_risk_assessments_ws_pr_sha
    ON public.pr_risk_assessments (workspace_id, repo_namespace, pull_number, head_sha);

-- 6. 5-Gate Automatic Approval state machine audit log
CREATE TABLE IF NOT EXISTS public.pr_approval_state (
    id                  UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id        UUID NOT NULL REFERENCES public.workspaces(id) ON DELETE CASCADE,
    review_id           UUID,
    repo_namespace      TEXT NOT NULL,
    pull_number         INT NOT NULL,
    head_sha            TEXT NOT NULL DEFAULT '',
    action              TEXT NOT NULL CHECK (action IN ('APPROVE', 'REQUEST_CHANGES', 'DISMISS', 'COMMENT', 'WITHHELD')),
    withheld_reason     TEXT NOT NULL DEFAULT '',
    gates_json          JSONB NOT NULL DEFAULT '[]'::jsonb,
    effective_threshold TEXT NOT NULL DEFAULT '',
    scm_submitted       BOOLEAN NOT NULL DEFAULT false,
    scm_error           TEXT NOT NULL DEFAULT '',
    updated_at          TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE UNIQUE INDEX IF NOT EXISTS uq_pr_approval_state_ws_pr_sha
    ON public.pr_approval_state (workspace_id, repo_namespace, pull_number, head_sha);

-- 7. Selective Formal Verification runs (Lean 4 & TLA+ with bounded solver timeout)
CREATE TABLE IF NOT EXISTS public.formal_verification_runs (
    id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id    UUID NOT NULL REFERENCES public.workspaces(id) ON DELETE CASCADE,
    review_id       UUID,
    repo_namespace  TEXT NOT NULL,
    pull_number     INT NOT NULL,
    head_sha        TEXT NOT NULL DEFAULT '',
    file_path       TEXT NOT NULL DEFAULT '',
    verifier_engine TEXT NOT NULL CHECK (verifier_engine IN ('lean4', 'tlaplus', 'none')),
    trigger_signals JSONB NOT NULL DEFAULT '[]'::jsonb,
    spec_snippet    TEXT NOT NULL DEFAULT '',
    status          TEXT NOT NULL CHECK (status IN ('proved', 'counterexample', 'inconclusive', 'skipped')),
    reason          TEXT NOT NULL DEFAULT '',
    timeout_ms      INT NOT NULL DEFAULT 15000,
    duration_ms     INT NOT NULL DEFAULT 0,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_formal_verification_runs_ws_pr
    ON public.formal_verification_runs (workspace_id, repo_namespace, pull_number, created_at DESC);

-- Apply uniform least-privilege grants and FORCE ROW LEVEL SECURITY across all tables.
DO $$
DECLARE
    tbl TEXT;
    pol TEXT;
BEGIN
    FOREACH tbl IN ARRAY ARRAY[
        'walkthrough_documents',
        'tracked_findings',
        'pr_slop_assessments',
        'pr_check_overrides',
        'pr_risk_assessments',
        'pr_approval_state',
        'formal_verification_runs'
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
