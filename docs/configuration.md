# Configuration & CLI Reference

## Configuration Precedence

Settings are resolved in strict order:

1. **CLI Flags** (`--s3-bucket`, `--passphrase`, etc.)
2. **Environment Variables** (`LIVESYNC_*`)
3. **YAML Config File** (`--config ./data/config.yaml`)
4. **Built-in Defaults**

---

## Flags & Environment Variables

| CLI Flag | Env Var | Default | Description |
|---|---|---|---|
| `--config` | — | `./data/config.yaml` | Path to YAML config file |
| `--vault` | `LIVESYNC_VAULT_DIR` | `./vault` | Unencrypted local vault directory |
| `--db` | `LIVESYNC_DB_PATH` | `./data/metadata.db` | SQLite metadata database path |
| `--setup-uri` | `LIVESYNC_SETUP_URI` | `""` | Obsidian LiveSync Setup URI (decoded in memory to populate S3, crypto, chunking, and sync settings) |
| `--uri-passphrase` | `LIVESYNC_URI_PASSPHRASE` | `""` | Passphrase to decrypt an encrypted Setup URI (defaults to `--passphrase` / `crypto.passphrase` if omitted) |
| `--s3-endpoint` | `LIVESYNC_S3_ENDPOINT` | `""` | S3/R2 endpoint URL |
| `--s3-region` | `LIVESYNC_S3_REGION` | `auto` | Region (`auto` for Cloudflare R2) |
| `--s3-bucket` | `LIVESYNC_S3_BUCKET` | `""` | Bucket name |
| `--s3-prefix` | `LIVESYNC_S3_PREFIX` | `""` | Optional object key prefix |
| `--s3-access-key` | `LIVESYNC_S3_ACCESS_KEY` | `""` | Access key ID |
| `--s3-secret-key` | `LIVESYNC_S3_SECRET_KEY` | `""` | Secret access key |
| `--s3-path-style` | `LIVESYNC_S3_PATH_STYLE` | `false` | Use path-style S3 addressing |
| `--passphrase` | `LIVESYNC_PASSPHRASE` | `""` | E2EE passphrase |
| `--encrypt` | `LIVESYNC_ENCRYPT` | `true` | Enable E2EE |
| `--sync-sequence` | `LIVESYNC_SYNC_SEQUENCE` | `pull-then-push` | `pull-then-push`, `push-then-pull`, `pull-only`, `push-only` |
| `--pull-interval` | `LIVESYNC_PULL_INTERVAL` | `30s` | Time-based S3 pull interval (`0` to disable) |
| `--push-interval` | `LIVESYNC_PUSH_INTERVAL` | `15s` | Time-based S3 push interval (`0` to disable) |
| `--watch-fs` | `LIVESYNC_WATCH_FS` | `true` | Watch local vault via `fsnotify` |
| `--push-on-fs-event` | `LIVESYNC_PUSH_ON_FS_EVENT` | `true` | Trigger sync on local file edits |
| `--push-on-mcp-write` | `LIVESYNC_PUSH_ON_MCP_WRITE` | `true` | Trigger sync on MCP writes |
| `--pull-before-mcp-read` | `LIVESYNC_PULL_BEFORE_MCP_READ` | `false` | Pull R2 before MCP `read_note` |
| `--debounce` | `LIVESYNC_DEBOUNCE` | `2s` | Coalesce rapid edit events |
| `--conflict-policy` | `LIVESYNC_CONFLICT_POLICY` | `auto-merge` | `auto-merge`, `keep-both`, `remote-wins`, `local-wins` |
| `--sync-hidden` | — | `false` | Sync hidden dotfiles (`i:`) |
| `--sync-customisations` | — | `false` | Sync `.obsidian/` customisations (`ix:`) |
| `--mcp` | `LIVESYNC_MCP_ENABLED` | `true` | Enable HTTP/SSE MCP server in `daemon` |
| `--mcp-addr` | `LIVESYNC_MCP_ADDR` | `:8765` | HTTP listen address for MCP + `/healthz` |
| `--mcp-auth-token` | `LIVESYNC_MCP_AUTH_TOKEN` | `""` | Bearer / `X-API-Key` token for MCP HTTP (also default OAuth/UI login password) |
| `--mcp-oauth` | `LIVESYNC_MCP_OAUTH` | `true` | Enable OAuth 2.1 PKCE endpoints and `/oauth/ui` auth manager |
| `--mcp-oauth-issuer` | `LIVESYNC_MCP_OAUTH_ISSUER` | `""` | Optional public base URL override for OAuth metadata (auto-detected from request if empty) |
| `--mcp-oauth-password` | `LIVESYNC_MCP_OAUTH_PASSWORD` | `""` | Optional login password override for OAuth UI/authorize (defaults to `--mcp-auth-token`) |
| `--mcp-allow-config-write` | `LIVESYNC_MCP_ALLOW_CONFIG_WRITE` | `true` | Allow MCP `update_config` tool |
| `--mcp-proxy-upstream` | `LIVESYNC_MCP_PROXY_UPSTREAM` | `""` | Reverse-proxy non-MCP routes (e.g. `http://127.0.0.1:42618`) |
| `-d`, `--debug` | `LIVESYNC_DEBUG` | `false` | Enable verbose `DEBUG` logging |

