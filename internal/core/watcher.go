package core

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"
)

// RootWatcher watches a library root on demand while opened in the desktop UI.
// Batches noisy filesystem events (300ms debounce) and reports dirty relative folders.
type RootWatcher struct {
	rootPath string
	watcher  *fsnotify.Watcher
	stopCh   chan struct{}
	once     sync.Once
	wg       sync.WaitGroup
}

// StartRootWatcher attaches an on-demand watcher for lib.RootPath.
// Caller must invoke Close() when switching libraries or closing the window.
func StartRootWatcher(ctx context.Context, rootPath string, onDirty func(relDirs []string)) (*RootWatcher, error) {
	w, err := fsnotify.NewWatcher()
	if err != nil {
		return nil, err
	}
	cleanRoot := filepath.Clean(rootPath)
	// Walk existing subdirectories up to a safe cap so we never stall startup on huge trees.
	const maxWatchedDirs = 4096
	watched := 0
	_ = filepath.WalkDir(cleanRoot, func(p string, d os.DirEntry, walkErr error) error {
		if walkErr != nil || !d.IsDir() {
			return nil
		}
		if ShouldIgnoreEntry(d.Name()) && p != cleanRoot {
			return filepath.SkipDir
		}
		if watched >= maxWatchedDirs {
			return filepath.SkipAll
		}
		if info, err := d.Info(); err == nil && isReparsePoint(info) {
			return filepath.SkipDir
		}
		if err := w.Add(p); err == nil {
			watched++
		}
		return nil
	})

	rw := &RootWatcher{
		rootPath: cleanRoot,
		watcher:  w,
		stopCh:   make(chan struct{}),
	}
	rw.wg.Add(1)
	go rw.loop(ctx, onDirty)
	return rw, nil
}

// Close stops the watcher and releases all OS handles.
func (rw *RootWatcher) Close() {
	if rw == nil {
		return
	}
	rw.once.Do(func() {
		close(rw.stopCh)
		_ = rw.watcher.Close()
	})
	rw.wg.Wait()
}

func (rw *RootWatcher) loop(ctx context.Context, onDirty func(relDirs []string)) {
	defer rw.wg.Done()
	dirty := make(map[string]struct{})
	var timer *time.Timer
	var timerC <-chan time.Time

	flush := func() {
		if len(dirty) == 0 {
			return
		}
		out := make([]string, 0, len(dirty))
		for k := range dirty {
			out = append(out, k)
		}
		clear(dirty)
		if onDirty != nil {
			onDirty(out)
		}
	}

	for {
		select {
		case <-ctx.Done():
			return
		case <-rw.stopCh:
			return
		case ev, ok := <-rw.watcher.Events:
			if !ok {
				return
			}
			base := filepath.Base(ev.Name)
			if ShouldIgnoreEntry(base) {
				continue
			}
			// Watch newly created subdirectories on the fly.
			if ev.Op&fsnotify.Create != 0 {
				if info, err := os.Lstat(ev.Name); err == nil && info.IsDir() && !isReparsePoint(info) {
					_ = rw.watcher.Add(ev.Name)
				}
			}
			dir := filepath.Dir(ev.Name)
			rel, err := filepath.Rel(rw.rootPath, dir)
			if err != nil {
				continue
			}
			norm := filepath.ToSlash(rel)
			if norm == "." {
				norm = ""
			}
			if strings.HasPrefix(norm, "..") {
				continue
			}
			dirty[norm] = struct{}{}
			if timer == nil {
				timer = time.NewTimer(300 * time.Millisecond)
				timerC = timer.C
			} else {
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
				timer.Reset(300 * time.Millisecond)
			}
		case _, ok := <-rw.watcher.Errors:
			if !ok {
				return
			}
		case <-timerC:
			timerC = nil
			flush()
		}
	}
}
