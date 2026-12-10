# Implementation Plan: `obsidian-headless-syncer` (Go — S3 + SQLite Metadata + MCP Server)

> **Goal:** Build a standalone Go CLI, sync daemon, and **MCP (Model Context Protocol) server** that connects to an Obsidian Self-Hosted LiveSync **S3-compatible Object Storage** bucket, maintains an **unencrypted local copy** of the vault on disk alongside a **human/AI-readable SQLite metadata database**, and provides configurable **time-based and event-based pull/push sequencing** so an AI can use the vault and its metadata as a reliable **source of truth**.

---

## 1. Core Capabilities & Design Goals

1. **Bucket Credentials → Unencrypted Local Copy & Sync:**
   - Provide S3/MinIO/R2 credentials (`endpoint`, `bucket`, `region`, `access-key`, `secret-key`, `prefix`, `passphrase` / `setup-uri`) via CLI flags, environment variables, or config file.
   - Automatically downloads, decrypts, reassembles, and mirrors the entire vault into a plain, unencrypted local directory (`--vault`) and keeps it synchronized bi-directionally.
2. **100% Configurable from CLI:**
   - Every setting—S3 credentials, encryption/obfuscation options, vault/DB paths, pull/push sequence, polling intervals, event triggers, conflict policy, and MCP server transport—is configurable via CLI flags (`init`, `config`, `daemon`, `pull`, `push`, `sync`, `mcp`, etc.) without editing files manually.
3. **Readable Metadata Database (SQLite — Source of Truth for AI):**
   - Uses pure-Go **SQLite (`modernc.org/sqlite`)** (zero CGo, single static binary) with clean, documented, queryable tables instead of an opaque key-value blob.
   - Stores both **sync state** (received journals like `7-docs.jsonl.gz`, revision trees, conflict leaves, provenance) and **readable vault metadata** (paths, sizes, timestamps, SHA-256 content hashes, YAML frontmatter properties, `#tags`, `[[wikilinks]]` / backlinks, sync status).
4. **Built-in MCP Server (Read & Write Source of Truth):**
   - Exposes the vault and SQLite metadata database over **MCP** (`stdio` for local AI clients or `HTTP/SSE` for remote/daemon mode).
   - AI agents can **read** notes, frontmatter, tags, backlinks, and sync status, and **write/update/delete** notes & metadata—with writes atomically persisted to disk, indexed in SQLite, and queued for S3 push according to the configured sequence.
5. **Configurable Pull & Push Sequencing (Time-based & Event-based):**
   - Inspired by `temp/obsidian-livesync`'s `src/apps/cli/` (`daemon`, `sync`, `mirror`, `pull`, `push`, `fetch`, `rebuild`, `journal-skip`) and `replicationScheduling.ts`:
     - **Sequence modes:** `pull-then-push` (default), `push-then-pull`, `pull-only`, `push-only`.
     - **Time-based triggers:** Independent `--pull-interval` and `--push-interval` (or unified `--interval`).
     - **Event-based triggers:** `--watch-fs` (`fsnotify` on local vault with `--debounce`), `--push-on-mcp-write` (push immediately/debounced after AI writes), and `--pull-before-mcp-read` (optional freshness guarantee).

---

## 2. How `obsidian-livesync` S3 Journal Sync Works

Based on `temp/obsidian-livesync` (v1.0.53 — `docs/design_docs_of_journalsync_2nd.md`, `docs/datastructure.md`, `src/apps/cli/README.md`, `SetupRemoteBucket.svelte`):

### 2.1 S3 Bucket & Journal Pack Protocol (2nd Edition)
- **Bucket Settings (`BucketSyncSetting`):** `endpoint`, `region`, `bucket`, `bucketPrefix`, `accessKey`, `secretKey`, `forcePathStyle`, custom headers.
- **Control Objects in S3:**
  - `_obsidian_livesync_journal_sync_parameters.json`: Protocol version and PBKDF2 salt (**Security Seed**).
  - `_00000000-milestone.json`: `locked` flag, `accepted_nodes`, chunk version ranges, and preferred `TweakValues`.
- **Journal Packs (`<seq>-docs.jsonl.gz`):**
  - Append-only, chronologically ordered compressed streams of CouchDB-compatible documents carrying full `_revisions` trees and `_deleted` flags (`bulkGet({ revs: true })` / `new_edits: false` semantics).
  - **Receive (Pull):** List bucket objects → filter unseen journals in order → stream-download & decompress → apply missing revisions (`revsDiff` equivalent) → decrypt & reassemble chunks → write plain files to disk. Stops on first error; supports `journal-skip <journal-key>` recovery.
  - **Send (Push):** Collect local changes since last send checkpoint (omitting `(docID, rev)` pairs already received from remote journals) → chunk, compress, encrypt → pack into a new `<seq>-docs.jsonl.gz` → upload to S3.

