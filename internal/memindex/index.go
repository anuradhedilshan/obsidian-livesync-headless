package memindex

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/anuradhe/obsidian-headless-syncer/internal/indexer"
	"github.com/anuradhe/obsidian-headless-syncer/internal/store"
)

// NoteMeta is the hot in-memory representation of a vault file & its AI metadata.
type NoteMeta struct {
	Path          string            `json:"path"`
	DocID         string            `json:"doc_id"`
	Namespace     string            `json:"namespace"`
	FileType      string            `json:"file_type"`
	Size          int64             `json:"size"`
	CTime         int64             `json:"ctime"`
	MTime         int64             `json:"mtime"`
	ContentHash   string            `json:"content_hash"`
	CurrentRev    string            `json:"current_rev"`
	Children      []string          `json:"children,omitempty"`
	Deleted       bool              `json:"deleted"`
	HasConflict   bool              `json:"has_conflict"`
	SyncStatus    string            `json:"sync_status"`
	Title         string            `json:"title"`
	WordCount     int               `json:"word_count"`
	LineCount     int               `json:"line_count,omitempty"`
	Headings      []indexer.Heading `json:"headings,omitempty"`
	Frontmatter   map[string]any    `json:"frontmatter,omitempty"`
	Tags          []string          `json:"tags,omitempty"`
	Aliases       []string          `json:"aliases,omitempty"`
	Links         []indexer.Link    `json:"links,omitempty"`
	AISummary     string            `json:"ai_summary,omitempty"`
	AIKeywords    []string          `json:"ai_keywords,omitempty"`
	AIEntities    []string          `json:"ai_entities,omitempty"`
	AICustomJSON  string            `json:"ai_custom_json,omitempty"`
	AIIndexedHash string            `json:"ai_indexed_hash,omitempty"`
}

// LocateQuery filters notes in RAM.
type LocateQuery struct {
	PathPrefix     string `json:"path_prefix,omitempty"`
	Tag            string `json:"tag,omitempty"`
	FrontmatterK   string `json:"frontmatter_key,omitempty"`
	FrontmatterV   string `json:"frontmatter_value,omitempty"`
	HeadingSubstr  string `json:"heading,omitempty"`
	Keyword        string `json:"keyword,omitempty"`
	Ext            string `json:"ext,omitempty"`
	ModifiedAfter  int64  `json:"modified_after,omitempty"`
	Fuzzy          bool   `json:"fuzzy,omitempty"`
	SortBy         string `json:"sort_by,omitempty"` // "path" (default) | "mtime_desc"
	IncludeDeleted bool   `json:"include_deleted,omitempty"`
	Offset         int    `json:"offset,omitempty"`
	Limit          int    `json:"limit,omitempty"`
}

// UnindexedNote describes a note whose ai_metadata is missing or stale.
type UnindexedNote struct {
	Path        string `json:"path"`
	Title       string `json:"title"`
	ContentHash string `json:"content_hash"`
	WordCount   int    `json:"word_count"`
	MTime       int64  `json:"mtime"`
	Reason      string `json:"reason"` // "missing" | "stale"
}

// MetadataStats summarizes AI metadata coverage across active Markdown notes.
type MetadataStats struct {
	TotalNotes   int `json:"total_notes"`
	IndexedNotes int `json:"indexed_notes"`
	MissingCount int `json:"missing_count"`
	StaleCount   int `json:"stale_count"`
}

// Index is a write-through RAM index backed by SQLite.
type Index struct {
	mu        sync.RWMutex
	notes     map[string]*NoteMeta
	byTag     map[string]map[string]struct{}
	backlinks map[string]map[string]struct{}
}

// New creates an empty RAM index.
func New() *Index {
	return &Index{
		notes:     make(map[string]*NoteMeta),
		byTag:     make(map[string]map[string]struct{}),
		backlinks: make(map[string]map[string]struct{}),
	}
}

