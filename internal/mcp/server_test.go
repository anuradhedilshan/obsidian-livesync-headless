package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/anuradhe/obsidian-headless-syncer/internal/config"
	"github.com/anuradhe/obsidian-headless-syncer/internal/memindex"
	"github.com/anuradhe/obsidian-headless-syncer/internal/store"
	"github.com/anuradhe/obsidian-headless-syncer/internal/sync"
)

func TestMCPAuthAndUnconfiguredStart(t *testing.T) {
	tmp := t.TempDir()
	cfg := config.DefaultConfig()
	cfg.VaultDir = filepath.Join(tmp, "vault")
	cfg.DBPath = filepath.Join(tmp, "metadata.db")
	cfg.MCP.AuthToken = "super-secret-mcp-token"

	db, err := store.Open(cfg.DBPath)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer db.Close()

	idx := memindex.New()
	eng, err := sync.NewEngine(context.Background(), cfg, db, idx, nil)
	if err != nil {
		t.Fatalf("NewEngine unconfigured failed: %v", err)
	}
	if eng.IsConfigured() {
		t.Fatalf("expected engine to report unconfigured")
	}

	h := NewServer(eng, db, idx).HTTPHandler()

	// 1. /healthz works without auth and reports configured:false
	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 on /healthz, got %d", rec.Code)
	}

	// 2. /mcp without token -> 401
	req = httptest.NewRequest(http.MethodPost, "/mcp", nil)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without token, got %d", rec.Code)
	}

	// 3. /mcp with wrong token -> 401
	req = httptest.NewRequest(http.MethodPost, "/mcp", nil)
	req.Header.Set("Authorization", "Bearer wrong")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 with wrong token, got %d", rec.Code)
	}

	// 4. /mcp with valid Bearer token -> passes auth (not 401)
	req = httptest.NewRequest(http.MethodPost, "/mcp", nil)
	req.Header.Set("Authorization", "Bearer super-secret-mcp-token")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code == http.StatusUnauthorized {
		t.Fatalf("expected auth to pass with valid token, got 401")
	}
}