### 2.2 Document, Chunk & Crypto Model
- **Metadata (`ChunkedMetadata`):** `_id`, `_rev`, `_revisions`, `_deleted`, `type` (`"plain"` UTF-8 text | `"newnote"` Base64 binary | legacy `"notes"`), `path`, `ctime`, `mtime`, `size`, `children: []string` (`h:...` / `h:+...`), `deleted: true` (logical deletion), `e_: true` (encrypted).
- **Chunks (`EntryLeaf`):** `_id: "h:..." | "h:+..."`, `type: "leaf"`, `data`.
- **Namespaces:** normal files (leading `/` if starting with `_`), `i:` (Hidden Files), `ix:` (`.obsidian/` Customisation Sync V2), `ps:` (legacy), `f:` (obfuscated path body).
- **Chunking & Compression:** `v3-rabin-karp` content-defined splitting + `xxHash64` (or `HMAC-SHA-256` with `idDerivationVersion: 1`) + optional raw `DEFLATE` (level 8, Base64 with marker).
- **E2EE & Path Obfuscation:**
  - **V2 (default):** Passphrase + Security Seed → HKDF → AES-GCM (`encryptInternalMetadata` for `i:`, `ix:`, `ps:`).
  - **V1 (legacy):** Passphrase-based AES encryption.
  - **Path Obfuscation:** Unicode NFC (`pathNormalizationVersion: 1`), optional case-folding, `f:<hash>`, and `idDerivationVersion: 1` (`PBKDF2-HMAC-SHA-256`, 310,000 iterations, `sls-id-v1:...`).

---

## 3. Readable Metadata Database (SQLite + Write-Through RAM Index)

Stored at `<db-path>/metadata.db` (pure-Go `modernc.org/sqlite`, WAL mode enabled so AI/external readers can query concurrently) and mirrored in a **write-through RAM index (`internal/memindex`, protected by `sync.RWMutex`)** for sub-millisecond MCP queries:

| Table | Purpose | Key Columns (Human & AI Readable) |
|---|---|---|
| `files` | Current state of every vault file | `path` (PK), `doc_id`, `namespace` (`note`/`hidden`/`customisation`), `file_type` (`plain`/`newnote`), `size`, `ctime`, `mtime`, `content_hash` (`sha256:...`), `current_rev`, `deleted`, `has_conflict`, `sync_status` (`synced`/`dirty_local`/`conflict`), `title`, `word_count`, `updated_at` |
| `file_headings` | Markdown outline (`H1`–`H6`) | `path`, `level`, `heading`, `line_start`, `line_end` (enables section-level reads/edits) |
| `file_frontmatter` | Parsed YAML frontmatter properties | `path`, `key`, `value_text`, `value_json`, `value_type` (`string`/`number`/`bool`/`array`/`date`) |
| `file_tags` | Indexed `#tags` & frontmatter tags | `path`, `tag` |
| `file_links` | `[[wikilinks]]` & markdown links | `source_path`, `target_path`, `link_text`, `is_resolved` |
| `ai_metadata` | AI-enriched content metadata | `path` (PK), `summary`, `keywords_json`, `entities_json`, `token_estimate`, `custom_json`, `ai_indexed_hash`, `ai_updated_at` |
| `files_fts` | SQLite FTS5 full-text search index | `path`, `title`, `body` (fast keyword search without scanning disk) |
| `revisions` | CouchDB-compatible `_revisions` history | `doc_id`, `rev`, `parent_rev`, `deleted`, `origin` (`remote`/`local`/`mcp`), `journal_key`, `created_at` |
| `conflicts` | Active `_conflicts` branches for review | `path`, `winning_rev`, `conflict_rev`, `ancestor_rev`, `conflict_type` (`text`/`binary`/`case`), `detected_at` |
| `journals` | Processed & uploaded S3/R2 journal log | `journal_key` (PK), `direction` (`pull`/`push`), `status` (`ok`/`failed`/`skipped`), `doc_count`, `error_msg`, `processed_at` |
| `chunks` | Local chunk metadata & cache index | `chunk_id` (PK), `size`, `compressed`, `ref_count` |
| `sync_state` | Key-value runtime state | `key` (`last_pull_at`, `last_push_at`, `node_id`, `tweak_values`, `failed_journal`) |

