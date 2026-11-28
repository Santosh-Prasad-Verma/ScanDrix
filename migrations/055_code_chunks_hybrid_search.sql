-- migrations/055_code_chunks_hybrid_search.sql
-- Code Chunks Schema with pgvector halfvec(1536), GIN Full-Text Search, and RLS

BEGIN;

CREATE EXTENSION IF NOT EXISTS vector;
CREATE EXTENSION IF NOT EXISTS pg_trgm;

CREATE TABLE IF NOT EXISTS code_chunks (
    id              uuid            PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id    uuid            NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    repo_id         text            NOT NULL,
    file_path       text            NOT NULL,
    chunk_index     int             NOT NULL,
    commit_sha      text            NOT NULL,
    symbol_name     text            NOT NULL DEFAULT '',
    code_content    text            NOT NULL,
    tsv             tsvector        GENERATED ALWAYS AS (to_tsvector('english', code_content || ' ' || symbol_name || ' ' || file_path)) STORED,
    embedding       halfvec(1536)   NOT NULL,
    updated_at      timestamptz     NOT NULL DEFAULT NOW(),
    UNIQUE (workspace_id, repo_id, file_path, chunk_index)
);

-- Force RLS
ALTER TABLE code_chunks ENABLE ROW LEVEL SECURITY;
ALTER TABLE code_chunks FORCE ROW LEVEL SECURITY;

DROP POLICY IF EXISTS code_chunks_tenant_isolation ON code_chunks;
CREATE POLICY code_chunks_tenant_isolation ON code_chunks
    FOR ALL
    USING (
        current_setting('app.is_system_worker', true) = 'true'
        OR workspace_id = scandrix_current_tenant_id()
    );

-- HNSW Vector Index with halfvec_cosine_ops
CREATE INDEX IF NOT EXISTS idx_code_chunks_embedding_hnsw
    ON code_chunks
    USING hnsw (embedding halfvec_cosine_ops)
    WITH (m = 16, ef_construction = 64);

-- Full-Text Search GIN index
CREATE INDEX IF NOT EXISTS idx_code_chunks_tsv_gin
    ON code_chunks
    USING gin (tsv);

-- Filter B-tree index for (workspace_id, repo_id)
CREATE INDEX IF NOT EXISTS idx_code_chunks_workspace_repo
    ON code_chunks (workspace_id, repo_id);

-- Least privilege grant to scandrix_app
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'scandrix_app') THEN
        GRANT SELECT, INSERT, UPDATE, DELETE ON code_chunks TO scandrix_app;
    END IF;
END $$;

COMMIT;
