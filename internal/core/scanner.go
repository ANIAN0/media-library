package core

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

const scanBatchSize = 256

var extToKind = map[string]string{
	".jpg":  KindImage,
	".jpeg": KindImage,
	".png":  KindImage,
	".webp": KindImage,
	".bmp":  KindImage,
	".gif":  KindGIF,
	".mp4":  KindVideo,
	".mov":  KindVideo,
	".m4v":  KindVideo,
	".webm": KindVideo,
	".mkv":  KindVideo,
}

func detectMediaKind(filename string) (string, bool) {
	ext := strings.ToLower(filepath.Ext(filename))
	kind, ok := extToKind[ext]
	return kind, ok
}

func stableID(prefix, key string) string {
	sum := sha256.Sum256([]byte(key))
	return prefix + hex.EncodeToString(sum[:8])
}

func fileVersion(size, mtimeNS int64) string {
	return strconv.FormatInt(size, 10) + ":" + strconv.FormatInt(mtimeNS, 10)
}

func parseSortTime(publishedAt string, mtimeNS int64) (int64, string) {
	if publishedAt != "" {
		for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02T15:04:05", "2006-01-02 15:04:05", "2006-01-02"} {
			if t, err := time.Parse(layout, publishedAt); err == nil {
				return t.UnixNano(), t.Format("2006-01-02 15:04")
			}
		}
	}
	t := time.Unix(0, mtimeNS).Local()
	return mtimeNS, t.Format("2006-01-02 15:04")
}

