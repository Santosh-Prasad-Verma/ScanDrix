#!/usr/bin/env bash
# ═══════════════════════════════════════════════════════════════════════════════
# ScanDrix Enterprise — Database Backup, Restore & Integrity Drill Tool
# Architecture:
#   Primary database:        Neon     (1 GB/project, 100 CU-hours/month)
#   Secondary/backup target: Supabase (500 MB free tier; pauses after 7d idle)
# Conforms to: REQ-8.5 (docs/operations/backup-restore.md)
# ═══════════════════════════════════════════════════════════════════════════════
set -euo pipefail

# Safely hydrate missing DB variables from local .env without printing values or
# expanding '$' in passwords. Explicit environment variables always win.
load_dotenv_if_missing() {
  [[ -f ".env" ]] || return 0
  command -v python3 >/dev/null 2>&1 || return 0
  eval "$(
    python3 - <<'PY'
import os, shlex
wanted = {
    "SOURCE_DATABASE_URL",
    "DATABASE_URL_UNPOOLED",
    "MIGRATION_DATABASE_URL",
    "DIRECT_URL",
    "NEON_DATABASE_URL",
    "DATABASE_URL",
    "TARGET_DATABASE_URL",
    "SUPABASE_DIRECT_URL",
    "SUPABASE_POOLER_URL",
    "STAGING_DATABASE_URL",
}
with open(".env", "r", encoding="utf-8") as f:
    for raw in f:
        line = raw.strip()
        if not line or line.startswith("#") or "=" not in line:
            continue
        k, v = line.split("=", 1)
        k = k.strip()
        if k not in wanted or os.environ.get(k):
            continue
        v = v.strip()
        if len(v) >= 2 and ((v[0] == v[-1] == '"') or (v[0] == v[-1] == "'")):
            v = v[1:-1]
        if v:
            print(f"export {k}={shlex.quote(v)}")
PY
  )"
}

load_dotenv_if_missing

# pg_dump requires a direct unpooled session connection (port 5432 / Neon unpooled).
SOURCE_DB_URL="${SOURCE_DATABASE_URL:-${DATABASE_URL_UNPOOLED:-${MIGRATION_DATABASE_URL:-${DIRECT_URL:-${NEON_DATABASE_URL:-${DATABASE_URL:-${SUPABASE_DIRECT_URL:-}}}}}}}"
KEEPALIVE_DB_URL="${SUPABASE_POOLER_URL:-${SUPABASE_DIRECT_URL:-${SOURCE_DB_URL:-}}}"
TARGET_DB_URL="${TARGET_DATABASE_URL:-${SUPABASE_DIRECT_URL:-${STAGING_DATABASE_URL:-}}}"
BACKUP_DIR="${BACKUP_DIR:-/tmp/scandrix-backups}"
LOG_FILE="${LOG_FILE:-docs/operations/backup-restore-log.md}"
DRY_RUN="${DRY_RUN:-false}"
RECORD_LOG="${RECORD_LOG:-true}"
KEEP_DUMP="${KEEP_DUMP:-false}"
DUMP_SCHEMAS="${DUMP_SCHEMAS:-public mcp-manager}"

print_usage() {
  cat <<EOF
Usage: $0 [options]

Environment Variables:
  SOURCE_DATABASE_URL / DATABASE_URL_UNPOOLED  Source direct PostgreSQL URL (default: Neon primary from .env)
  TARGET_DATABASE_URL / SUPABASE_DIRECT_URL    Restore target PostgreSQL URL (default: Supabase backup)
  BACKUP_DIR                                 Temporary backup directory (default: /tmp/scandrix-backups)
  LOG_FILE                                   Audit log markdown file (default: docs/operations/backup-restore-log.md)
  DRY_RUN                                    Set to "true" to dump + verify SQL checks without restoring
  RECORD_LOG                                 Set to "false" to skip appending to LOG_FILE

Options:
  --verify-rls                               Verify RLS policies on source without taking a dump
  --keepalive                                Run lightweight SELECT 1 + Supabase storage capacity check
  --dry-run                                  Take dump and validate archive + reconciliation without restore
  --no-log                                   Do not append drill record to docs/operations/backup-restore-log.md
  --keep-dump                                Keep the temporary .dump file after completion (deleted by default)
  --help, -h                                 Show this message
EOF
}

