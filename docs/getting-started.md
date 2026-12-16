# Getting Started

## 1. Install Binary

### Option A: Download Release Archive
Download the archive for your OS/architecture (`linux_amd64`, `linux_arm64`, `darwin_amd64`, `darwin_arm64`, `windows_amd64`) from GitHub Releases, verify with `sha256sum -c checksums.txt`, and install:

```bash
tar -xzf obsidian-headless-syncer_<version>_linux_amd64.tar.gz
cd obsidian-headless-syncer_<version>_linux_amd64
sudo install -m 0755 obsidian-headless-syncer /usr/local/bin/obsidian-headless-syncer
obsidian-headless-syncer version
```

### Option B: Build from Source (Requires Go 1.25+)
```bash
make build
# Or install directly to /usr/local/bin:
sudo make install
```

---

## 2. Configure & Run in CLI Mode

### Using a LiveSync Setup URI (Recommended)
Export the Setup URI from Obsidian LiveSync's **Copy settings as a new Setup URI** command and wrap it in single quotes. `--uri-passphrase` is optional if you exported a Time-bound or unencrypted Setup URI with an empty password (and `setup` prompts interactively if a passphrase is needed):

```bash
# Without a Setup URI passphrase (Time-bound empty-password / plain Setup URI)
obsidian-headless-syncer setup \
  --vault ./vault \
  --db ./data/metadata.db \
  'obsidian://setuplivesync?settings=...'

# With a Setup URI passphrase
obsidian-headless-syncer setup \
  --uri-passphrase "YOUR_URI_PASSPHRASE" \
  --vault ./vault \
  --db ./data/metadata.db \
  'obsidian://setuplivesync?settings=...'

obsidian-headless-syncer config validate
```

### Using Explicit S3 / Cloudflare R2 Credentials
```bash
obsidian-headless-syncer init \
  --s3-endpoint "https://<account-id>.r2.cloudflarestorage.com" \
  --s3-region auto \
  --s3-bucket "my-obsidian-vault" \
  --s3-access-key "..." \
  --s3-secret-key "..." \
  --passphrase "your-e2ee-passphrase" \
  --vault ./vault \
  --db ./data/metadata.db
```

### Common CLI Commands
```bash
obsidian-headless-syncer pull              # Pull remote changes into ./vault
obsidian-headless-syncer push              # Push local edits to S3/R2
obsidian-headless-syncer sync              # Run pull-then-push once
obsidian-headless-syncer status            # Show sync status & counts
obsidian-headless-syncer ls                # List indexed vault files
obsidian-headless-syncer cat "Inbox.md"    # Print a note to stdout
obsidian-headless-syncer daemon --mcp-auth-token "your-secret-token"
```

Open `http://127.0.0.1:8765/obsidian/` in your browser while `daemon` is running to view/edit notes, check live sync logs, and manage MCP tokens.

---

## 3. Docker Compose

```bash
export LIVESYNC_SETUP_URI='obsidian://setuplivesync?settings=...'
# Omit LIVESYNC_URI_PASSPHRASE if your Setup URI was exported with an empty password
export LIVESYNC_URI_PASSPHRASE="your-uri-passphrase"
export LIVESYNC_MCP_AUTH_TOKEN="your-secret-token"

docker compose up -d --build
```

- `./vault` → Plain unencrypted Obsidian files
- `./data` → `metadata.db` (SQLite) & `config.yaml`
- `http://localhost:42617/obsidian/` → Web Vault Board (Viewer/Editor, Sync Status & Logs, MCP Tokens)
- `http://localhost:42617/mcp` → MCP HTTP endpoint (`/sse` for SSE, `/healthz` for health)
- `docker compose logs -f` → View live logs

---

## 4. Heroku Single-Image Deployment

[heroku.yml](../heroku.yml) and [Dockerfile](../Dockerfile) are located at the repository root:

```bash
heroku create your-app-name
heroku stack:set container -a your-app-name

heroku config:set -a your-app-name \
  LIVESYNC_SETUP_URI='obsidian://setuplivesync?settings=...' \
  LIVESYNC_URI_PASSPHRASE='your-uri-passphrase' \
  LIVESYNC_MCP_AUTH_TOKEN='your-secret-token'

git push heroku main
```

> **Note:** Heroku dyno disks are ephemeral. Because S3/R2 is your source of truth, `obsidian-headless-syncer` automatically pulls and restores the entire vault on every dyno restart.
