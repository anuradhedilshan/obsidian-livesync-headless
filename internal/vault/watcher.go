package vault

import (
	"context"
	"io/fs"
	"path/filepath"

	"github.com/fsnotify/fsnotify"
)

// WatchEvents watches the vault directory recursively and emits relative paths on non-echo changes.
func WatchEvents(ctx context.Context, v *FS, onChange func(relPath string)) error {
	if err := v.EnsureRoot(); err != nil {
		return err
	}
	w, err := fsnotify.NewWatcher()
	if err != nil {
		return err
	}
	defer w.Close()

	addRecursive := func(dir string, emitExisting bool) error {
		return filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if path != v.Root {
				rel, rerr := filepath.Rel(v.Root, path)
				if rerr == nil && v.ShouldIgnore(rel) {
					if d.IsDir() {
						return filepath.SkipDir
					}
					return nil
				}
				if !d.IsDir() && emitExisting && rerr == nil {
					rel = v.NormalizeRelPath(rel)
					if !v.ConsumeEcho(rel) {
						onChange(rel)
					}
				}
			}
			if !d.IsDir() {
				return nil
			}
			return w.Add(path)
		})
	}
	if err := addRecursive(v.Root, false); err != nil {
		return err
	}

	for {
		select {
		case <-ctx.Done():
			return nil
		case ev, ok := <-w.Events:
			if !ok {
				return nil
			}
			if ev.Has(fsnotify.Create) {
				_ = addRecursive(ev.Name, true)
			}
			rel, err := filepath.Rel(v.Root, ev.Name)
			if err != nil {
				continue
			}
			rel = v.NormalizeRelPath(rel)
			if v.ShouldIgnore(rel) {
				continue
			}
			if v.ConsumeEcho(rel) {
				continue
			}
			if ev.Has(fsnotify.Write) || ev.Has(fsnotify.Create) || ev.Has(fsnotify.Remove) || ev.Has(fsnotify.Rename) {
				onChange(rel)
			}
		case _, ok := <-w.Errors:
			if !ok {
				return nil
			}
		}
	}
}
