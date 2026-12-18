-- scandrix:no-tx
-- migrations/117_concurrent_indexes_and_trgm.notx.sql
-- Executed outside a transaction block by cmd/migrate with lock_timeout='5s' (DB-002, DB-004, DB-006).

DROP INDEX CONCURRENTLY IF EXISTS public.idx_security_memory_embedding_halfvec;

CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_security_memory_embedding_halfvec
    ON public.security_memory USING hnsw (embedding halfvec_cosine_ops)
    WITH (m = 16, ef_construction = 64)
    WHERE embedding IS NOT NULL;

CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_pull_request_reviews_title_trgm
    ON public.pull_request_reviews USING gin (title extensions.gin_trgm_ops);

CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_pull_request_reviews_author_trgm
    ON public.pull_request_reviews USING gin (author_username extensions.gin_trgm_ops);

CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_code_findings_title_trgm
    ON public.code_findings USING gin (title extensions.gin_trgm_ops);

CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_code_findings_file_path_trgm
    ON public.code_findings USING gin (file_path extensions.gin_trgm_ops);

CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_security_memory_snippet_trgm
    ON public.security_memory USING gin (code_snippet extensions.gin_trgm_ops);

CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_review_gate_evaluations_name_trgm
    ON public.review_gate_evaluations USING gin (gate_name extensions.gin_trgm_ops);

CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_drixy_embeddings_ws_entity_created
    ON public.drixy_embedding_vectors (workspace_id, entity_type, created_at DESC);
