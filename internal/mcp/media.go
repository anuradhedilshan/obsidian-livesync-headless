package mcp

import (
	"bytes"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/anuradhe/obsidian-headless-syncer/internal/memindex"
	"github.com/anuradhe/obsidian-headless-syncer/internal/store"
	"github.com/anuradhe/obsidian-headless-syncer/internal/vault"
)

type mediaDetails struct {
	Width  int    `json:"width,omitempty"`
	Height int    `json:"height,omitempty"`
	Format string `json:"format,omitempty"`
	Pages  int    `json:"pages,omitempty"`
}

func inspectAttachmentMedia(vfs *vault.FS, relPath string) *mediaDetails {
	ext := strings.ToLower(filepath.Ext(relPath))
	raw, _, err := vfs.ReadFile(relPath)
	if err != nil {
		return nil
	}
	switch ext {
	case ".png", ".jpg", ".jpeg", ".gif":
		cfg, format, err := image.DecodeConfig(bytes.NewReader(raw))
		if err != nil {
			return nil
		}
		return &mediaDetails{Width: cfg.Width, Height: cfg.Height, Format: format}
	case ".pdf":
		// Lightweight PDF page marker count
		pages := bytes.Count(raw, []byte("/Type /Page")) - bytes.Count(raw, []byte("/Type /Pages"))
		if pages < 0 {
			pages = 0
		}
		return &mediaDetails{Format: "pdf", Pages: pages}
	}
	return nil
}

func collectDiagnostics(db *store.DB, idx *memindex.Index, dbPath string) map[string]any {
	var m runtime.MemStats
	runtime.ReadMemStats(&m)

	var dbSize int64
	if info, err := os.Stat(dbPath); err == nil {
		dbSize = info.Size()
	}
	integrity, _ := db.IntegrityCheck()
	metaStats := idx.MetadataStats()

	return map[string]any{
		"memory_alloc_mb":   float64(m.Alloc) / (1024 * 1024),
		"memory_sys_mb":     float64(m.Sys) / (1024 * 1024),
		"goroutines":        runtime.NumGoroutine(),
		"db_size_bytes":     dbSize,
		"db_integrity":      integrity,
		"ram_active_notes":  len(idx.AllActive()),
		"ai_metadata_stats": metaStats,
	}
}
