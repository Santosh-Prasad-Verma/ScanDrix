# Build context: docker/ (e.g. docker build -t scandrix-sandbox:local -f docker/sandbox.Dockerfile docker/)
# ScanDrix Ephemeral Analysis Sandbox Image
# Pre-installs deterministic multi-language scanners invoked by
# internal/review/analyzers/runner.go with zero host secrets and no egress.
FROM golang:1.26.0-bookworm AS go-tools
ENV GOTOOLCHAIN=local

RUN go install github.com/zricethezav/gitleaks/v8@v8.30.1

FROM python:3.15-slim-bookworm

ENV DEBIAN_FRONTEND=noninteractive \
    PIP_NO_CACHE_DIR=1 \
    NPM_CONFIG_UPDATE_NOTIFIER=false \
    SEMGREP_SEND_METRICS=off

RUN apt-get update && apt-get install -y --no-install-recommends \
      ca-certificates \
      curl \
      git \
      gnupg \
      ripgrep \
    && rm -rf /var/lib/apt/lists/* \
    && install -d -m 0755 /etc/apt/keyrings \
    && curl -fsSL https://deb.nodesource.com/gpgkey/nodesource-repo.gpg.key | gpg --dearmor -o /etc/apt/keyrings/nodesource.gpg \
    && chmod a+r /etc/apt/keyrings/nodesource.gpg \
    && echo "deb [signed-by=/etc/apt/keyrings/nodesource.gpg] https://deb.nodesource.com/node_22.x nodistro main" > /etc/apt/sources.list.d/nodesource.list \
    && apt-get update \
    && apt-get install -y --no-install-recommends nodejs \
    && rm -rf /var/lib/apt/lists/*

# Go toolchain & gitleaks
COPY --from=go-tools /usr/local/go /usr/local/go
COPY --from=go-tools /go/bin/gitleaks /usr/local/bin/gitleaks
ENV PATH="/usr/local/go/bin:${PATH}" \
    GOTOOLCHAIN=local

# Python & multi-language static analyzers (no telemetry)
RUN pip install --no-cache-dir semgrep==1.190.0 ruff==0.16.4 ast-grep-cli==0.51.4 && \
    npm install -g --no-audit --no-fund typescript@5.9.3 eslint@9.39.5

# Least-privilege non-root runtime user (purge sudo and all SUID/SGID bits cleanly)
RUN apt-get purge -y sudo 2>/dev/null || true && \
    groupadd -g 10001 scandrix && \
    useradd -m -u 10001 -g scandrix -s /bin/sh scandrix && \
    mkdir -p /workspace /tmp && \
    chown scandrix:scandrix /workspace && \
    chmod 1777 /tmp && \
    find /bin /usr/bin /sbin /usr/sbin -perm /6000 -exec chmod a-s {} + 2>/dev/null || true

# Unprivileged hostile-archive extractor (rejects traversal, /abs, external symlinks, SUID, >16MiB, >25k entries)
COPY --chmod=0755 scripts/scandrix-unpack /usr/local/bin/scandrix-unpack

WORKDIR /workspace
USER scandrix:scandrix

# Curated zero-egress offline deterministic rules (Semgrep & ast-grep fallback when repo has none)
COPY --chown=scandrix:scandrix rules /opt/scandrix/rules
ENV HOME=/tmp \
    SEMGREP_ENABLE_VERSION_CHECK=0

# Verify uid=10001, no sudo, every analyzer binary, scandrix-unpack, and baked rule configs offline at build time
RUN [ "$(id -u)" = "10001" ] && \
    ! command -v sudo >/dev/null 2>&1 && \
    command -v semgrep && command -v ast-grep && command -v gitleaks && command -v scandrix-unpack && \
    command -v go && command -v ruff && command -v eslint && command -v tsc && \
    test -f /opt/scandrix/rules/semgrep.yml && test -f /opt/scandrix/rules/sgconfig.yml && test -f /opt/scandrix/rules/gitleaks.toml && \
    semgrep scan --validate --metrics=off --disable-version-check --config=/opt/scandrix/rules/semgrep.yml && \
    ast-grep scan --config=/opt/scandrix/rules/sgconfig.yml --json=compact /opt/scandrix/rules >/dev/null && \
    gitleaks detect --no-git --config=/opt/scandrix/rules/gitleaks.toml --report-format json --report-path /dev/null /opt/scandrix/rules >/dev/null