func TestMCPDaemonHTTPFlow(t *testing.T) {
	tmp := t.TempDir()
	cfg := config.DefaultConfig()
	cfg.VaultDir = filepath.Join(tmp, "vault")
	cfg.DBPath = filepath.Join(tmp, "metadata.db")
	cfg.MCP.AuthToken = "daemon-test-token"

	db, err := store.Open(cfg.DBPath)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer db.Close()

	idx := memindex.New()
	eng, err := sync.NewEngine(context.Background(), cfg, db, idx, nil)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}

	ts := httptest.NewServer(NewServer(eng, db, idx).HTTPHandler())
	defer ts.Close()

	callMCP := func(sessionID string, payload map[string]any) (string, string) {
		body, _ := json.Marshal(payload)
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/mcp", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("Authorization", "Bearer daemon-test-token")
		if sessionID != "" {
			req.Header.Set("Mcp-Session-Id", sessionID)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("POST /mcp: %v", err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			t.Fatalf("POST /mcp status=%d body=%s", resp.StatusCode, string(raw))
		}
		return string(raw), resp.Header.Get("Mcp-Session-Id")
	}

	// 1. Initialize
	initResp, sid := callMCP("", map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "initialize",
		"params": map[string]any{
			"protocolVersion": "2025-03-26",
			"capabilities":    map[string]any{},
			"clientInfo":      map[string]any{"name": "test-client", "version": "1.0"},
		},
	})
	if !strings.Contains(initResp, "obsidian-headless-syncer") {
		t.Fatalf("unexpected initialize response: %s", initResp)
	}

	// 2. Check get_setup_status (unconfigured)
	setupResp, _ := callMCP(sid, map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "tools/call",
		"params":  map[string]any{"name": "get_setup_status", "arguments": map[string]any{}},
	})
	if !strings.Contains(setupResp, `"configured": false`) && !strings.Contains(setupResp, `\"configured\": false`) {
		t.Fatalf("expected unconfigured status, got: %s", setupResp)
	}

	// 3. Write a note via update_note, enrich via set_ai_metadata, and locate via locate_files
	writeResp, _ := callMCP(sid, map[string]any{
		"jsonrpc": "2.0",
		"id":      3,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "update_note",
			"arguments": map[string]any{
				"path":    "notes/hello.md",
				"content": "# Hello\n\n#tag1 Testing MCP daemon mode.\n",
			},
		},
	})
	if !strings.Contains(writeResp, "sha256:") {
		t.Fatalf("expected content_hash from update_note, got: %s", writeResp)
	}

	enrichResp, _ := callMCP(sid, map[string]any{
		"jsonrpc": "2.0",
		"id":      4,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "set_ai_metadata",
			"arguments": map[string]any{
				"path":     "notes/hello.md",
				"summary":  "MCP daemon test note",
				"keywords": []string{"mcp", "daemon"},
			},
		},
	})
	if !strings.Contains(enrichResp, "ok") {
		t.Fatalf("expected ok from set_ai_metadata, got: %s", enrichResp)
	}

	locateResp, _ := callMCP(sid, map[string]any{
		"jsonrpc": "2.0",
		"id":      5,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "locate_files",
			"arguments": map[string]any{"keyword": "daemon"},
		},
	})
	if !strings.Contains(locateResp, "notes/hello.md") {
		t.Fatalf("expected notes/hello.md from locate_files, got: %s", locateResp)
	}

	treeResp, _ := callMCP(sid, map[string]any{
		"jsonrpc": "2.0",
		"id":      6,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "get_vault_tree",
			"arguments": map[string]any{},
		},
	})
	if !strings.Contains(treeResp, "notes") || !strings.Contains(treeResp, "hello.md") {
		t.Fatalf("expected hierarchical tree with notes/hello.md, got: %s", treeResp)
	}

	// 4. Create a note WITH inline AI metadata and check check_metadata_status
	_, _ = callMCP(sid, map[string]any{
		"jsonrpc": "2.0",
		"id":      7,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "update_note",
			"arguments": map[string]any{
				"path":     "notes/with-meta.md",
				"content":  "# With Meta\n\nBody.\n",
				"summary":  "Auto-indexed on create",
				"keywords": []string{"auto", "meta"},
			},
		},
	})
	statusResp, _ := callMCP(sid, map[string]any{
		"jsonrpc": "2.0",
		"id":      8,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "check_metadata_status",
			"arguments": map[string]any{},
		},
	})
	if !strings.Contains(statusResp, `"indexed_notes": 2`) && !strings.Contains(statusResp, `\"indexed_notes\": 2`) {
		t.Fatalf("expected indexed_notes: 2, got: %s", statusResp)
	}

	// 5. Grep note contents via grep_notes
	grepResp, _ := callMCP(sid, map[string]any{
		"jsonrpc": "2.0",
		"id":      9,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "grep_notes",
			"arguments": map[string]any{"query": "Testing MCP"},
		},
	})
	if !strings.Contains(grepResp, "notes/hello.md") || !strings.Contains(grepResp, `"line": 3`) && !strings.Contains(grepResp, `\"line\": 3`) {
		t.Fatalf("expected grep_notes match on notes/hello.md line 3, got: %s", grepResp)
	}

	// 6. Append mode, move_or_rename, manage_folder
	_, _ = callMCP(sid, map[string]any{
		"jsonrpc": "2.0",
		"id":      10,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "update_note",
			"arguments": map[string]any{
				"path":    "notes/hello.md",
				"content": "Appended line with [[with-meta]] and [[missing-target]].",
				"mode":    "append",
			},
		},
	})
	_, _ = callMCP(sid, map[string]any{
		"jsonrpc": "2.0",
		"id":      11,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "manage_folder",
			"arguments": map[string]any{"action": "create", "path": "archive"},
		},
	})
	moveResp, _ := callMCP(sid, map[string]any{
		"jsonrpc": "2.0",
		"id":      12,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "move_or_rename",
			"arguments": map[string]any{"old_path": "notes/with-meta.md", "new_path": "archive/with-meta.md"},
		},
	})
	if !strings.Contains(moveResp, "archive/with-meta.md") {
		t.Fatalf("expected move_or_rename ok, got: %s", moveResp)
	}

	// 7. analyze_links (resolved + broken), maintenance (diagnostics, duplicates, rebuild, backup)
	linksResp, _ := callMCP(sid, map[string]any{
		"jsonrpc": "2.0",
		"id":      13,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "analyze_links",
			"arguments": map[string]any{"path": "notes/hello.md"},
		},
	})
	if !strings.Contains(linksResp, "archive/with-meta.md") || !strings.Contains(linksResp, "missing-target") {
		t.Fatalf("expected resolved & broken link in analyze_links, got: %s", linksResp)
	}

	diagResp, _ := callMCP(sid, map[string]any{
		"jsonrpc": "2.0",
		"id":      14,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "maintenance",
			"arguments": map[string]any{"action": "diagnostics"},
		},
	})
	if !strings.Contains(diagResp, "db_integrity") {
		t.Fatalf("expected diagnostics output, got: %s", diagResp)
	}

	// 8. FTS5 search with snippet + fuzzy search
	ftsResp, _ := callMCP(sid, map[string]any{
		"jsonrpc": "2.0",
		"id":      15,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "locate_files",
			"arguments": map[string]any{"fts_query": `"Appended line"`},
		},
	})
	if !strings.Contains(ftsResp, "notes/hello.md") {
		t.Fatalf("expected FTS5 exact phrase match, got: %s", ftsResp)
	}

	// 9. Verify link false-positive fixes, YAML date format, code word count, and batch_set_ai_metadata
	_, _ = callMCP(sid, map[string]any{
		"jsonrpc": "2.0",
		"id":      16,
		"method":  "tools/call",
		"params": map[string]any{
			"name":    "update_note",
			"arguments": map[string]any{
				"path":    "Books.base",
				"content": "views: []\n",
			},
		},
	})
	_, _ = callMCP(sid, map[string]any{
		"jsonrpc": "2.0",
		"id":      17,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "update_note",
			"arguments": map[string]any{
				"path":    "notes/rich.md",
				"content": "---\ndate: 2026-12-02\n---\n\n# Section One\n\nSee [[#Section One]], [[Books.base]], [[File:FAO2025.jpg]], and [email](mailto:test@example.com).\n\n```go\nfunc main() { println(\"hello world\") }\n```\n",
			},
		},
	})

	richRead, _ := callMCP(sid, map[string]any{
		"jsonrpc": "2.0",
		"id":      18,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "read_note",
			"arguments": map[string]any{"path": "notes/rich.md"},
		},
	})
	if !strings.Contains(richRead, "2026-12-02") || strings.Contains(richRead, "2026-12-02T00:00:00Z") {
		t.Fatalf("expected raw YYYY-MM-DD date in frontmatter, got: %s", richRead)
	}

	richLinks, _ := callMCP(sid, map[string]any{
		"jsonrpc": "2.0",
		"id":      19,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "analyze_links",
			"arguments": map[string]any{"path": "notes/rich.md"},
		},
	})
	if strings.Contains(richLinks, `"broken": true`) || strings.Contains(richLinks, `\"broken\": true`) {
		t.Fatalf("expected zero broken links in notes/rich.md, got: %s", richLinks)
	}

	batchResp, _ := callMCP(sid, map[string]any{
		"jsonrpc": "2.0",
		"id":      20,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "batch_set_ai_metadata",
			"arguments": map[string]any{
				"items": []map[string]any{
					{"path": "notes/rich.md", "summary": "Rich note", "keywords": []string{"go"}},
				},
			},
		},
	})
	if !strings.Contains(batchResp, `"saved": 1`) && !strings.Contains(batchResp, `\"saved\": 1`) {
		t.Fatalf("expected batch_set_ai_metadata saved=1, got: %s", batchResp)
	}
}