---

## 4. MCP Server Design (AI Source of Truth + Auto-Enrichment)

Exposed via `obsidian-headless-syncer mcp` (stdio) or `obsidian-headless-syncer daemon --mcp --mcp-addr :8765` (HTTP/SSE).

### MCP Server Instructions & Prompts (Initial & Incremental AI Enrichment)
- On MCP `initialize`, the server sends **built-in `Instructions`** + an **`enrich_vault_metadata` prompt** telling the AI agent:
  1. Treat this vault + metadata as the source of truth; always pass `expected_hash` on writes.
  2. Call `list_unindexed_notes` on first connection (and periodically) to find notes where `ai_metadata` is missing or stale (`ai_indexed_hash != content_hash`).
  3. Read those notes and call `set_ai_metadata` to store concise `summary`, `keywords`, `entities`, and `custom_json` in SQLite + RAM so future searches are instant and token-efficient.

### MCP Resources (Read-Only Context)
- `vault://files` — List of all active vault files with metadata
- `vault://file/{path}` — Unencrypted file content + parsed frontmatter/tags/links/headings
- `vault://conflicts` — Active unresolved conflicts
- `vault://sync/status` — Last pull/push timestamps, dirty count, failed journal state

### MCP Tools (Locate, Fetch, Update, Enrich & Sync)
- `locate_files` / `query_metadata` — Instant RAM + FTS5 search by frontmatter, `#tags`, `[[backlinks]]`, headings, AI keywords, or path prefix; returns compact metadata + `content_hash`.
- `read_note` — Read full note or a specific heading section (`line_start..line_end`), with optional `pull_first: true` for guaranteed R2 freshness; returns `content_hash` + `current_rev`.
- `update_note` / `replace_section` / `update_frontmatter` — Optimistically locked writes (`expected_hash` required to prevent overwriting concurrent Obsidian edits); writes atomically to disk, updates SQLite + RAM, and triggers R2 push if `--push-on-mcp-write` is enabled.
- `delete_note` — Logical delete (`deleted: true`), updating disk + SQLite + RAM + sync queue.
- `list_unindexed_notes` — Lists notes where `ai_metadata` is missing or `ai_indexed_hash != content_hash`.
- `set_ai_metadata` — Saves AI-generated `summary`, `keywords`, `entities`, and `custom_json` into `ai_metadata` (SQLite + RAM).
- `get_backlinks` — Return all notes linking to a given note path (served from RAM).
- `sync_now` — Trigger an immediate `pull`, `push`, `pull-then-push`, or `push-then-pull` cycle.
- `list_conflicts` / `resolve_conflict` — Inspect conflicting revisions and choose winner or save merged content.
- `get_config` / `update_config` / `test_connection` — Read current config (secrets redacted), update sync sequence/intervals/triggers/credentials (`config.yaml` + live hot-reload of the scheduler), and validate R2 connectivity. Guarded by `--mcp-allow-config-write` (default `true` for local/trusted use).

---

## 5. CLI Configuration & Pull/Push Sequencing

Every behavior is controllable from the CLI (flags override config file & env vars):

```bash
# 1. Initialize / Configure from S3 credentials or Setup URI
obsidian-headless-syncer init \
  --vault ./vault \
  --db ./state/metadata.db \
  --s3-endpoint https://s3.amazonaws.com \
  --s3-bucket my-obsidian-vault \
  --s3-region us-east-1 \
  --s3-access-key ... --s3-secret-key ... \
  --s3-prefix "" --s3-path-style \
  --passphrase "..." \
  --sync-sequence pull-then-push \
  --pull-interval 30s \
  --push-interval 10s \
  --watch-fs --push-on-event --debounce 2s

# Or import directly from LiveSync Setup URI:
obsidian-headless-syncer setup --vault ./vault --db ./state/metadata.db "obsidian://setuplivesync?..."

# 2. One-shot Pull / Push / Sync
obsidian-headless-syncer pull          # S3 -> SQLite + unencrypted local vault
obsidian-headless-syncer push          # Local vault changes -> S3 journal pack
obsidian-headless-syncer sync --sequence pull-then-push
obsidian-headless-syncer sync --sequence push-then-pull
obsidian-headless-syncer fetch --force # Clean rebuild of local DB + vault from S3

# 3. Daemon Mode (Time + Event Sequencing + Optional MCP HTTP Server)
obsidian-headless-syncer daemon \
  --sync-sequence pull-then-push \
  --pull-interval 60s \
  --push-interval 30s \
  --watch-fs \
  --push-on-fs-event \
  --push-on-mcp-write \
  --debounce 2s \
  --mcp --mcp-addr 127.0.0.1:8765

# 4. Standalone MCP Server (stdio for Claude/Cursor/Antigravity)
obsidian-headless-syncer mcp --vault ./vault --db ./state/metadata.db

# 5. Inspection & Recovery (inspired by src/apps/cli)
obsidian-headless-syncer status
obsidian-headless-syncer ls [prefix]
obsidian-headless-syncer cat <path>
obsidian-headless-syncer info <path>
obsidian-headless-syncer resolve <path> <rev>
obsidian-headless-syncer journal-skip <journal-key>
```

