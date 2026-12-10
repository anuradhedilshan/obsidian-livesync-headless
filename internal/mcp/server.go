package mcp

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httputil"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/anuradhe/obsidian-headless-syncer/internal/config"
	"github.com/anuradhe/obsidian-headless-syncer/internal/memindex"
	"github.com/anuradhe/obsidian-headless-syncer/internal/store"
	"github.com/anuradhe/obsidian-headless-syncer/internal/sync"
	"github.com/anuradhe/obsidian-headless-syncer/internal/vault"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

const serverInstructions = `You are connected to obsidian-headless-syncer, the authoritative source of truth for an Obsidian vault synced via S3/Cloudflare R2.

Follow this workflow:
1. CHECK SETUP FIRST: If this is a new session or any tool reports the vault is unconfigured, call get_setup_status. If configured=false, ask the user for EITHER their Obsidian LiveSync Setup URI + URI passphrase OR their S3/R2 credentials (endpoint, bucket, access key, secret key, region) + E2EE passphrase, then call update_config.
2. LOCATE & GREP BEFORE READING: Use get_vault_tree to see the folder/file hierarchy, locate_files to filter by metadata (tag, frontmatter, heading, keyword, fts_query), or grep_notes for regex/text line search across note contents.
3. READ WITH LINE RANGES & HASHES: Use read_note to read a note (or a specific line_start..line_end range for large notes) and obtain its content_hash.
4. SAFE WRITES & AUTO-METADATA: Always pass expected_hash to update_note when editing an existing note. Whenever you create or update a note with update_note, ALSO provide summary, keywords, and entities (or call set_ai_metadata immediately after) so AI metadata stays in sync.
5. CHECK EMPTY OR STALE METADATA: Call check_metadata_status on initial connection and after syncs. If missing_count > 0 or stale_count > 0, tell the user how many notes have empty or outdated metadata and ask for confirmation to index/reindex them. Once confirmed, call list_unindexed_notes, read each note with read_note, and save metadata with set_ai_metadata.
6. SYNC & CONFLICTS: Use sync_now to pull/push immediately, and list_conflicts / resolve_conflict if any concurrent edit conflicts appear.`

// Server wraps the MCPServer, Sync Engine, RAM Index, and SQLite DB.
type Server struct {
	mcp    *server.MCPServer
	engine *sync.Engine
	db     *store.DB
	idx    *memindex.Index
	oauth  *oauthManager
}

// NewServer constructs the MCP server with all tools, resources, and prompts registered.
func NewServer(engine *sync.Engine, db *store.DB, idx *memindex.Index) *Server {
	s := &Server{
		engine: engine,
		db:     db,
		idx:    idx,
		oauth:  newOAuthManager(db, engine.Config),
	}

	m := server.NewMCPServer(
		"obsidian-headless-syncer",
		"1.0.0",
		server.WithInstructions(serverInstructions),
		server.WithToolCapabilities(true),
		server.WithResourceCapabilities(false, true),
		server.WithPromptCapabilities(false),
	)

	s.registerTools(m)
	s.registerResources(m)
	s.registerPrompts(m)
	s.mcp = m
	return s
}

// ServeStdio runs the MCP server over stdin/stdout.
func (s *Server) ServeStdio() error {
	return server.ServeStdio(s.mcp)
}

// HTTPHandler returns an http.Handler serving /mcp (Streamable HTTP), /sse, and /healthz.
// If mcp.auth_token is configured, /mcp, /sse, and /message require Bearer or X-API-Key auth.
func (s *Server) HTTPHandler() http.Handler {
	mux := http.NewServeMux()
	streamable := server.NewStreamableHTTPServer(s.mcp)
	sse := server.NewSSEServer(s.mcp)

	mux.Handle("/mcp", s.authMiddleware(streamable))
	mux.Handle("/sse", s.authMiddleware(sse.SSEHandler()))
	mux.Handle("/message", s.authMiddleware(sse.MessageHandler()))
	if s.engine.Config().MCP.OAuthEnabled {
		s.oauth.registerRoutes(mux)
	}
	s.registerDashboardRoutes(mux)
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		st := s.engine.Status()
		w.Header().Set("Content-Type", "application/json")
		if st.FailedJournal != "" {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"configured": s.engine.IsConfigured(),
			"status":     st,
		})
	})
	if upstream := s.engine.Config().MCP.ProxyUpstream; upstream != "" {
		if target, err := url.Parse(upstream); err == nil {
			mux.Handle("/", httputil.NewSingleHostReverseProxy(target))
		}
	}
	return mux
}

