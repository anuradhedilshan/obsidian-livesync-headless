package memindex

import (
	"path/filepath"
	"sort"
	"strings"

	"github.com/anuradhe/obsidian-headless-syncer/internal/indexer"
)

// ResolvedLink describes an outgoing link and whether its target exists in the vault.
type ResolvedLink struct {
	Target       string `json:"target"`
	Text         string `json:"text"`
	IsEmbed      bool   `json:"is_embed,omitempty"`
	ResolvedPath string `json:"resolved_path,omitempty"`
	Broken       bool   `json:"broken"`
}

// LinkAnalysis holds full link graph info for a note (or the whole vault if path == "").
type LinkAnalysis struct {
	Path        string         `json:"path,omitempty"`
	Outgoing    []ResolvedLink `json:"outgoing,omitempty"`
	Backlinks   []string       `json:"backlinks,omitempty"`
	BrokenLinks []ResolvedLink `json:"broken_links,omitempty"`
}

// DuplicateGroup lists active files sharing the same content_hash.
type DuplicateGroup struct {
	ContentHash string   `json:"content_hash"`
	Paths       []string `json:"paths"`
}

// AttachmentInfo describes a non-Markdown/Canvas attachment in the vault.
type AttachmentInfo struct {
	Path        string `json:"path"`
	Ext         string `json:"ext"`
	Size        int64  `json:"size"`
	ContentHash string `json:"content_hash"`
	MTime       int64  `json:"mtime"`
	Orphaned    bool   `json:"orphaned"`
}

// TagCluster summarizes a tag and its notes.
type TagCluster struct {
	Tag   string   `json:"tag"`
	Count int      `json:"count"`
	Notes []string `json:"notes"`
}

// BacklinkSuggestion suggests linking source -> target because source mentions target's title/alias.
type BacklinkSuggestion struct {
	SourcePath string `json:"source_path"`
	TargetPath string `json:"target_path"`
	Reason     string `json:"reason"`
}

// KnowledgeInsights provides AI knowledge-graph insights: related notes, backlink suggestions, tag clusters, and gaps.
type KnowledgeInsights struct {
	Path                     string               `json:"path,omitempty"`
	RelatedNotes             []string             `json:"related_notes,omitempty"`
	SuggestedBacklinks       []string             `json:"suggested_backlinks,omitempty"`
	VaultBacklinkSuggestions []BacklinkSuggestion `json:"vault_backlink_suggestions,omitempty"`
	TagClusters              []TagCluster         `json:"tag_clusters,omitempty"`
	BrokenLinkCount          int                  `json:"broken_link_count"`
	SampleBrokenLinks        []ResolvedLink       `json:"sample_broken_links,omitempty"`
	OrphanedNotes            []string             `json:"orphaned_notes,omitempty"`
	MissingAIMetadata        int                  `json:"missing_ai_metadata"`
}

func (idx *Index) resolveTargetLocked(target string) (string, bool) {
	t := strings.TrimSpace(strings.TrimPrefix(target, "/"))
	if t == "" {
		return "", false
	}
	if n, ok := idx.notes[t]; ok && !n.Deleted {
		return n.Path, true
	}
	if !strings.Contains(filepath.Base(t), ".") {
		for _, ext := range []string{".md", ".base", ".canvas"} {
			if n, ok := idx.notes[t+ext]; ok && !n.Deleted {
				return n.Path, true
			}
		}
	}
	lowerT := strings.ToLower(t)
	lowerTNoExt := strings.TrimSuffix(lowerT, ".md")
	for p, n := range idx.notes {
		if n.Deleted {
			continue
		}
		lowerP := strings.ToLower(p)
		if lowerP == lowerT || strings.TrimSuffix(lowerP, ".md") == lowerTNoExt {
			return p, true
		}
		base := strings.ToLower(filepath.Base(p))
		if base == lowerT || strings.TrimSuffix(base, ".md") == lowerTNoExt {
			return p, true
		}
		for _, alias := range n.Aliases {
			if strings.ToLower(alias) == lowerT {
				return p, true
			}
		}
	}
	return "", false
}

func resolveSameNoteHeading(n *NoteMeta, anchor string) bool {
	want := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(anchor, "#")))
	if want == "" {
		return true
	}
	wantSlug := strings.ReplaceAll(want, " ", "-")
	for _, h := range n.Headings {
		hl := strings.ToLower(strings.TrimSpace(h.Text))
		if hl == want || strings.ReplaceAll(hl, " ", "-") == wantSlug {
			return true
		}
	}
	return false
}