### Pull/Push Sequence & Trigger Matrix
| Option | Values | Behavior |
|---|---|---|
| `--sync-sequence` | `pull-then-push` (default), `push-then-pull`, `pull-only`, `push-only` | Controls execution order on `sync` and scheduled ticks. |
| `--pull-interval` | Duration (`30s`, `5m`, `0` to disable) | Time-based S3 journal polling schedule. |
| `--push-interval` | Duration (`10s`, `1m`, `0` to disable) | Time-based local-to-S3 journal upload schedule. |
| `--watch-fs` | `true` / `false` | Watch local `--vault` via `fsnotify` for external edits. |
| `--push-on-fs-event` | `true` / `false` | Trigger debounced push (or `pull-then-push`) immediately when local files change. |
| `--push-on-mcp-write` | `true` / `false` | Trigger debounced push immediately when AI writes via MCP. |
| `--debounce` | Duration (e.g., `2s`) | Coalesce rapid local/AI edits before packing a journal. |
| `--conflict-policy` | `auto-merge` (default), `keep-both`, `remote-wins`, `local-wins` | How unmergeable or concurrent edits are handled. |

### Easy, Accurate Configuration & Docker Deployment
To avoid manual typos in LiveSync's low-level settings (E2EE version, chunk size, compression, `idDerivationVersion`, `sls-id-v1` key), configuration supports **3 layered sources** with strict precedence:
`CLI Flags > Environment Variables (LIVESYNC_*) > config.yaml > Defaults`

