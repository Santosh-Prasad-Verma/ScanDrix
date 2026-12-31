#!/usr/bin/env bash
# Provisions a hardened non-root (uid=10001, no sudo/SUID) Vercel Sandbox snapshot VM.
# Run once inside a temporary Vercel Sandbox build session (with default user) BEFORE calling snapshot(),
# then set VERCEL_SANDBOX_SNAPSHOT_STATIC_ID / VERCEL_SANDBOX_SNAPSHOT_TEST_ID in Doppler stg/prd.
# NEVER embed API keys, Git tokens, or .env files inside the snapshot.
set -euo pipefail

MODE="${MODE:-static}"
BOOTSTRAP_DIR="${BOOTSTRAP_DIR:-/tmp/scandrix-bootstrap}"
GITLEAKS_VERSION="v8.30.1"
SEMGREP_VERSION="1.190.0"
RUFF_VERSION="0.16.4"
AST_GREP_VERSION="0.51.4"
TYPESCRIPT_VERSION="5.9.3"
ESLINT_VERSION="9.39.5"
GUEST_USER="scandrix"
GUEST_UID="10001"
GUEST_GID="10001"
REPO_DIR="/vercel/sandbox/repo"

if [ "$(id -u)" -ne 0 ]; then
  echo "error: run as root inside the build sandbox before snapshotting" >&2
  exit 1
fi
if [ "$MODE" != "static" ] && [ "$MODE" != "test" ]; then
  echo "error: MODE must be 'static' or 'test' (got '$MODE')" >&2
  exit 1
fi
if [ ! -f "${BOOTSTRAP_DIR}/scandrix-unpack" ]; then
  echo "error: missing ${BOOTSTRAP_DIR}/scandrix-unpack" >&2
  exit 1
fi
if [ "$MODE" = "static" ] && [ ! -f "${BOOTSTRAP_DIR}/rules/semgrep.yml" ]; then
  echo "error: MODE=static requires ${BOOTSTRAP_DIR}/rules/semgrep.yml, sgconfig.yml, and gitleaks.toml" >&2
  exit 1
fi

export DEBIAN_FRONTEND=noninteractive
apt-get update
apt-get install -y --no-install-recommends ca-certificates curl git python3 python3-pip ripgrep

if [ "$MODE" = "static" ]; then
  if ! command -v node >/dev/null 2>&1; then
    apt-get install -y --no-install-recommends nodejs npm
  fi
  pip3 install --break-system-packages --no-cache-dir \
    "semgrep==${SEMGREP_VERSION}" \
    "ruff==${RUFF_VERSION}" \
    "ast-grep-cli==${AST_GREP_VERSION}"
  npm install -g --no-audit --no-fund \
    "typescript@${TYPESCRIPT_VERSION}" \
    "eslint@${ESLINT_VERSION}"
  if ! command -v gitleaks >/dev/null 2>&1; then
    if ! command -v go >/dev/null 2>&1; then
      echo "error: install Go or place verified gitleaks at /usr/local/bin/gitleaks" >&2
      exit 1
    fi
    GOBIN=/usr/local/bin go install "github.com/zricethezav/gitleaks/v8@${GITLEAKS_VERSION}"
  fi
  mkdir -p /opt/scandrix/rules
  cp -a "${BOOTSTRAP_DIR}/rules/." /opt/scandrix/rules/
  chmod -R a+rX /opt/scandrix/rules
else
  apt-get install -y --no-install-recommends build-essential ffmpeg xvfb
  mkdir -p /opt/scandrix-verify
  cd /opt/scandrix-verify
  npm init -y >/dev/null 2>&1
  npm install --no-audit --no-fund playwright@1.52.0
  npx playwright install-deps chromium
  npx playwright install chromium
  chmod -R a+rX /opt/scandrix-verify
fi

install -m 0755 "${BOOTSTRAP_DIR}/scandrix-unpack" /usr/local/bin/scandrix-unpack
rm -rf "${BOOTSTRAP_DIR}"

if ! getent group "${GUEST_USER}" >/dev/null 2>&1; then
  groupadd -g "${GUEST_GID}" "${GUEST_USER}"
fi
if ! id "${GUEST_USER}" >/dev/null 2>&1; then
  useradd -m -u "${GUEST_UID}" -g "${GUEST_GID}" -s /bin/sh "${GUEST_USER}"
fi

mkdir -p "${REPO_DIR}" /tmp
chown -R "${GUEST_UID}:${GUEST_GID}" /vercel/sandbox
chmod 1777 /tmp

# Purge sudo and strip SUID/SGID bits before snapshotting.
apt-get purge -y sudo 2>/dev/null || true
find /bin /usr/bin /sbin /usr/sbin -perm /6000 -exec chmod a-s {} + 2>/dev/null || true
rm -rf /var/lib/apt/lists/* /root/.cache /tmp/*

# Offline verification as uid=10001 scandrix.
su -s /bin/sh "${GUEST_USER}" -c '
  set -eu
  [ "$(id -u)" = "10001" ]
  ! command -v sudo >/dev/null 2>&1
  command -v scandrix-unpack >/dev/null
  command -v curl >/dev/null
  command -v python3 >/dev/null
  ulimit -f 262144
  [ "$(ulimit -f)" = "262144" ]
  PROBE="/tmp/sdrx-exec-probe-$$"
  printf "#!/bin/sh\nexit 0\n" > "$PROBE"
  chmod +x "$PROBE"
  "$PROBE"
  rm -f "$PROBE"
'

echo "OK: Vercel Sandbox hardened snapshot (MODE=${MODE}) ready."
echo "IMPORTANT: Vercel exec must run as uid=10001 (or non-root without sudo) — verify with canary -probe-templates -provider=vercel."
