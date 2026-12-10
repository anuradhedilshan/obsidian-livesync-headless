package sync

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/anuradhe/obsidian-headless-syncer/internal/chunker"
	"github.com/anuradhe/obsidian-headless-syncer/internal/config"
	"github.com/anuradhe/obsidian-headless-syncer/internal/crypto"
	"github.com/anuradhe/obsidian-headless-syncer/internal/memindex"
	"github.com/anuradhe/obsidian-headless-syncer/internal/s3journal"
	"github.com/anuradhe/obsidian-headless-syncer/internal/store"
	"github.com/anuradhe/obsidian-headless-syncer/internal/vault"
)

// StatusSnapshot reports live sync health & counts.
type StatusSnapshot struct {
	LastPullAt    string `json:"last_pull_at"`
	LastPushAt    string `json:"last_push_at"`
	FailedJournal string `json:"failed_journal,omitempty"`
	ActiveFiles   int    `json:"active_files"`
	DirtyFiles    int    `json:"dirty_files"`
	ConflictFiles int    `json:"conflict_files"`
	SyncSequence  string `json:"sync_sequence"`
}

// Engine coordinates S3 journal pull/push, SQLite store, RAM index, and local vault.
type Engine struct {
	mu      sync.Mutex
	cfgMu   sync.RWMutex
	cfg     *config.Config
	s3      *s3journal.Client
	db      *store.DB
	idx     *memindex.Index
	vfs     *vault.FS
	salt    []byte
	logger  *slog.Logger
	pushCh  chan struct{}
	reloadC chan struct{}
}

// NewEngine creates a sync engine and hydrates the RAM index from SQLite.
// If cfg is incomplete (e.g. first-time MCP setup), s3 remains nil until ReloadConfig is called.
func NewEngine(ctx context.Context, cfg *config.Config, db *store.DB, idx *memindex.Index, logger *slog.Logger) (*Engine, error) {
	if logger == nil {
		logger = slog.Default()
	}
	var s3c *s3journal.Client
	if cfg.Validate() == nil {
		var err error
		s3c, err = s3journal.NewClient(ctx, cfg.S3)
		if err != nil {
			return nil, err
		}
	}
	vfs := vault.NewFS(cfg.VaultDir, cfg.Sync.SyncHiddenFiles, cfg.Sync.SyncCustomisations, cfg.Crypto.PathNormalizationVersion)
	if err := vfs.EnsureRoot(); err != nil {
		return nil, err
	}
	if err := idx.LoadFromDB(db); err != nil {
		return nil, err
	}
	eng := &Engine{
		cfg:     cfg,
		s3:      s3c,
		db:      db,
		idx:     idx,
		vfs:     vfs,
		logger:  logger,
		pushCh:  make(chan struct{}, 1),
		reloadC: make(chan struct{}, 1),
	}
	if err := eng.IndexLocalFiles(); err != nil {
		logger.Warn("startup local vault scan failed", "err", err)
	}
	return eng, nil
}

// IndexLocalFiles scans VaultDir (including all subfolders) and ensures every unignored file on disk
// is indexed in SQLite and RAM (marking new/changed files as dirty_local).
func (e *Engine) IndexLocalFiles() error {
	scanned, err := e.vfs.Scan()
	if err != nil {
		return err
	}
	cfg := e.Config()
	for _, sf := range scanned {
		existing, ok := e.idx.Get(sf.RelPath)
		if ok && !existing.Deleted && existing.MTime == sf.MTimeMs && existing.Size == sf.Size {
			continue
		}
		data, info, err := e.vfs.ReadFile(sf.RelPath)
		if err != nil {
			continue
		}
		hash := memindex.ContentHash(data)
		if ok && !existing.Deleted && existing.ContentHash == hash {
			continue
		}
		docID, err := PathToDocID(sf.RelPath, cfg.Crypto)
		if err != nil {
			continue
		}
		ns, _ := NamespaceForPath(sf.RelPath)
		fileType := "newnote"
		if vault.IsTextContent(sf.RelPath, data) {
			fileType = "plain"
		}
		curRev := ""
		ctime := info.ModTime().UnixMilli()
		if ok {
			curRev = existing.CurrentRev
			if existing.CTime > 0 {
				ctime = existing.CTime
			}
		}
		_ = e.idx.UpsertNote(e.db, &memindex.NoteMeta{
			Path:       sf.RelPath,
			DocID:      docID,
			Namespace:  ns,
			FileType:   fileType,
			CTime:      ctime,
			MTime:      info.ModTime().UnixMilli(),
			CurrentRev: curRev,
			SyncStatus: "dirty_local",
		}, data)
	}
	return nil
}

// IsConfigured returns true if S3/R2 credentials and required settings are valid.
func (e *Engine) IsConfigured() bool {
	e.cfgMu.RLock()
	defer e.cfgMu.RUnlock()
	return e.s3 != nil && e.cfg.Validate() == nil
}

// ConfigError returns the current configuration validation error, or nil if configured.
func (e *Engine) ConfigError() error {
	e.cfgMu.RLock()
	defer e.cfgMu.RUnlock()
	return e.cfg.Validate()
}

