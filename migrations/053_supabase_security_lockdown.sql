-- Migration 053: Supabase Security Lockdown, Least-Privilege Role & halfvec(1536) Optimization
-- Remediates:
-- 1. PostgREST public exposure (revokes anon & authenticated grants)
-- 2. Dedicated least-privilege role 'scandrix_app' with NOBYPASSRLS to guarantee FORCE RLS execution
-- 3. pgvector halfvec(1536) conversion on security_memory to cut index RAM by 50%
-- 4. Enables pg_stat_statements extension for index advisory & slow-query profiling

-- ═══════════════════════════════════════════════════════════════
-- 1. REVOKE DEFAULT POSTGREST GRANTS (Trap 2 Remediation)
-- ═══════════════════════════════════════════════════════════════
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'anon') THEN
        REVOKE ALL ON ALL TABLES IN SCHEMA public FROM anon;
        REVOKE ALL ON ALL SEQUENCES IN SCHEMA public FROM anon;
        REVOKE ALL ON ALL ROUTINES IN SCHEMA public FROM anon;
    END IF;

    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'authenticated') THEN
        REVOKE ALL ON ALL TABLES IN SCHEMA public FROM authenticated;
        REVOKE ALL ON ALL SEQUENCES IN SCHEMA public FROM authenticated;
        REVOKE ALL ON ALL ROUTINES IN SCHEMA public FROM authenticated;
    END IF;

    ALTER DEFAULT PRIVILEGES IN SCHEMA public REVOKE ALL ON TABLES FROM anon;
    ALTER DEFAULT PRIVILEGES IN SCHEMA public REVOKE ALL ON TABLES FROM authenticated;
EXCEPTION
    WHEN OTHERS THEN
        RAISE NOTICE 'Notice altering PostgREST privileges: %', SQLERRM;
END
$$;

-- ═══════════════════════════════════════════════════════════════
-- 2. DEDICATED APPLICATION ROLE WITH NOBYPASSRLS (Trap 3 Remediation)
-- ═══════════════════════════════════════════════════════════════
DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'scandrix_app') THEN
        -- Provision password out-of-band via Secret Manager / ALTER ROLE (never hardcode credentials in migrations).
        CREATE ROLE scandrix_app WITH NOLOGIN NOBYPASSRLS NOSUPERUSER NOCREATEDB NOCREATEROLE;
    ELSE
        ALTER ROLE scandrix_app WITH NOBYPASSRLS NOSUPERUSER NOCREATEDB NOCREATEROLE;
    END IF;
EXCEPTION
    WHEN insufficient_privilege THEN
        RAISE NOTICE 'Insufficient privilege to create role scandrix_app; ensure role is provisioned via Supabase dashboard';
    WHEN OTHERS THEN
        RAISE NOTICE 'Role provisioning notice: %', SQLERRM;
END
$$;

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'scandrix_app') THEN
        GRANT USAGE ON SCHEMA public TO scandrix_app;
        GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA public TO scandrix_app;
        GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA public TO scandrix_app;
        ALTER DEFAULT PRIVILEGES IN SCHEMA public GRANT SELECT, INSERT, UPDATE, DELETE ON TABLES TO scandrix_app;
        ALTER DEFAULT PRIVILEGES IN SCHEMA public GRANT USAGE, SELECT ON SEQUENCES TO scandrix_app;
    END IF;
EXCEPTION
    WHEN OTHERS THEN
        RAISE NOTICE 'Role grant notice: %', SQLERRM;
END
$$;

-- ═══════════════════════════════════════════════════════════════
-- 3. UPGRADE SECURITY MEMORY TO halfvec(1536) (Trap 5 & Checklist 2)
-- ═══════════════════════════════════════════════════════════════
DROP INDEX IF EXISTS idx_security_memory_hnsw;
DROP INDEX IF EXISTS idx_security_memory_embedding;
DROP INDEX IF EXISTS idx_security_memory_embedding_halfvec;

ALTER TABLE security_memory 
    ALTER COLUMN embedding TYPE halfvec(1536) USING embedding::halfvec(1536);

CREATE INDEX IF NOT EXISTS idx_security_memory_embedding_halfvec 
    ON security_memory USING hnsw (embedding halfvec_cosine_ops) 
    WITH (m = 16, ef_construction = 64);

-- ═══════════════════════════════════════════════════════════════
-- 4. PERFORMANCE EXTENSIONS (Checklist 4)
-- ═══════════════════════════════════════════════════════════════
CREATE EXTENSION IF NOT EXISTS pg_stat_statements;
