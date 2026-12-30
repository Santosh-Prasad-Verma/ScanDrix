-- migrations/126_team_cli_key_workspace_fk.sql
-- Enforce same-workspace ownership for team_cli_key.team_id via composite FK (PostgreSQL 15+).

BEGIN;

DO $$
BEGIN
    IF NOT EXISTS (
        SELECT 1
        FROM pg_constraint c
        JOIN pg_class t ON t.oid = c.conrelid
        JOIN pg_namespace n ON n.oid = t.relnamespace
        WHERE n.nspname = 'public'
          AND t.relname = 'teams'
          AND c.conname = 'uq_teams_workspace_id_id'
    ) THEN
        ALTER TABLE public.teams
            ADD CONSTRAINT uq_teams_workspace_id_id UNIQUE (workspace_id, id);
    END IF;
END $$;

DO $$
DECLARE
    fk_name text;
BEGIN
    SELECT c.conname INTO fk_name
    FROM pg_constraint c
    JOIN pg_class t ON t.oid = c.conrelid
    JOIN pg_namespace n ON n.oid = t.relnamespace
    WHERE n.nspname = 'public'
      AND t.relname = 'team_cli_key'
      AND c.contype = 'f'
      AND c.confrelid = 'public.teams'::regclass
      AND array_length(c.conkey, 1) = 1;
    IF fk_name IS NOT NULL THEN
        EXECUTE format('ALTER TABLE public.team_cli_key DROP CONSTRAINT %I', fk_name);
    END IF;

    IF NOT EXISTS (
        SELECT 1
        FROM pg_constraint c
        JOIN pg_class t ON t.oid = c.conrelid
        JOIN pg_namespace n ON n.oid = t.relnamespace
        WHERE n.nspname = 'public'
          AND t.relname = 'team_cli_key'
          AND c.conname = 'fk_team_cli_key_workspace_team'
    ) THEN
        ALTER TABLE public.team_cli_key
            ADD CONSTRAINT fk_team_cli_key_workspace_team
            FOREIGN KEY (workspace_id, team_id)
            REFERENCES public.teams (workspace_id, id)
            ON DELETE SET NULL (team_id);
    END IF;
END $$;

COMMIT;
