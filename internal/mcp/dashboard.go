package mcp

import (
	"encoding/json"
	"fmt"
	"mime"
	"net/http"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/anuradhe/obsidian-headless-syncer/internal/logbuf"
	"github.com/anuradhe/obsidian-headless-syncer/internal/memindex"
	"github.com/anuradhe/obsidian-headless-syncer/internal/sync"
	"github.com/anuradhe/obsidian-headless-syncer/internal/vault"
)

const dashboardSessionCookie = "obs_mcp_session"

func (s *Server) registerDashboardRoutes(mux *http.ServeMux) {
	mux.HandleFunc("/obsidian", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/obsidian/", http.StatusFound)
	})
	mux.HandleFunc("/obsidian/", s.handleDashboardPage)
	mux.HandleFunc("/obsidian/login", s.handleDashboardLogin)
	mux.HandleFunc("/obsidian/logout", s.handleDashboardLogout)
	mux.HandleFunc("/obsidian/api/files", s.requireDashboardAuth(s.handleDashboardFiles))
	mux.HandleFunc("/obsidian/api/note", s.requireDashboardAuth(s.handleDashboardNote))
	mux.HandleFunc("/obsidian/api/raw", s.requireDashboardAuth(s.handleDashboardRaw))
	mux.HandleFunc("/obsidian/api/status", s.requireDashboardAuth(s.handleDashboardStatus))
	mux.HandleFunc("/obsidian/api/sync", s.requireDashboardAuth(s.handleDashboardSync))
	mux.HandleFunc("/obsidian/api/logs", s.requireDashboardAuth(s.handleDashboardLogs))
	mux.HandleFunc("/obsidian/api/tokens", s.requireDashboardAuth(s.handleDashboardTokens))
}

func (s *Server) isDashboardAuthed(r *http.Request) bool {
	if s.oauth.password() == "" {
		return true
	}
	if c, err := r.Cookie(dashboardSessionCookie); err == nil {
		if _, ok := s.oauth.verifySignedToken(c.Value, "session"); ok {
			return true
		}
	}
	provided := ""
	if auth := r.Header.Get("Authorization"); strings.HasPrefix(auth, "Bearer ") {
		provided = strings.TrimPrefix(auth, "Bearer ")
	} else if apiKey := r.Header.Get("X-API-Key"); apiKey != "" {
		provided = apiKey
	}
	return provided != "" && s.oauth.validateBearer(provided)
}

func (s *Server) requireDashboardAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.isDashboardAuthed(r) {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
			return
		}
		next(w, r)
	}
}

func (s *Server) handleDashboardPage(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/obsidian/" {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if !s.isDashboardAuthed(r) {
		fmt.Fprintf(w, dashboardLoginHTML, renderErrorBanner(""))
		return
	}
	_, _ = w.Write([]byte(dashboardAppHTML))
}

func (s *Server) handleDashboardLogin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Redirect(w, r, "/obsidian/", http.StatusFound)
		return
	}
	_ = r.ParseForm()
	ok, blocked := s.oauth.checkPasswordWithRateLimit(r, r.FormValue("password"))
	if blocked {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusTooManyRequests)
		fmt.Fprintf(w, dashboardLoginHTML, renderErrorBanner("Too many failed attempts. Try again in 60 seconds."))
		return
	}
	if ok {
		sess, _ := s.oauth.signToken("admin", "session", 12*time.Hour)
		http.SetCookie(w, &http.Cookie{
			Name:     dashboardSessionCookie,
			Value:    sess,
			Path:     "/",
			HttpOnly: true,
			Secure:   isHTTPS(r),
			SameSite: http.SameSiteLaxMode,
		})
		http.Redirect(w, r, "/obsidian/", http.StatusFound)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusUnauthorized)
	fmt.Fprintf(w, dashboardLoginHTML, renderErrorBanner("Invalid password. Use your MCP auth token / password."))
}

func (s *Server) handleDashboardLogout(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name:   dashboardSessionCookie,
		Value:  "",
		Path:   "/",
		MaxAge: -1,
	})
	http.Redirect(w, r, "/obsidian/", http.StatusFound)
}

