package indexer

import (
	"encoding/json"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Heading represents a Markdown heading with its 1-based line range.
type Heading struct {
	Level     int    `json:"level"`
	Text      string `json:"text"`
	LineStart int    `json:"line_start"`
	LineEnd   int    `json:"line_end"`
}

// Link represents an outgoing wikilink, embed, or markdown link.
type Link struct {
	Target  string `json:"target"`
	Text    string `json:"text"`
	IsEmbed bool   `json:"is_embed,omitempty"`
}

// ParsedNote holds extracted metadata from a Markdown or Canvas file.
type ParsedNote struct {
	Title       string
	Headings    []Heading
	Frontmatter map[string]any
	Tags        []string
	Aliases     []string
	Links       []Link
	WordCount   int
}

var (
	reInlineTag = regexp.MustCompile(`(?:^|\s)#([A-Za-z0-9_/-]+)`)
	reWikiLink  = regexp.MustCompile(`(!?)\[\[([^\]|#]*)(#[^\]|]+)?(?:\|([^\]]+))?\]\]`)
	reMdLink    = regexp.MustCompile(`(!?)\[([^\]]*)\]\(([^)]+)\)`)
)

// ParseCanvas extracts text and file links from an Obsidian .canvas JSON file.
func ParseCanvas(relPath, content string) ParsedNote {
	res := ParsedNote{
		Title:       strings.TrimSuffix(filepath.Base(relPath), filepath.Ext(relPath)),
		Frontmatter: make(map[string]any),
	}
	var canvas struct {
		Nodes []struct {
			Type string `json:"type"`
			Text string `json:"text"`
			File string `json:"file"`
		} `json:"nodes"`
	}
	if err := json.Unmarshal([]byte(content), &canvas); err != nil {
		return res
	}
	for _, n := range canvas.Nodes {
		if n.File != "" {
			res.Links = append(res.Links, Link{Target: n.File, Text: filepath.Base(n.File), IsEmbed: true})
		}
		if n.Text != "" {
			res.WordCount += len(strings.Fields(n.Text))
		}
	}
	return res
}

// ParseMarkdown extracts frontmatter, headings, tags, aliases, links/embeds, title, and word count.
func ParseMarkdown(relPath, content string) ParsedNote {
	if strings.HasSuffix(strings.ToLower(relPath), ".canvas") {
		return ParseCanvas(relPath, content)
	}
	lines := strings.Split(content, "\n")
	res := ParsedNote{
		Frontmatter: make(map[string]any),
	}

	bodyStartLine := 0
	if len(lines) > 0 && strings.TrimSpace(lines[0]) == "---" {
		for i := 1; i < len(lines); i++ {
			if strings.TrimSpace(lines[i]) == "---" {
				fmRaw := strings.Join(lines[1:i], "\n")
				_ = yaml.Unmarshal([]byte(fmRaw), &res.Frontmatter)
				normalizeFrontmatterDates(res.Frontmatter)
				bodyStartLine = i + 1
				break
			}
		}
	}

	tagSet := make(map[string]struct{})
	addTag := func(t string) {
		t = strings.TrimPrefix(strings.TrimSpace(t), "#")
		if t != "" {
			tagSet[t] = struct{}{}
		}
	}

	// Frontmatter tags
	if rawTags, ok := res.Frontmatter["tags"]; ok {
		switch v := rawTags.(type) {
		case []any:
			for _, item := range v {
				if s, ok := item.(string); ok {
					addTag(s)
				}
			}
		case string:
			for _, part := range strings.Split(v, ",") {
				addTag(part)
			}
		}
	}
	// Frontmatter aliases
	for _, key := range []string{"aliases", "alias"} {
		if rawAliases, ok := res.Frontmatter[key]; ok {
			switch v := rawAliases.(type) {
			case []any:
				for _, item := range v {
					if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
						res.Aliases = append(res.Aliases, strings.TrimSpace(s))
					}
				}
			case string:
				for _, part := range strings.Split(v, ",") {
					if p := strings.TrimSpace(part); p != "" {
						res.Aliases = append(res.Aliases, p)
					}
				}
			}
		}
	}
	if titleVal, ok := res.Frontmatter["title"].(string); ok && titleVal != "" {
		res.Title = titleVal
	}

	inCodeBlock := false
	for i := bodyStartLine; i < len(lines); i++ {
		line := lines[i]
		res.WordCount += len(strings.Fields(line))
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "```") {
			inCodeBlock = !inCodeBlock
			continue
		}
		if inCodeBlock {
			continue
		}

		// Headings
		if strings.HasPrefix(trimmed, "#") {
			level := 0
			for level < len(trimmed) && trimmed[level] == '#' {
				level++
			}
			if level >= 1 && level <= 6 && len(trimmed) > level && trimmed[level] == ' ' {
				headingText := strings.TrimSpace(trimmed[level+1:])
				if res.Title == "" && level == 1 {
					res.Title = headingText
				}
				res.Headings = append(res.Headings, Heading{
					Level:     level,
					Text:      headingText,
					LineStart: i + 1,
					LineEnd:   len(lines),
				})
			}
		}

		// Inline tags
		for _, m := range reInlineTag.FindAllStringSubmatch(line, -1) {
			addTag(m[1])
		}

		// Wikilinks & embeds (![[...]])
		for _, m := range reWikiLink.FindAllStringSubmatch(line, -1) {
			isEmbed := m[1] == "!"
			target := strings.TrimSpace(m[2])
			anchor := strings.TrimSpace(m[3])
			// Skip Wikipedia [[File:...]] / [[Image:...]] / [[Category:...]] non-embed links
			if !isEmbed && (strings.HasPrefix(target, "File:") || strings.HasPrefix(target, "Image:") || strings.HasPrefix(target, "Category:")) {
				continue
			}
			if target == "" && anchor != "" {
				target = anchor // Same-note heading link [[#Heading]]
			}
			if target == "" {
				continue
			}
			alias := target
			if len(m) > 4 && m[4] != "" {
				alias = strings.TrimSpace(m[4])
			}
			res.Links = append(res.Links, Link{Target: target, Text: alias, IsEmbed: isEmbed})
		}

		// Markdown links & embeds (![...](...))
		for _, m := range reMdLink.FindAllStringSubmatch(line, -1) {
			isEmbed := m[1] == "!"
			rawTarget := strings.TrimSpace(m[3])
			if isExternalURI(rawTarget) {
				continue
			}
			target := strings.SplitN(rawTarget, "#", 2)[0]
			if target == "" && strings.HasPrefix(rawTarget, "#") {
				target = rawTarget
			}
			if target == "" {
				continue
			}
			res.Links = append(res.Links, Link{Target: target, Text: strings.TrimSpace(m[2]), IsEmbed: isEmbed})
		}
	}

	for i := 0; i < len(res.Headings)-1; i++ {
		for j := i + 1; j < len(res.Headings); j++ {
			if res.Headings[j].Level <= res.Headings[i].Level {
				res.Headings[i].LineEnd = res.Headings[j].LineStart - 1
				break
			}
		}
	}

	if res.Title == "" {
		base := filepath.Base(relPath)
		res.Title = strings.TrimSuffix(base, filepath.Ext(base))
	}
	for t := range tagSet {
		res.Tags = append(res.Tags, t)
	}
	return res
}

func isExternalURI(s string) bool {
	lower := strings.ToLower(s)
	if strings.Contains(lower, "://") {
		return true
	}
	for _, scheme := range []string{"mailto:", "tel:", "obsidian:", "data:", "javascript:"} {
		if strings.HasPrefix(lower, scheme) {
			return true
		}
	}
	return false
}

func normalizeFrontmatterDates(m map[string]any) {
	for k, v := range m {
		m[k] = normalizeYAMLValue(v)
	}
}

func normalizeYAMLValue(v any) any {
	switch val := v.(type) {
	case time.Time:
		if val.Hour() == 0 && val.Minute() == 0 && val.Second() == 0 && val.Nanosecond() == 0 {
			return val.Format("2006-01-02")
		}
		return val.Format(time.RFC3339)
	case []any:
		for i, item := range val {
			val[i] = normalizeYAMLValue(item)
		}
		return val
	case map[string]any:
		normalizeFrontmatterDates(val)
		return val
	default:
		return v
	}
}