// ScanLibrary performs an iterative, cancellable, read-only scan of root (or scopeRel).
// Original files are never modified. Missing files are pruned only inside cleanly completed directories.
func (s *IndexStore) ScanLibrary(
	ctx context.Context,
	lib Library,
	opts IndexOptions,
	onProgress func(IndexProgress),
) (IndexReport, error) {
	if lib.State == "offline" {
		return IndexReport{}, NewError(ErrCodeRootOffline, ExitPathOrRegistry, true, "reconnect_root", "库根目录不可访问，已保留旧索引", nil)
	}
	startAbs, scopeRel, err := ResolveWithinRoot(lib.RootPath, opts.ScopeRel)
	if err != nil {
		return IndexReport{}, err
	}
	startInfo, err := os.Lstat(startAbs)
	if err != nil || !startInfo.IsDir() || isReparsePoint(startInfo) {
		return IndexReport{}, NewError(ErrCodePathInvalid, ExitPathOrRegistry, false, "check_scope", "扫描范围目录不存在或不可访问", err)
	}

	if opts.Rebuild {
		if scopeRel != "" {
			return IndexReport{}, NewError(ErrCodeInvalidArgument, ExitInvalidArgument, false, "omit_scope", "--rebuild 仅支持整库执行", nil)
		}
		if err := s.ClearAll(ctx); err != nil {
			return IndexReport{}, err
		}
	}

	report := IndexReport{
		LibraryID: lib.ID,
		ScopeRel:  scopeRel,
	}
	progress := IndexProgress{ScopeRel: scopeRel}
	lastEmit := time.Time{}
	emit := func(force bool, curFolder string) {
		if onProgress == nil {
			return
		}
		if !force && time.Since(lastEmit) < 250*time.Millisecond {
			return
		}
		lastEmit = time.Now()
		progress.CurrentFolder = curFolder
		onProgress(progress)
	}

	queue := []string{scopeRel}
	for len(queue) > 0 {
		select {
		case <-ctx.Done():
			report.Partial = true
			report.FinishedAt = nowISO()
			emit(true, "")
			return report, NewError(ErrCodeInterrupted, ExitInterrupted, true, "rerun_index", "扫描已中断，已提交目录已保留", ctx.Err())
		default:
		}

		curRel := queue[0]
		queue = queue[1:]
		curAbs, _, err := ResolveWithinRoot(lib.RootPath, curRel)
		if err != nil {
			report.Errors = append(report.Errors, err.Error())
			report.Partial = true
			progress.Errors++
			continue
		}

		entries, err := os.ReadDir(curAbs)
		if err != nil {
			report.Errors = append(report.Errors, fmt.Sprintf("读取目录失败 (%s): %v", curRel, err))
			report.Partial = true
			progress.Errors++
			continue
		}

		subDirs := make([]string, 0)
		dirFiles := make([]FileRecord, 0, len(entries))
		folderID := stableID("fld_", curRel)
		parentRel := ""
		if curRel != "" {
			parentRel = path.Dir(curRel)
			if parentRel == "." {
				parentRel = ""
			}
		}
		parentID := ""
		if curRel != "" {
			parentID = stableID("fld_", parentRel)
		}
		folderName := lib.Name
		if curRel != "" {
			folderName = path.Base(curRel)
		}
		dirClean := true

		for _, entry := range entries {
			name := entry.Name()
			if ShouldIgnoreEntry(name) {
				report.FilesSkipped++
				progress.FilesSkipped++
				continue
			}
			if name == ManifestFilename {
				continue
			}
			info, err := entry.Info()
			if err != nil {
				dirClean = false
				report.Errors = append(report.Errors, fmt.Sprintf("读取条目失败 (%s/%s): %v", curRel, name, err))
				progress.Errors++
				continue
			}
			if isReparsePoint(info) {
				report.FilesSkipped++
				progress.FilesSkipped++
				continue
			}
			entryRel := name
			if curRel != "" {
				entryRel = curRel + "/" + name
			}
			if info.IsDir() {
				subDirs = append(subDirs, entryRel)
				continue
			}
			if !info.Mode().IsRegular() {
				continue
			}
			kind, ok := detectMediaKind(name)
			if !ok {
				report.FilesSkipped++
				progress.FilesSkipped++
				continue
			}
			mtimeNS := info.ModTime().UnixNano()
			size := info.Size()
			dirFiles = append(dirFiles, FileRecord{
				ID:       stableID("fil_", entryRel),
				FolderID: folderID,
				RelPath:  entryRel,
				Name:     name,
				Kind:     kind,
				Size:     size,
				MtimeNS:  mtimeNS,
				Version:  fileVersion(size, mtimeNS),
			})
		}

		sort.Strings(subDirs)
		queue = append(queue, subDirs...)

		parsed, manifestWarnings := ParseManifestFile(curAbs, curRel)
		if parsed != nil {
			report.ManifestsParsed++
			progress.ManifestsParsed++
		}
		for _, w := range manifestWarnings {
			report.Errors = append(report.Errors, fmt.Sprintf("[%s] %s", curRel, w))
		}

		added, updated, removed, rev, err := s.commitFolder(ctx, folderID, parentID, curRel, folderName, dirFiles, parsed, dirClean)
		if err != nil {
			report.Errors = append(report.Errors, fmt.Sprintf("提交目录失败 (%s): %v", curRel, err))
			report.Partial = true
			progress.Errors++
			continue
		}

		report.Revision = rev
		report.FoldersVisited++
		report.FilesAdded += added
		report.FilesUpdated += updated
		report.FilesRemoved += removed
		progress.FoldersVisited++
		progress.FilesAdded += added
		progress.FilesUpdated += updated
		progress.FilesRemoved += removed

		emit(false, curRel)
	}

	report.FinishedAt = nowISO()
	progress.Done = true
	emit(true, "")
	return report, nil
}