func (s *Server) handleDashboardFiles(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	q := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("q")))
	all := s.idx.AllActive()
	type fileItem struct {
		Path       string   `json:"path"`
		MTime      int64    `json:"mtime"`
		Size       int64    `json:"size"`
		SyncStatus string   `json:"sync_status"`
		Tags       []string `json:"tags,omitempty"`
		Summary    string   `json:"summary,omitempty"`
		IsMarkdown bool     `json:"is_markdown"`
	}
	out := make([]fileItem, 0, len(all))
	for _, n := range all {
		if q != "" && !strings.Contains(strings.ToLower(n.Path), q) && !strings.Contains(strings.ToLower(n.AISummary), q) {
			continue
		}
		out = append(out, fileItem{
			Path:       n.Path,
			MTime:      n.MTime,
			Size:       n.Size,
			SyncStatus: n.SyncStatus,
			Tags:       n.Tags,
			Summary:    n.AISummary,
			IsMarkdown: strings.HasSuffix(strings.ToLower(n.Path), ".md"),
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	writeJSON(w, http.StatusOK, map[string]any{"files": out, "count": len(out)})
}

func (s *Server) handleDashboardNote(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		relPath := s.engine.VaultFS().NormalizeRelPath(r.URL.Query().Get("path"))
		if relPath == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "path is required"})
			return
		}
		raw, info, err := s.engine.VaultFS().ReadFile(relPath)
		if err != nil {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
			return
		}
		meta, _ := s.idx.Get(relPath)
		hash := memindex.ContentHash(raw)
		syncStatus := ""
		var tags []string
		summary := ""
		if meta != nil {
			syncStatus = meta.SyncStatus
			tags = meta.Tags
			summary = meta.AISummary
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"path":         relPath,
			"content":      string(raw),
			"content_hash": hash,
			"mtime":        info.ModTime().UnixMilli(),
			"size":         info.Size(),
			"sync_status":  syncStatus,
			"tags":         tags,
			"summary":      summary,
			"is_text":      vault.IsTextContent(relPath, raw),
		})

	case http.MethodPost:
		var req struct {
			Path         string `json:"path"`
			Content      string `json:"content"`
			ExpectedHash string `json:"expected_hash"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
			return
		}
		relPath := s.engine.VaultFS().NormalizeRelPath(req.Path)
		if relPath == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "path is required"})
			return
		}
		if req.ExpectedHash != "" {
			if existing, _, err := s.engine.VaultFS().ReadFile(relPath); err == nil {
				curHash := memindex.ContentHash(existing)
				if curHash != req.ExpectedHash {
					writeJSON(w, http.StatusConflict, map[string]string{
						"error":        "hash mismatch: file modified concurrently",
						"current_hash": curHash,
					})
					return
				}
			}
		}
		hash, err := s.saveVaultNote(relPath, []byte(req.Content))
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":           true,
			"path":         relPath,
			"content_hash": hash,
		})

	case http.MethodDelete:
		relPath := s.engine.VaultFS().NormalizeRelPath(r.URL.Query().Get("path"))
		if relPath == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "path is required"})
			return
		}
		if err := s.removeVaultNote(relPath); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "deleted": relPath})

	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *Server) handleDashboardRaw(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	relPath := s.engine.VaultFS().NormalizeRelPath(r.URL.Query().Get("path"))
	if relPath == "" {
		http.Error(w, "path is required", http.StatusBadRequest)
		return
	}
	raw, _, err := s.engine.VaultFS().ReadFile(relPath)
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	ct := mime.TypeByExtension(strings.ToLower(filepath.Ext(relPath)))
	if ct == "" {
		ct = http.DetectContentType(raw)
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if strings.Contains(strings.ToLower(ct), "svg") {
		w.Header().Set("Content-Security-Policy", "sandbox")
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(raw)
}

func (s *Server) saveVaultNote(relPath string, raw []byte) (string, error) {
	now := time.Now().UnixMilli()
	if err := s.engine.VaultFS().WriteAtomic(relPath, raw, now); err != nil {
		return "", err
	}
	docID, err := sync.PathToDocID(relPath, s.engine.Config().Crypto)
	if err != nil {
		return "", err
	}
	ns, _ := sync.NamespaceForPath(relPath)
	curRev := ""
	ctime := now
	if existing, ok := s.idx.Get(relPath); ok {
		curRev = existing.CurrentRev
		if existing.CTime > 0 {
			ctime = existing.CTime
		}
	}
	fileType := "newnote"
	if vault.IsTextContent(relPath, raw) {
		fileType = "plain"
	}
	meta := &memindex.NoteMeta{
		Path:       relPath,
		DocID:      docID,
		Namespace:  ns,
		FileType:   fileType,
		CTime:      ctime,
		MTime:      now,
		CurrentRev: curRev,
		SyncStatus: "dirty_local",
	}
	if err := s.idx.UpsertNote(s.db, meta, raw); err != nil {
		return "", err
	}
	if s.engine.Config().Sync.PushOnMCPWrite {
		s.engine.NotifyWrite()
	}
	return meta.ContentHash, nil
}

func (s *Server) removeVaultNote(relPath string) error {
	if err := s.engine.VaultFS().DeleteFile(relPath); err != nil {
		return err
	}
	if existing, ok := s.idx.Get(relPath); ok {
		existing.Deleted = true
		existing.SyncStatus = "dirty_local"
		existing.MTime = time.Now().UnixMilli()
		_ = s.idx.UpsertNote(s.db, existing, nil)
	}
	if s.engine.Config().Sync.PushOnMCPWrite {
		s.engine.NotifyWrite()
	}
	return nil
}

func (s *Server) handleDashboardStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	cfg := s.engine.Config()
	errMsg := ""
	if cfgErr := s.engine.ConfigError(); cfgErr != nil {
		errMsg = cfgErr.Error()
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"configured":          s.engine.IsConfigured(),
		"config_error":        errMsg,
		"vault_dir":           cfg.VaultDir,
		"status":              s.engine.Status(),
		"metadata_stats":      s.idx.MetadataStats(),
		"oauth_enabled":       cfg.MCP.OAuthEnabled,
		"oauth_discovery_url": s.oauth.baseURL(r) + "/.well-known/oauth-protected-resource",
		"mcp_url":             s.oauth.baseURL(r) + "/mcp",
	})
}

func (s *Server) handleDashboardSync(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !s.engine.IsConfigured() {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "sync engine is not configured"})
		return
	}
	pulled, pushed, err := s.engine.Sync(r.Context(), s.engine.Config().Sync.Sequence)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{
			"error":  err.Error(),
			"pulled": pulled,
			"pushed": pushed,
			"status": s.engine.Status(),
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":     true,
		"pulled": pulled,
		"pushed": pushed,
		"status": s.engine.Status(),
	})
}

func (s *Server) handleDashboardLogs(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	limit := 200
	if raw := r.URL.Query().Get("limit"); raw != "" {
		if v, err := strconv.Atoi(raw); err == nil && v > 0 {
			limit = v
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"lines": logbuf.Default().Lines(limit),
	})
}

func (s *Server) handleDashboardTokens(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		tokens, err := s.oauth.listPersonalTokens()
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"tokens": tokens})
	case http.MethodPost:
		var req struct {
			Name string `json:"name"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		name := strings.TrimSpace(req.Name)
		if name == "" {
			name = "mcp-client"
		}
		tok, err := s.oauth.createPersonalToken(name)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusCreated, map[string]any{"token": tok, "name": name})
	case http.MethodDelete:
		id := r.URL.Query().Get("id")
		if err := s.oauth.revokePersonalToken(id); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

const dashboardLoginHTML = `<!doctype html><html><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>Obsidian Vault Board — Sign In</title>` + baseCSS + `</head><body><div class="card">
<h1>Obsidian Vault Board</h1>
<p>Sign in with your MCP password (<code>LIVESYNC_MCP_AUTH_TOKEN</code>) to view/edit vault notes, inspect syncer logs, and manage MCP auth tokens.</p>
%s
<form method="POST" action="/obsidian/login">
<label>MCP Password</label>
<input type="password" name="password" placeholder="Enter MCP auth password" required autofocus>
<button type="submit">Open Dashboard</button>
</form>
</div></body></html>`

