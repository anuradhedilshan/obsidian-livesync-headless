# obsidian-headless-syncer

[![Release](https://github.com/anuradhedilshan/obsidian-livesync-headless/actions/workflows/release.yml/badge.svg)](https://github.com/anuradhedilshan/obsidian-livesync-headless/actions/workflows/release.yml)

> **Port Notice:** This project is a standalone headless Go port/implementation of the S3/R2 Journal Sync, chunking, and E2EE protocol from **[Obsidian Self-Hosted LiveSync (`obsidian-livesync`)](https://github.com/vrtmrz/obsidian-livesync)**.

A standalone, zero-CGo Go CLI, background sync service, **Web Vault Board (`/obsidian/`)**, and **MCP (Model Context Protocol) server** with **OAuth 2.1 + PKCE** for **Obsidian Self-Hosted LiveSync** over **S3-compatible Object Storage** (Cloudflare R2, MinIO, AWS S3).

- **Unencrypted Vault Mirror:** Pulls, decrypts (E2EE V2/V1), and maintains a plain local copy of your Obsidian vault.
- **Bi-Directional Sync:** Watches local & dashboard/AI edits (`fsnotify` + MCP + `/obsidian/`) and pushes encrypted LiveSync journal packs back to S3/R2.
- **Web Vault Board (`/obsidian/`):** Built-in Markdown viewer & editor (`Read` / `Split` / `Edit` with `[[wikilink]]` support), live syncer status & logs, and MCP token management.
- **MCP + OAuth 2.1:** Exposes vault tools & SQLite/RAM metadata over HTTP (`/mcp`), SSE (`/sse`), and `stdio`, with RFC 9728/8414/7591 OAuth 2.1 PKCE and `/oauth/ui`.
- **Single-Binary Release & Service Ready:** Cross-platform static binaries (`linux`, `macOS`, `Windows`), `systemd` & `launchd` service units, Docker, and Heroku support.

---

## Documentation

| Guide | What's Inside |
|---|---|
| **[Getting Started](docs/getting-started.md)** | Installing from release archives or source, CLI mode setup (`setup` / `init`), Docker, and Heroku |
| **[Running as a Service](docs/service-setup.md)** | Installing as a Linux `systemd` service, macOS `launchd` agent, and reverse-proxy / TLS setup |
| **[Configuration & CLI](docs/configuration.md)** | Precedence rules, YAML config (`deploy/config.example.yaml`), CLI flags, `LIVESYNC_*` env vars, and CLI commands |
| **[MCP & Web Board Guide](docs/mcp-guide.md)** | `/obsidian/` Vault Board, OAuth 2.1 PKCE, HTTP/SSE/`stdio` client configs, `curl` tests, and MCP tools |
| **[Architecture & Data Model](docs/architecture.md)** | System diagram, R2 Journal Sync protocol, and SQLite `metadata.db` schema |

---

## Quick Start

### 1. CLI Mode (Local Binary or Release Archive)
```bash
# Build from source (or download a release archive from GitHub Releases)
make build

# Configure using your Obsidian LiveSync Setup URI (omit --uri-passphrase if exported with empty password)
./obsidian-headless-syncer setup 'obsidian://setuplivesync?settings=...'
# Or with a Setup URI passphrase:
# ./obsidian-headless-syncer setup --uri-passphrase "your-uri-passphrase" 'obsidian://setuplivesync?settings=...'

# One-shot pull / push / sync in CLI mode
./obsidian-headless-syncer pull
./obsidian-headless-syncer sync

# Or run the continuous sync daemon + /obsidian/ board + MCP server
./obsidian-headless-syncer daemon --mcp-auth-token "your-secret-token"
```

### 2. Docker Compose
```bash
export LIVESYNC_SETUP_URI='obsidian://setuplivesync?settings=...'
export LIVESYNC_URI_PASSPHRASE='your-uri-passphrase'
export LIVESYNC_MCP_AUTH_TOKEN='your-secret-token'
docker compose up -d --build
```

### 3. Build Release Archives
```bash
make release VERSION=v1.0.0
# Outputs tar.gz / zip archives + checksums.txt in ./dist/v1.0.0/
```

---

## Origin & Attribution

`obsidian-headless-syncer` is a headless Go port of the S3/R2 journal sync, Rabin-Karp v3 chunking, revision-tree, and HKDF/AES-GCM E2EE protocol created by **[Obsidian Self-Hosted LiveSync](https://github.com/vrtmrz/obsidian-livesync)** (`vrtmrz/obsidian-livesync`), designed to run without the Obsidian Electron desktop app on servers, containers, and AI workflows.
