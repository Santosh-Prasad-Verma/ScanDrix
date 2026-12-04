# ═══════════════════════════════════════════════════════════════
# ScanDrix AI - MCP Manager Service
# Copyright (c) 2026 ScanDrix AI.
# Licensed under the GNU Affero General Public License v3.0 (AGPL-3.0).
# ═══════════════════════════════════════════════════════════════

FROM --platform=$BUILDPLATFORM golang:1.25.3-alpine AS builder
ENV GOTOOLCHAIN=auto
RUN apk add --no-cache git ca-certificates tzdata
WORKDIR /build
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG TARGETOS=linux
ARG TARGETARCH=amd64
RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} go build -ldflags="-s -w" -o /build/bin/scandrix-mcp-manager ./cmd/mcp-manager

FROM alpine:3.21 AS runner
RUN apk add --no-cache ca-certificates tzdata curl && \
    addgroup -g 10001 -S scandrix && \
    adduser -u 10001 -S scandrix -G scandrix -h /home/scandrix
WORKDIR /app
COPY --from=builder /build/bin/scandrix-mcp-manager /app/bin/scandrix-mcp-manager
COPY --from=builder /build/LICENSE /app/LICENSE
RUN chown -R scandrix:scandrix /app
USER scandrix:scandrix
EXPOSE 3101
HEALTHCHECK --interval=30s --timeout=10s --retries=3 --start-period=10s \
    CMD ["/bin/sh", "-c", "curl -f http://127.0.0.1:3101/health || exit 1"]
ENTRYPOINT ["/app/bin/scandrix-mcp-manager"]