// Config returns a copy of the active config.
func (e *Engine) Config() *config.Config {
	e.cfgMu.RLock()
	defer e.cfgMu.RUnlock()
	cp := *e.cfg
	return &cp
}

// VaultFS returns the local vault filesystem helper.
func (e *Engine) VaultFS() *vault.FS {
	return e.vfs
}

// ReloadConfig hot-reloads configuration and recreates the S3 client if S3 settings changed.
func (e *Engine) ReloadConfig(ctx context.Context, newCfg *config.Config) error {
	s3c, err := s3journal.NewClient(ctx, newCfg.S3)
	if err != nil {
		return err
	}
	e.cfgMu.Lock()
	e.cfg = newCfg
	e.s3 = s3c
	e.vfs = vault.NewFS(newCfg.VaultDir, newCfg.Sync.SyncHiddenFiles, newCfg.Sync.SyncCustomisations, newCfg.Crypto.PathNormalizationVersion)
	e.salt = nil
	e.cfgMu.Unlock()

	e.logger.Info("configuration reloaded",
		"sequence", newCfg.Sync.Sequence,
		"pull_interval", newCfg.Sync.PullInterval,
		"push_interval", newCfg.Sync.PushInterval,
		"watch_fs", newCfg.Sync.WatchFS,
	)

	select {
	case e.reloadC <- struct{}{}:
	default:
	}
	return nil
}

// NotifyWrite signals the daemon that a local or MCP write occurred.
func (e *Engine) NotifyWrite() {
	select {
	case e.pushCh <- struct{}{}:
	default:
	}
}

func (e *Engine) ensureSalt(ctx context.Context, cfg *config.Config) ([]byte, error) {
	e.cfgMu.RLock()
	salt := e.salt
	s3c := e.s3
	e.cfgMu.RUnlock()

	if len(salt) > 0 || !cfg.Crypto.Encrypt {
		return salt, nil
	}
	_, fetchedSalt, err := s3journal.FetchSyncParameters(ctx, s3c)
	if err != nil {
		if errors.Is(err, s3journal.ErrNotFound) {
			return nil, nil
		}
		return nil, fmt.Errorf("fetch sync parameters: %w", err)
	}
	e.cfgMu.Lock()
	e.salt = fetchedSalt
	e.cfgMu.Unlock()
	return fetchedSalt, nil
}

// Pull downloads unseen R2 journals in chronological order and applies them to SQLite, RAM, and disk.
func (e *Engine) Pull(ctx context.Context) (int, error) {
	if !e.IsConfigured() {
		return 0, fmt.Errorf("vault is not configured yet: %w", e.ConfigError())
	}
	e.mu.Lock()
	defer e.mu.Unlock()

	cfg := e.Config()
	salt, err := e.ensureSalt(ctx, cfg)
	if err != nil {
		return 0, err
	}

	e.cfgMu.RLock()
	s3c := e.s3
	e.cfgMu.RUnlock()

	keys, err := s3c.ListJournals(ctx)
	if err != nil {
		return 0, err
	}
	e.logger.Debug("listed remote journals", "count", len(keys))

	appliedDocs := 0
	for _, key := range keys {
		done, err := e.db.IsJournalProcessed(key)
		if err != nil {
			return appliedDocs, err
		}
		if done {
			continue
		}
		e.logger.Debug("downloading remote journal", "journal", key)

		raw, err := s3c.Download(ctx, key)
		if err != nil {
			_ = e.db.RecordJournal(key, "pull", "failed", 0, err.Error())
			_ = e.db.SetSyncState("failed_journal", key)
			return appliedDocs, fmt.Errorf("download journal %s: %w", key, err)
		}

		docs, err := s3journal.DecodeJournalPack(raw, cfg.Crypto, salt)
		if err != nil {
			_ = e.db.RecordJournal(key, "pull", "failed", 0, err.Error())
			_ = e.db.SetSyncState("failed_journal", key)
			return appliedDocs, fmt.Errorf("decode journal %s: %w", key, err)
		}

		// Pass 1: store all chunk documents first
		for _, doc := range docs {
			if strings.HasPrefix(doc.ID, "h:") {
				data, err := e.decodeDocData(doc, cfg.Crypto, salt)
				if err != nil {
					_ = e.db.RecordJournal(key, "pull", "failed", 0, err.Error())
					_ = e.db.SetSyncState("failed_journal", key)
					return appliedDocs, fmt.Errorf("decode chunk %s in %s: %w", doc.ID, key, err)
				}
				if err := e.db.UpsertChunk(doc.ID, data); err != nil {
					return appliedDocs, err
				}
			}
		}

		// Pass 2: apply metadata documents
		for _, doc := range docs {
			if strings.HasPrefix(doc.ID, "h:") || doc.ID == "obsydian_livesync_version" || doc.ID == "syncinfo" {
				continue
			}
			if err := e.applyMetadataDoc(doc, key, cfg, salt); err != nil {
				_ = e.db.RecordJournal(key, "pull", "failed", 0, err.Error())
				_ = e.db.SetSyncState("failed_journal", key)
				return appliedDocs, fmt.Errorf("apply doc %s in %s: %w", doc.ID, key, err)
			}
			appliedDocs++
		}

		if err := e.db.RecordJournal(key, "pull", "ok", len(docs), ""); err != nil {
			return appliedDocs, err
		}
		_ = e.db.SetSyncState("failed_journal", "")
		e.logger.Info("applied remote journal", "journal", key, "docs", len(docs))
	}

	restored, err := e.restoreMissingFilesFromCache(cfg)
	if err != nil {
		return appliedDocs, err
	}
	if restored > 0 {
		e.logger.Info("restored missing local vault files from cache", "count", restored)
	}
	appliedDocs += restored

	_ = e.db.SetSyncState("last_pull_at", time.Now().UTC().Format(time.RFC3339))
	return appliedDocs, nil
}