func (s *Server) authMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cfg := s.engine.Config()
		if cfg.MCP.AuthToken == "" && cfg.MCP.OAuthPassword == "" {
			next.ServeHTTP(w, r)
			return
		}
		provided := ""
		if auth := r.Header.Get("Authorization"); strings.HasPrefix(auth, "Bearer ") {
			provided = strings.TrimPrefix(auth, "Bearer ")
		} else if apiKey := r.Header.Get("X-API-Key"); apiKey != "" {
			provided = apiKey
		}
		if !s.oauth.validateBearer(provided) {
			if cfg.MCP.OAuthEnabled {
				w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer resource_metadata="%s/.well-known/oauth-protected-resource"`, s.oauth.baseURL(r)))
			} else {
				w.Header().Set("WWW-Authenticate", `Bearer realm="obsidian-headless-syncer"`)
			}
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) registerPrompts(m *server.MCPServer) {
	m.AddPrompt(
		mcp.NewPrompt("enrich_vault_metadata",
			mcp.WithPromptDescription("Read unindexed or changed Obsidian notes and store structured AI metadata in RAM + SQLite."),
		),
		func(ctx context.Context, req mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
			unindexed := s.idx.ListUnindexedForAI(50)
			b, _ := json.Marshal(unindexed)
			return mcp.NewGetPromptResult(
				"Enrich vault metadata for AI source-of-truth indexing",
				[]mcp.PromptMessage{
					mcp.NewPromptMessage(mcp.RoleUser, mcp.NewTextContent(fmt.Sprintf(
						"There are %d notes needing AI metadata enrichment. For each note, call read_note and then set_ai_metadata.\nNotes: %s",
						len(unindexed), string(b),
					))),
				},
			), nil
		},
	)
}

func (s *Server) registerResources(m *server.MCPServer) {
	m.AddResource(
		mcp.NewResource("vault://tree", "Vault Hierarchy Tree", mcp.WithResourceDescription("Hierarchical folder and file tree with metadata from RAM index"), mcp.WithMIMEType("application/json")),
		func(ctx context.Context, req mcp.ReadResourceRequest) ([]mcp.ResourceContents, error) {
			b, _ := json.Marshal(s.idx.BuildTree("", 0, false, false, s.engine.VaultFS().Exists))
			return []mcp.ResourceContents{
				mcp.TextResourceContents{URI: "vault://tree", MIMEType: "application/json", Text: string(b)},
			}, nil
		},
	)
	m.AddResource(
		mcp.NewResource("vault://sync/status", "Sync Status", mcp.WithResourceDescription("Current R2 sync status and counts"), mcp.WithMIMEType("application/json")),
		func(ctx context.Context, req mcp.ReadResourceRequest) ([]mcp.ResourceContents, error) {
			b, _ := json.Marshal(s.engine.Status())
			return []mcp.ResourceContents{
				mcp.TextResourceContents{URI: "vault://sync/status", MIMEType: "application/json", Text: string(b)},
			}, nil
		},
	)
	m.AddResource(
		mcp.NewResource("vault://conflicts", "Active Conflicts", mcp.WithResourceDescription("Unresolved sync conflicts"), mcp.WithMIMEType("application/json")),
		func(ctx context.Context, req mcp.ReadResourceRequest) ([]mcp.ResourceContents, error) {
			conflicts, err := s.queryConflicts()
			if err != nil {
				return nil, err
			}
			b, _ := json.Marshal(conflicts)
			return []mcp.ResourceContents{
				mcp.TextResourceContents{URI: "vault://conflicts", MIMEType: "application/json", Text: string(b)},
			}, nil
		},
	)
}

func (s *Server) registerTools(m *server.MCPServer) {
	// 0. get_vault_tree
	m.AddTool(
		mcp.NewTool("get_vault_tree",
			mcp.WithDescription("Return the hierarchical folder and file structure of the vault (only folders and files by default; set include_metadata=true for inline metadata)."),
			mcp.WithString("path_prefix", mcp.Description("Optional subfolder prefix, e.g. projects/")),
			mcp.WithNumber("max_depth", mcp.Description("Optional max folder depth (0 = unlimited)")),
			mcp.WithBoolean("include_deleted", mcp.Description("Include logically deleted notes (default false)")),
			mcp.WithBoolean("include_metadata", mcp.Description("Include titles, tags, headings, and AI summaries on files (default false)")),
		),
		func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			_ = s.engine.IndexLocalFiles()
			tree := s.idx.BuildTree(
				req.GetString("path_prefix", ""),
				req.GetInt("max_depth", 0),
				req.GetBool("include_deleted", false),
				req.GetBool("include_metadata", false),
				s.engine.VaultFS().Exists,
			)
			return jsonResult(tree)
		},
	)

	// 0b. grep_notes
	m.AddTool(
		mcp.NewTool("grep_notes",
			mcp.WithDescription("Search note contents using regex or text matching, returning matching file paths, 1-based line numbers, line text, and content_hash."),
			mcp.WithString("query", mcp.Required(), mcp.Description("Regex or text pattern to search for")),
			mcp.WithString("path_prefix", mcp.Description("Optional subfolder prefix")),
			mcp.WithBoolean("case_sensitive", mcp.Description("Case-sensitive match (default false)")),
			mcp.WithBoolean("is_regex", mcp.Description("Treat query as regex (default true)")),
			mcp.WithNumber("max_matches_per_file", mcp.Description("Max matching lines per file (default 5)")),
			mcp.WithNumber("limit", mcp.Description("Max files to return (default 50)")),
		),
		func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			_ = s.engine.IndexLocalFiles()
			query := req.GetString("query", "")
			prefix := req.GetString("path_prefix", "")
			caseSensitive := req.GetBool("case_sensitive", false)
			isRegex := req.GetBool("is_regex", true)
			maxPerFile := req.GetInt("max_matches_per_file", 5)
			if maxPerFile <= 0 {
				maxPerFile = 5
			}
			limit := req.GetInt("limit", 50)
			if limit <= 0 {
				limit = 50
			}

			var re *regexp.Regexp
			if isRegex {
				pattern := query
				if !caseSensitive {
					pattern = "(?i)" + pattern
				}
				var err error
				re, err = regexp.Compile(pattern)
				if err != nil {
					return mcp.NewToolResultError(fmt.Sprintf("invalid regex: %v", err)), nil
				}
			}
			needle := query
			if !caseSensitive {
				needle = strings.ToLower(needle)
			}

			type lineMatch struct {
				Line int    `json:"line"`
				Text string `json:"text"`
			}
			type fileMatch struct {
				Path        string      `json:"path"`
				ContentHash string      `json:"content_hash"`
				Matches     []lineMatch `json:"matches"`
			}

			results := make([]fileMatch, 0)
			for _, n := range s.idx.Locate(memindex.LocateQuery{PathPrefix: prefix, Limit: 100000}) {
				if n.FileType != "plain" && !strings.HasSuffix(strings.ToLower(n.Path), ".md") {
					continue
				}
				raw, _, err := s.engine.VaultFS().ReadFile(n.Path)
				if err != nil {
					continue
				}
				lines := strings.Split(string(raw), "\n")
				var matches []lineMatch
				for i, ln := range lines {
					matched := false
					if re != nil {
						matched = re.MatchString(ln)
					} else if caseSensitive {
						matched = strings.Contains(ln, needle)
					} else {
						matched = strings.Contains(strings.ToLower(ln), needle)
					}
					if matched {
						matches = append(matches, lineMatch{Line: i + 1, Text: ln})
						if len(matches) >= maxPerFile {
							break
						}
					}
				}
				if len(matches) > 0 {
					results = append(results, fileMatch{
						Path:        n.Path,
						ContentHash: n.ContentHash,
						Matches:     matches,
					})
					if len(results) >= limit {
						break
					}
				}
			}
			return jsonResult(results)
		},
	)

	// 1. locate_files
	m.AddTool(
		mcp.NewTool("locate_files",
			mcp.WithDescription("Locate vault notes using RAM metadata index (tag, frontmatter, heading, keyword, ext, modified_after, fuzzy, pagination) or SQLite FTS5 full-text search with snippets."),
			mcp.WithString("path_prefix", mcp.Description("Filter by path prefix")),
			mcp.WithString("tag", mcp.Description("Filter by #tag")),
			mcp.WithString("frontmatter_key", mcp.Description("Frontmatter property key")),
			mcp.WithString("frontmatter_value", mcp.Description("Frontmatter property value")),
			mcp.WithString("heading", mcp.Description("Substring in any heading")),
			mcp.WithString("keyword", mcp.Description("Keyword in path, title, AI summary, or AI keywords")),
			mcp.WithString("ext", mcp.Description("Filter by file extension e.g. .md, .canvas, .png")),
			mcp.WithNumber("modified_after", mcp.Description("Unix ms timestamp to filter recently modified notes")),
			mcp.WithBoolean("fuzzy", mcp.Description("Use fuzzy subsequence matching on path/title")),
			mcp.WithString("sort_by", mcp.Description("path (default) | mtime_desc")),
			mcp.WithString("fts_query", mcp.Description("Full-text search query (SQLite FTS5, supports quoted exact phrases)")),
			mcp.WithBoolean("include_deleted", mcp.Description("Include logically deleted notes (default false)")),
			mcp.WithBoolean("compact", mcp.Description("Return compact AI-friendly fields without internal chunk IDs (default true)")),
			mcp.WithNumber("offset", mcp.Description("Pagination offset (default 0)")),
			mcp.WithNumber("limit", mcp.Description("Max results (default 200)")),
		),
		func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			_ = s.engine.IndexLocalFiles()
			compact := req.GetBool("compact", true)
			offset := req.GetInt("offset", 0)
			limit := req.GetInt("limit", 200)
			fts := req.GetString("fts_query", "")
			if fts != "" {
				rows, err := s.db.SQL().QueryContext(
					ctx,
					`SELECT path, snippet(files_fts, 2, '<<', '>>', '...', 16)
					 FROM files_fts WHERE files_fts MATCH ?
					 ORDER BY bm25(files_fts) LIMIT ? OFFSET ?`,
					fts, limit, offset,
				)
				if err != nil {
					return mcp.NewToolResultError(err.Error()), nil
				}
				defer rows.Close()
				type ftsHit struct {
					Path        string `json:"path"`
					Title       string `json:"title,omitempty"`
					Snippet     string `json:"snippet"`
					ContentHash string `json:"content_hash,omitempty"`
				}
				hits := make([]ftsHit, 0)
				for rows.Next() {
					var p, snip string
					if rows.Scan(&p, &snip) == nil {
						hit := ftsHit{Path: p, Snippet: snip}
						if n, ok := s.idx.Get(p); ok {
							hit.Title = n.Title
							hit.ContentHash = n.ContentHash
						}
						hits = append(hits, hit)
					}
				}
				return jsonResult(hits)
			}
			q := memindex.LocateQuery{
				PathPrefix:     req.GetString("path_prefix", ""),
				Tag:            req.GetString("tag", ""),
				FrontmatterK:   req.GetString("frontmatter_key", ""),
				FrontmatterV:   req.GetString("frontmatter_value", ""),
				HeadingSubstr:  req.GetString("heading", ""),
				Keyword:        req.GetString("keyword", ""),
				Ext:            req.GetString("ext", ""),
				ModifiedAfter:  int64(req.GetInt("modified_after", 0)),
				Fuzzy:          req.GetBool("fuzzy", false),
				SortBy:         req.GetString("sort_by", "path"),
				IncludeDeleted: req.GetBool("include_deleted", false),
				Offset:         offset,
				Limit:          limit,
			}
			res, total := s.idx.LocatePaged(q)
			if !q.IncludeDeleted {
				filtered := make([]*memindex.NoteMeta, 0, len(res))
				for _, n := range res {
					if s.engine.VaultFS().Exists(n.Path) {
						filtered = append(filtered, n)
					}
				}
				res = filtered
			}
			if offset > 0 || total > len(res) {
				var items any = res
				if compact {
					items = toCompactNotes(res)
				}
				return jsonResult(map[string]any{
					"total":  total,
					"offset": offset,
					"limit":  limit,
					"items":  items,
				})
			}
			if compact {
				return jsonResult(toCompactNotes(res))
			}
			return jsonResult(res)
		},
	)

	// 2. read_note
	m.AddTool(
		mcp.NewTool("read_note",
			mcp.WithDescription("Read unencrypted note content (full or line range) and metadata including content_hash."),
			mcp.WithString("path", mcp.Required(), mcp.Description("Relative vault path, e.g. folder/note.md")),
			mcp.WithNumber("line_start", mcp.Description("Optional 1-based start line")),
			mcp.WithNumber("line_end", mcp.Description("Optional 1-based end line")),
			mcp.WithBoolean("pull_first", mcp.Description("If true, pull latest R2 journals before reading")),
		),
		func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			relPath := req.GetString("path", "")
			if req.GetBool("pull_first", false) || s.engine.Config().Sync.PullBeforeMCPRead {
				_, _ = s.engine.Pull(ctx)
			}
			data, _, err := s.engine.VaultFS().ReadFile(relPath)
			if err != nil {
				return mcp.NewToolResultError(fmt.Sprintf("read %s: %v", relPath, err)), nil
			}
			meta, _ := s.idx.Get(relPath)
			if !vault.IsTextContent(relPath, data) {
				return jsonResult(map[string]any{
					"path":           relPath,
					"is_binary":      true,
					"size":           len(data),
					"content_hash":   memindex.ContentHash(data),
					"content_base64": base64.StdEncoding.EncodeToString(data),
					"media":          inspectAttachmentMedia(s.engine.VaultFS(), relPath),
					"metadata":       meta,
				})
			}
			content := string(data)
			lines := strings.Split(content, "\n")
			totalLines := len(lines)
			ls := req.GetInt("line_start", 0)
			le := req.GetInt("line_end", 0)
			if ls > 0 || le > 0 {
				if ls < 1 {
					ls = 1
				}
				if le <= 0 || le > totalLines {
					le = totalLines
				}
				if ls <= le && ls <= totalLines {
					content = strings.Join(lines[ls-1:le], "\n")
				}
			}
			return jsonResult(map[string]any{
				"path":         relPath,
				"content":      content,
				"total_lines":  totalLines,
				"content_hash": memindex.ContentHash(data),
				"metadata":     meta,
			})
		},
	)

	// 3. update_note
	m.AddTool(
		mcp.NewTool("update_note",
			mcp.WithDescription("Create, overwrite, append, or prepend a note or binary attachment (with is_base64=true). Pass expected_hash for optimistic locking, and optionally summary/keywords/entities to update AI metadata."),
			mcp.WithString("path", mcp.Required(), mcp.Description("Relative vault path")),
			mcp.WithString("content", mcp.Required(), mcp.Description("File content (UTF-8 text, or Base64 if is_base64=true)")),
			mcp.WithString("mode", mcp.Description("overwrite (default) | append | prepend")),
			mcp.WithBoolean("is_base64", mcp.Description("If true, decode content from Base64 (for binary attachments)")),
			mcp.WithString("expected_hash", mcp.Description("Expected sha256:... content_hash to prevent overwriting concurrent edits")),
			mcp.WithString("summary", mcp.Description("Optional AI summary to store in ai_metadata")),
			mcp.WithArray("keywords", mcp.Description("Optional AI keywords/topics"), mcp.WithStringItems()),
			mcp.WithArray("entities", mcp.Description("Optional AI entities (people, projects, concepts)"), mcp.WithStringItems()),
			mcp.WithString("custom_json", mcp.Description("Optional JSON object string for extra AI metadata")),
		),
		func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			relPath := s.engine.VaultFS().NormalizeRelPath(req.GetString("path", ""))
			if s.engine.VaultFS().ShouldIgnore(relPath) {
				return mcp.NewToolResultError(fmt.Sprintf("invalid or ignored path %q", relPath)), nil
			}
			content := req.GetString("content", "")
			mode := req.GetString("mode", "overwrite")
			isB64 := req.GetBool("is_base64", false)
			expected := req.GetString("expected_hash", "")

			if expected != "" {
				if cur, ok := s.idx.Get(relPath); ok && !cur.Deleted && cur.ContentHash != expected {
					return mcp.NewToolResultError(fmt.Sprintf("optimistic lock conflict: expected %s, current is %s", expected, cur.ContentHash)), nil
				}
			}

			var raw []byte
			if isB64 {
				dec, err := base64.StdEncoding.DecodeString(content)
				if err != nil {
					return mcp.NewToolResultError(fmt.Sprintf("invalid base64: %v", err)), nil
				}
				raw = dec
			} else {
				if mode == "append" || mode == "prepend" {
					if curBytes, _, err := s.engine.VaultFS().ReadFile(relPath); err == nil {
						if mode == "append" {
							sep := ""
							if len(curBytes) > 0 && curBytes[len(curBytes)-1] != '\n' && !strings.HasPrefix(content, "\n") {
								sep = "\n"
							}
							content = string(curBytes) + sep + content
						} else {
							sep := ""
							if len(content) > 0 && !strings.HasSuffix(content, "\n") && len(curBytes) > 0 {
								sep = "\n"
							}
							content = content + sep + string(curBytes)
						}
					}
				}
				raw = []byte(content)
			}
			now := time.Now().UnixMilli()
			if err := s.engine.VaultFS().WriteAtomic(relPath, raw, now); err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}

			docID, err := sync.PathToDocID(relPath, s.engine.Config().Crypto)
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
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
				return mcp.NewToolResultError(err.Error()), nil
			}
			summary := req.GetString("summary", "")
			kw := req.GetStringSlice("keywords", nil)
			ent := req.GetStringSlice("entities", nil)
			cj := req.GetString("custom_json", "")
			aiSaved := false
			if summary != "" || len(kw) > 0 || len(ent) > 0 || cj != "" {
				if err := s.idx.SetAIMetadata(s.db, relPath, summary, kw, ent, cj); err != nil {
					return mcp.NewToolResultError(err.Error()), nil
				}
				aiSaved = true
			}
			if s.engine.Config().Sync.PushOnMCPWrite {
				s.engine.NotifyWrite()
			}
			return jsonResult(map[string]any{
				"ok":                true,
				"path":              relPath,
				"content_hash":      meta.ContentHash,
				"ai_metadata_saved": aiSaved,
			})
		},
	)

	// 4. delete_note
	m.AddTool(
		mcp.NewTool("delete_note",
			mcp.WithDescription("Delete a note from the local vault and queue logical deletion for R2 sync."),
			mcp.WithString("path", mcp.Required(), mcp.Description("Relative vault path")),
		),
		func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			relPath := s.engine.VaultFS().NormalizeRelPath(req.GetString("path", ""))
			if err := s.engine.VaultFS().DeleteFile(relPath); err != nil {
				return mcp.NewToolResultError(err.Error()), nil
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
			return jsonResult(map[string]any{"ok": true, "deleted": relPath})
		},
	)

	// 5. check_metadata_status, list_unindexed_notes, set_ai_metadata, batch_set_ai_metadata
	m.AddTool(
		mcp.NewTool("check_metadata_status",
			mcp.WithDescription("Check how many notes have missing (empty) or stale (updated) AI metadata, returning missing_paths and stale_paths directly."),
		),
		func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			_ = s.engine.IndexLocalFiles()
			st := s.idx.MetadataStats()
			unindexed := s.idx.ListUnindexedForAI(100)
			missingPaths := make([]string, 0)
			stalePaths := make([]string, 0)
			for _, u := range unindexed {
				if u.Reason == "missing" {
					missingPaths = append(missingPaths, u.Path)
				} else {
					stalePaths = append(stalePaths, u.Path)
				}
			}
			resp := map[string]any{
				"total_notes":   st.TotalNotes,
				"indexed_notes": st.IndexedNotes,
				"missing_count": st.MissingCount,
				"stale_count":   st.StaleCount,
				"missing_paths": missingPaths,
				"stale_paths":   stalePaths,
				"needs_reindex": st.MissingCount > 0 || st.StaleCount > 0,
			}
			if st.MissingCount > 0 || st.StaleCount > 0 {
				resp["action_required"] = fmt.Sprintf(
					"%d notes have empty AI metadata and %d notes were updated since last indexing. Ask the user if they want you to read and index/reindex them now, then call read_note and batch_set_ai_metadata.",
					st.MissingCount, st.StaleCount,
				)
			}
			return jsonResult(resp)
		},
	)
	m.AddTool(
		mcp.NewTool("list_unindexed_notes",
			mcp.WithDescription("List Markdown notes whose AI metadata is missing (empty) or stale (content_hash changed)."),
			mcp.WithNumber("limit", mcp.Description("Max notes to return (default 50)")),
		),
		func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			_ = s.engine.IndexLocalFiles()
			return jsonResult(s.idx.ListUnindexedForAI(req.GetInt("limit", 50)))
		},
	)

	// 6. set_ai_metadata
	m.AddTool(
		mcp.NewTool("set_ai_metadata",
			mcp.WithDescription("Save AI-extracted summary, keywords, entities, and custom JSON metadata for a note into SQLite + RAM."),
			mcp.WithString("path", mcp.Required(), mcp.Description("Relative vault path")),
			mcp.WithString("summary", mcp.Required(), mcp.Description("Concise summary of the note")),
			mcp.WithArray("keywords", mcp.Description("Keywords/topics"), mcp.WithStringItems()),
			mcp.WithArray("entities", mcp.Description("People, projects, or concepts"), mcp.WithStringItems()),
			mcp.WithString("custom_json", mcp.Description("Optional JSON object string for extra metadata")),
		),
		func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			p := req.GetString("path", "")
			summary := req.GetString("summary", "")
			kw := req.GetStringSlice("keywords", nil)
			ent := req.GetStringSlice("entities", nil)
			cj := req.GetString("custom_json", "{}")
			if err := s.idx.SetAIMetadata(s.db, p, summary, kw, ent, cj); err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			return jsonResult(map[string]any{"ok": true, "path": p})
		},
	)

	// 6b. batch_set_ai_metadata
	m.AddTool(
		mcp.NewTool("batch_set_ai_metadata",
			mcp.WithDescription("Save AI-extracted metadata for multiple notes in a single call."),
			mcp.WithArray("items", mcp.Required(), mcp.Description("Array of {path, summary, keywords, entities, custom_json} objects")),
		),
		func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			rawItems, ok := req.GetArguments()["items"]
			if !ok {
				return mcp.NewToolResultError("items array is required"), nil
			}
			b, err := json.Marshal(rawItems)
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			var items []struct {
				Path       string   `json:"path"`
				Summary    string   `json:"summary"`
				Keywords   []string `json:"keywords"`
				Entities   []string `json:"entities"`
				CustomJSON string   `json:"custom_json"`
			}
			if err := json.Unmarshal(b, &items); err != nil {
				return mcp.NewToolResultError(fmt.Sprintf("invalid items: %v", err)), nil
			}
			saved := 0
			var errs []string
			for _, it := range items {
				if err := s.idx.SetAIMetadata(s.db, it.Path, it.Summary, it.Keywords, it.Entities, it.CustomJSON); err != nil {
					errs = append(errs, fmt.Sprintf("%s: %v", it.Path, err))
				} else {
					saved++
				}
			}
			return jsonResult(map[string]any{
				"saved":  saved,
				"errors": errs,
			})
		},
	)
	m.AddTool(
		mcp.NewTool("move_or_rename",
			mcp.WithDescription("Move or rename a note or attachment within the vault, updating SQLite, RAM index, and R2 sync."),
			mcp.WithString("old_path", mcp.Required(), mcp.Description("Current relative path")),
			mcp.WithString("new_path", mcp.Required(), mcp.Description("New relative path")),
		),
		func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			oldP := req.GetString("old_path", "")
			newP := req.GetString("new_path", "")
			if err := s.engine.MoveOrRename(oldP, newP); err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			return jsonResult(map[string]any{"ok": true, "old_path": oldP, "new_path": newP})
		},
	)

	// 7c. manage_folder
	m.AddTool(
		mcp.NewTool("manage_folder",
			mcp.WithDescription("Create a folder or delete an empty folder inside the vault."),
			mcp.WithString("action", mcp.Required(), mcp.Description("create | delete_empty")),
			mcp.WithString("path", mcp.Required(), mcp.Description("Relative folder path")),
		),
		func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			action := req.GetString("action", "")
			p := req.GetString("path", "")
			var err error
			switch action {
			case "create":
				err = s.engine.VaultFS().CreateFolder(p)
			case "delete_empty":
				err = s.engine.VaultFS().DeleteEmptyFolder(p)
			default:
				return mcp.NewToolResultError(fmt.Sprintf("unknown action %q: use create or delete_empty", action)), nil
			}
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			return jsonResult(map[string]any{"ok": true, "action": action, "path": p})
		},
	)

	// 7d. analyze_links
	m.AddTool(
		mcp.NewTool("analyze_links",
			mcp.WithDescription("Inspect outgoing wikilinks/embeds, backlinks, resolved targets, and broken links for a note (or all broken links if path is omitted)."),
			mcp.WithString("path", mcp.Description("Optional relative vault path")),
		),
		func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			_ = s.engine.IndexLocalFiles()
			return jsonResult(s.idx.AnalyzeLinks(req.GetString("path", "")))
		},
	)

	// 7e. list_attachments
	m.AddTool(
		mcp.NewTool("list_attachments",
			mcp.WithDescription("List non-Markdown attachments (images, PDFs, media), detect orphaned attachments, and optionally inspect image/PDF metadata."),
			mcp.WithBoolean("orphaned_only", mcp.Description("Return only unreferenced attachments (default false)")),
			mcp.WithBoolean("include_media_info", mcp.Description("Inspect image dimensions or PDF page counts (default false)")),
		),
		func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			_ = s.engine.IndexLocalFiles()
			items := s.idx.ListAttachments(req.GetBool("orphaned_only", false))
			if !req.GetBool("include_media_info", false) {
				return jsonResult(items)
			}
			type enrichedAttachment struct {
				memindex.AttachmentInfo
				Media *mediaDetails `json:"media,omitempty"`
			}
			out := make([]enrichedAttachment, 0, len(items))
			for _, it := range items {
				out = append(out, enrichedAttachment{
					AttachmentInfo: it,
					Media:          inspectAttachmentMedia(s.engine.VaultFS(), it.Path),
				})
			}
			return jsonResult(out)
		},
	)

	// 7f. get_knowledge_insights
	m.AddTool(
		mcp.NewTool("get_knowledge_insights",
			mcp.WithDescription("Find related notes, tag clusters, vault-wide backlink suggestions, broken link summary, and orphaned notes."),
			mcp.WithString("path", mcp.Description("Optional focus note path")),
			mcp.WithArray("exclude_prefixes", mcp.Description("Folder prefixes to exclude (defaults to ['📒 Templates/', 'Templates/'])"), mcp.WithStringItems()),
		),
		func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			_ = s.engine.IndexLocalFiles()
			var excludes []string
			if _, ok := req.GetArguments()["exclude_prefixes"]; ok {
				excludes = req.GetStringSlice("exclude_prefixes", []string{})
			}
			return jsonResult(s.idx.FindKnowledgeInsights(req.GetString("path", ""), excludes))
		},
	)

	// 7g. maintenance
	m.AddTool(
		mcp.NewTool("maintenance",
			mcp.WithDescription("Database & cache maintenance: rebuild_index, backup_db, find_duplicates, or diagnostics."),
			mcp.WithString("action", mcp.Required(), mcp.Description("rebuild_index | backup_db | find_duplicates | diagnostics")),
			mcp.WithString("backup_path", mcp.Description("Destination file path for backup_db (optional)")),
		),
		func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			action := req.GetString("action", "")
			switch action {
			case "rebuild_index":
				count, err := s.engine.RebuildIndex()
				if err != nil {
					return mcp.NewToolResultError(err.Error()), nil
				}
				return jsonResult(map[string]any{"ok": true, "indexed_files": count})
			case "backup_db":
				dest := req.GetString("backup_path", "")
				if dest == "" {
					dest = s.engine.Config().DBPath + ".backup-" + time.Now().UTC().Format("20060102-150405")
				}
				if err := s.db.Backup(dest); err != nil {
					return mcp.NewToolResultError(err.Error()), nil
				}
				return jsonResult(map[string]any{"ok": true, "backup_path": dest})
			case "find_duplicates":
				_ = s.engine.IndexLocalFiles()
				return jsonResult(s.idx.FindDuplicates())
			case "diagnostics":
				return jsonResult(collectDiagnostics(s.db, s.idx, s.engine.Config().DBPath))
			default:
				return mcp.NewToolResultError(fmt.Sprintf("unknown action %q", action)), nil
			}
		},
	)

	// 8. sync_now
	m.AddTool(
		mcp.NewTool("sync_now",
			mcp.WithDescription("Trigger an immediate pull, push, pull-then-push, or push-then-pull sync with Cloudflare R2."),
			mcp.WithString("sequence", mcp.Description("Optional override: pull-only, push-only, pull-then-push, push-then-pull")),
		),
		func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			seq := config.SyncSequence(req.GetString("sequence", ""))
			pulled, pushed, err := s.engine.Sync(ctx, seq)
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			return jsonResult(map[string]any{"pulled": pulled, "pushed": pushed, "status": s.engine.Status()})
		},
	)

	// 9. list_conflicts & resolve_conflict
	m.AddTool(
		mcp.NewTool("list_conflicts",
			mcp.WithDescription("List active unresolved sync conflicts."),
		),
		func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			c, err := s.queryConflicts()
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			return jsonResult(c)
		},
	)
	m.AddTool(
		mcp.NewTool("resolve_conflict",
			mcp.WithDescription("Mark a conflict resolved for a path (after updating the note if needed)."),
			mcp.WithString("path", mcp.Required(), mcp.Description("Relative vault path")),
		),
		func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			p := req.GetString("path", "")
			if err := s.engine.ResolveConflict(p); err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			return jsonResult(map[string]any{"ok": true, "resolved": p})
		},
	)

	// 10. get_setup_status, get_config, update_config
	m.AddTool(
		mcp.NewTool("get_setup_status",
			mcp.WithDescription("Check whether the vault S3/R2 connection and E2EE passphrase are configured (optionally testing live R2 connectivity)."),
			mcp.WithBoolean("test_connection", mcp.Description("If true, verify live R2 bucket connectivity")),
		),
		func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			if !s.engine.IsConfigured() {
				return jsonResult(map[string]any{
					"configured": false,
					"error":      s.engine.ConfigError().Error(),
					"action_required": "Ask the user for EITHER (1) their Obsidian LiveSync Setup URI + URI passphrase, OR (2) their Cloudflare R2 / S3 endpoint, bucket, access key, secret key, region, and E2EE passphrase, then call update_config.",
				})
			}
			resp := map[string]any{
				"configured": true,
				"status":     s.engine.Status(),
			}
			if req.GetBool("test_connection", false) {
				if err := s.engine.TestConnection(ctx); err != nil {
					resp["connection_ok"] = false
					resp["connection_error"] = err.Error()
				} else {
					resp["connection_ok"] = true
				}
			}
			return jsonResult(resp)
		},
	)
	m.AddTool(
		mcp.NewTool("get_config",
			mcp.WithDescription("Return the current configuration with secrets redacted."),
		),
		func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return jsonResult(s.engine.Config().Redact())
		},
	)
	m.AddTool(
		mcp.NewTool("update_config",
			mcp.WithDescription("Configure or update S3/R2 credentials, Setup URI, E2EE passphrase, sync sequence, intervals, or event triggers, save to config.yaml, and hot-reload the daemon."),
			mcp.WithString("setup_uri", mcp.Description("Obsidian LiveSync Setup URI (obsidian://setuplivesync?...)")),
			mcp.WithString("uri_passphrase", mcp.Description("Passphrase to decrypt setup_uri")),
			mcp.WithString("s3_endpoint", mcp.Description("S3/R2 endpoint URL (e.g. https://<account-id>.r2.cloudflarestorage.com)")),
			mcp.WithString("s3_bucket", mcp.Description("S3/R2 bucket name")),
			mcp.WithString("s3_region", mcp.Description("S3/R2 region (auto for Cloudflare R2)")),
			mcp.WithString("s3_prefix", mcp.Description("Optional S3/R2 key prefix")),
			mcp.WithString("s3_access_key", mcp.Description("S3/R2 access key ID")),
			mcp.WithString("s3_secret_key", mcp.Description("S3/R2 secret access key")),
			mcp.WithBoolean("s3_path_style", mcp.Description("Use path-style S3 addressing")),
			mcp.WithString("passphrase", mcp.Description("E2EE passphrase")),
			mcp.WithBoolean("encrypt", mcp.Description("Enable E2EE (default true)")),
			mcp.WithString("mcp_auth_token", mcp.Description("Bearer/API token for MCP HTTP authentication")),
			mcp.WithString("sync_sequence", mcp.Description("pull-then-push | push-then-pull | pull-only | push-only")),
			mcp.WithString("pull_interval", mcp.Description("Go duration e.g. 30s, 5m, 0s")),
			mcp.WithString("push_interval", mcp.Description("Go duration e.g. 15s, 1m, 0s")),
			mcp.WithString("debounce", mcp.Description("Go duration e.g. 2s")),
			mcp.WithBoolean("watch_fs", mcp.Description("Enable fsnotify local watcher")),
			mcp.WithBoolean("push_on_fs_event", mcp.Description("Push on local FS edits")),
			mcp.WithBoolean("push_on_mcp_write", mcp.Description("Push on MCP writes")),
			mcp.WithString("conflict_policy", mcp.Description("auto-merge | keep-both | remote-wins | local-wins")),
		),
		func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			cfg := s.engine.Config()
			if !cfg.MCP.AllowConfigWrite {
				return mcp.NewToolResultError("MCP config updates are disabled (--mcp-allow-config-write=false)"), nil
			}
			args := req.GetArguments()
			if v, ok := args["setup_uri"].(string); ok && v != "" {
				uriPass, _ := args["uri_passphrase"].(string)
				if uriPass == "" {
					uriPass, _ = args["passphrase"].(string)
				}
				if uriPass == "" {
					uriPass = cfg.Crypto.Passphrase
				}
				if err := config.DecodeSetupURI(v, uriPass, cfg); err != nil {
					return mcp.NewToolResultError(fmt.Sprintf("decode setup_uri failed: %v", err)), nil
				}
			}
			if v, ok := args["sync_sequence"].(string); ok && v != "" {
				cfg.Sync.Sequence = config.SyncSequence(v)
			}
			if v, ok := args["pull_interval"].(string); ok && v != "" {
				d, err := time.ParseDuration(v)
				if err != nil {
					return mcp.NewToolResultError(err.Error()), nil
				}
				cfg.Sync.PullInterval = d
			}
			if v, ok := args["push_interval"].(string); ok && v != "" {
				d, err := time.ParseDuration(v)
				if err != nil {
					return mcp.NewToolResultError(err.Error()), nil
				}
				cfg.Sync.PushInterval = d
			}
			if v, ok := args["debounce"].(string); ok && v != "" {
				d, err := time.ParseDuration(v)
				if err != nil {
					return mcp.NewToolResultError(err.Error()), nil
				}
				cfg.Sync.Debounce = d
			}
			if v, ok := args["watch_fs"].(bool); ok {
				cfg.Sync.WatchFS = v
			}
			if v, ok := args["push_on_fs_event"].(bool); ok {
				cfg.Sync.PushOnFSEvent = v
			}
			if v, ok := args["push_on_mcp_write"].(bool); ok {
				cfg.Sync.PushOnMCPWrite = v
			}
			if v, ok := args["conflict_policy"].(string); ok && v != "" {
				cfg.Sync.ConflictPolicy = config.ConflictPolicy(v)
			}
			if v, ok := args["s3_endpoint"].(string); ok && v != "" {
				cfg.S3.Endpoint = v
			}
			if v, ok := args["s3_bucket"].(string); ok && v != "" {
				cfg.S3.Bucket = v
			}
			if v, ok := args["s3_region"].(string); ok && v != "" {
				cfg.S3.Region = v
			}
			if v, ok := args["s3_prefix"].(string); ok {
				cfg.S3.Prefix = v
			}
			if v, ok := args["s3_access_key"].(string); ok && v != "" {
				cfg.S3.AccessKey = v
			}
			if v, ok := args["s3_secret_key"].(string); ok && v != "" {
				cfg.S3.SecretKey = v
			}
			if v, ok := args["s3_path_style"].(bool); ok {
				cfg.S3.ForcePathStyle = v
			}
			if v, ok := args["passphrase"].(string); ok && v != "" {
				cfg.Crypto.Passphrase = v
				cfg.Crypto.Encrypt = true
			}
			if v, ok := args["encrypt"].(bool); ok {
				cfg.Crypto.Encrypt = v
			}
			if v, ok := args["mcp_auth_token"].(string); ok && v != "" {
				cfg.MCP.AuthToken = v
			}
			if err := cfg.Validate(); err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			if cfg.ConfigPath != "" {
				if err := cfg.Save(cfg.ConfigPath); err != nil {
					return mcp.NewToolResultError(err.Error()), nil
				}
			}
			if err := s.engine.ReloadConfig(ctx, cfg); err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			return jsonResult(cfg.Redact())
		},
	)
}

func (s *Server) queryConflicts() ([]map[string]any, error) {
	rows, err := s.db.SQL().Query(`SELECT path, winning_rev, conflict_rev, ancestor_rev, conflict_type, detected_at FROM conflicts`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []map[string]any
	for rows.Next() {
		var p, w, c, a, ct string
		var dt int64
		if err := rows.Scan(&p, &w, &c, &a, &ct, &dt); err != nil {
			return nil, err
		}
		out = append(out, map[string]any{
			"path": p, "winning_rev": w, "conflict_rev": c,
			"ancestor_rev": a, "conflict_type": ct, "detected_at": dt,
		})
	}
	return out, rows.Err()
}

func jsonResult(v any) (*mcp.CallToolResult, error) {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return nil, errors.New(err.Error())
	}
	return mcp.NewToolResultText(string(b)), nil
}

type compactNote struct {
	Path        string   `json:"path"`
	Title       string   `json:"title,omitempty"`
	Tags        []string `json:"tags,omitempty"`
	AISummary   string   `json:"ai_summary,omitempty"`
	AIKeywords  []string `json:"ai_keywords,omitempty"`
	ContentHash string   `json:"content_hash"`
	Size        int64    `json:"size,omitempty"`
	WordCount   int      `json:"word_count,omitempty"`
	LineCount   int      `json:"line_count,omitempty"`
	MTime       int64    `json:"mtime"`
	SyncStatus  string   `json:"sync_status"`
	HasConflict bool     `json:"has_conflict,omitempty"`
	Deleted     bool     `json:"deleted,omitempty"`
}

func toCompactNotes(in []*memindex.NoteMeta) []compactNote {
	out := make([]compactNote, 0, len(in))
	for _, n := range in {
		out = append(out, compactNote{
			Path:        n.Path,
			Title:       n.Title,
			Tags:        n.Tags,
			AISummary:   n.AISummary,
			AIKeywords:  n.AIKeywords,
			ContentHash: n.ContentHash,
			Size:        n.Size,
			WordCount:   n.WordCount,
			LineCount:   n.LineCount,
			MTime:       n.MTime,
			SyncStatus:  n.SyncStatus,
			HasConflict: n.HasConflict,
			Deleted:     n.Deleted,
		})
	}
	return out
}