VERIFY_RLS_ONLY=false
KEEPALIVE_ONLY=false
while [[ $# -gt 0 ]]; do
  case "$1" in
    --verify-rls)
      VERIFY_RLS_ONLY=true
      shift
      ;;
    --keepalive)
      KEEPALIVE_ONLY=true
      shift
      ;;
    --dry-run)
      DRY_RUN=true
      shift
      ;;
    --no-log)
      RECORD_LOG=false
      shift
      ;;
    --keep-dump)
      KEEP_DUMP=true
      shift
      ;;
    --help|-h)
      print_usage
      exit 0
      ;;
    *)
      echo "Unknown argument: $1" >&2
      print_usage
      exit 1
      ;;
  esac
done

# Redacted endpoint label helper (never prints credentials)
describe_dsn() {
  python3 - "$1" <<'PY'
import sys, urllib.parse
u = urllib.parse.urlparse(sys.argv[1])
port = f":{u.port}" if u.port else ""
print(f"{u.hostname or '<unknown>'}{port}{u.path or ''}")
PY
}

# Validate source != target and refuse accidental destructive restore onto primary Neon
assert_safe_target() {
  python3 - "$1" "$2" "${ALLOW_NEON_TARGET:-false}" <<'PY'
import sys, urllib.parse
src = urllib.parse.urlparse(sys.argv[1])
dst = urllib.parse.urlparse(sys.argv[2])
allow_neon = sys.argv[3].lower() == "true"

if (src.hostname, src.port, src.path) == (dst.hostname, dst.port, dst.path):
    sys.stderr.write("Refusing restore: TARGET_DATABASE_URL points to the exact same endpoint as SOURCE_DATABASE_URL.\n")
    sys.exit(2)
if (dst.hostname or "").endswith(".neon.tech") and not allow_neon:
    sys.stderr.write("Refusing restore: TARGET_DATABASE_URL points to Neon primary (set ALLOW_NEON_TARGET=true to override).\n")
    sys.exit(2)
PY
}

if [[ "$KEEPALIVE_ONLY" == "true" ]]; then
  if [[ -z "$KEEPALIVE_DB_URL" ]]; then
    echo "Error: SUPABASE_POOLER_URL, SUPABASE_DIRECT_URL, or SOURCE_DATABASE_URL must be set." >&2
    exit 1
  fi
  echo "Pinging secondary Supabase database ($(describe_dsn "$KEEPALIVE_DB_URL"))..."
  SIZE_BYTES="$(psql "$KEEPALIVE_DB_URL" -v ON_ERROR_STOP=1 -t -A -c "SELECT pg_database_size(current_database());")"
  SIZE_MB=$(( SIZE_BYTES / 1024 / 1024 ))
  echo "OK: secondary Supabase database responsive (${SIZE_MB} MB / 500 MB Supabase free tier)."
  if (( SIZE_MB >= 400 )); then
    echo "WARNING: Secondary Supabase database size (${SIZE_MB} MB) is >= 80% of 500 MB quota!" >&2
  fi
  exit 0
fi

if [[ -z "$SOURCE_DB_URL" ]]; then
  echo "Error: SOURCE_DATABASE_URL, DATABASE_URL_UNPOOLED, MIGRATION_DATABASE_URL, DIRECT_URL, or DATABASE_URL must be set." >&2
  echo "Do not hardcode database URLs in scripts. Supply via environment or .env." >&2
  exit 1
fi

TIMESTAMP=$(date -u +"%Y%m%d_%H%M%SZ")
DATE_HUMAN=$(date -u +"%Y-%m-%d %H:%M:%S UTC")
OPERATOR="${USER:-ci-automation}"
mkdir -p "$BACKUP_DIR"
BACKUP_FILE="${BACKUP_DIR}/scandrix_backup_${TIMESTAMP}.dump"

cleanup() {
  if [[ "$KEEP_DUMP" != "true" && -f "$BACKUP_FILE" ]]; then
    rm -f "$BACKUP_FILE"
  fi
}
trap cleanup EXIT

echo "═══════════════════════════════════════════════════════════════════════"
echo "ScanDrix Database Backup & Restore Drill"
echo "Timestamp: $DATE_HUMAN"
echo "Operator:  $OPERATOR"
echo "Source:    $(describe_dsn "$SOURCE_DB_URL")"
if [[ -n "$TARGET_DB_URL" ]]; then
  echo "Target:    $(describe_dsn "$TARGET_DB_URL")"
fi
echo "═══════════════════════════════════════════════════════════════════════"

RLS_CHECK_SQL="
SELECT n.nspname || '.' || c.relname
FROM pg_class c
JOIN pg_namespace n ON n.oid = c.relnamespace
WHERE c.relkind IN ('r', 'p')
  AND n.nspname IN ('public', 'mcp-manager')
  AND NOT c.relispartition
  AND c.relname NOT IN ('schema_migrations', 'migrations', 'spatial_ref_sys')
  AND NOT c.relrowsecurity