// restoreMissingFilesFromCache recreates synced files on disk if the vault folder (or individual files)
// were deleted externally, using the cached chunks in SQLite.
func (e *Engine) restoreMissingFilesFromCache(cfg *config.Config) (int, error) {
	if err := e.vfs.EnsureRoot(); err != nil {
		return 0, err
	}
	restored := 0
	for _, n := range e.idx.AllActive() {
		if n.Deleted || n.SyncStatus == "dirty_local" {
			continue
		}
		if n.Namespace == "hidden" && !cfg.Sync.SyncHiddenFiles {
			continue
		}
		if n.Namespace == "customisation" && !cfg.Sync.SyncCustomisations {
			continue
		}
		if e.vfs.ShouldIgnore(n.Path) {
			continue
		}
		if _, _, err := e.vfs.ReadFile(n.Path); err == nil {
			continue // already present on disk
		}
		if len(n.Children) == 0 && n.Size > 0 {
			continue
		}
		pieces := make([]string, 0, len(n.Children))
		missingChunk := false
		for _, cid := range n.Children {
			cData, ok, err := e.db.GetChunk(cid)
			if err != nil {
				return restored, err
			}
			if !ok {
				missingChunk = true
				break
			}
			pieces = append(pieces, cData)
		}
		if missingChunk {
			continue
		}
		rawBytes, err := chunker.Reassemble(pieces, n.FileType == "plain")
		if err != nil {
			continue
		}
		if err := e.vfs.WriteAtomic(n.Path, rawBytes, n.MTime); err != nil {
			return restored, err
		}
		restored++
	}
	return restored, nil
}

// FetchForce clears local journal/file state and re-pulls the entire vault from R2.
func (e *Engine) FetchForce(ctx context.Context) (int, error) {
	e.mu.Lock()
	for _, tbl := range []string{"journals", "conflicts", "revisions", "files", "sync_state"} {
		if _, err := e.db.SQL().Exec("DELETE FROM " + tbl); err != nil {
			e.mu.Unlock()
			return 0, err
		}
	}
	if err := e.idx.LoadFromDB(e.db); err != nil {
		e.mu.Unlock()
		return 0, err
	}
	e.mu.Unlock()
	return e.Pull(ctx)
}

func (e *Engine) decodeDocData(doc s3journal.Doc, cfg config.CryptoConfig, salt []byte) (string, error) {
	data := doc.Data
	if (doc.Encrypted || cfg.Encrypt) && cfg.Passphrase != "" {
		switch {
		case strings.HasPrefix(data, crypto.HKDFEncryptedPrefix):
			p, err := crypto.DecryptStringHKDF(data, cfg.Passphrase, salt)
			if err != nil {
				return "", err
			}
			data = p
		case looksLikeV1Encrypted(data):
			p, err := crypto.DecryptStringV1(data, cfg.Passphrase, cfg.UseDynamicIterationCount)
			if err != nil {
				p2, err2 := crypto.DecryptStringV1(data, cfg.Passphrase, false)
				if err2 != nil {
					if !doc.Encrypted {
						// Compact ~h: frame may contain plaintext starting with '[' or '%'.
						return crypto.DecompressDocData(data)
					}
					return "", err
				}
				p = p2
			}
			data = p
		}
	}
	return crypto.DecompressDocData(data)
}

func looksLikeV1Encrypted(s string) bool {
	if strings.HasPrefix(s, crypto.V1EncryptedPrefix) && len(s) >= 65 {
		return isHexString(s[1:65])
	}
	if strings.HasPrefix(s, "[") && strings.HasSuffix(s, "]") {
		var parts []string
		if err := json.Unmarshal([]byte(s), &parts); err == nil && len(parts) == 3 {
			return isHexString(parts[1]) && isHexString(parts[2])
		}
	}
	return false
}

