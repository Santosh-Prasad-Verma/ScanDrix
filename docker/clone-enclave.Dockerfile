# syntax=docker/dockerfile:1
# Secretless isolated Git Clone Enclave (P0-05)
# Build context: repository root (docker build -f docker/clone-enclave.Dockerfile .)
FROM golang:1.26.0-bookworm AS builder

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd/clone-enclave ./cmd/clone-enclave
COPY internal/core/idgen ./internal/core/idgen
COPY internal/core/log ./internal/core/log
COPY internal/core/observability ./internal/core/observability
COPY internal/netguard ./internal/netguard
COPY internal/sandbox/contracts ./internal/sandbox/contracts
COPY internal/sandbox/enclave ./internal/sandbox/enclave
COPY internal/telemetry ./internal/telemetry
COPY pkg ./pkg

RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/clone-enclave ./cmd/clone-enclave

FROM debian:bookworm-slim
# Debian Bookworm security point releases prune superseded patch versions; track latest patched versions within the pinned bookworm-slim base.
# hadolint ignore=DL3008
RUN apt-get update && apt-get install -y --no-install-recommends git ca-certificates && \
    rm -rf /var/lib/apt/lists/* && \
    groupadd -g 10002 enclave && useradd -m -u 10002 -g enclave -s /bin/sh enclave
COPY --from=builder /out/clone-enclave /usr/local/bin/clone-enclave
USER enclave:enclave
EXPOSE 8091
ENTRYPOINT ["/usr/local/bin/clone-enclave"]