// ContentHash computes the canonical sha256:... hash for optimistic locking.
func ContentHash(data []byte) string {
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// LoadFromDB hydrates the RAM index from SQLite on startup.
func (idx *Index) LoadFromDB(db *store.DB) error {
	idx.mu.Lock()
	defer idx.mu.Unlock()

	idx.notes = make(map[string]*NoteMeta)
	idx.byTag = make(map[string]map[string]struct{})
	idx.backlinks = make(map[string]map[string]struct{})

	rows, err := db.SQL().Query(`
		SELECT f.path, f.doc_id, f.namespace, f.file_type, f.size, f.ctime, f.mtime,
		       f.content_hash, f.current_rev, f.children_json, f.deleted, f.has_conflict,
		       f.sync_status, f.title, f.word_count,
		       COALESCE(a.summary, ''), COALESCE(a.keywords_json, '[]'),
		       COALESCE(a.entities_json, '[]'), COALESCE(a.custom_json, '{}'),
		       COALESCE(a.ai_indexed_hash, '')
		FROM files f
		LEFT JOIN ai_metadata a ON f.path = a.path
	`)
	if err != nil {
		return fmt.Errorf("load files: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var m NoteMeta
		var childrenJSON, kwJSON, entJSON string
		var deletedInt, conflictInt int
		if err := rows.Scan(
			&m.Path, &m.DocID, &m.Namespace, &m.FileType, &m.Size, &m.CTime, &m.MTime,
			&m.ContentHash, &m.CurrentRev, &childrenJSON, &deletedInt, &conflictInt,
			&m.SyncStatus, &m.Title, &m.WordCount,
			&m.AISummary, &kwJSON, &entJSON, &m.AICustomJSON, &m.AIIndexedHash,
		); err != nil {
			return err
		}
		m.Deleted = deletedInt != 0
		m.HasConflict = conflictInt != 0
		_ = json.Unmarshal([]byte(childrenJSON), &m.Children)
		_ = json.Unmarshal([]byte(kwJSON), &m.AIKeywords)
		_ = json.Unmarshal([]byte(entJSON), &m.AIEntities)
		m.Frontmatter = make(map[string]any)
		idx.notes[m.Path] = &m
	}
	if err := rows.Err(); err != nil {
		return err
	}

	// Hydrate tags
	tRows, err := db.SQL().Query(`SELECT path, tag FROM file_tags`)
	if err == nil {
		defer tRows.Close()
		for tRows.Next() {
			var p, tag string
			if tRows.Scan(&p, &tag) == nil {
				if n, ok := idx.notes[p]; ok {
					n.Tags = append(n.Tags, tag)
					idx.addTagLocked(p, tag)
				}
			}
		}
	}

	// Hydrate headings
	hRows, err := db.SQL().Query(`SELECT path, level, heading, line_start, line_end FROM file_headings ORDER BY line_start`)
	if err == nil {
		defer hRows.Close()
		for hRows.Next() {
			var p string
			var h indexer.Heading
			if hRows.Scan(&p, &h.Level, &h.Text, &h.LineStart, &h.LineEnd) == nil {
				if n, ok := idx.notes[p]; ok {
					n.Headings = append(n.Headings, h)
				}
			}
		}
	}

	// Hydrate frontmatter
	fmRows, err := db.SQL().Query(`SELECT path, key, value_json FROM file_frontmatter`)
	if err == nil {
		defer fmRows.Close()
		for fmRows.Next() {
			var p, k, vj string
			if fmRows.Scan(&p, &k, &vj) == nil {
				if n, ok := idx.notes[p]; ok {
					var val any
					_ = json.Unmarshal([]byte(vj), &val)
					n.Frontmatter[k] = val
				}
			}
		}
	}

	// Hydrate links & backlinks
	lRows, err := db.SQL().Query(`SELECT source_path, target_path, link_text FROM file_links`)
	if err == nil {
		defer lRows.Close()
		for lRows.Next() {
			var src, tgt, txt string
			if lRows.Scan(&src, &tgt, &txt) == nil {
				if n, ok := idx.notes[src]; ok {
					n.Links = append(n.Links, indexer.Link{Target: tgt, Text: txt})
					idx.addBacklinkLocked(src, tgt)
				}
			}
		}
	}

	return nil
}

// UpsertNote persists file + parsed Markdown metadata in SQLite and updates RAM atomically.
func (idx *Index) UpsertNote(db *store.DB, meta *NoteMeta, body []byte) error {
	now := time.Now().UnixMilli()
	meta.ContentHash = ContentHash(body)
	meta.Size = int64(len(body))

	var parsed indexer.ParsedNote
	lowerPath := strings.ToLower(meta.Path)
	isIndexableText := strings.HasSuffix(lowerPath, ".md") || strings.HasSuffix(lowerPath, ".canvas")
	if isIndexableText && !meta.Deleted {
		parsed = indexer.ParseMarkdown(meta.Path, string(body))
		meta.Title = parsed.Title
		meta.WordCount = parsed.WordCount
		meta.LineCount = strings.Count(string(body), "\n") + 1
		meta.Headings = parsed.Headings
		meta.Frontmatter = parsed.Frontmatter
		meta.Tags = parsed.Tags
		meta.Aliases = parsed.Aliases
		meta.Links = parsed.Links
	}

	childrenJSON, _ := json.Marshal(meta.Children)
	if len(meta.Children) == 0 {
		childrenJSON = []byte("[]")
	}

	tx, err := db.SQL().Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	_, err = tx.Exec(`
		INSERT INTO files(
			path, doc_id, namespace, file_type, size, ctime, mtime, content_hash,
			current_rev, children_json, deleted, has_conflict, sync_status, title, word_count, updated_at
		) VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(path) DO UPDATE SET
			doc_id=excluded.doc_id, namespace=excluded.namespace, file_type=excluded.file_type,
			size=excluded.size, ctime=excluded.ctime, mtime=excluded.mtime,
			content_hash=excluded.content_hash, current_rev=excluded.current_rev,
			children_json=excluded.children_json, deleted=excluded.deleted,
			has_conflict=excluded.has_conflict, sync_status=excluded.sync_status,
			title=excluded.title, word_count=excluded.word_count, updated_at=excluded.updated_at
	`,
		meta.Path, meta.DocID, meta.Namespace, meta.FileType, meta.Size, meta.CTime, meta.MTime,
		meta.ContentHash, meta.CurrentRev, string(childrenJSON), boolToInt(meta.Deleted),
		boolToInt(meta.HasConflict), meta.SyncStatus, meta.Title, meta.WordCount, now,
	)
	if err != nil {
		return err
	}

	for _, tbl := range []string{"file_headings", "file_frontmatter", "file_tags"} {
		if _, err := tx.Exec("DELETE FROM "+tbl+" WHERE path = ?", meta.Path); err != nil {
			return err
		}
	}
	if _, err := tx.Exec("DELETE FROM file_links WHERE source_path = ?", meta.Path); err != nil {
		return err
	}
	if _, err := tx.Exec("DELETE FROM files_fts WHERE path = ?", meta.Path); err != nil {
		return err
	}

	if !meta.Deleted {
		for _, h := range meta.Headings {
			if _, err := tx.Exec(
				`INSERT INTO file_headings(path, level, heading, line_start, line_end) VALUES(?, ?, ?, ?, ?)`,
				meta.Path, h.Level, h.Text, h.LineStart, h.LineEnd,
			); err != nil {
				return err
			}
		}
		for k, v := range meta.Frontmatter {
			vj, _ := json.Marshal(v)
			vt := fmt.Sprintf("%T", v)
			if _, err := tx.Exec(
				`INSERT INTO file_frontmatter(path, key, value_text, value_json, value_type) VALUES(?, ?, ?, ?, ?)`,
				meta.Path, k, fmt.Sprintf("%v", v), string(vj), vt,
			); err != nil {
				return err
			}
		}
		for _, t := range meta.Tags {
			if _, err := tx.Exec(`INSERT INTO file_tags(path, tag) VALUES(?, ?)`, meta.Path, t); err != nil {
				return err
			}
		}
		for _, l := range meta.Links {
			if _, err := tx.Exec(
				`INSERT INTO file_links(source_path, target_path, link_text, is_resolved) VALUES(?, ?, ?, 0)`,
				meta.Path, l.Target, l.Text,
			); err != nil {
				return err
			}
		}
		if strings.HasSuffix(strings.ToLower(meta.Path), ".md") {
			if _, err := tx.Exec(
				`INSERT INTO files_fts(path, title, body) VALUES(?, ?, ?)`,
				meta.Path, meta.Title, string(body),
			); err != nil {
				return err
			}
		}
	}

	if err := tx.Commit(); err != nil {
		return err
	}

	// Update RAM index
	idx.mu.Lock()
	defer idx.mu.Unlock()
	if old, exists := idx.notes[meta.Path]; exists {
		idx.removeInvertedLocked(old)
		meta.AISummary = old.AISummary
		meta.AIKeywords = old.AIKeywords
		meta.AIEntities = old.AIEntities
		meta.AICustomJSON = old.AICustomJSON
		meta.AIIndexedHash = old.AIIndexedHash
	}
	cp := *meta
	idx.notes[meta.Path] = &cp
	if !meta.Deleted {
		for _, t := range meta.Tags {
			idx.addTagLocked(meta.Path, t)
		}
		for _, l := range meta.Links {
			idx.addBacklinkLocked(meta.Path, l.Target)
		}
	}
	return nil
}

// Get returns a copy of NoteMeta from RAM.
func (idx *Index) Get(path string) (*NoteMeta, bool) {
	idx.mu.RLock()
	defer idx.mu.RUnlock()
	n, ok := idx.notes[path]
	if !ok {
		return nil, false
	}
	cp := *n
	return &cp, true
}

// Locate queries the RAM index using structured filters.
func (idx *Index) Locate(q LocateQuery) []*NoteMeta {
	res, _ := idx.LocatePaged(q)
	return res
}

// LocatePaged queries the RAM index with filtering, sorting, and offset/limit pagination.
func (idx *Index) LocatePaged(q LocateQuery) ([]*NoteMeta, int) {
	idx.mu.RLock()
	defer idx.mu.RUnlock()

	limit := q.Limit
	if limit <= 0 {
		limit = 200
	}
	ext := strings.ToLower(strings.TrimSpace(q.Ext))
	if ext != "" && !strings.HasPrefix(ext, ".") {
		ext = "." + ext
	}

	matchedAll := make([]*NoteMeta, 0)
	for _, n := range idx.notes {
		if n.Deleted && !q.IncludeDeleted {
			continue
		}
		if q.PathPrefix != "" && !strings.HasPrefix(n.Path, q.PathPrefix) {
			continue
		}
		if ext != "" && !strings.HasSuffix(strings.ToLower(n.Path), ext) {
			continue
		}
		if q.ModifiedAfter > 0 && n.MTime < q.ModifiedAfter {
			continue
		}
		if q.Tag != "" {
			wantTag := strings.TrimPrefix(q.Tag, "#")
			if set, ok := idx.byTag[wantTag]; !ok {
				continue
			} else if _, has := set[n.Path]; !has {
				continue
			}
		}
		if q.FrontmatterK != "" {
			v, ok := n.Frontmatter[q.FrontmatterK]
			if !ok {
				continue
			}
			if q.FrontmatterV != "" && fmt.Sprintf("%v", v) != q.FrontmatterV {
				continue
			}
		}
		if q.HeadingSubstr != "" {
			matched := false
			needle := strings.ToLower(q.HeadingSubstr)
			for _, h := range n.Headings {
				if strings.Contains(strings.ToLower(h.Text), needle) {
					matched = true
					break
				}
			}
			if !matched {
				continue
			}
		}
		if q.Keyword != "" {
			needle := strings.ToLower(q.Keyword)
			var matched bool
			if q.Fuzzy {
				matched = fuzzySubseq(needle, strings.ToLower(n.Path)) || fuzzySubseq(needle, strings.ToLower(n.Title))
			} else {
				matched = strings.Contains(strings.ToLower(n.Path), needle) ||
					strings.Contains(strings.ToLower(n.Title), needle) ||
					strings.Contains(strings.ToLower(n.AISummary), needle)
				if !matched {
					for _, kw := range n.AIKeywords {
						if strings.Contains(strings.ToLower(kw), needle) {
							matched = true
							break
						}
					}
				}
			}
			if !matched {
				continue
			}
		}
		cp := *n
		matchedAll = append(matchedAll, &cp)
	}

	if q.SortBy == "mtime_desc" {
		sort.Slice(matchedAll, func(i, j int) bool {
			if matchedAll[i].MTime != matchedAll[j].MTime {
				return matchedAll[i].MTime > matchedAll[j].MTime
			}
			return matchedAll[i].Path < matchedAll[j].Path
		})
	} else {
		sort.Slice(matchedAll, func(i, j int) bool {
			return matchedAll[i].Path < matchedAll[j].Path
		})
	}

	total := len(matchedAll)
	start := q.Offset
	if start < 0 {
		start = 0
	}
	if start >= total {
		return []*NoteMeta{}, total
	}
	end := start + limit
	if end > total {
		end = total
	}
	return matchedAll[start:end], total
}

func fuzzySubseq(pattern, text string) bool {
	if pattern == "" {
		return true
	}
	pi := 0
	for i := 0; i < len(text) && pi < len(pattern); i++ {
		if text[i] == pattern[pi] {
			pi++
		}
	}
	return pi == len(pattern)
}

// GetBacklinks returns all note paths linking to targetPath.
func (idx *Index) GetBacklinks(targetPath string) []string {
	idx.mu.RLock()
	defer idx.mu.RUnlock()

	base := strings.TrimSuffix(targetPath, ".md")
	seen := make(map[string]struct{})
	for _, key := range []string{targetPath, base} {
		if srcs, ok := idx.backlinks[key]; ok {
			for s := range srcs {
				seen[s] = struct{}{}
			}
		}
	}
	out := make([]string, 0, len(seen))
	for s := range seen {
		out = append(out, s)
	}
	sort.Strings(out)
	return out
}

// MetadataStats returns counts of total, indexed, missing, and stale Markdown notes.
func (idx *Index) MetadataStats() MetadataStats {
	idx.mu.RLock()
	defer idx.mu.RUnlock()

	var st MetadataStats
	for _, n := range idx.notes {
		if n.Deleted || !strings.HasSuffix(strings.ToLower(n.Path), ".md") {
			continue
		}
		st.TotalNotes++
		switch {
		case n.AIIndexedHash == "":
			st.MissingCount++
		case n.AIIndexedHash != n.ContentHash:
			st.StaleCount++
		default:
			st.IndexedNotes++
		}
	}
	return st
}

// ListUnindexedForAI returns active Markdown notes whose AI metadata is missing or stale.
func (idx *Index) ListUnindexedForAI(limit int) []UnindexedNote {
	idx.mu.RLock()
	defer idx.mu.RUnlock()

	if limit <= 0 {
		limit = 50
	}
	out := make([]UnindexedNote, 0)
	for _, n := range idx.notes {
		if n.Deleted || !strings.HasSuffix(strings.ToLower(n.Path), ".md") {
			continue
		}
		if n.AIIndexedHash != n.ContentHash {
			reason := "stale"
			if n.AIIndexedHash == "" {
				reason = "missing"
			}
			out = append(out, UnindexedNote{
				Path:        n.Path,
				Title:       n.Title,
				ContentHash: n.ContentHash,
				WordCount:   n.WordCount,
				MTime:       n.MTime,
				Reason:      reason,
			})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	if len(out) > limit {
		out = out[:limit]
	}
	return out
}

// SetAIMetadata persists AI-generated metadata for a note in SQLite and updates RAM.
func (idx *Index) SetAIMetadata(db *store.DB, path, summary string, keywords, entities []string, customJSON string) error {
	idx.mu.RLock()
	n, ok := idx.notes[path]
	if !ok || n.Deleted {
		idx.mu.RUnlock()
		return fmt.Errorf("note %q not found", path)
	}
	curHash := n.ContentHash
	tokenEst := (n.WordCount * 4) / 3
	idx.mu.RUnlock()

	if customJSON == "" {
		customJSON = "{}"
	}
	kwJSON, _ := json.Marshal(keywords)
	entJSON, _ := json.Marshal(entities)
	now := time.Now().UnixMilli()

	_, err := db.SQL().Exec(`
		INSERT INTO ai_metadata(path, summary, keywords_json, entities_json, token_estimate, custom_json, ai_indexed_hash, ai_updated_at)
		VALUES(?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(path) DO UPDATE SET
			summary=excluded.summary, keywords_json=excluded.keywords_json,
			entities_json=excluded.entities_json, token_estimate=excluded.token_estimate,
			custom_json=excluded.custom_json, ai_indexed_hash=excluded.ai_indexed_hash,
			ai_updated_at=excluded.ai_updated_at
	`, path, summary, string(kwJSON), string(entJSON), tokenEst, customJSON, curHash, now)
	if err != nil {
		return err
	}

	idx.mu.Lock()
	if cur, exists := idx.notes[path]; exists {
		cur.AISummary = summary
		cur.AIKeywords = keywords
		cur.AIEntities = entities
		cur.AICustomJSON = customJSON
		cur.AIIndexedHash = curHash
	}
	idx.mu.Unlock()
	return nil
}

// AllActive returns all non-deleted notes sorted by path.
func (idx *Index) AllActive() []*NoteMeta {
	return idx.Locate(LocateQuery{Limit: 100000})
}

// TreeNode represents a folder or file in the vault hierarchy with AI-friendly metadata.
type TreeNode struct {
	Name        string      `json:"name"`
	Path        string      `json:"path"`
	IsDir       bool        `json:"is_dir"`
	OnDisk      *bool       `json:"on_disk,omitempty"`
	FileCount   int         `json:"file_count,omitempty"`
	Title       string      `json:"title,omitempty"`
	Tags        []string    `json:"tags,omitempty"`
	Headings    []string    `json:"headings,omitempty"`
	AISummary   string      `json:"ai_summary,omitempty"`
	AIKeywords  []string    `json:"ai_keywords,omitempty"`
	ContentHash string      `json:"content_hash,omitempty"`
	WordCount   int         `json:"word_count,omitempty"`
	SyncStatus  string      `json:"sync_status,omitempty"`
	Deleted     bool        `json:"deleted,omitempty"`
	Children    []*TreeNode `json:"children,omitempty"`
}

// BuildTree builds a hierarchical folder/file tree from the RAM index.
// When includeMetadata is false, only folder/file names, paths, and file_count are returned.
// If existsOnDisk is provided, missing-on-disk files are excluded unless includeDeleted is true.
func (idx *Index) BuildTree(pathPrefix string, maxDepth int, includeDeleted, includeMetadata bool, existsOnDisk func(string) bool) *TreeNode {
	idx.mu.RLock()
	defer idx.mu.RUnlock()

	rootName := "vault"
	if pathPrefix != "" {
		rootName = strings.TrimSuffix(pathPrefix, "/")
	}
	root := &TreeNode{
		Name:  rootName,
		Path:  strings.TrimSuffix(pathPrefix, "/"),
		IsDir: true,
	}

	dirMap := map[string]*TreeNode{"": root}
	var ensureDir func(relDir string) *TreeNode
	ensureDir = func(relDir string) *TreeNode {
		if n, ok := dirMap[relDir]; ok {
			return n
		}
		parentPath := ""
		name := relDir
		if slash := strings.LastIndexByte(relDir, '/'); slash != -1 {
			parentPath = relDir[:slash]
			name = relDir[slash+1:]
		}
		parent := ensureDir(parentPath)
		node := &TreeNode{
			Name:  name,
			Path:  relDir,
			IsDir: true,
		}
		parent.Children = append(parent.Children, node)
		dirMap[relDir] = node
		return node
	}

	var paths []string
	for p, n := range idx.notes {
		if n.Deleted && !includeDeleted {
			continue
		}
		if !n.Deleted && existsOnDisk != nil && !existsOnDisk(p) && !includeDeleted {
			continue
		}
		if pathPrefix != "" && !strings.HasPrefix(p, pathPrefix) {
			continue
		}
		paths = append(paths, p)
	}
	sort.Strings(paths)

	for _, p := range paths {
		n := idx.notes[p]
		rel := strings.TrimPrefix(p, pathPrefix)
		rel = strings.TrimPrefix(rel, "/")
		parts := strings.Split(rel, "/")
		if maxDepth > 0 && len(parts) > maxDepth {
			// Still count files inside truncated subtrees on the ancestor folder.
			dirRel := strings.Join(parts[:maxDepth], "/")
			d := ensureDir(dirRel)
			d.FileCount++
			continue
		}

		dirRel := ""
		if len(parts) > 1 {
			dirRel = strings.Join(parts[:len(parts)-1], "/")
		}
		parent := ensureDir(dirRel)

		node := &TreeNode{
			Name:  parts[len(parts)-1],
			Path:  n.Path,
			IsDir: false,
		}
		if existsOnDisk != nil {
			onDisk := existsOnDisk(n.Path)
			node.OnDisk = &onDisk
		}
		if includeMetadata {
			var hTexts []string
			for _, h := range n.Headings {
				hTexts = append(hTexts, h.Text)
			}
			node.Title = n.Title
			node.Tags = n.Tags
			node.Headings = hTexts
			node.AISummary = n.AISummary
			node.AIKeywords = n.AIKeywords
			node.ContentHash = n.ContentHash
			node.WordCount = n.WordCount
			node.SyncStatus = n.SyncStatus
			node.Deleted = n.Deleted
		}
		parent.Children = append(parent.Children, node)
	}

	var countFiles func(node *TreeNode) int
	countFiles = func(node *TreeNode) int {
		if !node.IsDir {
			return 1
		}
		total := node.FileCount
		for _, ch := range node.Children {
			total += countFiles(ch)
		}
		node.FileCount = total
		sort.Slice(node.Children, func(i, j int) bool {
			if node.Children[i].IsDir != node.Children[j].IsDir {
				return node.Children[i].IsDir
			}
			return node.Children[i].Name < node.Children[j].Name
		})
		return total
	}
	countFiles(root)
	return root
}

func (idx *Index) addTagLocked(path, tag string) {
	if idx.byTag[tag] == nil {
		idx.byTag[tag] = make(map[string]struct{})
	}
	idx.byTag[tag][path] = struct{}{}
}

func (idx *Index) addBacklinkLocked(src, target string) {
	if idx.backlinks[target] == nil {
		idx.backlinks[target] = make(map[string]struct{})
	}
	idx.backlinks[target][src] = struct{}{}
}

func (idx *Index) removeInvertedLocked(old *NoteMeta) {
	for _, t := range old.Tags {
		if m, ok := idx.byTag[t]; ok {
			delete(m, old.Path)
		}
	}
	for _, l := range old.Links {
		if m, ok := idx.backlinks[l.Target]; ok {
			delete(m, old.Path)
		}
	}
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
