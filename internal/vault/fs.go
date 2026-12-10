package vault

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/anuradhe/obsidian-headless-syncer/internal/crypto"
)

// FS manages atomic, unencrypted file I/O on the local vault directory with echo suppression.
type FS struct {
	Root               string
	SyncHiddenFiles    bool
	SyncCustomisations bool
	NormVersion        int

	echoMu sync.Mutex
	echoes map[string]time.Time
}

// NewFS creates a vault filesystem helper.
func NewFS(root string, syncHidden, syncCustomisations bool, normVersion int) *FS {
	return &FS{
		Root:               root,
		SyncHiddenFiles:    syncHidden,
		SyncCustomisations: syncCustomisations,
		NormVersion:        normVersion,
		echoes:             make(map[string]time.Time),
	}
}

// EnsureRoot creates the vault directory if it does not exist.
func (v *FS) EnsureRoot() error {
	return os.MkdirAll(v.Root, 0o755)
}

// NormalizeRelPath cleans and NFC-normalizes a relative vault path using forward slashes.
func (v *FS) NormalizeRelPath(rel string) string {
	rel = filepath.ToSlash(filepath.Clean(rel))
	rel = strings.TrimPrefix(rel, "./")
	return crypto.NormalizePath(rel, v.NormVersion)
}

// AbsPath resolves a relative vault path safely within Root, preventing path traversal.
func (v *FS) AbsPath(rel string) (string, error) {
	rel = v.NormalizeRelPath(rel)
	if rel == "." || rel == ".." || strings.HasPrefix(rel, "../") || filepath.IsAbs(rel) {
		return "", fmt.Errorf("invalid vault path %q", rel)
	}
	return filepath.Join(v.Root, filepath.FromSlash(rel)), nil
}

// ShouldIgnore returns true if relPath should be excluded from vault sync.
func (v *FS) ShouldIgnore(relPath string) bool {
	if relPath == "" || relPath == "." || relPath == "/" || strings.Contains(relPath, "\\") {
		return true
	}
	rel := v.NormalizeRelPath(relPath)
	if rel == "" || rel == "." || rel == "/" {
		return true
	}
	parts := strings.Split(rel, "/")
	for _, p := range parts {
		if p == ".git" || p == ".livesync" || p == ".DS_Store" || p == "Thumbs.db" {
			return true
		}
		if strings.HasSuffix(p, ".tmp") {
			return true
		}
	}
	if strings.HasPrefix(rel, ".obsidian/") || rel == ".obsidian" {
		return !v.SyncCustomisations
	}
	for _, p := range parts {
		if strings.HasPrefix(p, ".") && p != ".obsidian" {
			return !v.SyncHiddenFiles
		}
	}
	return false
}

// MarkEcho records a recent programmatic write so fsnotify ignores the resulting OS event.
func (v *FS) MarkEcho(relPath string) {
	v.echoMu.Lock()
	v.echoes[v.NormalizeRelPath(relPath)] = time.Now().Add(3 * time.Second)
	v.echoMu.Unlock()
}

// ConsumeEcho returns true if relPath was just written programmatically (and clears expired entries).
func (v *FS) ConsumeEcho(relPath string) bool {
	rel := v.NormalizeRelPath(relPath)
	now := time.Now()
	v.echoMu.Lock()
	defer v.echoMu.Unlock()
	for k, exp := range v.echoes {
		if now.After(exp) {
			delete(v.echoes, k)
		}
	}
	exp, ok := v.echoes[rel]
	if ok && now.Before(exp) {
		delete(v.echoes, rel)
		return true
	}
	return false
}

// WriteAtomic writes data to relPath atomically via a temp file + rename and updates mtime if > 0.
func (v *FS) WriteAtomic(relPath string, data []byte, mtimeMs int64) error {
	abs, err := v.AbsPath(relPath)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		return err
	}
	v.MarkEcho(relPath)
	tmp := abs + ".livesync.tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmp, abs); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if mtimeMs > 0 {
		mt := time.UnixMilli(mtimeMs)
		_ = os.Chtimes(abs, mt, mt)
	}
	return nil
}

// ReadFile reads raw bytes from relPath.
func (v *FS) ReadFile(relPath string) ([]byte, os.FileInfo, error) {
	abs, err := v.AbsPath(relPath)
	if err != nil {
		return nil, nil, err
	}
	info, err := os.Stat(abs)
	if err != nil {
		return nil, nil, err
	}
	data, err := os.ReadFile(abs)
	if err != nil {
		return nil, nil, err
	}
	return data, info, nil
}

// Exists returns true if relPath currently exists as a file on disk.
func (v *FS) Exists(relPath string) bool {
	abs, err := v.AbsPath(relPath)
	if err != nil {
		return false
	}
	info, err := os.Stat(abs)
	return err == nil && !info.IsDir()
}

// DeleteFile removes relPath from disk.
func (v *FS) DeleteFile(relPath string) error {
	abs, err := v.AbsPath(relPath)
	if err != nil {
		return err
	}
	v.MarkEcho(relPath)
	err = os.Remove(abs)
	if os.IsNotExist(err) {
		return nil
	}
	return err
}

// CreateFolder creates a folder (and parents) inside the vault.
func (v *FS) CreateFolder(relPath string) error {
	abs, err := v.AbsPath(relPath)
	if err != nil {
		return err
	}
	return os.MkdirAll(abs, 0o755)
}

// DeleteEmptyFolder removes an empty folder inside the vault.
func (v *FS) DeleteEmptyFolder(relPath string) error {
	abs, err := v.AbsPath(relPath)
	if err != nil {
		return err
	}
	info, err := os.Stat(abs)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("%q is not a folder", relPath)
	}
	entries, err := os.ReadDir(abs)
	if err != nil {
		return err
	}
	if len(entries) > 0 {
		return fmt.Errorf("folder %q is not empty", relPath)
	}
	return os.Remove(abs)
}

// ScannedFile represents a file found on disk.
type ScannedFile struct {
	RelPath string
	Size    int64
	MTimeMs int64
}

// Scan walks Root and returns all non-ignored files.
func (v *FS) Scan() ([]ScannedFile, error) {
	if err := v.EnsureRoot(); err != nil {
		return nil, err
	}
	var out []ScannedFile
	err := filepath.WalkDir(v.Root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if path == v.Root {
			return nil
		}
		rel, err := filepath.Rel(v.Root, path)
		if err != nil {
			return err
		}
		rel = v.NormalizeRelPath(rel)
		if v.ShouldIgnore(rel) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		out = append(out, ScannedFile{
			RelPath: rel,
			Size:    info.Size(),
			MTimeMs: info.ModTime().UnixMilli(),
		})
		return nil
	})
	return out, err
}

// IsTextContent returns true if data is valid UTF-8 without NUL bytes.
func IsTextContent(relPath string, data []byte) bool {
	ext := strings.ToLower(filepath.Ext(relPath))
	switch ext {
	case ".md", ".txt", ".json", ".yaml", ".yml", ".css", ".js", ".ts", ".canvas", ".csv", ".xml", ".svg":
		return utf8.Valid(data)
	}
	if len(data) == 0 {
		return true
	}
	for _, b := range data {
		if b == 0 {
			return false
		}
	}
	return utf8.Valid(data)
}
