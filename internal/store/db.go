package store

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"time"

	_ "modernc.org/sqlite"
)

// DB wraps the readable SQLite metadata & sync state database.
type DB struct {
	sql *sql.DB
}

// Open opens (or creates) the SQLite database at dbPath in WAL mode and runs migrations.
func Open(dbPath string) (*DB, error) {
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		return nil, fmt.Errorf("mkdir db dir: %w", err)
	}
	sqldb, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return nil, fmt.Errorf("open sqlite %s: %w", dbPath, err)
	}
	// Single writer connection avoids SQLITE_BUSY in-process; WAL allows concurrent readers.
	sqldb.SetMaxOpenConns(1)

	pragmas := []string{
		"PRAGMA journal_mode=WAL;",
		"PRAGMA synchronous=NORMAL;",
		"PRAGMA busy_timeout=5000;",
		"PRAGMA foreign_keys=ON;",
	}
	for _, p := range pragmas {
		if _, err := sqldb.Exec(p); err != nil {
			_ = sqldb.Close()
			return nil, fmt.Errorf("exec %s: %w", p, err)
		}
	}

	db := &DB{sql: sqldb}
	if err := db.migrate(); err != nil {
		_ = sqldb.Close()
		return nil, err
	}
	return db, nil
}

// Close closes the underlying SQLite connection.
func (d *DB) Close() error {
	return d.sql.Close()
}

// SQL exposes the underlying *sql.DB for advanced queries.
func (d *DB) SQL() *sql.DB {
	return d.sql
}

