#!/usr/bin/env bash
set -euo pipefail

WEB_PORT="${PORT:-42617}"
SYNCER_ADDR="0.0.0.0:${WEB_PORT}"
SYNCER_CONFIG="${LIVESYNC_CONFIG_PATH:-/app/data/config.yaml}"
VAULT_DIR="${LIVESYNC_VAULT_DIR:-/app/vault}"
DB_PATH="${LIVESYNC_DB_PATH:-/app/data/metadata.db}"

mkdir -p "${VAULT_DIR}" "$(dirname "${DB_PATH}")" "$(dirname "${SYNCER_CONFIG}")"

echo "[entrypoint] Starting obsidian-headless-syncer daemon on ${SYNCER_ADDR} (vault=${VAULT_DIR})..."
exec obsidian-headless-syncer daemon \
  --config "${SYNCER_CONFIG}" \
  --vault "${VAULT_DIR}" \
  --db "${DB_PATH}" \
  --mcp \
  --mcp-addr "${SYNCER_ADDR}"