func (s *IndexStore) commitFolder(
	ctx context.Context,
	folderID, parentID, relPath, folderName string,
	files []FileRecord,
	parsed *ParsedManifest,
	dirClean bool,
) (added, updated, removed int, revision int64, err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, 0, 0, 0, err
	}
	defer func() { _ = tx.Rollback() }()

	now := nowISO()
	status := "ok"
	if !dirClean {
		status = "partial"
	}
	if _, err = tx.ExecContext(ctx, `
		INSERT INTO folders(id, parent_id, rel_path, name, status, last_scanned_at)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(rel_path) DO UPDATE SET
			parent_id = excluded.parent_id,
			name = excluded.name,
			status = excluded.status,
			last_scanned_at = excluded.last_scanned_at
	`, folderID, parentID, relPath, folderName, status, now); err != nil {
		return 0, 0, 0, 0, err
	}

	existing := make(map[string]string)
	rows, err := tx.QueryContext(ctx, `SELECT rel_path, version FROM files WHERE folder_id = ?`, folderID)
	if err != nil {
		return 0, 0, 0, 0, err
	}
	for rows.Next() {
		var rp, ver string
		if err = rows.Scan(&rp, &ver); err != nil {
			_ = rows.Close()
			return 0, 0, 0, 0, err
		}
		existing[rp] = ver
	}
	_ = rows.Close()

	// Map manifest sha256 hints by filename.
	shaByFile := make(map[string]string)
	if parsed != nil {
		for _, a := range parsed.Assets {
			if a.SHA256 != "" {
				shaByFile[strings.ToLower(a.File)] = a.SHA256
			}
		}
	}

	seen := make(map[string]struct{}, len(files))
	fileByLowerName := make(map[string]FileRecord, len(files))
	for i := range files {
		f := &files[i]
		seen[f.RelPath] = struct{}{}
		if sha, ok := shaByFile[strings.ToLower(f.Name)]; ok {
			f.SHA256 = sha
		}
		fileByLowerName[strings.ToLower(f.Name)] = *f

		prevVer, ok := existing[f.RelPath]
		if !ok {
			added++
		} else if prevVer != f.Version {
			updated++
		} else {
			continue
		}

		if _, err = tx.ExecContext(ctx, `
			INSERT INTO files(id, folder_id, rel_path, name, kind, size, mtime_ns, version, sha256)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(rel_path) DO UPDATE SET
				folder_id = excluded.folder_id,
				name = excluded.name,
				kind = excluded.kind,
				size = excluded.size,
				mtime_ns = excluded.mtime_ns,
				version = excluded.version,
				sha256 = CASE WHEN excluded.sha256 != '' THEN excluded.sha256 ELSE files.sha256 END
		`, f.ID, f.FolderID, f.RelPath, f.Name, f.Kind, f.Size, f.MtimeNS, f.Version, f.SHA256); err != nil {
			return 0, 0, 0, 0, err
		}
	}

	if dirClean {
		for oldRel := range existing {
			if _, ok := seen[oldRel]; !ok {
				if _, err = tx.ExecContext(ctx, `DELETE FROM files WHERE rel_path = ?`, oldRel); err != nil {
					return 0, 0, 0, 0, err
				}
				removed++
			}
		}
	}

	postDeleted := false
	if parsed != nil {
		warnJSON, _ := json.Marshal(parsed.Post.Warnings)
		if _, err = tx.ExecContext(ctx, `
			INSERT INTO posts(
				rel_dir, platform, post_id, revision, author_id, author_name,
				title, text, published_at, url, state, warnings
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(rel_dir) DO UPDATE SET
				platform = excluded.platform,
				post_id = excluded.post_id,
				revision = excluded.revision,
				author_id = excluded.author_id,
				author_name = excluded.author_name,
				title = excluded.title,
				text = excluded.text,
				published_at = excluded.published_at,
				url = excluded.url,
				state = excluded.state,
				warnings = excluded.warnings
		`, relPath, parsed.Post.Platform, parsed.Post.PostID, parsed.Post.Revision,
			parsed.Post.AuthorID, parsed.Post.AuthorName, parsed.Post.Title,
			parsed.Post.Text, parsed.Post.PublishedAt, parsed.Post.URL,
			parsed.Post.State, string(warnJSON)); err != nil {
			return 0, 0, 0, 0, err
		}
	} else {
		if res, derr := tx.ExecContext(ctx, `DELETE FROM posts WHERE rel_dir = ?`, relPath); derr == nil {
			if n, _ := res.RowsAffected(); n > 0 {
				postDeleted = true
			}
		}
	}

	changed := added > 0 || updated > 0 || removed > 0 || postDeleted
	var existingCardCount int
	_ = tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM cards WHERE folder_path = ?`, relPath).Scan(&existingCardCount)
	if !changed && parsed == nil && existingCardCount == len(files) {
		revision = s.getRevisionTx(ctx, tx)
		if err = tx.Commit(); err != nil {
			return 0, 0, 0, 0, err
		}
		return 0, 0, 0, revision, nil
	}

	// Rebuild cards for this folder only (never affects sibling folders).
	if _, err = tx.ExecContext(ctx, `DELETE FROM cards WHERE folder_path = ?`, relPath); err != nil {
		return 0, 0, 0, 0, err
	}

	consumed := make(map[string]struct{})
	postPublished := ""
	postSearch := ""
	postTitle := ""
	postRelDir := ""
	if parsed != nil {
		postPublished = parsed.Post.PublishedAt
		postTitle = parsed.Post.Title
		postRelDir = relPath
		postSearch = strings.ToLower(strings.Join([]string{
			parsed.Post.AuthorName, parsed.Post.AuthorID, parsed.Post.Title, parsed.Post.Text, parsed.Post.Platform, parsed.Post.PostID,
		}, " "))
		// Paired still + motion cards first.
		for _, pair := range parsed.Pairs {
			still, okS := fileByLowerName[strings.ToLower(pair.StillFile)]
			motion, okM := fileByLowerName[strings.ToLower(pair.MotionFile)]
			if !okS || !okM {
				continue
			}
			consumed[strings.ToLower(still.Name)] = struct{}{}
			consumed[strings.ToLower(motion.Name)] = struct{}{}
			sortTime, dispTime := parseSortTime(postPublished, still.MtimeNS)
			title := still.Name
			if postTitle != "" {
				title = postTitle
			}
			blob := strings.ToLower(still.RelPath+" "+motion.Name) + " " + postSearch
			if _, err = tx.ExecContext(ctx, `
				INSERT INTO cards(
					id, card_kind, kind, title, rel_path, folder_path, sort_time, display_time,
					size, version, primary_rel, motion_rel, post_rel_dir, search_blob
				) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			`, stableID("crd_pair_", relPath+":"+pair.PairID), CardKindPair, still.Kind, title,
				still.RelPath, relPath, sortTime, dispTime, still.Size+motion.Size, still.Version,
				still.RelPath, motion.RelPath, postRelDir, blob); err != nil {
				return 0, 0, 0, 0, err
			}
		}
	}

	for _, f := range files {
		if _, skip := consumed[strings.ToLower(f.Name)]; skip {
			continue
		}
		cardKind := CardKindFile
		if parsed != nil {
			cardKind = CardKindPost
		}
		sortTime, dispTime := parseSortTime(postPublished, f.MtimeNS)
		title := f.Name
		if postTitle != "" {
			title = postTitle + " · " + f.Name
		}
		blob := strings.ToLower(f.RelPath+" "+f.Name) + " " + postSearch
		if _, err = tx.ExecContext(ctx, `
			INSERT INTO cards(
				id, card_kind, kind, title, rel_path, folder_path, sort_time, display_time,
				size, version, primary_rel, motion_rel, post_rel_dir, search_blob
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, '', ?, ?)
		`, stableID("crd_", f.RelPath), cardKind, f.Kind, title,
			f.RelPath, relPath, sortTime, dispTime, f.Size, f.Version,
			f.RelPath, postRelDir, blob); err != nil {
			return 0, 0, 0, 0, err
		}
	}

	revision, err = s.bumpRevisionTx(ctx, tx, now)
	if err != nil {
		return 0, 0, 0, 0, err
	}
	if err = tx.Commit(); err != nil {
		return 0, 0, 0, 0, err
	}
	return added, updated, removed, revision, nil
}

// ComputeFileSHA256 computes a streaming SHA-256 digest only when explicitly needed (e.g. export).
func ComputeFileSHA256(absPath string) (string, error) {
	f, err := os.Open(absPath)
	if err != nil {
		return "", err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || info.Mode()&fs.ModeType != 0 {
		return "", NewError(ErrCodePathInvalid, ExitPathOrRegistry, false, "check_file", "只能对普通文件计算摘要", err)
	}
	h := sha256.New()
	buf := make([]byte, 128*1024)
	for {
		n, rerr := f.Read(buf)
		if n > 0 {
			h.Write(buf[:n])
		}
		if rerr != nil {
			if errors.Is(rerr, io.EOF) {
				break
			}
			return "", rerr
		}
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
