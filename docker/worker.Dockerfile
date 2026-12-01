FROM golang:1.27.2-alpine AS builder
ENV GOTOOLCHAIN=auto
RUN apk add --no-cache git ca-certificates tzdata
WORKDIR /build
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -ldflags="-s -w" -o /build/bin/scandrix-worker ./cmd/worker

FROM alpine:3.21 AS runner
RUN apk add --no-cache ca-certificates tzdata git && \
    addgroup -g 10001 -S scandrix && \
    adduser -u 10001 -S scandrix -G scandrix -h /home/scandrix
WORKDIR /app
COPY --from=builder /build/bin/scandrix-worker /app/bin/scandrix-worker
COPY --from=builder /build/LICENSE /app/LICENSE
RUN chown -R scandrix:scandrix /app
USER scandrix:scandrix
ENTRYPOINT ["/app/bin/scandrix-worker"]