// AnalyzeLinks inspects outgoing links, backlinks, and broken links for a note (or all notes if path == "").
func (idx *Index) AnalyzeLinks(path string) LinkAnalysis {
	idx.mu.RLock()
	defer idx.mu.RUnlock()

	res := LinkAnalysis{Path: path}
	checkLink := func(n *NoteMeta, l indexer.Link) ResolvedLink {
		if strings.HasPrefix(l.Target, "#") {
			ok := resolveSameNoteHeading(n, l.Target)
			rp := ""
			if ok {
				rp = n.Path + l.Target
			}
			return ResolvedLink{
				Target:       l.Target,
				Text:         l.Text,
				IsEmbed:      l.IsEmbed,
				ResolvedPath: rp,
				Broken:       !ok,
			}
		}
		rp, found := idx.resolveTargetLocked(l.Target)
		return ResolvedLink{
			Target:       l.Target,
			Text:         l.Text,
			IsEmbed:      l.IsEmbed,
			ResolvedPath: rp,
			Broken:       !found,
		}
	}

	if path != "" {
		n, ok := idx.notes[path]
		if !ok || n.Deleted {
			return res
		}
		for _, l := range n.Links {
			rl := checkLink(n, l)
			res.Outgoing = append(res.Outgoing, rl)
			if rl.Broken {
				res.BrokenLinks = append(res.BrokenLinks, rl)
			}
		}
		res.Backlinks = idx.backlinksForLocked(path)
		return res
	}

	for _, n := range idx.notes {
		if n.Deleted {
			continue
		}
		for _, l := range n.Links {
			rl := checkLink(n, l)
			if rl.Broken {
				res.BrokenLinks = append(res.BrokenLinks, ResolvedLink{
					Target:  n.Path + " -> " + l.Target,
					Text:    l.Text,
					IsEmbed: l.IsEmbed,
					Broken:  true,
				})
			}
		}
	}
	return res
}