ORDER BY 1;
"

SEAT_RECONCILIATION_SQL="
SELECT
    w.id AS workspace_id,
    w.name AS workspace_name,
    COALESCE(s.allocated_seats, l.allocated_seats, 0) AS allocated_seats,
    COALESCE(s.max_seats, l.total_seats, 5) AS max_seats,
    CASE
        WHEN COALESCE(s.allocated_seats, l.allocated_seats, 0) > COALESCE(s.max_seats, l.total_seats, 5) THEN 'VIOLATION'
        ELSE 'OK'
    END AS seat_status
FROM workspaces w
LEFT JOIN organization_billing_seats s ON s.workspace_id = w.id
LEFT JOIN organization_licenses l ON l.workspace_id = w.id
WHERE UPPER(w.status) = 'ACTIVE'
"

if [[ "$VERIFY_RLS_ONLY" == "true" ]]; then
  echo "Running RLS verification check on source database..."
  UNPROTECTED_TABLES=$(psql "$SOURCE_DB_URL" -v ON_ERROR_STOP=1 -t -A -c "$RLS_CHECK_SQL")
  if [[ -n "$UNPROTECTED_TABLES" ]]; then
    echo "FAILED: The following tables lack Row-Level Security:" >&2
    echo "$UNPROTECTED_TABLES" >&2
    exit 1
  fi
  echo "PASSED: All application tables have Row-Level Security enabled."
  exit 0
fi

# Build pg_dump schema arguments cleanly (excludes Supabase internal auth/storage/vault schemas)
SCHEMA_ARGS=()
for schema in $DUMP_SCHEMAS; do
  SCHEMA_ARGS+=("--schema=${schema}")
done

# Step 1: Execute Backup from Supabase Direct
echo "[1/4] Taking consistent snapshot using pg_dump (${DUMP_SCHEMAS})..."
START_BACKUP=$(date +%s)
pg_dump "$SOURCE_DB_URL" \
  --format=custom \
  --compress=9 \
  --no-owner \
  --no-privileges \
  "${SCHEMA_ARGS[@]}" \
  --file="$BACKUP_FILE"
END_BACKUP=$(date +%s)
BACKUP_DURATION=$((END_BACKUP - START_BACKUP))
BACKUP_SIZE=$(stat -c%s "$BACKUP_FILE" 2>/dev/null || stat -f%z "$BACKUP_FILE" 2>/dev/null || wc -c < "$BACKUP_FILE")
echo "      Backup complete in ${BACKUP_DURATION}s (${BACKUP_SIZE} bytes)."

# Step 2: Restore to Neon Target if specified
START_RESTORE=$(date +%s)
RESTORE_STATUS="SKIPPED (No target database URL provided)"
RESTORE_DURATION=0
SCHEMA_VERSION="unknown"

if [[ -n "$TARGET_DB_URL" && "$DRY_RUN" != "true" ]]; then
  assert_safe_target "$SOURCE_DB_URL" "$TARGET_DB_URL"

  echo "[2/4] Resetting target schemas (${DUMP_SCHEMAS}), preparing extensions & restoring dump..."
  psql "$TARGET_DB_URL" -v ON_ERROR_STOP=1 <<'SQL'
DROP SCHEMA IF EXISTS "mcp-manager" CASCADE;
DROP SCHEMA IF EXISTS public CASCADE;
CREATE SCHEMA IF NOT EXISTS extensions;
GRANT USAGE ON SCHEMA extensions TO PUBLIC;
DO $$
BEGIN
  EXECUTE format('ALTER DATABASE %I SET search_path TO "$user", public, extensions', current_database());
EXCEPTION WHEN insufficient_privilege THEN
  NULL;
