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
	watched  map[string]string
	rootPath string
	ignored  string
	watcher  *fsnotify.Watcher
	stopCh   chan struct{}
	once     sync.Once
	wg       sync.WaitGroup
}

const maxWatchedDirs = 4096

// StartRootWatcher attaches an on-demand watcher for lib.RootPath.
// Caller must invoke Close() when switching libraries or closing the window.
func StartRootWatcher(ctx context.Context, rootPath string, onDirty func(relDirs []string), dataDir string) (*RootWatcher, error) {
	w, err := fsnotify.NewWatcher()
	if err != nil {
		return nil, err
	}
	cleanRoot := filepath.Clean(rootPath)
	// Walk existing subdirectories up to a safe cap so we never stall startup on huge trees.
	watched := make(map[string]string)
	incomplete := false
	_ = filepath.WalkDir(cleanRoot, func(p string, d os.DirEntry, walkErr error) error {
		if ctx.Err() != nil {
			return filepath.SkipAll
		}
		if walkErr != nil {
			incomplete = true
			return nil
		}
		if !d.IsDir() {
			return nil
		}
		if (ShouldIgnoreEntry(d.Name()) || CanonicalRootKey(p) == CanonicalRootKey(dataDir)) && p != cleanRoot {
			return filepath.SkipDir
		}
		if len(watched) >= maxWatchedDirs {
			incomplete = true
			return filepath.SkipAll
		}
		if info, err := d.Info(); err != nil || isReparsePoint(info) {
			return filepath.SkipDir
		}
		if err := w.Add(p); err == nil {
			watched[CanonicalRootKey(p)] = p
		} else {
			incomplete = true
		}
		return nil
	})

	rw := &RootWatcher{
		rootPath: cleanRoot, ignored: CanonicalRootKey(dataDir),
		watcher: w, watched: watched,
		stopCh: make(chan struct{}),
	}
	rw.wg.Add(1)
	go rw.loop(ctx, onDirty, incomplete)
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

func (rw *RootWatcher) loop(ctx context.Context, onDirty func(relDirs []string), incomplete bool) {
	defer rw.wg.Done()
	dirty := make(map[string]struct{})
	var timer *time.Timer
	var timerC <-chan time.Time
	var ticker *time.Ticker
	defer func() {
		if ticker != nil {
			ticker.Stop()
		}
	}()
	var fallback <-chan time.Time
	enableFallback := func() {
		if fallback == nil {
			ticker = time.NewTicker(5 * time.Minute)
			fallback = ticker.C
		}
	}
	if incomplete {
		enableFallback()
	}
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	var first time.Time

	flush := func() {
		if len(dirty) == 0 {
			return
		}
		out := make([]string, 0, len(dirty))
		for k := range dirty {
			out = append(out, k)
		}
		clear(dirty)
		first = time.Time{}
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
			if strings.HasPrefix(CanonicalRootKey(ev.Name)+"/", rw.ignored+"/") {
				continue
			}
			base := filepath.Base(ev.Name)
			if ShouldIgnoreEntry(base) {
				continue
			}
			// Release the whole subtree on rename or removal, including children
			// whose individual events may never arrive.
			key := CanonicalRootKey(ev.Name)
			if ev.Op&(fsnotify.Remove|fsnotify.Rename) != 0 {
				if _, ok := rw.watched[key]; ok {
					for dir := range rw.watched {
						if dir == key || strings.HasPrefix(dir, key+"/") {
							_ = rw.watcher.Remove(rw.watched[dir])
							delete(rw.watched, dir)
						}
					}
					if key == CanonicalRootKey(rw.rootPath) {
						enableFallback()
					}
				}
			}
			// Watch newly created subdirectories on the fly.
			if ev.Op&fsnotify.Create != 0 {
				if info, err := os.Lstat(ev.Name); err == nil && info.IsDir() && !isReparsePoint(info) {
					// Moved-in trees can already contain nested directories.
					if len(rw.watched) >= maxWatchedDirs || rw.watcher.Add(ev.Name) != nil {
						enableFallback()
					} else {
						rw.watched[key] = ev.Name
						entries, e := os.ReadDir(ev.Name)
						if e != nil {
							enableFallback()
						}
						for _, child := range entries {
							if child.IsDir() {
								enableFallback()
								break
							}
						}
					}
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
			if norm == ".." || strings.HasPrefix(norm, "../") {
				continue
			}
			dirty[norm] = struct{}{}
			if first.IsZero() {
				first = time.Now()
			}
			if time.Since(first) > 2*time.Second {
				flush()
				continue
			}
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
				timerC = timer.C
			}
		case _, ok := <-rw.watcher.Errors:
			if !ok {
				return
			}
			enableFallback()
			dirty[""] = struct{}{}
			flush()
		case <-fallback:
			dirty[""] = struct{}{}
			flush()
		case <-timerC:
			timerC = nil
			flush()
		}
	}
}
