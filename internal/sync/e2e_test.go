package sync

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anuradhe/obsidian-headless-syncer/internal/chunker"
	"github.com/anuradhe/obsidian-headless-syncer/internal/config"
	"github.com/anuradhe/obsidian-headless-syncer/internal/crypto"
	"github.com/anuradhe/obsidian-headless-syncer/internal/memindex"
	"github.com/anuradhe/obsidian-headless-syncer/internal/s3journal"
	"github.com/anuradhe/obsidian-headless-syncer/internal/store"
	"github.com/anuradhe/obsidian-headless-syncer/internal/vault"
)

func TestPullApplyAndAIMetadataPipeline(t *testing.T) {
	tmp := t.TempDir()
	db, err := store.Open(filepath.Join(tmp, "metadata.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer db.Close()

	idx := memindex.New()
	cfg := config.DefaultConfig()
	cfg.VaultDir = filepath.Join(tmp, "vault")
	cfg.DBPath = filepath.Join(tmp, "metadata.db")
	cfg.Crypto.Passphrase = "vault-secret"
	cfg.S3.Endpoint = "https://example.r2.cloudflarestorage.com"
	cfg.S3.Bucket = "test-bucket"
	cfg.S3.AccessKey = "ak"
	cfg.S3.SecretKey = "sk"

	vfs := vault.NewFS(cfg.VaultDir, false, false, 1)
	if err := vfs.EnsureRoot(); err != nil {
		t.Fatalf("ensure root: %v", err)
	}

	eng := &Engine{
		cfg: cfg,
		db:  db,
		idx: idx,
		vfs: vfs,
	}

	salt := make([]byte, 32)
	for i := range salt {
		salt[i] = byte(i + 1)
	}

	noteBody := "---\ntitle: Project Alpha\ntags: [ai, sync]\nstatus: active\n---\n\n# Overview\n\nLinked to [[Architecture]].\n"
	pieces := chunker.SplitPiecesRabinKarp([]byte(noteBody), true, 50*1024, 20)
	var childIDs []string
	var docs []s3journal.Doc
	for _, p := range pieces {
		cid := "h:" + crypto.XXHash64Hex(p)
		childIDs = append(childIDs, cid)
		enc, err := crypto.EncryptStringHKDF(p, cfg.Crypto.Passphrase, salt)
		if err != nil {
			t.Fatalf("encrypt chunk: %v", err)
		}
		docs = append(docs, s3journal.Doc{
			ID:        cid,
			Rev:       "1-c1",
			Type:      "leaf",
			Data:      enc,
			Encrypted: true,
		})
	}
	docs = append(docs, s3journal.Doc{
		ID:       "projects/alpha.md",
		Rev:      "1-m1",
		Type:     "plain",
		Path:     "projects/alpha.md",
		CTime:    1000,
		MTime:    2000,
		Size:     int64(len(noteBody)),
		Children: childIDs,
	})

	pack, err := s3journal.EncodeJournalPack(docs, cfg.Crypto, salt)
	if err != nil {
		t.Fatalf("encode pack: %v", err)
	}
	decoded, err := s3journal.DecodeJournalPack(pack, cfg.Crypto, salt)
	if err != nil {
		t.Fatalf("decode pack: %v", err)
	}

	for _, d := range decoded {
		if len(d.ID) > 2 && d.ID[:2] == "h:" {
			plain, err := eng.decodeDocData(d, cfg.Crypto, salt)
			if err != nil {
				t.Fatalf("decodeDocData: %v", err)
			}
			if err := db.UpsertChunk(d.ID, plain); err != nil {
				t.Fatalf("upsert chunk: %v", err)
			}
		}
	}
	for _, d := range decoded {
		if len(d.ID) <= 2 || d.ID[:2] != "h:" {
			if err := eng.applyMetadataDoc(d, "1-docs.jsonl.gz", cfg, salt); err != nil {
				t.Fatalf("applyMetadataDoc: %v", err)
			}
		}
	}

	// Verify unencrypted file on disk
	gotBytes, _, err := vfs.ReadFile("projects/alpha.md")
	if err != nil {
		t.Fatalf("read unencrypted file: %v", err)
	}
	if string(gotBytes) != noteBody {
		t.Fatalf("unencrypted file mismatch: got %q", string(gotBytes))
	}

	// Verify RAM index & AI enrichment workflow
	found := idx.Locate(memindex.LocateQuery{Tag: "ai", FrontmatterK: "status", FrontmatterV: "active"})
	if len(found) != 1 || found[0].Path != "projects/alpha.md" {
		t.Fatalf("expected 1 located note, got %+v", found)
	}
	backlinks := idx.GetBacklinks("Architecture")
	if len(backlinks) != 1 || backlinks[0] != "projects/alpha.md" {
		t.Fatalf("expected backlink from projects/alpha.md, got %v", backlinks)
	}

	unindexed := idx.ListUnindexedForAI(10)
	if len(unindexed) != 1 {
		t.Fatalf("expected 1 unindexed note, got %d", len(unindexed))
	}
	if err := idx.SetAIMetadata(db, "projects/alpha.md", "Project Alpha overview", []string{"alpha", "sync"}, []string{"Architecture"}, `{"priority":"high"}`); err != nil {
		t.Fatalf("SetAIMetadata: %v", err)
	}
	if unindexedAfter := idx.ListUnindexedForAI(10); len(unindexedAfter) != 0 {
		t.Fatalf("expected 0 unindexed notes after enrichment, got %d", len(unindexedAfter))
	}

	// Verify ThreeWayMerge
	merged, ok := ThreeWayMerge("line1\nline2\nline3\n", "line1-local\nline2\nline3\n", "line1\nline2\nline3-remote\n")
	if !ok || merged != "line1-local\nline2\nline3-remote\n" {
		t.Fatalf("ThreeWayMerge unexpected result: ok=%v merged=%q", ok, merged)
	}

	// Verify deleted vault folder is restored from cached chunks
	if err := os.RemoveAll(cfg.VaultDir); err != nil {
		t.Fatalf("remove vault dir: %v", err)
	}
	restored, err := eng.restoreMissingFilesFromCache(cfg)
	if err != nil {
		t.Fatalf("restoreMissingFilesFromCache: %v", err)
	}
	if restored != 1 {
		t.Fatalf("expected 1 restored file, got %d", restored)
	}
	gotAfterRestore, _, err := vfs.ReadFile("projects/alpha.md")
	if err != nil || string(gotAfterRestore) != noteBody {
		t.Fatalf("restored file mismatch: err=%v got=%q", err, string(gotAfterRestore))
	}

	// Verify IndexLocalFiles indexes files placed in nested subfolders on disk
	if err := vfs.WriteAtomic("deep/sub/nested.md", []byte("# Nested\n\n#nestedtag\n"), 0); err != nil {
		t.Fatalf("write nested: %v", err)
	}
	if err := eng.IndexLocalFiles(); err != nil {
		t.Fatalf("IndexLocalFiles: %v", err)
	}
	nestedMeta, ok := idx.Get("deep/sub/nested.md")
	if !ok || nestedMeta.Title != "Nested" || nestedMeta.SyncStatus != "dirty_local" {
		t.Fatalf("expected nested.md indexed as dirty_local, got ok=%v meta=%+v", ok, nestedMeta)
	}

	// Verify tombstone on a losing conflict branch does NOT delete the active branch
	tombstoneDoc := s3journal.Doc{
		ID:         "projects/alpha.md",
		Rev:        "2-deadbeef",
		Revisions:  &s3journal.Revisions{Start: 2, IDs: []string{"deadbeef", "other111"}},
		Type:       "plain",
		Path:       "projects/alpha.md",
		Deleted:    true,
		LogicalDel: true,
	}
	if err := eng.applyMetadataDoc(tombstoneDoc, "2-docs.jsonl.gz", cfg, salt); err != nil {
		t.Fatalf("applyMetadataDoc tombstone: %v", err)
	}
	alphaMeta, ok := idx.Get("projects/alpha.md")
	if !ok || alphaMeta.Deleted {
		t.Fatalf("expected projects/alpha.md to remain active when tombstone is on another branch, got ok=%v deleted=%v", ok, alphaMeta.Deleted)
	}
	if _, _, err := vfs.ReadFile("projects/alpha.md"); err != nil {
		t.Fatalf("expected projects/alpha.md to remain on disk: %v", err)
	}
}

func TestDaemonIntervalsAndDebounce(t *testing.T) {
	var listCalls atomic.Int32
	s3Mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Query().Has("list-type") {
			listCalls.Add(1)
			w.Header().Set("Content-Type", "application/xml")
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><ListBucketResult><Name>test-bucket</Name><IsTruncated>false</IsTruncated></ListBucketResult>`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer s3Mock.Close()

	tmp := t.TempDir()
	cfg := config.DefaultConfig()
	cfg.VaultDir = filepath.Join(tmp, "vault")
	cfg.DBPath = filepath.Join(tmp, "metadata.db")
	cfg.S3.Endpoint = s3Mock.URL
	cfg.S3.Bucket = "test-bucket"
	cfg.S3.AccessKey = "ak"
	cfg.S3.SecretKey = "sk"
	cfg.S3.ForcePathStyle = true
	cfg.Crypto.Encrypt = false
	cfg.Sync.Sequence = config.SequencePullThenPush
	cfg.Sync.PullInterval = 35 * time.Millisecond
	cfg.Sync.PushInterval = 45 * time.Millisecond
	cfg.Sync.Debounce = 25 * time.Millisecond
	cfg.Sync.WatchFS = false

	db, err := store.Open(cfg.DBPath)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer db.Close()

	idx := memindex.New()
	eng, err := NewEngine(context.Background(), cfg, db, idx, nil)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 220*time.Millisecond)
	defer cancel()

	// Trigger an event-based write mid-flight as well
	go func() {
		time.Sleep(60 * time.Millisecond)
		eng.NotifyWrite()
	}()

	if err := eng.RunDaemon(ctx); err != nil {
		t.Fatalf("RunDaemon: %v", err)
	}
	// Initial sync (1) + multiple pullInterval ticks + debounced NotifyWrite should be >= 3
	if got := listCalls.Load(); got < 3 {
		t.Fatalf("expected >= 3 pull list calls from initial + pullInterval + debounce, got %d", got)
	}
	st := eng.Status()
	if st.LastPullAt == "" || st.LastPushAt == "" {
		t.Fatalf("expected LastPullAt and LastPushAt to be populated, got %+v", st)
	}
}