func (d *DB) migrate() error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS files (
			path TEXT PRIMARY KEY,
			doc_id TEXT NOT NULL,
			namespace TEXT NOT NULL DEFAULT 'note',
			file_type TEXT NOT NULL DEFAULT 'plain',
			size INTEGER NOT NULL DEFAULT 0,
			ctime INTEGER NOT NULL DEFAULT 0,
			mtime INTEGER NOT NULL DEFAULT 0,
			content_hash TEXT NOT NULL DEFAULT '',
			current_rev TEXT NOT NULL DEFAULT '',
			children_json TEXT NOT NULL DEFAULT '[]',
			deleted INTEGER NOT NULL DEFAULT 0,
			has_conflict INTEGER NOT NULL DEFAULT 0,
			sync_status TEXT NOT NULL DEFAULT 'synced',
			title TEXT NOT NULL DEFAULT '',
			word_count INTEGER NOT NULL DEFAULT 0,
			updated_at INTEGER NOT NULL DEFAULT 0
		);`,
		`CREATE INDEX IF NOT EXISTS idx_files_doc_id ON files(doc_id);`,
		`CREATE INDEX IF NOT EXISTS idx_files_sync_status ON files(sync_status);`,

		`CREATE TABLE IF NOT EXISTS file_headings (
			path TEXT NOT NULL,
			level INTEGER NOT NULL,
			heading TEXT NOT NULL,
			line_start INTEGER NOT NULL,
			line_end INTEGER NOT NULL,
			FOREIGN KEY(path) REFERENCES files(path) ON DELETE CASCADE
		);`,
		`CREATE INDEX IF NOT EXISTS idx_headings_path ON file_headings(path);`,

		`CREATE TABLE IF NOT EXISTS file_frontmatter (
			path TEXT NOT NULL,
			key TEXT NOT NULL,
			value_text TEXT NOT NULL,
			value_json TEXT NOT NULL,
			value_type TEXT NOT NULL,
			FOREIGN KEY(path) REFERENCES files(path) ON DELETE CASCADE
		);`,
		`CREATE INDEX IF NOT EXISTS idx_fm_key_val ON file_frontmatter(key, value_text);`,
		`CREATE INDEX IF NOT EXISTS idx_fm_path ON file_frontmatter(path);`,

		`CREATE TABLE IF NOT EXISTS file_tags (
			path TEXT NOT NULL,
			tag TEXT NOT NULL,
			FOREIGN KEY(path) REFERENCES files(path) ON DELETE CASCADE
		);`,
		`CREATE INDEX IF NOT EXISTS idx_tags_tag ON file_tags(tag);`,
		`CREATE INDEX IF NOT EXISTS idx_tags_path ON file_tags(path);`,

		`CREATE TABLE IF NOT EXISTS file_links (
			source_path TEXT NOT NULL,
			target_path TEXT NOT NULL,
			link_text TEXT NOT NULL,
			is_resolved INTEGER NOT NULL DEFAULT 0,
			FOREIGN KEY(source_path) REFERENCES files(path) ON DELETE CASCADE
		);`,
		`CREATE INDEX IF NOT EXISTS idx_links_target ON file_links(target_path);`,
		`CREATE INDEX IF NOT EXISTS idx_links_source ON file_links(source_path);`,

		`CREATE TABLE IF NOT EXISTS ai_metadata (
			path TEXT PRIMARY KEY,
			summary TEXT NOT NULL DEFAULT '',
			keywords_json TEXT NOT NULL DEFAULT '[]',
			entities_json TEXT NOT NULL DEFAULT '[]',
			token_estimate INTEGER NOT NULL DEFAULT 0,
			custom_json TEXT NOT NULL DEFAULT '{}',
			ai_indexed_hash TEXT NOT NULL DEFAULT '',
			ai_updated_at INTEGER NOT NULL DEFAULT 0,
			FOREIGN KEY(path) REFERENCES files(path) ON DELETE CASCADE
		);`,

		`CREATE VIRTUAL TABLE IF NOT EXISTS files_fts USING fts5(
			path UNINDEXED,
			title,
			body
		);`,

		`CREATE TABLE IF NOT EXISTS revisions (
			doc_id TEXT NOT NULL,
			rev TEXT NOT NULL,
			parent_rev TEXT NOT NULL DEFAULT '',
			deleted INTEGER NOT NULL DEFAULT 0,
			origin TEXT NOT NULL DEFAULT 'remote',
			journal_key TEXT NOT NULL DEFAULT '',
			created_at INTEGER NOT NULL DEFAULT 0,
			PRIMARY KEY(doc_id, rev)
		);`,

		`CREATE TABLE IF NOT EXISTS conflicts (
			path TEXT NOT NULL,
			winning_rev TEXT NOT NULL,
			conflict_rev TEXT NOT NULL,
			ancestor_rev TEXT NOT NULL DEFAULT '',
			conflict_type TEXT NOT NULL DEFAULT 'text',
			detected_at INTEGER NOT NULL DEFAULT 0,
			PRIMARY KEY(path, conflict_rev)
		);`,

		`CREATE TABLE IF NOT EXISTS journals (
			journal_key TEXT PRIMARY KEY,
			direction TEXT NOT NULL,
			status TEXT NOT NULL,
			doc_count INTEGER NOT NULL DEFAULT 0,
			error_msg TEXT NOT NULL DEFAULT '',
			processed_at INTEGER NOT NULL DEFAULT 0
		);`,

		`CREATE TABLE IF NOT EXISTS chunks (
			chunk_id TEXT PRIMARY KEY,
			data TEXT NOT NULL,
			size INTEGER NOT NULL DEFAULT 0,
			compressed INTEGER NOT NULL DEFAULT 0,
			updated_at INTEGER NOT NULL DEFAULT 0
		);`,

		`CREATE TABLE IF NOT EXISTS sync_state (
			key TEXT PRIMARY KEY,
			value TEXT NOT NULL,
			updated_at INTEGER NOT NULL DEFAULT 0
		);`,

		`CREATE TABLE IF NOT EXISTS mcp_tokens (
			id TEXT PRIMARY KEY,
			name TEXT NOT NULL,
			token_hash TEXT NOT NULL UNIQUE,
			token_prefix TEXT NOT NULL,
			created_at INTEGER NOT NULL DEFAULT 0,
			revoked INTEGER NOT NULL DEFAULT 0
		);`,
	}

	for _, s := range stmts {
		if _, err := d.sql.Exec(s); err != nil {
			return fmt.Errorf("migrate: %w\nsql: %s", err, s)
		}
	}
	return nil
}

// GetSyncState retrieves a value from sync_state. Returns "", false if not found.
func (d *DB) GetSyncState(key string) (string, bool, error) {
	var val string
	err := d.sql.QueryRow(`SELECT value FROM sync_state WHERE key = ?`, key).Scan(&val)
	if err == sql.ErrNoRows {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return val, true, nil
}

// SetSyncState upserts a key/value pair into sync_state.
func (d *DB) SetSyncState(key, value string) error {
	now := time.Now().UnixMilli()
	_, err := d.sql.Exec(
		`INSERT INTO sync_state(key, value, updated_at) VALUES(?, ?, ?)
		 ON CONFLICT(key) DO UPDATE SET value=excluded.value, updated_at=excluded.updated_at`,
		key, value, now,
	)
	return err
}

// IsJournalProcessed returns true if a journal key has status 'ok' or 'skipped'.
func (d *DB) IsJournalProcessed(key string) (bool, error) {
	var status string
	err := d.sql.QueryRow(`SELECT status FROM journals WHERE journal_key = ?`, key).Scan(&status)
	if err == sql.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return status == "ok" || status == "skipped", nil
}

// RecordJournal records a processed/failed/skipped journal in the journals table.
func (d *DB) RecordJournal(key, direction, status string, docCount int, errMsg string) error {
	now := time.Now().UnixMilli()
	_, err := d.sql.Exec(
		`INSERT INTO journals(journal_key, direction, status, doc_count, error_msg, processed_at)
		 VALUES(?, ?, ?, ?, ?, ?)
		 ON CONFLICT(journal_key) DO UPDATE SET
		   direction=excluded.direction, status=excluded.status, doc_count=excluded.doc_count,
		   error_msg=excluded.error_msg, processed_at=excluded.processed_at`,
		key, direction, status, docCount, errMsg, now,
	)
	return err
}

// UpsertChunk stores or updates a plaintext chunk in the local chunk cache.
func (d *DB) UpsertChunk(chunkID, data string) error {
	now := time.Now().UnixMilli()
	_, err := d.sql.Exec(
		`INSERT INTO chunks(chunk_id, data, size, compressed, updated_at)
		 VALUES(?, ?, ?, 0, ?)
		 ON CONFLICT(chunk_id) DO UPDATE SET data=excluded.data, size=excluded.size, updated_at=excluded.updated_at`,
		chunkID, data, len(data), now,
	)
	return err
}

// GetChunk retrieves a cached chunk by ID.
func (d *DB) GetChunk(chunkID string) (string, bool, error) {
	var data string
	err := d.sql.QueryRow(`SELECT data FROM chunks WHERE chunk_id = ?`, chunkID).Scan(&data)
	if err == sql.ErrNoRows {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return data, true, nil
}

// Backup creates a consistent hot online backup of metadata.db using VACUUM INTO.
func (d *DB) Backup(destPath string) error {
	if err := os.MkdirAll(filepath.Dir(destPath), 0o755); err != nil {
		return err
	}
	_ = os.Remove(destPath)
	_, err := d.sql.Exec(`VACUUM INTO ?`, destPath)
	return err
}

// IntegrityCheck runs SQLite PRAGMA quick_check.
func (d *DB) IntegrityCheck() (string, error) {
	var res string
	err := d.sql.QueryRow(`PRAGMA quick_check`).Scan(&res)
	return res, err
}