1. **Zero-Mistake Setup URI (Recommended):**
   - Pass `--setup-uri` or `LIVESYNC_SETUP_URI` (copied once from Obsidian LiveSync's *Copy Setup URI* button). It automatically extracts exact R2 credentials, passphrase, path obfuscation, and `TweakValues`.
2. **Auto-Discovery from R2 Control Objects:**
   - Even if you only supply R2 credentials + passphrase, `obsidian-headless-syncer` automatically reads `_00000000-milestone.json` (`TweakValues`) and `_obsidian_livesync_journal_sync_parameters.json` (Security Seed) from your R2 bucket so sync settings always match Obsidian.
3. **Config Validation & Inspection:**
   - `obsidian-headless-syncer config validate` — checks R2 connectivity, passphrase decryption, and path permissions before starting.
   - `obsidian-headless-syncer config show --redact` — prints the effective resolved configuration with secrets masked.

#### Docker Compose Example (Cloudflare R2 + Unencrypted Vault + MCP)
```yaml
services:
  livesync:
    image: ghcr.io/your-org/obsidian-headless-syncer:latest
    restart: unless-stopped
    ports:
      - "8765:8765" # MCP HTTP/SSE + /healthz
    environment:
      # Option A: Easiest & most accurate (1 line from Obsidian)
      LIVESYNC_SETUP_URI: "${LIVESYNC_SETUP_URI}"
      # Option B: Or explicit Cloudflare R2 credentials
      # LIVESYNC_S3_ENDPOINT: "https://<account-id>.r2.cloudflarestorage.com"
      # LIVESYNC_S3_REGION: "auto"
      # LIVESYNC_S3_BUCKET: "my-obsidian-vault"
      # LIVESYNC_S3_ACCESS_KEY: "..."
      # LIVESYNC_S3_SECRET_KEY: "..."
      # LIVESYNC_PASSPHRASE: "..."
      LIVESYNC_SYNC_SEQUENCE: "pull-then-push"
      LIVESYNC_PULL_INTERVAL: "30s"
      LIVESYNC_PUSH_INTERVAL: "15s"
      LIVESYNC_WATCH_FS: "true"
      LIVESYNC_PUSH_ON_FS_EVENT: "true"
      LIVESYNC_PUSH_ON_MCP_WRITE: "true"
      LIVESYNC_DEBOUNCE: "2s"
      LIVESYNC_MCP_ENABLED: "true"
      LIVESYNC_MCP_ADDR: ":8765"
    volumes:
      - ./vault:/vault   # Plain unencrypted Obsidian files (shared with AI/git/tools)
      - ./data:/data     # SQLite metadata.db + config.yaml
```

---

## 6. Proposed Go Package Layout

```text
obsidian-headless-syncer/
├── cmd/obsidian-headless-syncer/main.go   # Cobra/CLI commands & flags
├── internal/
│   ├── config/                            # Config struct, CLI/env binding, Setup URI decoder
│   ├── crypto/                            # E2EE V1/V2, metadata crypto, idDerivation v1, DEFLATE
│   ├── chunker/                           # v3-rabin-karp splitter, xxHash64, reassembler
│   ├── s3journal/                         # aws-sdk-go-v2 S3 client, journal packs, control JSONs
│   ├── store/                             # SQLite (modernc.org/sqlite) schema, FTS5, migrations, queries
│   ├── memindex/                          # Write-through RAM metadata & graph index (sync.RWMutex)
│   ├── indexer/                           # Markdown frontmatter, headings, #tags, [[wikilinks]] extractor
│   ├── vault/                             # Atomic unencrypted FS R/W, NFC, fsnotify watcher
│   ├── sync/                              # Scheduler (time + event), pull, push, 3-way merge
│   ├── mcp/                               # MCP server (stdio + HTTP/SSE) tools & resources
│   └── testvectors/                       # Golden vectors from @vrtmrz/livesync-commonlib
├── go.mod
└── README.md
```

---

## 7. Phased Implementation Roadmap

### Phase 0: Wire-Format Verification & Golden Test Vectors
- Inspect `@vrtmrz/livesync-commonlib@0.8.1` (`JournalSyncCore`, `MinioStorageAdapter`) and `octagonal-wheels@0.1.57` in `/tmp` to extract exact S3 journal pack naming (`<seq>-docs.jsonl.gz`), JSONL framing, `%=` / `%$` E2EE prefixes, HKDF info strings, and Rabin-Karp constants.
- Generate golden test vectors so Go tests verify 100% byte-for-byte compatibility with Obsidian LiveSync.

### Phase 1: Scaffold, CLI Config, S3 Client & SQLite Metadata DB
- Initialize Go module (`go.mod`), CLI framework (`cobra`), full flag/config/Setup-URI support.
- Implement `internal/s3journal` (`aws-sdk-go-v2`) and `internal/store` (SQLite schema + migrations).

### Phase 2: Crypto, Compression & Rabin-Karp Chunker
- Implement `e2ee_v2`, `e2ee_v1`, `metadata_crypto`, `id_derivation`, `compress`, `rabin_karp`, and `xxhash64`.
- Pass 100% of Phase 0 golden vector tests.

### Phase 3: Pull & Local Unencrypted Mirror + Metadata Indexer
- Implement `pull`: S3 preflight (`_obsidian_livesync_journal_sync_parameters.json`, `_00000000-milestone.json`, `TweakValues`), ordered journal download, revision-tree application, chunk reassembly, atomic plain-file write, and Markdown metadata indexing (`frontmatter`, `tags`, `links`) into SQLite.
- Implement `journal-skip`, `fetch --force`, `ls`, `cat`, `info`.

### Phase 4: Push, Time/Event Scheduler & Conflict Resolution
- Implement `push`: collect dirty local/MCP changes, chunk, encrypt, omit already-received `(docID, rev)`, pack `<seq>-docs.jsonl.gz`, upload to S3.
- Implement `internal/sync` scheduler supporting `--sync-sequence`, `--pull-interval`, `--push-interval`, `--watch-fs`, `--push-on-fs-event`, `--push-on-mcp-write`, and `--debounce`.
- Implement 3-way merge conflict resolution (`go-diff/diffmatchpatch`) + `resolve` CLI command.

### Phase 5: Built-in MCP Server & E2E Testing
- Implement `internal/mcp` (`stdio` + HTTP/SSE) with all read/write vault & SQLite metadata tools/resources, wired to the sync scheduler.
- End-to-end integration tests against a local MinIO container (Obsidian LiveSync format compatibility + AI MCP read/write round-trip).
