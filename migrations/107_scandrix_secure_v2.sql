-- migrations/107_scandrix_secure_v2.sql
-- ScanDrix Secure v2 tables: PR security architecture triad reviews, blast radius graphs,
-- deep scan checkpoints/telemetry, 5-lane attack surface map, isolated security learnings,
-- CycloneDX/SPDX/VEX signed SBOM snapshots, dependency advisories, and Dual-VM Effect Oracle proofs.

BEGIN;

-- 1. PR Security Architecture Review Triad
CREATE TABLE IF NOT EXISTS public.pr_security_arch_reviews (
    id                      UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id            UUID NOT NULL REFERENCES public.workspaces(id) ON DELETE CASCADE,
    review_id               UUID,
    repository_id           UUID,
    repo_namespace          TEXT NOT NULL,
    pull_number             INT NOT NULL,
    head_sha                TEXT NOT NULL DEFAULT '',
    snapshot_hash           TEXT NOT NULL DEFAULT '',
    stage1_triggered        BOOLEAN NOT NULL DEFAULT false,
    stage1_signals          JSONB NOT NULL DEFAULT '[]'::jsonb,
    skip_reason             TEXT NOT NULL DEFAULT '',
    instructions_text       TEXT NOT NULL DEFAULT '',
    max_security_risk       TEXT NOT NULL DEFAULT 'low'
        CHECK (max_security_risk IN ('low', 'medium', 'high', 'critical', 'unavailable', 'skipped')),
    trust_boundaries        JSONB NOT NULL DEFAULT '[]'::jsonb,
    data_flows_assets       JSONB NOT NULL DEFAULT '[]'::jsonb,
    attack_vectors_controls JSONB NOT NULL DEFAULT '[]'::jsonb,
    walkthrough_markdown    TEXT NOT NULL DEFAULT '',
    status                  TEXT NOT NULL DEFAULT 'completed'
        CHECK (status IN ('completed', 'skipped', 'unavailable')),
    created_at              TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at              TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE UNIQUE INDEX IF NOT EXISTS uq_pr_sec_arch_ws_pr_sha
    ON public.pr_security_arch_reviews (workspace_id, repo_namespace, pull_number, head_sha);

CREATE INDEX IF NOT EXISTS idx_pr_sec_arch_ws_lookup
    ON public.pr_security_arch_reviews (workspace_id, repo_namespace, pull_number, updated_at DESC);

-- 2. PR Blast Radius & Architecture Impact Graphs
CREATE TABLE IF NOT EXISTS public.pr_blast_radius_graphs (
    id                     UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id           UUID NOT NULL REFERENCES public.workspaces(id) ON DELETE CASCADE,
    review_id              UUID,
    repository_id          UUID,
    repo_namespace         TEXT NOT NULL,
    pull_number            INT NOT NULL,
    head_sha               TEXT NOT NULL DEFAULT '',
    snapshot_hash          TEXT NOT NULL DEFAULT '',
    direct_impact_count    INT NOT NULL DEFAULT 0,
    tier1_downstream_count INT NOT NULL DEFAULT 0,
    tier2_downstream_count INT NOT NULL DEFAULT 0,
    risk_score             DOUBLE PRECISION,
    nodes_json             JSONB NOT NULL DEFAULT '[]'::jsonb,
    edges_json             JSONB NOT NULL DEFAULT '[]'::jsonb,
    impact_summary         TEXT NOT NULL DEFAULT '',
    created_at             TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at             TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE UNIQUE INDEX IF NOT EXISTS uq_pr_blast_radius_ws_pr_sha
    ON public.pr_blast_radius_graphs (workspace_id, repo_namespace, pull_number, head_sha);

-- 3. Deep Scan Checkpoints, Engine Telemetry & Resumption Parent Link
ALTER TABLE public.security_scans
    ADD COLUMN IF NOT EXISTS checkpoint_state JSONB NOT NULL DEFAULT '{}'::jsonb,
    ADD COLUMN IF NOT EXISTS engine_telemetry JSONB NOT NULL DEFAULT '{}'::jsonb,
    ADD COLUMN IF NOT EXISTS parent_scan_id UUID REFERENCES public.security_scans(id) ON DELETE SET NULL;

-- 4. 5-Lane Attack Surface Map Nodes
CREATE TABLE IF NOT EXISTS public.attack_surface_nodes (
    id               UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id     UUID NOT NULL REFERENCES public.workspaces(id) ON DELETE CASCADE,
    repository_id    UUID NOT NULL REFERENCES public.tracked_repositories(id) ON DELETE CASCADE,
    scan_id          UUID REFERENCES public.security_scans(id) ON DELETE SET NULL,
    node_key         TEXT NOT NULL,
    lane             TEXT NOT NULL
        CHECK (lane IN ('internet_ingress', 'auth_identity', 'data_stores', 'egress_webhooks', 'background_jobs')),
    label            TEXT NOT NULL,
    file_path        TEXT NOT NULL DEFAULT '',
    line_number      INT NOT NULL DEFAULT 0,
    http_method      TEXT NOT NULL DEFAULT '',
    route_pattern    TEXT NOT NULL DEFAULT '',
    controls_json    JSONB NOT NULL DEFAULT '[]'::jsonb,
    missing_controls JSONB NOT NULL DEFAULT '[]'::jsonb,
    outlier_reason   TEXT NOT NULL DEFAULT '',
    is_outlier       BOOLEAN NOT NULL DEFAULT false,
    ast_hash         TEXT NOT NULL DEFAULT '',
    freshness_status TEXT NOT NULL DEFAULT 'unverified'
        CHECK (freshness_status IN ('verified', 'stale', 'unverified')),
    metadata_json    JSONB NOT NULL DEFAULT '{}'::jsonb,
    created_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at       TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE UNIQUE INDEX IF NOT EXISTS uq_attack_surface_nodes_ws_repo_key
    ON public.attack_surface_nodes (workspace_id, repository_id, node_key);

CREATE INDEX IF NOT EXISTS idx_attack_surface_nodes_lane_fresh
    ON public.attack_surface_nodes (workspace_id, repository_id, lane, freshness_status);

-- 5. 5-Lane Attack Surface Edges
CREATE TABLE IF NOT EXISTS public.attack_surface_edges (
    id            UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id  UUID NOT NULL REFERENCES public.workspaces(id) ON DELETE CASCADE,
    repository_id UUID NOT NULL REFERENCES public.tracked_repositories(id) ON DELETE CASCADE,
    scan_id       UUID REFERENCES public.security_scans(id) ON DELETE SET NULL,
    source_key    TEXT NOT NULL,
    target_key    TEXT NOT NULL,
    edge_kind     TEXT NOT NULL DEFAULT 'data_flow',
    label         TEXT NOT NULL DEFAULT '',
    tainted       BOOLEAN NOT NULL DEFAULT false,
    metadata_json JSONB NOT NULL DEFAULT '{}'::jsonb,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE UNIQUE INDEX IF NOT EXISTS uq_attack_surface_edges_ws_repo_st
    ON public.attack_surface_edges (workspace_id, repository_id, source_key, target_key, edge_kind);

-- 6. Isolated Security Learnings (separate from PR review style learnings; reopens on ast_hash drift)
CREATE TABLE IF NOT EXISTS public.security_learnings (
    id                  UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id        UUID NOT NULL REFERENCES public.workspaces(id) ON DELETE CASCADE,
    repository_id       UUID NOT NULL REFERENCES public.tracked_repositories(id) ON DELETE CASCADE,
    finding_fingerprint TEXT NOT NULL,
    rule_id             TEXT NOT NULL DEFAULT '',
    file_path           TEXT NOT NULL DEFAULT '',
    ast_hash            TEXT NOT NULL DEFAULT '',
    verdict             TEXT NOT NULL
        CHECK (verdict IN ('false_positive', 'accepted_risk', 'mitigated', 'compensating_control')),
    status              TEXT NOT NULL DEFAULT 'active'
        CHECK (status IN ('active', 'reopened_stale', 'expired')),
    rationale           TEXT NOT NULL DEFAULT '',
    actor               TEXT NOT NULL DEFAULT '',
    reopened_reason     TEXT NOT NULL DEFAULT '',
    reopened_at         TIMESTAMPTZ,
    created_at          TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at          TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE UNIQUE INDEX IF NOT EXISTS uq_security_learnings_ws_repo_fp
    ON public.security_learnings (workspace_id, repository_id, finding_fingerprint);

-- 7. CycloneDX 1.6/1.7 & SPDX 3.0.1 Signed SBOM Snapshots
CREATE TABLE IF NOT EXISTS public.sbom_snapshots (
    id               UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id     UUID NOT NULL REFERENCES public.workspaces(id) ON DELETE CASCADE,
    repository_id    UUID NOT NULL REFERENCES public.tracked_repositories(id) ON DELETE CASCADE,
    scan_id          UUID REFERENCES public.security_scans(id) ON DELETE SET NULL,
    pull_number      INT NOT NULL DEFAULT 0,
    commit_sha       TEXT NOT NULL DEFAULT '',
    format           TEXT NOT NULL CHECK (format IN ('cyclonedx-1.6', 'cyclonedx-1.7', 'spdx-3.0.1')),
    source_tool      TEXT NOT NULL DEFAULT 'lockfile_parser',
    missing_lockfile BOOLEAN NOT NULL DEFAULT false,
    warning_message  TEXT NOT NULL DEFAULT '',
    component_count  INT NOT NULL DEFAULT 0,
    components_json  JSONB NOT NULL DEFAULT '[]'::jsonb,
    drift_json       JSONB NOT NULL DEFAULT '{}'::jsonb,
    document_json    JSONB NOT NULL DEFAULT '{}'::jsonb,
    dsse_envelope    JSONB NOT NULL DEFAULT '{}'::jsonb,
    signature_key_id TEXT NOT NULL DEFAULT '',
    created_at       TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_sbom_snapshots_ws_repo
    ON public.sbom_snapshots (workspace_id, repository_id, created_at DESC);

-- 8. Dependency Advisories, Code-Graph Reachability & Mutable VEX
CREATE TABLE IF NOT EXISTS public.dependency_advisories (
    id                    UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id          UUID NOT NULL REFERENCES public.workspaces(id) ON DELETE CASCADE,
    repository_id         UUID NOT NULL REFERENCES public.tracked_repositories(id) ON DELETE CASCADE,
    sbom_snapshot_id      UUID REFERENCES public.sbom_snapshots(id) ON DELETE SET NULL,
    package_purl          TEXT NOT NULL,
    package_name          TEXT NOT NULL,
    installed_version     TEXT NOT NULL DEFAULT '',
    advisory_id           TEXT NOT NULL,
    source_feed           TEXT NOT NULL DEFAULT 'osv'
        CHECK (source_feed IN ('osv', 'openssf_malicious', 'distro_tracker', 'ghsa')),
    severity              TEXT NOT NULL DEFAULT 'medium'
        CHECK (severity IN ('critical', 'high', 'medium', 'low', 'info')),
    is_malware            BOOLEAN NOT NULL DEFAULT false,
    distro_backport_fixed BOOLEAN NOT NULL DEFAULT false,
    code_graph_reachable  BOOLEAN,
    reachability_path     JSONB NOT NULL DEFAULT '[]'::jsonb,
    vex_status            TEXT NOT NULL DEFAULT 'under_investigation'
        CHECK (vex_status IN ('affected', 'not_affected', 'fixed', 'under_investigation')),
    vex_justification     TEXT NOT NULL DEFAULT '',
    fixed_version         TEXT NOT NULL DEFAULT '',
    bump_pr_url           TEXT NOT NULL DEFAULT '',
    summary               TEXT NOT NULL DEFAULT '',
    created_at            TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at            TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE UNIQUE INDEX IF NOT EXISTS uq_dep_advisories_ws_repo_purl_adv
    ON public.dependency_advisories (workspace_id, repository_id, package_purl, advisory_id);

-- 9. Dual-VM Effect Oracle Runtime Verifications
CREATE TABLE IF NOT EXISTS public.effect_oracle_verifications (
    id                  UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id        UUID NOT NULL REFERENCES public.workspaces(id) ON DELETE CASCADE,
    repository_id       UUID NOT NULL REFERENCES public.tracked_repositories(id) ON DELETE CASCADE,
    scan_id             UUID REFERENCES public.security_scans(id) ON DELETE SET NULL,
    finding_fingerprint TEXT NOT NULL,
    target_vm_id        TEXT NOT NULL DEFAULT '',
    exploit_vm_id       TEXT NOT NULL DEFAULT '',
    oracle_kind         TEXT NOT NULL CHECK (oracle_kind IN ('http_oob', 'db_state', 'file_canary', 'auth_escalation')),
    status              TEXT NOT NULL CHECK (status IN ('confirmed', 'refuted', 'inconclusive', 'unavailable')),
    reason              TEXT NOT NULL DEFAULT '',
    effect_evidence     JSONB NOT NULL DEFAULT '{}'::jsonb,
    duration_ms         INT NOT NULL DEFAULT 0,
    verified_at         TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_effect_oracle_ws_repo_scan
    ON public.effect_oracle_verifications (workspace_id, repository_id, verified_at DESC);

-- Apply uniform least-privilege grants and FORCE ROW LEVEL SECURITY across all new tables.
DO $$
DECLARE
    tbl TEXT;
    pol TEXT;
BEGIN
    FOREACH tbl IN ARRAY ARRAY[
        'pr_security_arch_reviews',
        'pr_blast_radius_graphs',
        'attack_surface_nodes',
        'attack_surface_edges',
        'security_learnings',
        'sbom_snapshots',
        'dependency_advisories',
        'effect_oracle_verifications'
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
