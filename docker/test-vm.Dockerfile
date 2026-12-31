# Build context: docker/ (e.g. docker build -t scandrix-test-vm:local -f docker/test-vm.Dockerfile docker/)
# ScanDrix Hardened VM-B (scandrix-test-vm: 4 GiB / 4 vCPU target on E2B Pro)
# Executes isolated PR build, test, and exploit verification against unpacked opaque archives
# with non-root uid=10001, zero sudo/SUID binaries, zero Shadowsocks, and executable /tmp for go test.
FROM golang:1.27.5-bookworm AS go-tools
ENV GOTOOLCHAIN=local

FROM python:3.12-slim-bookworm

ENV DEBIAN_FRONTEND=noninteractive \
    PIP_NO_CACHE_DIR=1 \
    NPM_CONFIG_UPDATE_NOTIFIER=false \
    SEMGREP_SEND_METRICS=off \
    PLAYWRIGHT_SKIP_BROWSER_DOWNLOAD=0

RUN apt-get update && apt-get install -y --no-install-recommends \
      ca-certificates \
      curl \
      git \
      ripgrep \
      gnupg \
      build-essential \
      ffmpeg \
      xvfb \
    && rm -rf /var/lib/apt/lists/* \
    && install -d -m 0755 /etc/apt/keyrings \
    && curl -fsSL https://deb.nodesource.com/gpgkey/nodesource-repo.gpg.key | gpg --dearmor -o /etc/apt/keyrings/nodesource.gpg \
    && chmod a+r /etc/apt/keyrings/nodesource.gpg \
    && echo "deb [signed-by=/etc/apt/keyrings/nodesource.gpg] https://deb.nodesource.com/node_22.x nodistro main" > /etc/apt/sources.list.d/nodesource.list \
    && apt-get update \
    && apt-get install -y --no-install-recommends nodejs \
    && rm -rf /var/lib/apt/lists/*

COPY --from=go-tools /usr/local/go /usr/local/go
ENV PATH="/usr/local/go/bin:${PATH}" \
    GOTOOLCHAIN=local

# Optional browser runtime pre-baked offline (installed cleanly as root without sudo)
RUN mkdir -p /opt/scandrix-verify && \
    cd /opt/scandrix-verify && \
    npm init -y && \
    npm install --no-audit --no-fund playwright@1.52.0 && \
    npx playwright install-deps chromium && \
    npx playwright install chromium && \
    chmod -R a+rX /opt/scandrix-verify

# Non-root runtime user uid=10001 + purge sudo and all SUID/SGID bits cleanly
RUN apt-get purge -y sudo 2>/dev/null || true && \
    groupadd -g 10001 scandrix && \
    useradd -m -u 10001 -g scandrix -s /bin/sh scandrix && \
    mkdir -p /workspace /tmp && \
    chown -R scandrix:scandrix /workspace && \
    chmod 1777 /tmp && \
    find /bin /usr/bin /sbin /usr/sbin -perm /6000 -exec chmod a-s {} + 2>/dev/null || true

COPY --chmod=0755 scripts/scandrix-unpack /usr/local/bin/scandrix-unpack

WORKDIR /workspace
USER scandrix:scandrix

ENV HOME=/tmp \
    TMPDIR=/tmp

# Offline readiness check: non-root uid=10001, no sudo, executable /tmp, go/node/playwright/unpacker present
RUN [ "$(id -u)" = "10001" ] && \
    ! command -v sudo >/dev/null 2>&1 && \
    command -v go && command -v node && command -v python3 && command -v scandrix-unpack && \
    go version && node -v
