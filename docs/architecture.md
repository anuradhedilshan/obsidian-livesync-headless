# Architecture & Data Model

## System Overview

```text
Cloudflare R2 / S3 (<seq>-docs.jsonl.gz)
        │  ▲
        ▼  │  (E2EE V2/V1, DEFLATE, Rabin-Karp v3, xxHash64)
┌─────────────────────────────────────────────────────────────┐
│                obsidian-headless-syncer (Go)                │
│                                                             │
│  Sync Engine ──▶ Unencrypted Vault (./vault/*.md)           │
│       │                 ▲                                   │
│       ▼                 │ (fsnotify + echo suppression)     │
│  SQLite (WAL) ◀──▶ RAM Index (sync.RWMutex)                 │
│  (metadata.db)          ▲                                   │
│                         │                                   │
│  HTTP (:8765 / $PORT) ─┴─ stdio (obsidian-headless-syncer  │
│  ├── /mcp, /sse, /message    mcp)                           │
│  ├── /obsidian/ (Vault Board: Notes, Status, Logs, Tokens)  │
│  ├── /oauth/*, /.well-known/* (OAuth 2.1 + PKCE)            │
│  └── /healthz                                               │
└─────────────────────────────────────────────────────────────┘
```

---

## LiveSync S3/R2 Journal Protocol

- **Journal Packs (`<seq>-docs.jsonl.gz`):** Encrypted (E2EE V2 HKDF+AES-GCM or V1) and DEFLATE-compressed streams of CouchDB metadata docs and `~h:` compact chunk frames.
- **Control Objects:**
  - `_obsidian_livesync_journal_sync_parameters.json` — Protocol version and PBKDF2 salt (Security Seed).
  - `_00000000-milestone.json` — Accepted nodes, lock status, and `TweakValues`.
- **Chunking & Hashing:** `v3-rabin-karp` content-defined splitting with `xxHash64` (or `HMAC-SHA-256` when `idDerivationVersion: 1` is active) and `h:+` prefixing for encrypted vaults.
- **Revision-Tree Safety:** Tracks `parent_rev` in SQLite `revisions` so `_deleted: true` tombstones on losing conflict branches never delete active non-deleted files.
- **Vault Restore & Wipe Guard:** `pull` automatically restores missing synced files from cached chunks in SQLite; `push` refuses mass-deletion if `./vault` is empty while active files exist.

---

## Readable SQLite Metadata Database (`metadata.db`)

Opened in SQLite **WAL mode** so external tools and AI agents can query concurrently without blocking sync, and mirrored in RAM (`internal/memindex`) for sub-millisecond reads:

| Table | Contents |
|---|---|
| `files` | `path`, `doc_id`, `namespace`, `file_type`, `size`, `ctime`, `mtime`, `content_hash`, `current_rev`, `deleted`, `has_conflict`, `sync_status`, `title`, `word_count` |
| `file_headings` | Markdown `H1`–`H6` outline with `line_start` and `line_end` |
| `file_frontmatter` | Parsed YAML frontmatter properties (`key`, `value_text`, `value_json`, `value_type`) with `YYYY-MM-DD` date preservation |
| `file_tags` | Frontmatter and inline `#tags` |
| `file_links` | Outgoing `[[wikilinks]]`, `![[embeds]]`, and Markdown links |
| `ai_metadata` | AI-enriched `summary`, `keywords_json`, `entities_json`, `token_estimate`, `custom_json`, `ai_indexed_hash` |
| `files_fts` | SQLite FTS5 full-text search index over note titles and bodies |
| `revisions` | CouchDB-compatible `_revisions` history |
| `conflicts` | Unresolved conflict branches |
| `journals` | Processed/uploaded/failed/skipped R2 journal log |
| `chunks` | Local chunk cache (`h:...` / `h:+...`) |
| `sync_state` | Runtime state (`last_pull_at`, `last_push_at`, `failed_journal`) |
