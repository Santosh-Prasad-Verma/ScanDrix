FROM --platform=$BUILDPLATFORM golang:1.26.0-alpine AS builder
ENV GOTOOLCHAIN=local
RUN apk add --no-cache git ca-certificates tzdata
WORKDIR /build
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG TARGETOS=linux
ARG TARGETARCH=amd64
RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} go build -ldflags="-s -w" -o /build/bin/scandrix-server ./cmd/server

FROM alpine:3.25 AS runner
RUN apk add --no-cache ca-certificates tzdata git && \
    addgroup -g 10001 -S scandrix && \
    adduser -u 10001 -S scandrix -G scandrix -h /home/scandrix
WORKDIR /app
COPY --from=builder /build/bin/scandrix-server /app/bin/scandrix-server
COPY --from=builder /build/LICENSE /app/LICENSE
RUN mkdir -p /app/data /app/sandboxes /app/logs && \
    chown -R scandrix:scandrix /app
USER scandrix:scandrix
EXPOSE 8080 8081 9090
ENTRYPOINT ["/app/bin/scandrix-server"]
