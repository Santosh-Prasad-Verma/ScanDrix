-- Migration 084: Supabase Index Audit & Extension Schema Hardening
-- Resolves Supabase Security & Performance Advisor lints cleanly:
--   1. Move `vector` and `pg_trgm` extensions from `public` to `extensions`
--      schema and grant USAGE + ensure `search_path` includes `extensions`.
--   2. Drop confirmed duplicate, left-prefix-redundant, and genuinely unused
--      write-amplifying indexes (e.g., partition category indexes, unqueried
--      JSONB GIN indexes, warehouse aggregate index, duplicate rules/auth/CLI indexes)
--      while preserving all FK covering indexes, unique indexes, and live query paths.

-- 1. Ensure dedicated `extensions` schema and move `vector` / `pg_trgm` out of `public`
CREATE SCHEMA IF NOT EXISTS extensions;
GRANT USAGE ON SCHEMA extensions TO PUBLIC;

DO $$
DECLARE
    role_name TEXT;
BEGIN
    IF EXISTS (
        SELECT 1
        FROM pg_extension e
        JOIN pg_namespace n ON n.oid = e.extnamespace
        WHERE e.extname = 'vector' AND n.nspname = 'public'
    ) THEN
        BEGIN
            ALTER EXTENSION vector SET SCHEMA extensions;
        EXCEPTION WHEN insufficient_privilege THEN
            RAISE NOTICE 'Skipping vector schema move due to insufficient privilege';
        END;
    END IF;

    IF EXISTS (
        SELECT 1
        FROM pg_extension e
        JOIN pg_namespace n ON n.oid = e.extnamespace
        WHERE e.extname = 'pg_trgm' AND n.nspname = 'public'
    ) THEN
        BEGIN
            ALTER EXTENSION pg_trgm SET SCHEMA extensions;
        EXCEPTION WHEN insufficient_privilege THEN
            RAISE NOTICE 'Skipping pg_trgm schema move due to insufficient privilege';
        END;
    END IF;

    BEGIN
        EXECUTE format(
            'ALTER DATABASE %I SET search_path TO "$user", public, extensions',
            current_database()
        );
    EXCEPTION WHEN insufficient_privilege THEN
        NULL;
    END;

    FOREACH role_name IN ARRAY ARRAY['scandrix_runtime', 'postgres', 'authenticator', 'anon', 'authenticated', 'service_role']
    LOOP
        IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = role_name) THEN
            EXECUTE format('GRANT USAGE ON SCHEMA extensions TO %I', role_name);
        END IF;
    END LOOP;

    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'scandrix_runtime') THEN
        ALTER ROLE scandrix_runtime SET search_path = "$user", public, extensions;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'service_role') THEN
        ALTER ROLE service_role SET search_path = "$user", public, extensions;
    END IF;
END $$;

-- 2. Drop duplicate, redundant, and verified-unused write-amplifying indexes
DROP INDEX IF EXISTS public.idx_analytics_pr_category;
DROP INDEX IF EXISTS public.idx_auth_token_hash;
DROP INDEX IF EXISTS public.idx_cli_auth_sessions_sid;
DROP INDEX IF EXISTS public.idx_cli_session_id;
DROP INDEX IF EXISTS public.idx_drixy_rules_org;
DROP INDEX IF EXISTS public.idx_drixy_rules_gin;
DROP INDEX IF EXISTS public.idx_drixy_rules_jsonb_gin;
DROP INDEX IF EXISTS public.idx_drixy_rule_likes_rule;
DROP INDEX IF EXISTS public.idx_global_params_config_key;
DROP INDEX IF EXISTS public.idx_global_params_config_value_gin;
DROP INDEX IF EXISTS public.idx_parameters_config_value_gin;
DROP INDEX IF EXISTS public.idx_platform_prs_ws_repo_num;
DROP INDEX IF EXISTS public.idx_platform_prs_commits_gin;
DROP INDEX IF EXISTS public.idx_platform_prs_user_data_gin;
DROP INDEX IF EXISTS public.idx_outbox_status_created;
DROP INDEX IF EXISTS public.idx_users_mfa_enabled;
DROP INDEX IF EXISTS public.idx_sso_configs_enforced;
DROP INDEX IF EXISTS public.idx_warehouse_events_agg;
DROP INDEX IF EXISTS public.idx_inbox_message_id;
DROP INDEX IF EXISTS public.idx_code_symbols_embedding_hnsw;
DROP INDEX IF EXISTS public.idx_code_symbols_called_gin;
