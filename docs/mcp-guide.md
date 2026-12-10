# MCP Server Guide (HTTP, SSE & stdio)

`obsidian-headless-syncer` exposes your Obsidian vault and readable SQLite/RAM metadata over the **Model Context Protocol (MCP)** so AI agents can use it as an authoritative source of truth.

---

## 1. Connecting Clients

### HTTP / SSE (External AI Clients — Gemini, Claude, Cursor)
```json
{
  "mcpServers": {
    "obsidian-syncer": {
      "httpUrl": "http://localhost:42617/mcp",
      "headers": {
        "Authorization": "Bearer YOUR_LIVESYNC_MCP_AUTH_TOKEN"
      }
    }
  }
}
```
- **Heroku URL:** `https://<your-app>.herokuapp.com/mcp` (or `/sse`)
- **Local `go run ... daemon` URL:** `http://127.0.0.1:8765/mcp` (or `/sse`)
- **Authentication:** Set `--mcp-auth-token` / `LIVESYNC_MCP_AUTH_TOKEN`. Clients can authenticate using:
  1. **OAuth 2.1 + PKCE (`S256`):** Automatic discovery via `/.well-known/oauth-protected-resource` and `/.well-known/oauth-authorization-server` (dynamic registration at `/oauth/register`, authorize at `/oauth/authorize`, token exchange at `/oauth/token`). Log in with your `LIVESYNC_MCP_AUTH_TOKEN` (or `--mcp-oauth-password`).
  2. **Web Vault Board & Auth Manager (`/obsidian/`):** Open `https://<your-app>.herokuapp.com/obsidian/` in a browser, sign in with your `LIVESYNC_MCP_AUTH_TOKEN`, and browse/edit Markdown notes, view live syncer status & logs, trigger **Sync Now**, and create/revoke named Bearer tokens (`obs_mcp_...`). (`/oauth/ui` and `/auth` also remain available for token management.)
  3. **Static Bearer / API Key:** `Authorization: Bearer <token>` or `X-API-Key: <token>`.

### Standalone `stdio` (Local AI Clients)
```json
{
  "mcpServers": {
    "obsidian-syncer": {
      "command": "/path/to/obsidian-headless-syncer",
      "args": [
        "mcp",
        "--vault", "./vault",
        "--db", "./data/metadata.db",
        "--config", "./data/config.yaml"
      ]
    }
  }
}
```

### Container Paths
Inside the Docker/Heroku container, files are stored cleanly at:
- **Binary:** `/usr/local/bin/obsidian-headless-syncer`
- **Vault:** `/app/vault`
- **Metadata DB:** `/app/data/metadata.db`
- **Config:** `/app/data/config.yaml`

---

## 2. Testing MCP with `curl`

```bash
# 1. Health check (unauthenticated)
curl -s http://localhost:42617/healthz

# 2. Initialize MCP session
curl -i -s -X POST http://localhost:42617/mcp \
  -H "Content-Type: application/json" \
  -H "Accept: application/json, text/event-stream" \
  -H "Authorization: Bearer YOUR_TOKEN" \
  -d '{
    "jsonrpc": "2.0",
    "id": 1,
    "method": "initialize",
    "params": {
      "protocolVersion": "2025-03-26",
      "capabilities": {},
      "clientInfo": { "name": "curl-test", "version": "1.0" }
    }
  }'

# 3. Call get_vault_tree (use Mcp-Session-Id from step 2)
curl -s -X POST http://localhost:42617/mcp \
  -H "Content-Type: application/json" \
  -H "Accept: application/json, text/event-stream" \
  -H "Authorization: Bearer YOUR_TOKEN" \
  -H "Mcp-Session-Id: <SESSION_ID>" \
  -d '{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"get_vault_tree","arguments":{}}}'
```

---

## 3. MCP Tools Reference

| Category | Tool | Description |
|---|---|---|
| **Setup & Config** | `get_setup_status` | Check setup status; optional `test_connection: true` tests R2 |
| | `get_config` | Return active config with secrets redacted |
| | `update_config` | Update Setup URI, R2, passphrase, or sync intervals & hot-reload |
| **Vault & Files** | `get_vault_tree` | Clean folder/file hierarchy (`include_metadata: true` for inline metadata) |
| | `read_note` | Read UTF-8 note (full or `line_start..line_end`) or binary Base64 + `content_hash` |
| | `update_note` | Create/overwrite/append/prepend text or Base64 binary; `expected_hash` lock + inline AI metadata |
| | `delete_note` | Delete file and queue logical deletion for R2 sync |
| | `move_or_rename` | Move or rename a note/attachment within the vault |
| | `manage_folder` | `create` or `delete_empty` folder |
| **Search** | `locate_files` | RAM filters (`tag`, `frontmatter`, `heading`, `keyword`, `ext`, `modified_after`, `fuzzy`, `sort_by`, pagination) or SQLite FTS5 `fts_query` with snippets |
| | `grep_notes` | Regex/text line search returning exact line numbers and `content_hash` |
| **Obsidian & AI** | `analyze_links` | Outgoing links, backlinks, broken links (`#Heading`, `.base`, `.canvas` aware) |
| | `list_attachments` | Non-Markdown files, `orphaned_only`, image dimensions & PDF page count |
| | `get_knowledge_insights` | Tag clusters, backlink suggestions, broken link summary, orphaned notes |
| | `check_metadata_status` | Counts + `missing_paths` and `stale_paths` |
| | `list_unindexed_notes` | Notes needing initial or updated AI metadata |
| | `set_ai_metadata` | Save summary, keywords, entities, and `custom_json` for one note |
| | `batch_set_ai_metadata` | Save AI metadata for multiple notes in one call |
| **Sync & Maintenance** | `sync_now` | Trigger immediate `pull`, `push`, `pull-then-push`, or `push-then-pull` |
| | `list_conflicts` | List active unresolved sync conflicts |
| | `resolve_conflict` | Mark a conflict resolved |
| | `maintenance` | `rebuild_index`, `backup_db` (`VACUUM INTO`), `find_duplicates`, `diagnostics` |

### Resources & Prompts
- **Resources:** `vault://tree`, `vault://sync/status`, `vault://conflicts`
- **Prompts:** `enrich_vault_metadata`
