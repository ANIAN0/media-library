package core

import (
	"context"
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// Readers hold a shared maintenance lease until all connections close.
// A second, exclusive writer lease covers enumeration as well as commits.
func lease(ctx context.Context, dir, name string, exclusive bool) (*os.File, error) {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(dir, name+".lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		if err = lockFile(f, exclusive); err == nil {
			return f, nil
		}
		if time.Now().After(deadline) {
			f.Close()
			return nil, NewError(ErrCodeBusy, ExitBusy, true, "retry", "索引正在使用，请稍后重试", err)
		}
		select {
		case <-ctx.Done():
			f.Close()
			return nil, ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// Rebuild creates a separate generation. The active database is never cleared.
// A current pointer avoids replacing SQLite files with live/stale WAL sidecars.
func (svc *Service) Rebuild(ctx context.Context, id string, progress func(IndexProgress)) (IndexReport, error) {
	var report IndexReport
	lib, err := svc.State.GetLibrary(ctx, id)
	if err != nil {
		return report, err
	}
	dir := LibraryCacheDir(svc.DataDir, lib.ID)
	guard, err := lease(ctx, dir, "maintenance", true)
	if err != nil {
		return report, err
	}
	defer guard.Close()
	old, err := activeIndexPath(dir)
	if err != nil {
		return report, err
	}
	discardAbandonedIndexes(dir, filepath.Base(old))
	name := "index-" + rand.Text() + ".sqlite"
	next := filepath.Join(dir, name)
	tmp := next + ".current"
	published := false
	defer func() {
		if !published {
			removeGeneration(next)
			os.Remove(tmp)
		}
	}()
	store, err := openDB(svc.DataDir, lib.ID, next)
	if err != nil {
		return report, err
	}
	report, err = store.ScanLibrary(ctx, lib, IndexOptions{}, progress)
	if err == nil && !report.Partial {
		var check string
		err = store.db.QueryRowContext(ctx, "PRAGMA quick_check").Scan(&check)
		if err == nil && check != "ok" {
			err = errors.New("新索引完整性检查失败")
		}
	}
	if closeErr := store.Close(); err == nil {
		err = closeErr
	}
	if err != nil || report.Partial {
		return report, err
	}
	if _, err = lib.CheckedPath(""); err != nil {
		return report, err
	}
	if err = os.WriteFile(tmp, []byte(name), 0600); err != nil {
		return report, err
	}
	if err = ctx.Err(); err != nil {
		return report, err
	}
	if err = os.Rename(tmp, filepath.Join(dir, "current")); err != nil {
		return report, err
	}
	published = true
	// Keep the last known-good generation until the new catalog is usable.
	current, err := openDB(svc.DataDir, lib.ID, next)
	if err == nil {
		err = current.syncMedia(ctx)
		current.Close()
	}
	if err != nil {
		pointer := filepath.Join(dir, "current")
		var restore error
		if filepath.Base(old) == "index.sqlite" {
			restore = os.Remove(pointer)
		} else {
			restore = os.WriteFile(tmp, []byte(filepath.Base(old)), 0600)
			if restore == nil {
				restore = os.Rename(tmp, pointer)
			}
		}
		if restore != nil {
			return report, errors.Join(err, restore)
		}
		published = false
		return report, err
	}
	removeGeneration(old)
	return report, nil
}
func activeIndexPath(dir string) (string, error) {
	b, err := os.ReadFile(filepath.Join(dir, "current"))
	if os.IsNotExist(err) {
		return filepath.Join(dir, "index.sqlite"), nil
	}
	if err != nil {
		return "", err
	}
	name := string(b)
	ok, _ := filepath.Match("index-*.sqlite", name)
	if !ok || !filepath.IsLocal(name) || filepath.Base(name) != name {
		return "", errors.New("索引代次无效")
	}
	return filepath.Join(dir, name), nil
}

// A killed rebuild cannot run deferred cleanup. Only reclaim generated files
// under the exclusive maintenance lease, after resolving the active pointer.
var generationFile = regexp.MustCompile(`^(index-[A-Z2-7]{26}\.sqlite)(?:-wal|-shm|-journal|\.current)?$`)

func discardAbandonedIndexes(dir, active string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		match := generationFile.FindStringSubmatch(entry.Name())
		if match == nil || strings.EqualFold(match[1], active) || !entry.Type().IsRegular() {
			continue
		}
		_ = os.Remove(filepath.Join(dir, entry.Name()))
	}
}

func removeGeneration(p string) {
	for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
		_ = os.Remove(p + suffix)
	}
}