func isHexString(s string) bool {
	if len(s) == 0 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

func (e *Engine) applyMetadataDoc(doc s3journal.Doc, journalKey string, cfg *config.Config, salt []byte) error {
	rawPath := doc.Path
	if rawPath == "" {
		rawPath = doc.ID
	}
	if metaPayload, ok, err := DecryptInternalMetaIfNeeded(rawPath, cfg.Crypto, salt); err != nil {
		return fmt.Errorf("decrypt internal metadata: %w", err)
	} else if ok {
		rawPath = metaPayload.Path
		doc.CTime = metaPayload.CTime
		doc.MTime = metaPayload.MTime
		doc.Size = metaPayload.Size
		doc.Children = metaPayload.Children
	}

	ns, relPath := StripNamespacePrefix(rawPath)
	relPath = e.vfs.NormalizeRelPath(relPath)
	if ns == "hidden" && !cfg.Sync.SyncHiddenFiles {
		return nil
	}
	if ns == "customisation" && !cfg.Sync.SyncCustomisations {
		return nil
	}
	if e.vfs.ShouldIgnore(relPath) {
		return nil
	}

	// Record revision history
	parentRev := ""
	if doc.Revisions != nil && len(doc.Revisions.IDs) > 1 {
		parentRev = fmt.Sprintf("%d-%s", doc.Revisions.Start-1, doc.Revisions.IDs[1])
	}
	isDeleted := doc.Deleted || doc.LogicalDel
	_, _ = e.db.SQL().Exec(
		`INSERT OR IGNORE INTO revisions(doc_id, rev, parent_rev, deleted, origin, journal_key, created_at)
		 VALUES(?, ?, ?, ?, 'remote', ?, ?)`,
		doc.ID, doc.Rev, parentRev, boolInt(isDeleted), journalKey, time.Now().UnixMilli(),
	)

	if isDeleted {
		// CouchDB/PouchDB rule: a deleted revision only deletes the file if it actually
		// supersedes the active branch AND no other non-deleted leaf exists for this doc_id.
		if e.hasOtherActiveLeaf(doc.ID, doc.Rev) {
			if e.logger != nil {
				e.logger.Debug("ignoring tombstone on non-winning conflict branch", "doc_id", doc.ID, "rev", doc.Rev, "parent_rev", parentRev)
			}
			return nil
		}
		if err := e.vfs.DeleteFile(relPath); err != nil {
			return err
		}
		return e.idx.UpsertNote(e.db, &memindex.NoteMeta{
			Path:       relPath,
			DocID:      doc.ID,
			Namespace:  ns,
			FileType:   doc.Type,
			CTime:      doc.CTime,
			MTime:      doc.MTime,
			CurrentRev: doc.Rev,
			Children:   doc.Children,
			Deleted:    true,
			SyncStatus: "synced",
		}, nil)
	}

	// Reassemble content
	var rawBytes []byte
	switch doc.Type {
	case "notes":
		d, err := e.decodeDocData(doc, cfg.Crypto, salt)
		if err != nil {
			return err
		}
		rawBytes = []byte(d)
	case "plain", "newnote":
		pieces := make([]string, 0, len(doc.Children))
		for _, cid := range doc.Children {
			cData, ok, err := e.db.GetChunk(cid)
			if err != nil {
				return err
			}
			if !ok {
				return fmt.Errorf("missing chunk %s for %s", cid, relPath)
			}
			pieces = append(pieces, cData)
		}
		var err error
		rawBytes, err = chunker.Reassemble(pieces, doc.Type == "plain")
		if err != nil {
			return fmt.Errorf("reassemble %s: %w", relPath, err)
		}
	default:
		return nil
	}

	// Check for local unpushed edits / conflicts
	if existing, ok := e.idx.Get(relPath); ok && existing.SyncStatus == "dirty_local" {
		localBytes, _, rerr := e.vfs.ReadFile(relPath)
		if rerr == nil && memindex.ContentHash(localBytes) != memindex.ContentHash(rawBytes) {
			resolvedBytes, hasConflict, err := e.resolveOnPull(relPath, existing, doc.Rev, localBytes, rawBytes, cfg.Sync.ConflictPolicy)
			if err != nil {
				return err
			}
			rawBytes = resolvedBytes
			if hasConflict {
				_, _ = e.db.SQL().Exec(
					`INSERT OR REPLACE INTO conflicts(path, winning_rev, conflict_rev, ancestor_rev, conflict_type, detected_at)
					 VALUES(?, ?, ?, '', 'text', ?)`,
					relPath, doc.Rev, existing.CurrentRev, time.Now().UnixMilli(),
				)
			}
		}
	}

	if err := e.vfs.WriteAtomic(relPath, rawBytes, doc.MTime); err != nil {
		return err
	}

	return e.idx.UpsertNote(e.db, &memindex.NoteMeta{
		Path:       relPath,
		DocID:      doc.ID,
		Namespace:  ns,
		FileType:   doc.Type,
		CTime:      doc.CTime,
		MTime:      doc.MTime,
		CurrentRev: doc.Rev,
		Children:   doc.Children,
		Deleted:    false,
		SyncStatus: "synced",
	}, rawBytes)
}

func (e *Engine) resolveOnPull(relPath string, existing *memindex.NoteMeta, remoteRev string, localBytes, remoteBytes []byte, policy config.ConflictPolicy) ([]byte, bool, error) {
	switch policy {
	case config.ConflictRemoteWins:
		return remoteBytes, false, nil
	case config.ConflictLocalWins:
		return localBytes, false, nil
	case config.ConflictKeepBoth:
		conflictPath := relPath + ".conflict-" + strings.SplitN(remoteRev, "-", 2)[0]
		_ = e.vfs.WriteAtomic(conflictPath, remoteBytes, 0)
		return localBytes, true, nil
	default: // ConflictAutoMerge
		if vault.IsTextContent(relPath, localBytes) && vault.IsTextContent(relPath, remoteBytes) {
			if merged, ok := ThreeWayMerge("", string(localBytes), string(remoteBytes)); ok {
				return []byte(merged), false, nil
			}
		}
		conflictPath := relPath + ".conflict-" + strings.SplitN(remoteRev, "-", 2)[0]
		_ = e.vfs.WriteAtomic(conflictPath, remoteBytes, 0)
		return remoteBytes, true, nil
	}
}

// Push scans the local vault for new/modified/deleted files, chunks & encrypts them, and uploads a journal pack to R2.
func (e *Engine) Push(ctx context.Context) (int, error) {
	if !e.IsConfigured() {
		return 0, fmt.Errorf("vault is not configured yet: %w", e.ConfigError())
	}
	e.mu.Lock()
	defer e.mu.Unlock()

	cfg := e.Config()
	salt, err := e.ensureSalt(ctx, cfg)
	if err != nil {
		return 0, err
	}

	scanned, err := e.vfs.Scan()
	if err != nil {
		return 0, err
	}
	onDisk := make(map[string]vault.ScannedFile, len(scanned))
	for _, f := range scanned {
		onDisk[f.RelPath] = f
	}

	var docs []s3journal.Doc
	pushedMeta := make([]*memindex.NoteMeta, 0)
	pushedBodies := make([][]byte, 0)

	// 1. Created or modified files
	for _, sf := range scanned {
		existing, ok := e.idx.Get(sf.RelPath)
		if ok && !existing.Deleted && existing.SyncStatus == "synced" && existing.MTime == sf.MTimeMs && existing.Size == sf.Size {
			continue
		}
		data, info, err := e.vfs.ReadFile(sf.RelPath)
		if err != nil {
			continue
		}
		hash := memindex.ContentHash(data)
		if ok && !existing.Deleted && existing.SyncStatus == "synced" && existing.ContentHash == hash {
			continue
		}

		isText := vault.IsTextContent(sf.RelPath, data)
		fileType := "newnote"
		if isText {
			fileType = "plain"
		}
		pieces := chunker.SplitPiecesRabinKarp(data, isText, cfg.Crypto.CustomChunkSize, cfg.Crypto.MinimumChunkSize)
		children := make([]string, 0, len(pieces))

		for _, piece := range pieces {
			cid, err := e.makeChunkID(piece, cfg.Crypto)
			if err != nil {
				return 0, err
			}
			children = append(children, cid)
			_ = e.db.UpsertChunk(cid, piece)

			// In S3 Journal Sync, ~h: compact frames are stored unencrypted/uncompressed
			// inside the journal pack because EncodeJournalPack compresses and encrypts
			// the entire .jsonl.gz pack.
			docs = append(docs, s3journal.Doc{
				ID:   cid,
				Rev:  "1-" + strings.TrimPrefix(strings.TrimPrefix(cid, "h:+"), "h:"),
				Type: "leaf",
				Data: piece,
			})
		}

		docID, err := PathToDocID(sf.RelPath, cfg.Crypto)
		if err != nil {
			return 0, err
		}
		ns, nsPrefix := NamespaceForPath(sf.RelPath)
		logicalPath := nsPrefix + sf.RelPath

		prevRev := ""
		if ok {
			prevRev = existing.CurrentRev
		}
		newRev, revs := nextRevision(prevRev, hash)
		ctime := info.ModTime().UnixMilli()
		if ok && existing.CTime > 0 {
			ctime = existing.CTime
		}

		docs = append(docs, s3journal.Doc{
			ID:        docID,
			Rev:       newRev,
			Revisions: revs,
			Type:      fileType,
			Path:      logicalPath,
			CTime:     ctime,
			MTime:     info.ModTime().UnixMilli(),
			Size:      int64(len(data)),
			Children:  children,
			Eden:      map[string]any{},
		})

		pushedMeta = append(pushedMeta, &memindex.NoteMeta{
			Path:       sf.RelPath,
			DocID:      docID,
			Namespace:  ns,
			FileType:   fileType,
			CTime:      ctime,
			MTime:      info.ModTime().UnixMilli(),
			CurrentRev: newRev,
			Children:   children,
			Deleted:    false,
			SyncStatus: "synced",
		})
		pushedBodies = append(pushedBodies, data)
	}

	// 2. Deleted files (known in index, missing from disk)
	active := e.idx.AllActive()
	if len(scanned) == 0 && len(active) > 5 {
		return 0, fmt.Errorf("refusing to push %d deletions because vault directory %q is empty; run 'pull' or 'fetch --force' to restore", len(active), cfg.VaultDir)
	}
	for _, n := range active {
		if _, exists := onDisk[n.Path]; exists {
			continue
		}
		newRev, revs := nextRevision(n.CurrentRev, "deleted")
		_, nsPrefix := NamespaceForPath(n.Path)
		docs = append(docs, s3journal.Doc{
			ID:         n.DocID,
			Rev:        newRev,
			Revisions:  revs,
			Type:       n.FileType,
			Path:       nsPrefix + n.Path,
			CTime:      n.CTime,
			MTime:      time.Now().UnixMilli(),
			Size:       0,
			Children:   n.Children,
			LogicalDel: true,
			Eden:       map[string]any{},
		})
		cp := *n
		cp.Deleted = true
		cp.CurrentRev = newRev
		cp.SyncStatus = "synced"
		pushedMeta = append(pushedMeta, &cp)
		pushedBodies = append(pushedBodies, nil)
	}

	if len(docs) == 0 {
		_ = e.db.SetSyncState("last_push_at", time.Now().UTC().Format(time.RFC3339))
		return 0, nil
	}

	packBytes, err := s3journal.EncodeJournalPack(docs, cfg.Crypto, salt)
	if err != nil {
		return 0, err
	}
	journalKey := fmt.Sprintf("%d-docs.jsonl.gz", time.Now().UnixMilli())

	e.cfgMu.RLock()
	s3c := e.s3
	e.cfgMu.RUnlock()

	if err := s3c.Upload(ctx, journalKey, packBytes, "application/octet-stream"); err != nil {
		_ = e.db.RecordJournal(journalKey, "push", "failed", len(docs), err.Error())
		return 0, err
	}

	_ = e.db.RecordJournal(journalKey, "push", "ok", len(docs), "")
	for i, m := range pushedMeta {
		_ = e.idx.UpsertNote(e.db, m, pushedBodies[i])
	}
	_ = e.db.SetSyncState("last_push_at", time.Now().UTC().Format(time.RFC3339))
	e.logger.Info("uploaded local journal", "journal", journalKey, "files", len(pushedMeta), "docs", len(docs))
	return len(pushedMeta), nil
}

func (e *Engine) makeChunkID(piece string, cfg config.CryptoConfig) (string, error) {
	if cfg.IDDerivationVersion == 1 && cfg.IDDerivationKey != "" && cfg.Encrypt {
		d, err := crypto.DeriveChunkIDV1(cfg.IDDerivationKey, piece)
		if err != nil {
			return "", err
		}
		return "h:+" + d, nil
	}
	prefix := "h:"
	if cfg.Encrypt {
		prefix = "h:+"
	}
	return prefix + crypto.XXHash64Hex(piece), nil
}

func nextRevision(prevRev, seed string) (string, *s3journal.Revisions) {
	gen := 1
	var prevHash string
	if prevRev != "" {
		parts := strings.SplitN(prevRev, "-", 2)
		if len(parts) == 2 {
			if n, err := strconv.Atoi(parts[0]); err == nil {
				gen = n + 1
			}
			prevHash = parts[1]
		}
	}
	sum := sha256.Sum256([]byte(fmt.Sprintf("%d:%s:%d", gen, seed, time.Now().UnixNano())))
	newHash := hex.EncodeToString(sum[:16])
	ids := []string{newHash}
	if prevHash != "" {
		ids = append(ids, prevHash)
	}
	return fmt.Sprintf("%d-%s", gen, newHash), &s3journal.Revisions{
		Start: gen,
		IDs:   ids,
	}
}

// Sync executes pull and/or push in the configured sequence.
func (e *Engine) Sync(ctx context.Context, seq config.SyncSequence) (pulled int, pushed int, err error) {
	if seq == "" {
		seq = e.Config().Sync.Sequence
	}
	switch seq {
	case config.SequencePullOnly:
		pulled, err = e.Pull(ctx)
		return pulled, 0, err
	case config.SequencePushOnly:
		pushed, err = e.Push(ctx)
		return 0, pushed, err
	case config.SequencePushThenPull:
		pushed, err = e.Push(ctx)
		if err != nil {
			return 0, pushed, err
		}
		pulled, err = e.Pull(ctx)
		return pulled, pushed, err
	default: // SequencePullThenPush
		pulled, err = e.Pull(ctx)
		if err != nil {
			return pulled, 0, err
		}
		pushed, err = e.Push(ctx)
		return pulled, pushed, err
	}
}

// RunDaemon runs the time-based and event-based sync coordinator until ctx is cancelled.
func (e *Engine) RunDaemon(ctx context.Context) error {
	startCfg := e.Config()
	e.logger.Info("daemon started",
		"vault", startCfg.VaultDir,
		"db", startCfg.DBPath,
		"configured", e.IsConfigured(),
		"sequence", startCfg.Sync.Sequence,
		"pull_interval", startCfg.Sync.PullInterval,
		"push_interval", startCfg.Sync.PushInterval,
		"watch_fs", startCfg.Sync.WatchFS,
		"debounce", startCfg.Sync.Debounce,
	)

	if e.IsConfigured() {
		if pulled, pushed, err := e.Sync(ctx, ""); err != nil {
			e.logger.Warn("initial sync failed", "err", err)
		} else {
			e.logger.Info("initial sync complete", "pulled", pulled, "pushed", pushed)
		}
	} else {
		e.logger.Warn("daemon started in unconfigured mode; waiting for MCP update_config", "err", e.ConfigError())
	}

	var watchCancel context.CancelFunc
	startWatcher := func(cfg *config.Config) {
		if watchCancel != nil {
			watchCancel()
			watchCancel = nil
		}
		if cfg.Sync.WatchFS {
			wctx, cancel := context.WithCancel(ctx)
			watchCancel = cancel
			go func() {
				_ = vault.WatchEvents(wctx, e.vfs, func(relPath string) {
					if e.Config().Sync.PushOnFSEvent {
						e.logger.Info("local vault change detected", "path", relPath)
						e.NotifyWrite()
					}
				})
			}()
		}
	}

	cfg := e.Config()
	startWatcher(cfg)
	defer func() {
		if watchCancel != nil {
			watchCancel()
		}
	}()

	makeTicker := func(d time.Duration) *time.Ticker {
		if d <= 0 {
			return nil
		}
		return time.NewTicker(d)
	}

	pullTicker := makeTicker(cfg.Sync.PullInterval)
	pushTicker := makeTicker(cfg.Sync.PushInterval)
	stopTickers := func() {
		if pullTicker != nil {
			pullTicker.Stop()
		}
		if pushTicker != nil {
			pushTicker.Stop()
		}
	}
	defer stopTickers()

	var debounceTimer *time.Timer
	var debounceC <-chan time.Time

	for {
		var pullC, pushC <-chan time.Time
		if pullTicker != nil {
			pullC = pullTicker.C
		}
		if pushTicker != nil {
			pushC = pushTicker.C
		}

		select {
		case <-ctx.Done():
			e.logger.Info("daemon stopping")
			return nil
		case <-e.reloadC:
			stopTickers()
			cfg = e.Config()
			pullTicker = makeTicker(cfg.Sync.PullInterval)
			pushTicker = makeTicker(cfg.Sync.PushInterval)
			startWatcher(cfg)
			if e.IsConfigured() {
				if _, _, err := e.Sync(ctx, ""); err != nil {
					e.logger.Error("post-reload sync failed", "err", err)
				}
			}
		case <-pullC:
			if e.IsConfigured() && cfg.Sync.Sequence != config.SequencePushOnly {
				e.logger.Debug("scheduled pull tick")
				if n, err := e.Pull(ctx); err != nil {
					e.logger.Error("scheduled pull failed", "err", err)
				} else if n > 0 {
					e.logger.Info("scheduled pull complete", "pulled", n)
				}
			}
		case <-pushC:
			if e.IsConfigured() && cfg.Sync.Sequence != config.SequencePullOnly {
				e.logger.Debug("scheduled push tick")
				if n, err := e.Push(ctx); err != nil {
					e.logger.Error("scheduled push failed", "err", err)
				} else if n > 0 {
					e.logger.Info("scheduled push complete", "pushed", n)
				}
			}
		case <-e.pushCh:
			d := cfg.Sync.Debounce
			if d <= 0 {
				d = 500 * time.Millisecond
			}
			e.logger.Debug("scheduling debounced sync", "debounce", d)
			if debounceTimer == nil {
				debounceTimer = time.NewTimer(d)
				debounceC = debounceTimer.C
			} else {
				debounceTimer.Reset(d)
			}
		case <-debounceC:
			debounceTimer = nil
			debounceC = nil
			if e.IsConfigured() && cfg.Sync.Sequence != config.SequencePullOnly {
				if pulled, pushed, err := e.Sync(ctx, cfg.Sync.Sequence); err != nil {
					e.logger.Error("event-triggered sync failed", "err", err)
				} else if pulled > 0 || pushed > 0 {
					e.logger.Info("event-triggered sync complete", "pulled", pulled, "pushed", pushed)
				}
			}
		}
	}
}

// JournalSkip marks a stopped/failed journal as skipped so Pull can resume.
func (e *Engine) JournalSkip(journalKey string) error {
	failed, ok, err := e.db.GetSyncState("failed_journal")
	if err != nil {
		return err
	}
	if !ok || failed == "" {
		return errors.New("no failed journal is currently recorded")
	}
	if failed != journalKey {
		return fmt.Errorf("current failed journal is %q, not %q", failed, journalKey)
	}
	if err := e.db.RecordJournal(journalKey, "pull", "skipped", 0, "skipped by user"); err != nil {
		return err
	}
	return e.db.SetSyncState("failed_journal", "")
}

// Status returns a live StatusSnapshot.
func (e *Engine) Status() StatusSnapshot {
	lastPull, _, _ := e.db.GetSyncState("last_pull_at")
	lastPush, _, _ := e.db.GetSyncState("last_push_at")
	failed, _, _ := e.db.GetSyncState("failed_journal")

	active := e.idx.AllActive()
	dirty, conflicts := 0, 0
	for _, n := range active {
		if n.SyncStatus == "dirty_local" {
			dirty++
		}
		if n.HasConflict {
			conflicts++
		}
	}
	return StatusSnapshot{
		LastPullAt:    lastPull,
		LastPushAt:    lastPush,
		FailedJournal: failed,
		ActiveFiles:   len(active),
		DirtyFiles:    dirty,
		ConflictFiles: conflicts,
		SyncSequence:  string(e.Config().Sync.Sequence),
	}
}

// ResolveConflict marks a conflict resolved in SQLite and writes/keeps the chosen content.
func (e *Engine) ResolveConflict(path string) error {
	_, err := e.db.SQL().Exec(`DELETE FROM conflicts WHERE path = ?`, path)
	if err != nil {
		return err
	}
	_, err = e.db.SQL().Exec(`UPDATE files SET has_conflict = 0, sync_status = 'dirty_local' WHERE path = ?`, path)
	return err
}

// MoveOrRename moves or renames a file within the vault and updates SQLite + RAM + sync queue.
func (e *Engine) MoveOrRename(oldPath, newPath string) error {
	oldRel := e.vfs.NormalizeRelPath(oldPath)
	newRel := e.vfs.NormalizeRelPath(newPath)
	if e.vfs.ShouldIgnore(oldRel) || e.vfs.ShouldIgnore(newRel) {
		return fmt.Errorf("invalid or ignored path")
	}
	data, info, err := e.vfs.ReadFile(oldRel)
	if err != nil {
		return fmt.Errorf("read %s: %w", oldRel, err)
	}
	mtime := info.ModTime().UnixMilli()
	if err := e.vfs.WriteAtomic(newRel, data, mtime); err != nil {
		return err
	}
	if err := e.vfs.DeleteFile(oldRel); err != nil {
		return err
	}

	if oldMeta, ok := e.idx.Get(oldRel); ok {
		oldMeta.Deleted = true
		oldMeta.SyncStatus = "dirty_local"
		oldMeta.MTime = time.Now().UnixMilli()
		_ = e.idx.UpsertNote(e.db, oldMeta, nil)
	}

	cfg := e.Config()
	docID, err := PathToDocID(newRel, cfg.Crypto)
	if err != nil {
		return err
	}
	ns, _ := NamespaceForPath(newRel)
	fileType := "newnote"
	if vault.IsTextContent(newRel, data) {
		fileType = "plain"
	}
	if err := e.idx.UpsertNote(e.db, &memindex.NoteMeta{
		Path:       newRel,
		DocID:      docID,
		Namespace:  ns,
		FileType:   fileType,
		CTime:      mtime,
		MTime:      mtime,
		SyncStatus: "dirty_local",
	}, data); err != nil {
		return err
	}
	if cfg.Sync.PushOnMCPWrite {
		e.NotifyWrite()
	}
	return nil
}

// RebuildIndex clears and rebuilds the SQLite + RAM file/FTS5 index from disk.
func (e *Engine) RebuildIndex() (int, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, tbl := range []string{"file_headings", "file_frontmatter", "file_tags", "file_links", "files_fts", "files"} {
		if _, err := e.db.SQL().Exec("DELETE FROM " + tbl); err != nil {
			return 0, err
		}
	}
	if err := e.idx.LoadFromDB(e.db); err != nil {
		return 0, err
	}
	if err := e.IndexLocalFiles(); err != nil {
		return 0, err
	}
	return len(e.idx.AllActive()), nil
}

// TestConnection verifies S3/R2 bucket access and sync parameter readability.
func (e *Engine) TestConnection(ctx context.Context) error {
	if !e.IsConfigured() {
		return fmt.Errorf("vault is not configured yet: %w", e.ConfigError())
	}
	e.cfgMu.RLock()
	s3c := e.s3
	e.cfgMu.RUnlock()
	if err := s3c.HeadBucket(ctx); err != nil {
		return fmt.Errorf("head bucket: %w", err)
	}
	_, err := e.ensureSalt(ctx, e.Config())
	return err
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// hasOtherActiveLeaf returns true if docID has at least one non-deleted leaf revision
// (a revision that is not the parent_rev of any other known revision for docID) other than excludeRev.
func (e *Engine) hasOtherActiveLeaf(docID, excludeRev string) bool {
	var count int
	err := e.db.SQL().QueryRow(`
		SELECT COUNT(*) FROM revisions r
		WHERE r.doc_id = ?
		  AND r.rev != ?
		  AND r.deleted = 0
		  AND NOT EXISTS (
			SELECT 1 FROM revisions c
			WHERE c.doc_id = r.doc_id AND c.parent_rev = r.rev
		  )
	`, docID, excludeRev).Scan(&count)
	return err == nil && count > 0
}

// MarshalJSONRaw is a tiny helper used by tests/MCP.
func MarshalJSONRaw(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// DecodeBase64Helper decodes base64 safely.
func DecodeBase64Helper(s string) ([]byte, error) {
	return base64.StdEncoding.DecodeString(s)
}