### Container Environment Variables

| Env Var | Default | Description |
|---|---|---|
| `PORT` | `42617` | Public HTTP port inside Docker/Heroku (mapped to `--mcp-addr 0.0.0.0:$PORT`) |
| `LIVESYNC_CONFIG_PATH` | `/app/data/config.yaml` | Config file path used by `entrypoint.sh` |

---

## Using Setup URI (`--setup-uri` / `LIVESYNC_SETUP_URI`)

`--setup-uri` (or `LIVESYNC_SETUP_URI`) lets you bootstrap configuration directly from an Obsidian LiveSync Setup URI (`obsidian://setuplivesync?settings=...`) on any command (`config show`, `config validate`, `init`, `pull`, `push`, `sync`, `daemon`, etc.).

- **In-memory resolution**: The URI is decoded at startup to populate S3/R2, E2EE/crypto, chunking, and sync settings for that run. The URI itself is never written to `config.yaml`.
- **Supported formats**: Salted HKDF (`%$`, persistent or 7-day UTC time-bound), V1 encrypted, plain JSON, and unencrypted base64 JSON.
- **Passphrase resolution order**: `--uri-passphrase` flag → `crypto.passphrase` (`--passphrase` / `LIVESYNC_PASSPHRASE` / `config.yaml`) → `LIVESYNC_URI_PASSPHRASE` env var (and `setup` prompts interactively if stdin is a TTY).
- **Empty-password / unencrypted URIs**: Omit `--uri-passphrase` and `LIVESYNC_URI_PASSPHRASE`.

### Environment Variable Examples

```bash
# Password-protected Setup URI
export LIVESYNC_SETUP_URI='obsidian://setuplivesync?settings=...'
export LIVESYNC_URI_PASSPHRASE='your-uri-passphrase'
obsidian-headless-syncer config show

# Empty-password or unencrypted Setup URI
unset LIVESYNC_URI_PASSPHRASE
export LIVESYNC_SETUP_URI='obsidian://setuplivesync?settings=...'
obsidian-headless-syncer config show
```

### CLI Flag Examples

```bash
# Preview resolved config without saving to disk
obsidian-headless-syncer config show \
  --uri-passphrase "your-uri-passphrase" \
  --setup-uri 'obsidian://setuplivesync?settings=...'

# Decode and save extracted settings to config.yaml
obsidian-headless-syncer setup --uri-passphrase "your-uri-passphrase" 'obsidian://setuplivesync?settings=...'

# Or without a Setup URI passphrase:
obsidian-headless-syncer setup 'obsidian://setuplivesync?settings=...'
```

---

## CLI Commands

```bash
# Setup & Config
obsidian-headless-syncer setup --uri-passphrase "..." 'obsidian://setuplivesync?settings=...'
obsidian-headless-syncer init [flags]
obsidian-headless-syncer config show [--redact=true]
obsidian-headless-syncer config validate

# Sync Operations
obsidian-headless-syncer pull [-f|--force]   # -f resets local state & re-pulls all journals
obsidian-headless-syncer push
obsidian-headless-syncer sync [--sync-sequence pull-then-push]
obsidian-headless-syncer daemon [--debug] [--mcp-auth-token "..."]

# Inspection & Recovery
obsidian-headless-syncer status
obsidian-headless-syncer ls [prefix]
obsidian-headless-syncer cat <path>
obsidian-headless-syncer info <path>
obsidian-headless-syncer resolve <path>
obsidian-headless-syncer journal-skip <journal-key>

# Standalone MCP (stdio)
obsidian-headless-syncer mcp
```
