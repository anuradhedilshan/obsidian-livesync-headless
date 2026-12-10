# Stage 1: Build static obsidian-headless-syncer binary
FROM golang:1.27-alpine AS builder
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd/ ./cmd/
COPY internal/ ./internal/
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/obsidian-headless-syncer ./cmd/obsidian-headless-syncer

# Stage 2: Minimal Debian runtime
FROM debian:bookworm-slim
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates curl && rm -rf /var/lib/apt/lists/*

COPY --from=builder /out/obsidian-headless-syncer /usr/local/bin/obsidian-headless-syncer
COPY entrypoint.sh /usr/local/bin/entrypoint.sh
RUN chmod +x /usr/local/bin/entrypoint.sh

WORKDIR /app
RUN mkdir -p /app/vault /app/data

ENV LIVESYNC_VAULT_DIR=/app/vault \
    LIVESYNC_DB_PATH=/app/data/metadata.db \
    LIVESYNC_MCP_ENABLED=true \
    PORT=42617

EXPOSE 42617
HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 \
  CMD curl -sf "http://127.0.0.1:${PORT:-42617}/healthz" || exit 1
ENTRYPOINT ["/usr/local/bin/entrypoint.sh"]
