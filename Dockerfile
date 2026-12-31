# Stage 1: Build Binaries
# Pinned to the Go release go.mod requires (1.26.0). An unpinned
# `golang:alpine` drifts with the tag, so builds either break or silently
# download a toolchain at image-build time (AUDIT_REMEDIATION.md F-58).
# `--platform=$BUILDPLATFORM` builds natively on the runner host without QEMU.
FROM --platform=$BUILDPLATFORM golang:1.26.0-alpine AS builder
ENV GOTOOLCHAIN=local

RUN apk add --no-cache git ca-certificates tzdata

WORKDIR /build

# Cache Go modules
COPY go.mod go.sum ./
RUN go mod download

# Copy source tree
COPY . .

# Build statically linked, stripped pure-Go binaries with multi-arch support
ARG TARGETOS=linux
ARG TARGETARCH=amd64

RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -ldflags="-s -w" -o /build/bin/scandrix-api ./cmd/api && \
    CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -ldflags="-s -w" -o /build/bin/scandrix-server ./cmd/server && \
    CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -ldflags="-s -w" -o /build/bin/scandrix-webhooks ./cmd/webhooks && \
    CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -ldflags="-s -w" -o /build/bin/scandrix-migrate ./cmd/migrate && \
    CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -ldflags="-s -w" -o /build/bin/scandrix-mcp-manager ./cmd/mcp-manager && \
    CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -ldflags="-s -w" -o /build/bin/scandrix-ast-cli ./cmd/ast-cli && \
    CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -ldflags="-s -w" -o /build/bin/scandrix-analytics-cli ./cmd/analytics-cli && \
    CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -ldflags="-s -w" -o /build/bin/scandrix-try ./cmd/try && \
    CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -ldflags="-s -w" -o /build/bin/scandrix ./cmd/scandrix && \
    CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -ldflags="-s -w" -o /build/bin/scandrix-worker ./cmd/worker

# Stage 2: Minimal Shared Runtime Base (no Node/npm/Chromium)
FROM alpine:3.21 AS runner-base

RUN apk add --no-cache ca-certificates tzdata git wget nodejs npm chromium nss freetype harfbuzz ttf-freefont && \
    addgroup -g 10001 -S scandrix && \
    adduser -u 10001 -S scandrix -G scandrix -h /home/scandrix

WORKDIR /app

# Install headless Playwright Chromium driver for Verify worker runs
ENV PLAYWRIGHT_SKIP_BROWSER_DOWNLOAD=1 \
    PLAYWRIGHT_CHROMIUM_EXECUTABLE_PATH=/usr/bin/chromium-browser \
    VERIFY_RUNNER_PACKAGE_JSON=/app/verify-runner/package.json
RUN mkdir -p /app/verify-runner && \
    printf '{"name":"scandrix-verify-runner","private":true}\n' > /app/verify-runner/package.json && \
    npm install --prefix /app/verify-runner --no-save --no-audit --no-fund playwright-core@1.52.0 && \
    npm cache clean --force

# Copy compiled binaries, migrations, skills, and license notices from builder
COPY --from=builder /build/bin/ /app/bin/
COPY --from=builder /build/migrations/ /app/migrations/
COPY --from=builder /build/skills/ /app/skills/
COPY --from=builder /build/LICENSE /app/LICENSE
COPY --from=builder /build/NOTICE /app/NOTICE

# Create runtime directories with non-root ownership
RUN mkdir -p /app/data /app/sandboxes /app/logs && \
    chown -R scandrix:scandrix /app

USER scandrix:scandrix

EXPOSE 8080 8081 9090

# This image is shared by api, webhooks, worker and migrate. The health probe
# port differs per service: api/webhooks serve on 8080, the worker on
# WORKER_HEALTH_PORT (8082). Hardcoding 8080 left the worker permanently
# unhealthy. The shell expands this from the container environment, so the
# port is resolved at run time rather than baked in.
HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 \
  CMD ["/bin/sh", "-c", "wget -qO- \"http://localhost:${HEALTH_PROBE_PORT:-8080}/healthz\" || exit 1"]

ENTRYPOINT ["/app/bin/scandrix-api"]

# Stage 3 (opt-in target): Verify worker image with headless Playwright Chromium
# Build with: docker build --target verify-runner .
FROM runner-base AS verify-runner

USER root

ENV PLAYWRIGHT_SKIP_BROWSER_DOWNLOAD=1 \
    PLAYWRIGHT_CHROMIUM_EXECUTABLE_PATH=/usr/bin/chromium-browser \
    VERIFY_RUNNER_PACKAGE_JSON=/app/verify-runner/package.json

RUN apk add --no-cache nodejs npm chromium nss freetype harfbuzz ttf-freefont && \
    test -x "${PLAYWRIGHT_CHROMIUM_EXECUTABLE_PATH}" && \
    "${PLAYWRIGHT_CHROMIUM_EXECUTABLE_PATH}" --version && \
    mkdir -p /app/verify-runner && \
    printf '{"name":"scandrix-verify-runner","private":true}\n' > /app/verify-runner/package.json && \
    npm install --prefix /app/verify-runner --no-save --no-audit --no-fund playwright-core@1.52.0 && \
    npm cache clean --force && \
    chown -R scandrix:scandrix /app/verify-runner

USER scandrix:scandrix

# Stage 4 (default): Minimal Production Image without browser dependencies
FROM runner-base AS runner

USER scandrix:scandrix
