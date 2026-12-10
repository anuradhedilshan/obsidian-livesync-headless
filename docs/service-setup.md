# Running as a Background Service

`obsidian-headless-syncer` runs cleanly as a long-lived background service on Linux (`systemd`) or macOS (`launchd`), keeping your vault synced continuously while serving `/obsidian/` and `/mcp`.

---

## 1. Linux (`systemd`)

Unit file template: [deploy/systemd/obsidian-headless-syncer.service](../deploy/systemd/obsidian-headless-syncer.service)  
Config template: [deploy/config.example.yaml](../deploy/config.example.yaml)

```bash
# 1. Create dedicated user and directories
sudo useradd --system --no-create-home --shell /usr/sbin/nologin obsidian || true
sudo mkdir -p /etc/obsidian-headless-syncer /var/lib/obsidian-headless-syncer/vault /var/lib/obsidian-headless-syncer/data
sudo chown -R obsidian:obsidian /var/lib/obsidian-headless-syncer

# 2. Install binary (if not already in /usr/local/bin)
sudo install -m 0755 ./obsidian-headless-syncer /usr/local/bin/obsidian-headless-syncer

# 3. Create configuration (either copy example YAML or run `setup`)
sudo cp deploy/config.example.yaml /etc/obsidian-headless-syncer/config.yaml
sudo chmod 0600 /etc/obsidian-headless-syncer/config.yaml
sudo chown obsidian:obsidian /etc/obsidian-headless-syncer/config.yaml
# Edit /etc/obsidian-headless-syncer/config.yaml with your R2/S3 credentials or setup_uri

# Or generate config.yaml using the CLI:
# sudo -u obsidian obsidian-headless-syncer setup \
#   --config /etc/obsidian-headless-syncer/config.yaml \
#   --vault /var/lib/obsidian-headless-syncer/vault \
#   --db /var/lib/obsidian-headless-syncer/data/metadata.db \
#   --uri-passphrase "YOUR_URI_PASSPHRASE" \
#   'obsidian://setuplivesync?settings=...'

# 4. Install and start the systemd service
sudo cp deploy/systemd/obsidian-headless-syncer.service /etc/systemd/system/
sudo systemctl daemon-reload
sudo systemctl enable --now obsidian-headless-syncer

# 5. Check status & logs
sudo systemctl status obsidian-headless-syncer
sudo journalctl -u obsidian-headless-syncer -f
```

### Optional Environment Overrides (`/etc/obsidian-headless-syncer/env`)
Create `/etc/obsidian-headless-syncer/env` (`chmod 0600`) to set secrets outside `config.yaml`:

```env
LIVESYNC_MCP_AUTH_TOKEN=replace-with-strong-secret
LIVESYNC_MCP_OAUTH=true
LIVESYNC_MCP_OAUTH_ISSUER=https://notes.example.com
```

---

## 2. macOS (`launchd`)

Plist template: [deploy/launchd/com.obsidian.headless-syncer.plist](../deploy/launchd/com.obsidian.headless-syncer.plist)

```bash
mkdir -p ~/.config/obsidian-headless-syncer
cp deploy/config.example.yaml ~/.config/obsidian-headless-syncer/config.yaml
# Edit ~/.config/obsidian-headless-syncer/config.yaml and replace YOUR_USER in the plist

cp deploy/launchd/com.obsidian.headless-syncer.plist ~/Library/LaunchAgents/
launchctl load -w ~/Library/LaunchAgents/com.obsidian.headless-syncer.plist
```

---

## 3. Reverse Proxy with Caddy / Nginx (HTTPS)

If exposing `/obsidian/` and `/mcp` publicly, keep `--mcp-addr 127.0.0.1:8765` and terminate TLS with Caddy or Nginx:

```caddyfile
notes.example.com {
    reverse_proxy 127.0.0.1:8765
}
```

Set `--mcp-oauth-issuer https://notes.example.com` (or `LIVESYNC_MCP_OAUTH_ISSUER`) so OAuth 2.1 discovery URLs match your public HTTPS domain.
