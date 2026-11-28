-- migrations/051_code_symbol_graph.sql
-- Repository Symbol Graph Table with pgvector halfvec(1536) & HNSW Index

BEGIN;

CREATE EXTENSION IF NOT EXISTS vector;

-- 1. Repository Symbol Graph Table
CREATE TABLE IF NOT EXISTS code_symbols (
    id              uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id    uuid        NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    repo_name       text        NOT NULL,
    commit_sha      text        NOT NULL,
    file_path       text        NOT NULL,
    language        text        NOT NULL, -- 'go' | 'typescript'
    symbol_name     text        NOT NULL,
    qualified_name  text        NOT NULL, -- e.g. 'pkg/auth.TokenVerifier.Verify'
    symbol_kind     text        NOT NULL, -- 'function' | 'method' | 'interface'
    signature       text        NOT NULL,
    doc_comment     text        NOT NULL DEFAULT '',
    start_line      int         NOT NULL,
    end_line        int         NOT NULL,
    imports         text[]      NOT NULL DEFAULT '{}',
    called_symbols  text[]      NOT NULL DEFAULT '{}', -- Outbound calls made by this symbol
    embedding       halfvec(1536) NOT NULL,            -- 2-byte float16 vector
    updated_at      timestamptz NOT NULL DEFAULT NOW(),
    UNIQUE (workspace_id, repo_name, file_path, qualified_name)
);

-- 2. Enforce strict Row-Level Security (RLS)
ALTER TABLE code_symbols ENABLE ROW LEVEL SECURITY;
ALTER TABLE code_symbols FORCE ROW LEVEL SECURITY;

DROP POLICY IF EXISTS code_symbols_tenant_isolation_policy ON code_symbols;
CREATE POLICY code_symbols_tenant_isolation_policy ON code_symbols
    FOR ALL
    USING (
        current_setting('app.is_system_worker', true) = 'true'
        OR workspace_id = scandrix_current_tenant_id()
    );

-- 3. Indexes:
-- (a) HNSW index on halfvec(1536) using cosine distance
CREATE INDEX IF NOT EXISTS idx_code_symbols_embedding_hnsw
    ON code_symbols
    USING hnsw (embedding halfvec_cosine_ops)
    WITH (m = 16, ef_construction = 64);

-- (b) GIN index on called_symbols array for sub-millisecond exact caller lookups
CREATE INDEX IF NOT EXISTS idx_code_symbols_called_gin
    ON code_symbols
    USING gin (called_symbols);

-- (c) B-Tree lookup index for symbol resolution within a workspace repository
CREATE INDEX IF NOT EXISTS idx_code_symbols_lookup
    ON code_symbols (workspace_id, repo_name, symbol_name);

COMMIT;
