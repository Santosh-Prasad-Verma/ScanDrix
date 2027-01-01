#!/usr/bin/env bash
# Creates or updates a local .env file from .env.example and populates any blank
# or missing secrets required by docker-compose.yml. Existing non-empty values
# are never overwritten, and secret values are never printed.

set -euo pipefail
umask 077

EXAMPLE_FILE=".env.example"
ENV_FILE=".env"

while [ "$#" -gt 0 ]; do
  case "$1" in
    --example)
      [ "$#" -ge 2 ] || { echo "error: --example requires a path" >&2; exit 2; }
      EXAMPLE_FILE="$2"
      shift 2
      ;;
    --env-file)
      [ "$#" -ge 2 ] || { echo "error: --env-file requires a path" >&2; exit 2; }
      ENV_FILE="$2"
      shift 2
      ;;
    -h|--help)
      echo "Usage: scripts/init-env.sh [--example PATH] [--env-file PATH]"
      exit 0
      ;;
    *)
      echo "error: unknown argument: $1" >&2
      exit 2
      ;;
  esac
done

gen_hex() {
  local bytes="$1"
  if command -v openssl >/dev/null 2>&1; then
    openssl rand -hex "$bytes"
  elif command -v python3 >/dev/null 2>&1; then
    python3 -c "import secrets; print(secrets.token_hex($bytes))"
  elif [ -r /dev/urandom ] && command -v od >/dev/null 2>&1; then
    od -An -N "$bytes" -tx1 /dev/urandom | tr -d ' \n'
    echo
  else
    echo "error: need openssl, python3, or od + /dev/urandom to generate secrets" >&2
    exit 1
  fi
}

ENV_DIR="$(dirname "$ENV_FILE")"
mkdir -p "$ENV_DIR"

if [ ! -f "$ENV_FILE" ]; then
  if [ ! -f "$EXAMPLE_FILE" ]; then
    echo "error: template file not found: $EXAMPLE_FILE" >&2
    exit 1
  fi
  cp "$EXAMPLE_FILE" "$ENV_FILE"
  chmod 600 "$ENV_FILE"
  echo "Created $ENV_FILE from $EXAMPLE_FILE"
fi

# Required variables enforced by :? in docker-compose.yml.
# Hex encoding keeps credentials URL-safe inside postgres://, redis://, and amqp:// URIs.
TARGET_SPECS=(
  "POSTGRES_PASSWORD:24"
  "REDIS_PASSWORD:24"
  "RABBITMQ_PASSWORD:24"
  "SCANDRIX_RUNTIME_PASSWORD:24"
  "JWT_SECRET:32"
)

TMP_FILE="$(mktemp "$ENV_DIR/.env.init.XXXXXX")"
cleanup() {
  rm -f "$TMP_FILE" "${TMP_FILE}.next"
}
trap cleanup EXIT

cp "$ENV_FILE" "$TMP_FILE"
chmod 600 "$TMP_FILE"

GENERATED=()
KEPT=()

for spec in "${TARGET_SPECS[@]}"; do
  key="${spec%%:*}"
  nbytes="${spec##*:}"

  if grep -qE "^[[:space:]]*${key}=" "$TMP_FILE"; then
    # Check whether the first matching assignment has a non-empty value (ignoring whitespace/quotes).
    cur_line="$(grep -m1 -E "^[[:space:]]*${key}=" "$TMP_FILE")"
    cur_val="${cur_line#*=}"
    cur_val="$(printf '%s' "$cur_val" | sed -E 's/^[[:space:]]+//; s/[[:space:]]+$//; s/^"(.*)"$/\1/; s/^'"'"'(.*)'"'"'$/\1/')"
    if [ -n "$cur_val" ]; then
      KEPT+=("$key")
      continue
    fi
    secret="$(gen_hex "$nbytes")"
    awk -v k="$key" -v v="$secret" '
      !done && $0 ~ "^[[:space:]]*" k "=" {
        print k "=" v
        done = 1
        next
      }
      { print }
    ' "$TMP_FILE" > "${TMP_FILE}.next"
    mv "${TMP_FILE}.next" "$TMP_FILE"
    chmod 600 "$TMP_FILE"
    GENERATED+=("$key")
  else
    secret="$(gen_hex "$nbytes")"
    # Ensure trailing newline before appending.
    if [ -s "$TMP_FILE" ] && [ -n "$(tail -c 1 "$TMP_FILE")" ]; then
      printf '\n' >> "$TMP_FILE"
    fi
    printf '%s=%s\n' "$key" "$secret" >> "$TMP_FILE"
    GENERATED+=("$key")
  fi
done

mv "$TMP_FILE" "$ENV_FILE"
chmod 600 "$ENV_FILE"

if [ "${#GENERATED[@]}" -gt 0 ]; then
  echo "Generated local secrets in $ENV_FILE: ${GENERATED[*]}"
fi
if [ "${#KEPT[@]}" -gt 0 ]; then
  echo "Kept existing values in $ENV_FILE: ${KEPT[*]}"
fi