func (idx *Index) backlinksForLocked(targetPath string) []string {
	base := strings.TrimSuffix(targetPath, ".md")
	baseName := strings.TrimSuffix(filepath.Base(targetPath), ".md")
	seen := make(map[string]struct{})
	for _, key := range []string{targetPath, base, baseName} {
		if srcs, ok := idx.backlinks[key]; ok {
			for s := range srcs {
				if s != targetPath {
					seen[s] = struct{}{}
				}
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

// FindDuplicates returns groups of active files with identical content_hash.
func (idx *Index) FindDuplicates() []DuplicateGroup {
	idx.mu.RLock()
	defer idx.mu.RUnlock()

	byHash := make(map[string][]string)
	for _, n := range idx.notes {
		if n.Deleted || n.ContentHash == "" {
			continue
		}
		byHash[n.ContentHash] = append(byHash[n.ContentHash], n.Path)
	}
	out := make([]DuplicateGroup, 0)
	for h, paths := range byHash {
		if len(paths) > 1 {
			sort.Strings(paths)
			out = append(out, DuplicateGroup{ContentHash: h, Paths: paths})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Paths[0] < out[j].Paths[0] })
	return out
}

// ListAttachments lists non-Markdown/Canvas/Base files and detects orphaned attachments.
func (idx *Index) ListAttachments(orphanedOnly bool) []AttachmentInfo {
	idx.mu.RLock()
	defer idx.mu.RUnlock()

	referenced := make(map[string]struct{})
	for _, n := range idx.notes {
		if n.Deleted {
			continue
		}
		for _, l := range n.Links {
			if rp, ok := idx.resolveTargetLocked(l.Target); ok {
				referenced[rp] = struct{}{}
			}
		}
	}

	out := make([]AttachmentInfo, 0)
	for _, n := range idx.notes {
		if n.Deleted {
			continue
		}
		ext := strings.ToLower(filepath.Ext(n.Path))
		if ext == ".md" || ext == ".canvas" || ext == ".base" {
			continue
		}
		_, isRef := referenced[n.Path]
		orphaned := !isRef
		if orphanedOnly && !orphaned {
			continue
		}
		out = append(out, AttachmentInfo{
			Path:        n.Path,
			Ext:         ext,
			Size:        n.Size,
			ContentHash: n.ContentHash,
			MTime:       n.MTime,
			Orphaned:    orphaned,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}

// FindKnowledgeInsights computes related notes, tag clusters, backlink suggestions, broken links, and orphaned notes.
func (idx *Index) FindKnowledgeInsights(path string, excludePrefixes []string) KnowledgeInsights {
	idx.mu.RLock()
	defer idx.mu.RUnlock()

	if excludePrefixes == nil {
		excludePrefixes = []string{"📒 Templates/", "Templates/"}
	}
	isExcluded := func(p string) bool {
		for _, pref := range excludePrefixes {
			if pref != "" && strings.HasPrefix(p, pref) {
				return true
			}
		}
		return false
	}

	res := KnowledgeInsights{Path: path}
	var target *NoteMeta
	if path != "" {
		target = idx.notes[path]
	}

	tagSet := make(map[string]struct{})
	kwSet := make(map[string]struct{})
	if target != nil {
		for _, t := range target.Tags {
			tagSet[t] = struct{}{}
		}
		for _, kw := range target.AIKeywords {
			kwSet[strings.ToLower(kw)] = struct{}{}
		}
	}

	type scored struct {
		path  string
		score int
	}
	var related []scored
	var activeNotes []*NoteMeta

	for _, n := range idx.notes {
		if n.Deleted || !strings.HasSuffix(strings.ToLower(n.Path), ".md") || isExcluded(n.Path) {
			continue
		}
		activeNotes = append(activeNotes, n)
		if n.AIIndexedHash == "" {
			res.MissingAIMetadata++
		}
		if len(n.Links) == 0 && len(idx.backlinksForLocked(n.Path)) == 0 {
			res.OrphanedNotes = append(res.OrphanedNotes, n.Path)
		}
		for _, l := range n.Links {
			if strings.HasPrefix(l.Target, "#") {
				if !resolveSameNoteHeading(n, l.Target) {
					res.BrokenLinkCount++
					if len(res.SampleBrokenLinks) < 20 {
						res.SampleBrokenLinks = append(res.SampleBrokenLinks, ResolvedLink{Target: n.Path + " -> " + l.Target, Broken: true})
					}
				}
			} else if _, found := idx.resolveTargetLocked(l.Target); !found {
				res.BrokenLinkCount++
				if len(res.SampleBrokenLinks) < 20 {
					res.SampleBrokenLinks = append(res.SampleBrokenLinks, ResolvedLink{Target: n.Path + " -> " + l.Target, Broken: true})
				}
			}
		}

		if target == nil || n.Path == target.Path {
			continue
		}
		score := 0
		for _, t := range n.Tags {
			if _, ok := tagSet[t]; ok {
				score += 2
			}
		}
		for _, kw := range n.AIKeywords {
			if _, ok := kwSet[strings.ToLower(kw)]; ok {
				score++
			}
		}
		if score > 0 {
			related = append(related, scored{path: n.Path, score: score})
		}
		if target.Title != "" && strings.Contains(strings.ToLower(n.AISummary), strings.ToLower(target.Title)) {
			alreadyLinked := false
			for _, l := range n.Links {
				if rp, ok := idx.resolveTargetLocked(l.Target); ok && rp == target.Path {
					alreadyLinked = true
					break
				}
			}
			if !alreadyLinked {
				res.SuggestedBacklinks = append(res.SuggestedBacklinks, n.Path)
			}
		}
	}

	// Vault-wide tag clusters
	var clusters []TagCluster
	for tag, pathSet := range idx.byTag {
		var notes []string
		for p := range pathSet {
			if n, ok := idx.notes[p]; ok && !n.Deleted && !isExcluded(p) {
				notes = append(notes, p)
			}
		}
		if len(notes) > 0 {
			sort.Strings(notes)
			if len(notes) > 10 {
				notes = notes[:10]
			}
			clusters = append(clusters, TagCluster{Tag: tag, Count: len(pathSet), Notes: notes})
		}
	}
	sort.Slice(clusters, func(i, j int) bool {
		if clusters[i].Count != clusters[j].Count {
			return clusters[i].Count > clusters[j].Count
		}
		return clusters[i].Tag < clusters[j].Tag
	})
	if len(clusters) > 15 {
		clusters = clusters[:15]
	}
	res.TagClusters = clusters

	// Vault-wide backlink suggestions (when path == "")
	if path == "" {
		for _, src := range activeNotes {
			if src.AISummary == "" {
				continue
			}
			lowerSum := strings.ToLower(src.AISummary)
			for _, cand := range activeNotes {
				if cand.Path == src.Path || len(cand.Title) < 4 {
					continue
				}
				if strings.Contains(lowerSum, strings.ToLower(cand.Title)) {
					alreadyLinked := false
					for _, l := range src.Links {
						if rp, ok := idx.resolveTargetLocked(l.Target); ok && rp == cand.Path {
							alreadyLinked = true
							break
						}
					}
					if !alreadyLinked {
						res.VaultBacklinkSuggestions = append(res.VaultBacklinkSuggestions, BacklinkSuggestion{
							SourcePath: src.Path,
							TargetPath: cand.Path,
							Reason:     "mentions title " + cand.Title,
						})
						if len(res.VaultBacklinkSuggestions) >= 25 {
							break
						}
					}
				}
			}
			if len(res.VaultBacklinkSuggestions) >= 25 {
				break
			}
		}
	}

	sort.Slice(related, func(i, j int) bool {
		if related[i].score != related[j].score {
			return related[i].score > related[j].score
		}
		return related[i].path < related[j].path
	})
	for i, r := range related {
		if i >= 10 {
			break
		}
		res.RelatedNotes = append(res.RelatedNotes, r.path)
	}
	sort.Strings(res.OrphanedNotes)
	if len(res.OrphanedNotes) > 50 {
		res.OrphanedNotes = res.OrphanedNotes[:50]
	}
	sort.Strings(res.SuggestedBacklinks)
	return res
}