const dashboardAppHTML = `<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<title>Obsidian Vault Board</title>
<style>
:root{
  --bg:#0b1120;--panel:#111827;--panel2:#1e293b;--border:#334155;
  --text:#e2e8f0;--muted:#94a3b8;--accent:#6366f1;--accent2:#818cf8;
  --ok:#10b981;--warn:#f59e0b;--err:#ef4444;--code:#0f172a;
}
*{box-sizing:border-box}
body{margin:0;background:var(--bg);color:var(--text);font-family:system-ui,-apple-system,Segoe UI,Roboto,sans-serif;height:100vh;display:flex;flex-direction:column;overflow:hidden}
header{display:flex;align-items:center;justify-content:space-between;gap:12px;padding:10px 16px;background:var(--panel);border-bottom:1px solid var(--border);flex-shrink:0;flex-wrap:wrap}
.brand{display:flex;align-items:center;gap:10px;font-weight:700;font-size:1.05rem}
.pill{font-size:.75rem;padding:3px 9px;border-radius:999px;background:var(--panel2);border:1px solid var(--border);color:var(--muted)}
.pill.ok{border-color:#065f46;background:#064e3b;color:#a7f3d0}
.pill.warn{border-color:#92400e;background:#78350f;color:#fde68a}
.pill.err{border-color:#991b1b;background:#7f1d1d;color:#fecaca}
.tabs{display:flex;gap:6px}
.tab{background:transparent;border:1px solid transparent;color:var(--muted);padding:6px 12px;border-radius:8px;cursor:pointer;font-weight:600;font-size:.88rem}
.tab.active{background:var(--panel2);border-color:var(--border);color:var(--text)}
.actions{display:flex;align-items:center;gap:8px}
button{background:var(--accent);color:#fff;border:0;border-radius:8px;padding:6px 12px;font-weight:600;font-size:.85rem;cursor:pointer}
button:hover{background:#4f46e5}
button.ghost{background:var(--panel2);border:1px solid var(--border);color:var(--text)}
button.ghost:hover{border-color:var(--accent2)}
button.danger{background:#dc2626}
button.danger:hover{background:#b91c1c}
button:disabled{opacity:.5;cursor:not-allowed}
main{flex:1;min-height:0;display:flex}
.view{display:none;width:100%;height:100%}
.view.active{display:flex}
/* Notes workspace */
.sidebar{width:290px;min-width:220px;background:var(--panel);border-right:1px solid var(--border);display:flex;flex-direction:column}
.sb-top{padding:10px;border-bottom:1px solid var(--border);display:flex;gap:6px}
.sb-top input{flex:1;background:var(--code);border:1px solid var(--border);color:var(--text);padding:6px 10px;border-radius:7px;font-size:.85rem}
.sb-tools{padding:5px 8px;border-bottom:1px solid var(--border);display:flex;align-items:center;justify-content:space-between;gap:6px;font-size:.75rem;color:var(--muted)}
.sb-tools select{background:var(--code);border:1px solid var(--border);color:var(--muted);border-radius:5px;padding:2px 4px;font-size:.73rem;outline:0;cursor:pointer}
button.sm{padding:2px 7px;font-size:.74rem;border-radius:5px}
.file-list{flex:1;overflow-y:auto;padding:6px}
.tree-node{display:flex;flex-direction:column}
.tree-children{margin-left:11px;padding-left:7px;border-left:1px solid #263148}
.tree-folder{display:flex;align-items:center;gap:5px;padding:4px 6px;border-radius:6px;cursor:pointer;font-size:.84rem;font-weight:600;color:#cbd5e1;user-select:none}
.tree-folder:hover{background:var(--panel2)}
.tree-chev{width:14px;height:14px;display:inline-flex;align-items:center;justify-content:center;color:var(--muted);flex-shrink:0;transition:transform .12s ease}
.tree-chev.open{transform:rotate(90deg)}
.tree-icon{width:14px;height:14px;display:inline-flex;align-items:center;justify-content:center;color:var(--muted);flex-shrink:0}
.tree-fname{flex:1;overflow:hidden;text-overflow:ellipsis;white-space:nowrap}
.tree-count{font-size:.71rem;color:var(--muted);font-weight:500;padding:0 3px}
.row-actions{display:none;align-items:center;gap:2px;flex-shrink:0}
.tree-folder:hover .row-actions,.file-item:hover .row-actions,.file-item.active .row-actions{display:inline-flex}
.row-btn{background:transparent;color:var(--muted);padding:1px 5px;border-radius:4px;font-size:.78rem;line-height:1.2}
.row-btn:hover{background:#334155;color:#fff}
.file-item{display:flex;align-items:center;gap:6px;padding:4px 6px;border-radius:6px;cursor:pointer;font-size:.84rem;color:var(--text)}
.file-item:hover{background:var(--panel2)}
.file-item.active{background:#312e81;color:#fff}
.file-item.active .tree-icon{color:#c7d2fe}
.file-name{flex:1;overflow:hidden;text-overflow:ellipsis;white-space:nowrap}
.ctx-menu{position:fixed;background:var(--panel);border:1px solid var(--border);border-radius:8px;padding:4px;min-width:170px;box-shadow:0 12px 32px rgba(0,0,0,.45);z-index:100;display:none}
.ctx-item{display:flex;align-items:center;width:100%;text-align:left;background:transparent;color:var(--text);padding:6px 10px;border-radius:5px;font-size:.82rem;font-weight:500}
.ctx-item:hover{background:var(--panel2)}
.ctx-item.danger{color:#fca5a5}
.ctx-sep{height:1px;background:var(--border);margin:4px 0}
.dot{width:7px;height:7px;border-radius:50%;flex-shrink:0}
.dot.dirty{background:var(--warn)}
.dot.conflict{background:var(--err)}
.editor-wrap{flex:1;display:flex;flex-direction:column;min-width:0}
.note-bar{display:flex;align-items:center;justify-content:space-between;gap:10px;padding:8px 14px;background:var(--panel);border-bottom:1px solid var(--border);flex-wrap:wrap}
.note-path{font-family:ui-monospace,SFMono-Regular,Menlo,monospace;font-size:.88rem;color:#cbd5e1;display:flex;align-items:center;gap:8px}
.mode-group{display:flex;background:var(--code);border:1px solid var(--border);border-radius:8px;overflow:hidden}
.mode-group button{background:transparent;border-radius:0;color:var(--muted);padding:5px 10px;font-size:.8rem}
.mode-group button.active{background:var(--accent);color:#fff}
.panes{flex:1;min-height:0;display:flex}
.pane-edit{flex:1;display:flex;flex-direction:column;border-right:1px solid var(--border);min-width:0}
.pane-edit textarea{flex:1;width:100%;resize:none;border:0;outline:0;background:var(--code);color:#f8fafc;padding:18px;font-family:ui-monospace,SFMono-Regular,Menlo,monospace;font-size:.92rem;line-height:1.6}
.pane-preview{flex:1;overflow-y:auto;padding:22px 28px;line-height:1.7;min-width:0}
.pane-preview h1,.pane-preview h2,.pane-preview h3{border-bottom:1px solid #1e293b;padding-bottom:.25em;color:#f8fafc}
.pane-preview a,.pane-preview .wikilink{color:#818cf8;cursor:pointer;text-decoration:underline}
.pane-preview code{background:#1e293b;padding:2px 6px;border-radius:5px;font-family:ui-monospace,monospace;font-size:.86em;color:#38bdf8}
.pane-preview pre{background:#0f172a;border:1px solid #1e293b;padding:12px 14px;border-radius:8px;overflow-x:auto}
.pane-preview pre code{background:transparent;padding:0;color:#e2e8f0}
.pane-preview blockquote{border-left:3px solid var(--accent);margin:10px 0;padding:4px 14px;color:var(--muted);background:#0f172a}
.pane-preview table{border-collapse:collapse;width:100%;margin:12px 0}
.pane-preview th,.pane-preview td{border:1px solid var(--border);padding:6px 10px;text-align:left}
.pane-preview img{max-width:100%;height:auto;border-radius:8px;border:1px solid var(--border);margin:6px 0}
.image-viewer{flex:1;display:flex;flex-direction:column;align-items:center;justify-content:center;gap:14px;padding:24px;overflow:auto;background:var(--code)}
.image-viewer img{max-width:100%;max-height:72vh;object-fit:contain;border-radius:8px;border:1px solid var(--border);background:repeating-conic-gradient(#1e293b 0% 25%,#0f172a 0% 50%) 50%/16px 16px}
.image-meta{display:flex;align-items:center;gap:12px;font-size:.82rem;color:var(--muted)}
.image-meta a{color:#818cf8;text-decoration:none}
.image-meta a:hover{text-decoration:underline}
.empty{margin:auto;text-align:center;color:var(--muted);padding:24px}
/* Status & Logs */
.panel-scroll{flex:1;overflow-y:auto;padding:20px;max-width:1200px;margin:0 auto;width:100%}
.grid{display:grid;grid-template-columns:repeat(auto-fit,minmax(180px,1fr));gap:12px;margin-bottom:18px}
.stat-card{background:var(--panel);border:1px solid var(--border);border-radius:10px;padding:14px}
.stat-label{font-size:.78rem;color:var(--muted);text-transform:uppercase}
.stat-val{font-size:1.35rem;font-weight:700;margin-top:4px;word-break:break-all}
.log-box{background:var(--code);border:1px solid var(--border);border-radius:10px;padding:12px;font-family:ui-monospace,SFMono-Regular,Menlo,monospace;font-size:.82rem;line-height:1.5;max-height:58vh;overflow-y:auto;white-space:pre-wrap}
.log-line.err{color:#fca5a5}
.log-line.warn{color:#fcd34d}
.toolbar{display:flex;align-items:center;justify-content:space-between;gap:10px;margin-bottom:10px;flex-wrap:wrap}
.toolbar input{background:var(--code);border:1px solid var(--border);color:var(--text);padding:6px 10px;border-radius:7px;font-size:.85rem;min-width:220px}
/* Tokens */
.card-box{background:var(--panel);border:1px solid var(--border);border-radius:10px;padding:18px;margin-bottom:16px}
table.tbl{width:100%;border-collapse:collapse;font-size:.88rem}
table.tbl th,table.tbl td{padding:8px 10px;border-bottom:1px solid var(--border);text-align:left}
.banner-ok{background:#064e3b;border:1px solid #10b981;color:#d1fae5;padding:12px;border-radius:8px;margin:12px 0}
.toast{position:fixed;bottom:16px;right:16px;background:var(--panel2);border:1px solid var(--accent);color:#fff;padding:10px 14px;border-radius:8px;font-size:.86rem;display:none;z-index:50}
@media(max-width:760px){.sidebar{width:200px}}
</style>
</head>
<body>
<header>
  <div class="brand">
    <span>Obsidian Vault Board</span>
    <span id="statusPill" class="pill">Loading...</span>
  </div>
  <div class="tabs">
    <button class="tab active" data-tab="notes">Notes</button>
    <button class="tab" data-tab="sync">Status &amp; Logs</button>
    <button class="tab" data-tab="tokens">MCP Auth Tokens</button>
  </div>
  <div class="actions">
    <button id="syncNowBtn" class="ghost" onclick="triggerSync()">Sync Now</button>
    <form method="POST" action="/obsidian/logout" style="margin:0"><button type="submit" class="ghost">Logout</button></form>
  </div>
</header>

<main>
  <!-- NOTES TAB -->
  <section id="tab-notes" class="view active">
    <aside class="sidebar">
      <div class="sb-top">
        <input id="fileFilter" type="text" placeholder="Search notes..." oninput="renderFileList()">
        <button onclick="newNote()" title="Create new markdown note">+ New</button>
      </div>
      <div class="sb-tools">
        <span id="fileCount">0 notes</span>
        <div style="display:flex;gap:4px;align-items:center">
          <select id="sortMode" onchange="setSortMode(this.value)" title="Sort order">
            <option value="az">A–Z</option>
            <option value="za">Z–A</option>
            <option value="recent">Recent</option>
          </select>
          <button type="button" class="ghost sm" onclick="expandAllFolders()" title="Expand all folders">Expand</button>
          <button type="button" class="ghost sm" onclick="collapseAllFolders()" title="Collapse all folders">Collapse</button>
        </div>
      </div>
      <div id="fileList" class="file-list"></div>
    </aside>
    <div class="editor-wrap">
      <div class="note-bar">
        <div class="note-path">
          <span id="currentPath">Select a note</span>
          <span id="dirtyBadge" class="pill warn" style="display:none">Unsaved</span>
        </div>
        <div style="display:flex;align-items:center;gap:8px">
          <div class="mode-group">
            <button id="modeRead" class="active" onclick="setMode('read')">Read</button>
            <button id="modeSplit" onclick="setMode('split')">Split</button>
            <button id="modeEdit" onclick="setMode('edit')">Edit</button>
          </div>
          <button id="saveBtn" onclick="saveNote()" disabled>Save</button>
          <button id="delBtn" class="danger" onclick="deleteNote()" disabled>Delete</button>
        </div>
      </div>
      <div id="noteEmpty" class="empty">Select a Markdown note from the left sidebar or click <strong>+ New</strong> to create one.</div>
      <div id="imageViewer" class="image-viewer" style="display:none">
        <img id="imagePreview" alt="">
        <div class="image-meta">
          <span id="imageDims"></span>
          <a id="imageRawLink" href="#" target="_blank" rel="noopener noreferrer">Open raw</a>
          <a id="imageDownloadLink" href="#" download>Download</a>
        </div>
      </div>
      <div id="notePanes" class="panes" style="display:none">
        <div id="paneEdit" class="pane-edit" style="display:none">
          <textarea id="noteEditor" spellcheck="false" oninput="onEditorInput()"></textarea>
        </div>
        <div id="panePreview" class="pane-preview"></div>
      </div>
    </div>
  </section>

  <!-- STATUS & LOGS TAB -->
  <section id="tab-sync" class="view">
    <div class="panel-scroll">
      <div id="statusGrid" class="grid"></div>
      <div class="card-box">
        <div class="toolbar">
          <strong>Live Syncer Logs</strong>
          <div style="display:flex;gap:8px;align-items:center;flex-wrap:wrap">
            <input id="logFilter" type="text" placeholder="Filter logs (e.g. ERROR, pull, push)..." oninput="renderLogs()">
            <label style="font-size:.82rem;color:var(--muted);display:flex;align-items:center;gap:4px">
              <input id="autoRefresh" type="checkbox" checked> Auto-refresh (3s)
            </label>
            <button class="ghost" onclick="loadLogs();loadStatus()">Refresh</button>
          </div>
        </div>
        <div id="logBox" class="log-box">Loading logs...</div>
      </div>
    </div>
  </section>

  <!-- TOKENS TAB -->
  <section id="tab-tokens" class="view">
    <div class="panel-scroll">
      <div class="card-box">
        <h3 style="margin-top:0">MCP Auth Tokens &amp; OAuth 2.1</h3>
        <p style="color:var(--muted);font-size:.9rem">
          MCP Endpoint: <code id="mcpUrl">-</code><br>
          OAuth 2.1 Discovery: <code id="oauthUrl">-</code>
        </p>
        <div style="display:flex;gap:8px;max-width:520px">
          <input id="newTokenName" type="text" placeholder="Token label (e.g. claude-desktop, cursor)" style="flex:1;background:var(--code);border:1px solid var(--border);color:var(--text);padding:8px 10px;border-radius:8px">
          <button onclick="createToken()">Create Token</button>
        </div>
        <div id="createdTokenBanner" style="display:none" class="banner-ok"></div>
      </div>
      <div class="card-box">
        <table class="tbl">
          <thead><tr><th>Name</th><th>Prefix</th><th>Created (UTC)</th><th>Status</th><th>Action</th></tr></thead>
          <tbody id="tokenRows"></tbody>
        </table>
      </div>
    </div>
  </section>
</main>

<div id="toast" class="toast"></div>
<div id="ctxMenu" class="ctx-menu"></div>

<script>
let allFiles = [];
let currentNote = null;
let viewMode = 'read';
let isDirty = false;
let logLines = [];
let sortMode = (() => {
  try { return localStorage.getItem('obs_sort_mode') || 'az'; } catch (_) { return 'az'; }
})();
let expandedFolders = (() => {
  try {
    const saved = JSON.parse(localStorage.getItem('obs_expanded_folders') || '[]');
    return new Set(Array.isArray(saved) ? saved : []);
  } catch (_) {
    return new Set();
  }
})();

const CHEV_SVG = '<svg width="10" height="10" viewBox="0 0 16 16" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><path d="M6 4l4 4-4 4"/></svg>';
const FOLDER_SVG = '<svg width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><path d="M3 7a2 2 0 0 1 2-2h4l2 2h8a2 2 0 0 1 2 2v8a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2z"/></svg>';
const FOLDER_OPEN_SVG = '<svg width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><path d="M3 7a2 2 0 0 1 2-2h4l2 2h8a2 2 0 0 1 2 2v1H3z"/><path d="M3 10h18l-2 9H5z"/></svg>';
const FILE_SVG = '<svg width="13" height="13" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><path d="M14 2H6a2 2 0 0 0-2 2v16a2 2 0 0 0 2 2h12a2 2 0 0 0 2-2V8z"/><polyline points="14 2 14 8 20 8"/></svg>';
const IMAGE_SVG = '<svg width="13" height="13" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><rect x="3" y="3" width="18" height="18" rx="2"/><circle cx="8.5" cy="8.5" r="1.5"/><polyline points="21 15 16 10 5 21"/></svg>';

function isImagePath(p) {
  return /\.(png|jpe?g|gif|webp|svg|bmp|ico|avif)$/i.test(p || '');
}

function resolveAssetURL(target) {
  const clean = (target || '').split('#')[0].trim();
  if (/^https?:\/\//i.test(clean)) return clean;
  const lower = clean.toLowerCase();
  const match = allFiles.find(f => f.path.toLowerCase() === lower || f.path.toLowerCase().endsWith('/' + lower));
  const resolved = match ? match.path : clean;
  return '/obsidian/api/raw?path=' + encodeURIComponent(resolved);
}

(function initSortSelect() {
  const sel = document.getElementById('sortMode');
  if (sel) sel.value = sortMode;
})();

function setSortMode(mode) {
  sortMode = mode;
  try { localStorage.setItem('obs_sort_mode', mode); } catch (_) {}
  renderFileList();
}

function saveExpandedFolders() {
  try { localStorage.setItem('obs_expanded_folders', JSON.stringify([...expandedFolders])); } catch (_) {}
}

function expandAncestors(path) {
  const parts = path.split('/');
  let cur = '';
  for (let i = 0; i < parts.length - 1; i++) {
    cur = cur ? cur + '/' + parts[i] : parts[i];
    expandedFolders.add(cur);
  }
  saveExpandedFolders();
}

function expandSubtree(node) {
  if (node.path) expandedFolders.add(node.path);
  for (const k of Object.keys(node.folders)) expandSubtree(node.folders[k]);
}

function collapseSubtree(node) {
  if (node.path) expandedFolders.delete(node.path);
  for (const k of Object.keys(node.folders)) collapseSubtree(node.folders[k]);
}

function expandAllFolders() {
  for (const f of allFiles) expandAncestors(f.path);
  renderFileList();
}

function collapseAllFolders() {
  expandedFolders.clear();
  saveExpandedFolders();
  renderFileList();
}

function hideContextMenu() {
  const m = document.getElementById('ctxMenu');
  if (m) m.style.display = 'none';
}

function showContextMenu(e, items) {
  e.preventDefault();
  e.stopPropagation();
  const m = document.getElementById('ctxMenu');
  m.innerHTML = '';
  for (const it of items) {
    if (it.sep) {
      const s = document.createElement('div');
      s.className = 'ctx-sep';
      m.appendChild(s);
      continue;
    }
    const btn = document.createElement('button');
    btn.type = 'button';
    btn.className = 'ctx-item' + (it.danger ? ' danger' : '');
    btn.textContent = it.label;
    btn.onclick = () => { hideContextMenu(); it.action(); };
    m.appendChild(btn);
  }
  m.style.display = 'block';
  const vw = window.innerWidth, vh = window.innerHeight;
  const mw = m.offsetWidth || 180, mh = m.offsetHeight || 160;
  m.style.left = Math.min(e.clientX, vw - mw - 8) + 'px';
  m.style.top = Math.min(e.clientY, vh - mh - 8) + 'px';
}

document.addEventListener('click', hideContextMenu);
document.addEventListener('keydown', e => { if (e.key === 'Escape') hideContextMenu(); });

function toast(msg) {
  const el = document.getElementById('toast');
  el.textContent = msg;
  el.style.display = 'block';
  clearTimeout(window._toastTimer);
  window._toastTimer = setTimeout(() => { el.style.display = 'none'; }, 2800);
}

document.querySelectorAll('.tab').forEach(btn => {
  btn.onclick = () => {
    document.querySelectorAll('.tab').forEach(b => b.classList.remove('active'));
    document.querySelectorAll('.view').forEach(v => v.classList.remove('active'));
    btn.classList.add('active');
    document.getElementById('tab-' + btn.dataset.tab).classList.add('active');
    if (btn.dataset.tab === 'sync') { loadStatus(); loadLogs(); }
    if (btn.dataset.tab === 'tokens') { loadTokens(); loadStatus(); }
  };
});

async function api(url, opts) {
  const res = await fetch(url, opts);
  if (res.status === 401) { location.reload(); throw new Error('unauthorized'); }
  const data = await res.json().catch(() => ({}));
  if (!res.ok) throw new Error(data.error || ('HTTP ' + res.status));
  return data;
}

async function loadFiles() {
  const data = await api('/obsidian/api/files');
  allFiles = data.files || [];
  renderFileList();
}

function buildFolderTree(files) {
  const root = { name: '', path: '', folders: {}, files: [], totalFiles: 0 };
  for (const f of files) {
    const parts = f.path.split('/');
    let node = root;
    let curPath = '';
    for (let i = 0; i < parts.length - 1; i++) {
      const seg = parts[i];
      curPath = curPath ? curPath + '/' + seg : seg;
      if (!node.folders[seg]) {
        node.folders[seg] = { name: seg, path: curPath, folders: {}, files: [], totalFiles: 0 };
      }
      node.totalFiles++;
      node = node.folders[seg];
    }
    node.totalFiles++;
    node.files.push({ name: parts[parts.length - 1], file: f });
  }
  return root;
}

function renderTreeNode(container, node, forceExpand) {
  const folderNames = Object.keys(node.folders).sort((a, b) =>
    sortMode === 'za' ? b.localeCompare(a) : a.localeCompare(b)
  );
  for (const fname of folderNames) {
    const child = node.folders[fname];
    const isOpen = forceExpand || expandedFolders.has(child.path);
    const wrap = document.createElement('div');
    wrap.className = 'tree-node';

    const hdr = document.createElement('div');
    hdr.className = 'tree-folder';
    const toggleFolder = () => {
      if (expandedFolders.has(child.path)) expandedFolders.delete(child.path);
      else expandedFolders.add(child.path);
      saveExpandedFolders();
      renderFileList();
    };
    hdr.onclick = toggleFolder;

    const folderMenuItems = () => [
      { label: 'New note in "' + child.name + '"', action: () => newNote(child.path) },
      { sep: true },
      { label: 'Expand all inside', action: () => { expandSubtree(child); saveExpandedFolders(); renderFileList(); } },
      { label: 'Collapse all inside', action: () => { collapseSubtree(child); saveExpandedFolders(); renderFileList(); } }
    ];
    hdr.oncontextmenu = (e) => showContextMenu(e, folderMenuItems());

    const chev = document.createElement('span');
    chev.className = 'tree-chev' + (isOpen ? ' open' : '');
    chev.innerHTML = CHEV_SVG;

    const icon = document.createElement('span');
    icon.className = 'tree-icon';
    icon.innerHTML = isOpen ? FOLDER_OPEN_SVG : FOLDER_SVG;

    const label = document.createElement('span');
    label.className = 'tree-fname';
    label.textContent = child.name;

    const cnt = document.createElement('span');
    cnt.className = 'tree-count';
    cnt.textContent = child.totalFiles;

    const acts = document.createElement('span');
    acts.className = 'row-actions';
    const addBtn = document.createElement('button');
    addBtn.type = 'button';
    addBtn.className = 'row-btn';
    addBtn.title = 'New note in ' + child.name;
    addBtn.textContent = '+';
    addBtn.onclick = (e) => { e.stopPropagation(); newNote(child.path); };
    const moreBtn = document.createElement('button');
    moreBtn.type = 'button';
    moreBtn.className = 'row-btn';
    moreBtn.title = 'Folder options';
    moreBtn.textContent = '⋯';
    moreBtn.onclick = (e) => showContextMenu(e, folderMenuItems());
    acts.appendChild(addBtn);
    acts.appendChild(moreBtn);

    hdr.appendChild(chev);
    hdr.appendChild(icon);
    hdr.appendChild(label);
    hdr.appendChild(cnt);
    hdr.appendChild(acts);
    wrap.appendChild(hdr);

    if (isOpen) {
      const children = document.createElement('div');
      children.className = 'tree-children';
      renderTreeNode(children, child, forceExpand);
      wrap.appendChild(children);
    }
    container.appendChild(wrap);
  }

  const files = node.files.slice().sort((a, b) => {
    if (sortMode === 'recent') return (b.file.mtime || 0) - (a.file.mtime || 0);
    return sortMode === 'za' ? b.name.localeCompare(a.name) : a.name.localeCompare(b.name);
  });
  for (const entry of files) {
    const f = entry.file;
    const row = document.createElement('div');
    row.className = 'file-item' + (currentNote && currentNote.path === f.path ? ' active' : '');
    row.onclick = () => openNote(f.path);

    const isImg = isImagePath(f.path);
    const fileMenuItems = () => isImg ? [
      { label: 'View image', action: () => openNote(f.path) },
      { label: 'Open raw', action: () => window.open('/obsidian/api/raw?path=' + encodeURIComponent(f.path), '_blank') },
      { label: 'Copy path', action: () => {
        if (navigator.clipboard) navigator.clipboard.writeText(f.path).then(() => toast('Copied ' + f.path));
        else toast(f.path);
      }},
      { sep: true },
      { label: 'Delete image', danger: true, action: () => deleteNoteByPath(f.path) }
    ] : [
      { label: 'Open in Read', action: () => { setMode('read'); openNote(f.path); } },
      { label: 'Open in Edit', action: () => { setMode('edit'); openNote(f.path); } },
      { label: 'Copy path', action: () => {
        if (navigator.clipboard) navigator.clipboard.writeText(f.path).then(() => toast('Copied ' + f.path));
        else toast(f.path);
      }},
      { sep: true },
      { label: 'Delete note', danger: true, action: () => deleteNoteByPath(f.path) }
    ];
    row.oncontextmenu = (e) => showContextMenu(e, fileMenuItems());

    const icon = document.createElement('span');
    icon.className = 'tree-icon';
    icon.innerHTML = isImg ? IMAGE_SVG : FILE_SVG;

    const span = document.createElement('span');
    span.className = 'file-name';
    span.textContent = entry.name;

    row.appendChild(icon);
    row.appendChild(span);

    if (f.sync_status === 'dirty_local' || f.sync_status === 'conflict') {
      const dot = document.createElement('span');
      dot.className = 'dot ' + (f.sync_status === 'conflict' ? 'conflict' : 'dirty');
      dot.title = f.sync_status;
      row.appendChild(dot);
    }

    const acts = document.createElement('span');
    acts.className = 'row-actions';
    const moreBtn = document.createElement('button');
    moreBtn.type = 'button';
    moreBtn.className = 'row-btn';
    moreBtn.title = 'Note options';
    moreBtn.textContent = '⋯';
    moreBtn.onclick = (e) => showContextMenu(e, fileMenuItems());
    acts.appendChild(moreBtn);
    row.appendChild(acts);

    container.appendChild(row);
  }
}

function renderFileList() {
  const q = document.getElementById('fileFilter').value.trim().toLowerCase();
  const list = document.getElementById('fileList');
  list.innerHTML = '';
  const filtered = allFiles.filter(f => !q || f.path.toLowerCase().includes(q));
  const countEl = document.getElementById('fileCount');
  if (countEl) countEl.textContent = filtered.length + (filtered.length === 1 ? ' note' : ' notes');
  if (!filtered.length) {
    list.innerHTML = '<div style="padding:14px;color:var(--muted);font-size:.85rem">No matching notes.</div>';
    return;
  }
  const tree = buildFolderTree(filtered);
  renderTreeNode(list, tree, q !== '');
}

async function openNote(path) {
  if (isDirty && !confirm('Discard unsaved changes in ' + currentNote.path + '?')) return;
  if (isImagePath(path)) {
    currentNote = { path, is_image: true };
    isDirty = false;
    expandAncestors(path);
    const rawUrl = '/obsidian/api/raw?path=' + encodeURIComponent(path);
    document.getElementById('currentPath').textContent = path;
    document.getElementById('dirtyBadge').style.display = 'none';
    document.getElementById('noteEmpty').style.display = 'none';
    document.getElementById('notePanes').style.display = 'none';
    document.getElementById('imageViewer').style.display = 'flex';
    const img = document.getElementById('imagePreview');
    const dims = document.getElementById('imageDims');
    dims.textContent = 'Loading...';
    img.onload = () => {
      const fmeta = allFiles.find(f => f.path === path);
      const sz = fmeta && fmeta.size ? ' · ' + (fmeta.size >= 1024 ? (fmeta.size / 1024).toFixed(1) + ' KB' : fmeta.size + ' B') : '';
      dims.textContent = img.naturalWidth + ' × ' + img.naturalHeight + sz;
    };
    img.onerror = () => { dims.textContent = 'Failed to load image'; };
    img.src = rawUrl;
    img.alt = path;
    document.getElementById('imageRawLink').href = rawUrl;
    document.getElementById('imageDownloadLink').href = rawUrl;
    document.getElementById('imageDownloadLink').download = path.split('/').pop();
    document.getElementById('saveBtn').disabled = true;
    document.getElementById('delBtn').disabled = false;
    renderFileList();
    return;
  }
  const data = await api('/obsidian/api/note?path=' + encodeURIComponent(path));
  currentNote = data;
  isDirty = false;
  expandAncestors(data.path);
  document.getElementById('currentPath').textContent = data.path;
  document.getElementById('dirtyBadge').style.display = 'none';
  document.getElementById('noteEmpty').style.display = 'none';
  document.getElementById('imageViewer').style.display = 'none';
  document.getElementById('notePanes').style.display = 'flex';
  document.getElementById('noteEditor').value = data.content || '';
  document.getElementById('saveBtn').disabled = false;
  document.getElementById('delBtn').disabled = false;
  renderPreview();
  setMode(viewMode);
  renderFileList();
}

function setMode(mode) {
  viewMode = mode;
  ['read', 'split', 'edit'].forEach(m => {
    document.getElementById('mode' + m[0].toUpperCase() + m.slice(1)).classList.toggle('active', m === mode);
  });
  const pe = document.getElementById('paneEdit');
  const pp = document.getElementById('panePreview');
  if (mode === 'read') { pe.style.display = 'none'; pp.style.display = 'block'; }
  else if (mode === 'edit') { pe.style.display = 'flex'; pp.style.display = 'none'; }
  else { pe.style.display = 'flex'; pp.style.display = 'block'; }
}

function onEditorInput() {
  isDirty = true;
  document.getElementById('dirtyBadge').style.display = 'inline-block';
  renderPreview();
}

async function saveNote() {
  if (!currentNote) return;
  const content = document.getElementById('noteEditor').value;
  try {
    const res = await api('/obsidian/api/note', {
      method: 'POST',
      headers: {'Content-Type': 'application/json'},
      body: JSON.stringify({path: currentNote.path, content, expected_hash: currentNote.content_hash || ''})
    });
    currentNote.content = content;
    currentNote.content_hash = res.content_hash;
    isDirty = false;
    document.getElementById('dirtyBadge').style.display = 'none';
    toast('Saved ' + currentNote.path);
    await loadFiles();
    await loadStatus();
  } catch (e) {
    toast('Save failed: ' + e.message);
  }
}

async function newNote(folderPrefix) {
  const initial = folderPrefix ? folderPrefix.replace(/\/+$/, '') + '/' : '';
  const path = prompt('Enter new note path (e.g. inbox/idea.md):', initial);
  if (!path || path === initial) return;
  const norm = path.endsWith('.md') ? path : path + '.md';
  try {
    await api('/obsidian/api/note', {
      method: 'POST',
      headers: {'Content-Type': 'application/json'},
      body: JSON.stringify({path: norm, content: '# ' + norm.split('/').pop().replace(/\.md$/,'') + '\n\n'})
    });
    await loadFiles();
    setMode('split');
    await openNote(norm);
    toast('Created ' + norm);
  } catch (e) {
    toast('Create failed: ' + e.message);
  }
}

async function deleteNoteByPath(path) {
  if (!path || !confirm('Delete ' + path + '?')) return;
  try {
    await api('/obsidian/api/note?path=' + encodeURIComponent(path), {method: 'DELETE'});
    toast('Deleted ' + path);
    if (currentNote && currentNote.path === path) {
      currentNote = null;
      isDirty = false;
      document.getElementById('currentPath').textContent = 'Select a note';
      document.getElementById('noteEmpty').style.display = 'block';
      document.getElementById('imageViewer').style.display = 'none';
      document.getElementById('notePanes').style.display = 'none';
      document.getElementById('saveBtn').disabled = true;
      document.getElementById('delBtn').disabled = true;
    }
    await loadFiles();
    await loadStatus();
  } catch (e) {
    toast('Delete failed: ' + e.message);
  }
}

async function deleteNote() {
  if (currentNote) await deleteNoteByPath(currentNote.path);
}

document.addEventListener('keydown', e => {
  if ((e.ctrlKey || e.metaKey) && e.key.toLowerCase() === 's') {
    if (currentNote) { e.preventDefault(); saveNote(); }
  }
});

// Lightweight Markdown + [[wikilink]] renderer
function esc(s) {
  return s.replace(/&/g,'&amp;').replace(/</g,'&lt;').replace(/>/g,'&gt;').replace(/"/g,'&quot;');
}
function renderPreview() {
  const raw = document.getElementById('noteEditor').value;
  const pp = document.getElementById('panePreview');
  const lines = raw.replace(/\r\n/g, '\n').split('\n');
  let html = '', inCode = false, inList = false;
  const flushList = () => { if (inList) { html += '</ul>'; inList = false; } };
  const inline = (t) => {
    let s = esc(t);
    s = s.replace(/\x60([^\x60]+)\x60/g, '<code>$1</code>');
    s = s.replace(/\*\*([^*]+)\*\*/g, '<strong>$1</strong>');
    s = s.replace(/\*([^*]+)\*/g, '<em>$1</em>');
    s = s.replace(/\~\~([^~]+)\~\~/g, '<del>$1</del>');
    s = s.replace(/!\[\[([^\]|]+)(?:\|([^\]]+))?\]\]/g, (_, target, opt) => {
      const w = opt && /^\d+$/.test(opt.trim()) ? ' style="max-width:' + opt.trim() + 'px"' : '';
      return '<img src="' + esc(resolveAssetURL(target)) + '" alt="' + esc(opt || target) + '"' + w + '>';
    });
    s = s.replace(/!\[([^\]]*)\]\(([^)]+)\)/g, (_, alt, src) =>
      '<img src="' + esc(resolveAssetURL(src)) + '" alt="' + alt + '">');
    s = s.replace(/\[\[([^\]|]+)(?:\|([^\]]+))?\]\]/g, (_, target, alias) =>
      '<span class="wikilink" data-target="' + target + '">' + (alias || target) + '</span>');
    s = s.replace(/\[([^\]]+)\]\((https?:\/\/[^)]+)\)/g, '<a href="$2" target="_blank" rel="noopener noreferrer">$1</a>');
    return s;
  };
  for (const line of lines) {
    if (line.startsWith('\x60\x60\x60')) {
      flushList();
      if (!inCode) { html += '<pre><code>'; inCode = true; }
      else { html += '</code></pre>'; inCode = false; }
      continue;
    }
    if (inCode) { html += esc(line) + '\n'; continue; }
    const h = line.match(/^(#{1,6})\s+(.*)$/);
    if (h) { flushList(); html += '<h' + h[1].length + '>' + inline(h[2]) + '</h' + h[1].length + '>'; continue; }
    if (/^---+$/.test(line.trim())) { flushList(); html += '<hr>'; continue; }
    if (line.startsWith('> ')) { flushList(); html += '<blockquote>' + inline(line.slice(2)) + '</blockquote>'; continue; }
    const li = line.match(/^[-*]\s+(.*)$/);
    if (li) {
      if (!inList) { html += '<ul>'; inList = true; }
      let item = li[1].replace(/^\[x\]\s+/i, '&#9745; ').replace(/^\[ \]\s+/, '&#9744; ');
      html += '<li>' + inline(item) + '</li>';
      continue;
    }
    flushList();
    if (!line.trim()) html += '<br>';
    else html += '<p style="margin:.45em 0">' + inline(line) + '</p>';
  }
  flushList();
  if (inCode) html += '</code></pre>';
  pp.innerHTML = html;
}
function openWikilink(target) {
  const clean = target.split('#')[0].trim().toLowerCase();
  const match = allFiles.find(f => f.path.toLowerCase() === clean || f.path.toLowerCase() === clean + '.md' || f.path.toLowerCase().endsWith('/' + clean + '.md'));
  if (match) openNote(match.path);
  else toast('Note not found: ' + target);
}
document.getElementById('panePreview').addEventListener('click', e => {
  const wl = e.target.closest('.wikilink');
  if (wl && wl.dataset.target) openWikilink(wl.dataset.target);
});

async function loadStatus() {
  const data = await api('/obsidian/api/status');
  const st = data.status || {};
  const pill = document.getElementById('statusPill');
  if (!data.configured) { pill.className = 'pill warn'; pill.textContent = 'Unconfigured'; }
  else if (st.failed_journal) { pill.className = 'pill err'; pill.textContent = 'Journal Error'; }
  else if (st.dirty_files > 0) { pill.className = 'pill warn'; pill.textContent = st.dirty_files + ' Dirty'; }
  else { pill.className = 'pill ok'; pill.textContent = 'Synced (' + (st.active_files || 0) + ' notes)'; }

  document.getElementById('mcpUrl').textContent = data.mcp_url || '-';
  document.getElementById('oauthUrl').textContent = data.oauth_discovery_url || '-';

  const cards = [
    ['Configured', data.configured ? 'Yes' : 'No'],
    ['Active Files', st.active_files ?? 0],
    ['Dirty Files', st.dirty_files ?? 0],
    ['Conflicts', st.conflict_files ?? 0],
    ['Sync Sequence', st.sync_sequence || '-'],
    ['Last Pull', st.last_pull_at || 'Never'],
    ['Last Push', st.last_push_at || 'Never'],
    ['Failed Journal', st.failed_journal || 'None']
  ];
  document.getElementById('statusGrid').innerHTML = cards.map(([k, v]) =>
    '<div class="stat-card"><div class="stat-label">' + esc(String(k)) + '</div><div class="stat-val">' + esc(String(v)) + '</div></div>'
  ).join('');
}

async function triggerSync() {
  const btn = document.getElementById('syncNowBtn');
  btn.disabled = true; btn.textContent = 'Syncing...';
  try {
    const res = await api('/obsidian/api/sync', {method: 'POST'});
    toast('Sync complete: pulled ' + res.pulled + ', pushed ' + res.pushed);
    await Promise.all([loadStatus(), loadFiles(), loadLogs()]);
  } catch (e) {
    toast('Sync error: ' + e.message);
    await loadLogs();
  } finally {
    btn.disabled = false; btn.textContent = 'Sync Now';
  }
}

async function loadLogs() {
  const data = await api('/obsidian/api/logs?limit=250');
  logLines = data.lines || [];
  renderLogs();
}

function renderLogs() {
  const q = document.getElementById('logFilter').value.trim().toLowerCase();
  const box = document.getElementById('logBox');
  const lines = logLines.filter(l => !q || l.toLowerCase().includes(q));
  if (!lines.length) { box.textContent = 'No log entries yet.'; return; }
  box.innerHTML = lines.map(l => {
    let cls = 'log-line';
    if (l.includes('level=ERROR')) cls += ' err';
    else if (l.includes('level=WARN')) cls += ' warn';
    return '<div class="' + cls + '">' + esc(l) + '</div>';
  }).join('');
  box.scrollTop = box.scrollHeight;
}

async function loadTokens() {
  const data = await api('/obsidian/api/tokens');
  const rows = (data.tokens || []).map(t => {
    const ts = new Date(t.CreatedAt).toISOString().replace('T',' ').slice(0,19);
    const badge = t.Revoked ? '<span class="pill">Revoked</span>' : '<span class="pill ok">Active</span>';
    const btn = t.Revoked ? '' : '<button class="danger" onclick="revokeToken(\'' + esc(t.ID) + '\')">Revoke</button>';
    return '<tr><td>' + esc(t.Name) + '</td><td><code>' + esc(t.Prefix) + '...</code></td><td>' + ts + '</td><td>' + badge + '</td><td>' + btn + '</td></tr>';
  }).join('');
  document.getElementById('tokenRows').innerHTML = rows || '<tr><td colspan="5" style="color:var(--muted)">No personal tokens created yet.</td></tr>';
}

async function createToken() {
  const input = document.getElementById('newTokenName');
  const name = input.value.trim() || 'mcp-client';
  const res = await api('/obsidian/api/tokens', {
    method: 'POST',
    headers: {'Content-Type': 'application/json'},
    body: JSON.stringify({name})
  });
  input.value = '';
  const b = document.getElementById('createdTokenBanner');
  b.style.display = 'block';
  b.innerHTML = '<strong>Token created (shown once):</strong><pre style="margin:8px 0">' + esc(res.token) + '</pre><small>Use header: <code>Authorization: Bearer ' + esc(res.token) + '</code></small>';
  await loadTokens();
}

async function revokeToken(id) {
  await api('/obsidian/api/tokens?id=' + encodeURIComponent(id), {method: 'DELETE'});
  toast('Token revoked');
  await loadTokens();
}

setInterval(() => {
  if (document.getElementById('autoRefresh').checked && document.getElementById('tab-sync').classList.contains('active')) {
    loadLogs(); loadStatus();
  }
}, 3000);

loadStatus();
loadFiles();
</script>
</body>
</html>`