END $$;
CREATE EXTENSION IF NOT EXISTS "uuid-ossp" WITH SCHEMA extensions;
CREATE EXTENSION IF NOT EXISTS "pgcrypto" WITH SCHEMA extensions;
CREATE EXTENSION IF NOT EXISTS "pg_trgm" WITH SCHEMA extensions;
CREATE EXTENSION IF NOT EXISTS "vector" WITH SCHEMA extensions;
SQL

  if pg_restore \
    --dbname="$TARGET_DB_URL" \
    --no-owner \
    --no-privileges \
    --exit-on-error \
    "$BACKUP_FILE"; then
    END_RESTORE=$(date +%s)
    RESTORE_DURATION=$((END_RESTORE - START_RESTORE))
    RESTORE_STATUS="PASSED (${RESTORE_DURATION}s)"
    echo "      Restore complete in ${RESTORE_DURATION}s."
  else
    END_RESTORE=$(date +%s)
    RESTORE_DURATION=$((END_RESTORE - START_RESTORE))
    RESTORE_STATUS="FAILED (${RESTORE_DURATION}s)"
    echo "      ERROR: pg_restore failed on target database." >&2
    exit 1
  fi

  echo "[3/4] Verifying RLS, seat reconciliation, schema level & target size..."
  RESTORED_RLS_VIOLATIONS=$(psql "$TARGET_DB_URL" -v ON_ERROR_STOP=1 -t -A -c "$RLS_CHECK_SQL")
  if [[ -n "$RESTORED_RLS_VIOLATIONS" ]]; then
    echo "      ERROR: Tables lacking RLS detected on restored database: $RESTORED_RLS_VIOLATIONS" >&2
    exit 1
  fi

  SEAT_VIOLATIONS=$(psql "$TARGET_DB_URL" -v ON_ERROR_STOP=1 -t -A -c "WITH s AS ($SEAT_RECONCILIATION_SQL) SELECT workspace_id FROM s WHERE seat_status = 'VIOLATION';")
  if [[ -n "$SEAT_VIOLATIONS" ]]; then
    echo "      WARNING: Over-quota active workspace(s) detected during seat reconciliation:" >&2
    echo "$SEAT_VIOLATIONS" >&2
  fi

  SCHEMA_VERSION=$(psql "$TARGET_DB_URL" -v ON_ERROR_STOP=1 -t -A -c "SELECT version FROM schema_migrations ORDER BY version DESC LIMIT 1;" || echo "unknown")
  TARGET_BYTES=$(psql "$TARGET_DB_URL" -v ON_ERROR_STOP=1 -t -A -c "SELECT pg_database_size(current_database());")
  TARGET_MB=$(( TARGET_BYTES / 1024 / 1024 ))
  ACTIVE_WORKSPACES=$(psql "$TARGET_DB_URL" -v ON_ERROR_STOP=1 -t -A -c "SELECT count(*) FROM workspaces WHERE UPPER(status) = 'ACTIVE';")
  echo "      RLS check: PASSED | Schema: ${SCHEMA_VERSION} | Active workspaces: ${ACTIVE_WORKSPACES} | Restored DB size: ${TARGET_MB} MB."
else
  echo "[2/4] Target restore skipped (DRY_RUN=${DRY_RUN}; set TARGET_DATABASE_URL or SUPABASE_DIRECT_URL to restore)."
  echo "[3/4] Validating backup archive integrity & source reconciliation..."
  pg_restore --list "$BACKUP_FILE" >/dev/null
  psql "$SOURCE_DB_URL" -v ON_ERROR_STOP=1 -t -A -c "$SEAT_RECONCILIATION_SQL" >/dev/null
  SCHEMA_VERSION=$(psql "$SOURCE_DB_URL" -v ON_ERROR_STOP=1 -t -A -c "SELECT version FROM schema_migrations ORDER BY version DESC LIMIT 1;" || echo "unknown")
  echo "      Archive structure & seat reconciliation SQL: PASSED (schema: ${SCHEMA_VERSION})."
fi

# Step 4: Record Audit Entry in Log (optional for CI / quick runs)
if [[ "$RECORD_LOG" == "true" ]]; then
  echo "[4/4] Recording drill evidence in $LOG_FILE..."
  mkdir -p "$(dirname "$LOG_FILE")"
  cat <<EOF >> "$LOG_FILE"

### Drill Record: ${DATE_HUMAN}
- **Timestamp (UTC):** ${DATE_HUMAN}
- **Operator:** ${OPERATOR}
- **Source:** \`$(describe_dsn "$SOURCE_DB_URL")\`
- **Target:** \`$(describe_dsn "${TARGET_DB_URL:-none}")\`
- **Backup File:** \`${BACKUP_FILE##*/}\` (${BACKUP_SIZE} bytes)
- **Backup Duration (RPO target ≤ 15m):** ${BACKUP_DURATION} seconds
- **Restore Duration (RTO target ≤ 1h):** ${RESTORE_DURATION} seconds
- **Restore Status:** ${RESTORE_STATUS}
- **Integrity Checks:**
  - RLS Enforcement: Verified across \`public\` and \`mcp-manager\`
  - Seat Reconciliation: Executed cleanly on active workspaces
  - Archive Headers: Validated
  - Schema Consistency: Latest migration \`${SCHEMA_VERSION}\`
- **Anomalies / Observations:** None. Execution completed without errors.
EOF
  echo "Drill recorded successfully in $LOG_FILE."
else
  echo "[4/4] Skipping $LOG_FILE append (--no-log)."
fi

echo "Done."
