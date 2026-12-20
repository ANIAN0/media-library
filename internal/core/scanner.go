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
	writer, err := lease(ctx, LibraryCacheDir(s.dataDir, lib.ID), "writer", true)
	if err != nil {
		return IndexReport{}, err
	}
	defer writer.Close()
	scopeRel, err := ValidateRelativePath(opts.ScopeRel)
	if err != nil {
		return IndexReport{}, err
	}
	startAbs, err := lib.CheckedPath(scopeRel)
	if err != nil {
		return IndexReport{}, err
	}
	startInfo, err := os.Lstat(startAbs)
	if err != nil || !startInfo.IsDir() || isReparsePoint(startInfo) {
		return IndexReport{}, NewError(ErrCodePathInvalid, ExitPathOrRegistry, false, "check_scope", "扫描范围目录不存在或不可访问", err)
	}

	if strings.HasPrefix(CanonicalRootKey(startAbs)+"/", CanonicalRootKey(s.dataDir)+"/") {
		return IndexReport{}, NewError(ErrCodePathInvalid, ExitPathOrRegistry, false, "check_scope", "不能扫描应用缓存", nil)
	}
	if opts.Rebuild {
		return IndexReport{}, NewError(ErrCodeInvalidArgument, ExitInvalidArgument, false, "rebuild", "请使用独立重建入口", nil)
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
		curAbs, err := lib.CheckedPath(curRel)
		if err != nil {
			report.Errors = append(report.Errors, err.Error())
			report.Partial = true
			progress.Errors++
			continue
		}

		dir, err := os.Open(curAbs)
		if err != nil {
			report.Errors = append(report.Errors, fmt.Sprintf("读取目录失败 (%s): %v", curRel, err))
			report.Partial = true
			progress.Errors++
			continue
		}

		subDirs := make([]string, 0)
		dirFiles := make([]FileRecord, 0, scanBatchSize)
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

		parsed, manifestWarnings := ParseManifestFile(curAbs, curRel)
		var prior int
		if err := s.db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM posts WHERE rel_dir=?)", curRel).Scan(&prior); err != nil {
			dir.Close()
			return report, err
		}
		plain := parsed == nil && prior == 0
		seenPlain := map[string]bool{}
		fail := func(e error) {
			dirClean = false
			report.Partial = true
			progress.Errors++
			report.Errors = append(report.Errors, e.Error())
		}
		for {
			if ctx.Err() != nil {
				dir.Close()
				return report, ctx.Err()
			}
			entries, readErr := dir.ReadDir(scanBatchSize)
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
					report.Partial = true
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
					if CanonicalRootKey(filepath.Join(curAbs, name)) == CanonicalRootKey(s.dataDir) {
						continue
					}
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
				identity, _ := mediaFileIdentity(filepath.Join(curAbs, name), info)
				dirFiles = append(dirFiles, FileRecord{
					identity: identity,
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

			if plain && len(dirFiles) > 0 {
				for _, f := range dirFiles {
					seenPlain[f.RelPath] = true
				}
				add, upd, _, rev, e := s.commitFolder(ctx, folderID, parentID, curRel, folderName, dirFiles, nil, false, true)
				if e != nil {
					fail(e)
					break
				}
				report.FilesAdded += add
				report.FilesUpdated += upd
				report.Revision = rev
				progress.FilesAdded += add
				progress.FilesUpdated += upd
				dirFiles = dirFiles[:0]
				emit(false, curRel)
			}
			if readErr != nil {
				if readErr != io.EOF {
					fail(readErr)
				}
				break
			}
		}
		dir.Close()
		sort.Strings(subDirs)
		if !opts.folderOnly {
			queue = append(queue, subDirs...)
		}

		if parsed != nil {
			files := make(map[string]FileRecord, len(dirFiles))
			for _, file := range dirFiles {
				files[strings.ToLower(file.Name)] = file
			}
			for _, a := range parsed.Assets {
				f, ok := files[strings.ToLower(a.File)]
				if !ok || f.Kind != a.Kind || (a.Bytes != 0 && a.Bytes != f.Size) {
					w := "附件缺失、类型或大小不符: " + a.File
					parsed.Post.Warnings = append(parsed.Post.Warnings, w)
					manifestWarnings = append(manifestWarnings, w)
					parsed.Post.State = "partial"
					delete(parsed.Pairs, a.PairID)
				}
			}
			report.ManifestsParsed++
			progress.ManifestsParsed++
		}
		for _, w := range manifestWarnings {
			report.Errors = append(report.Errors, fmt.Sprintf("[%s] %s", curRel, w))
		}

		if _, e := lib.CheckedPath(curRel); e != nil {
			fail(e)
			continue
		}
		if !dirClean {
			continue
		}
		// Incomplete directory reads must never prune files or rewrite associations.
		var added, updated, removed int
		var rev int64
		if plain {
			removed, rev, err = s.finishPlain(ctx, lib, folderID, parentID, curRel, folderName, seenPlain)
		} else {
			added, updated, removed, rev, err = s.commitFolder(ctx, folderID, parentID, curRel, folderName, dirFiles, parsed, true, false)
		}
		if err == nil {
			n, v, e := s.pruneMissingFolders(ctx, lib, folderID, subDirs)
			if e != nil {
				fail(e)
			} else {
				removed += n
				if v > rev {
					rev = v
				}
			}
		}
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

	if err := ctx.Err(); err != nil {
		return report, err
	}
	if !report.Partial && scopeRel == "" && !opts.folderOnly {
		if _, err = s.db.ExecContext(ctx, "UPDATE meta SET value=? WHERE key='last_indexed_at'", nowISO()); err != nil {
			return report, err
		}
	}
	// A staging rebuild has no maintenance guard and is only published later.
	if s.guard != nil {
		if err = s.syncMedia(ctx); err != nil {
			return report, err
		}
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
	batch bool,
) (added, updated, removed int, revision int64, err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, 0, 0, 0, err
	}
	defer func() { _ = tx.Rollback() }()

	now := nowISO()
	status := "ok"
	if batch {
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
	sqlText := "SELECT rel_path, version FROM files WHERE folder_id = ?"
	args := []any{folderID}
	if batch {
		sqlText += " AND rel_path IN (" + strings.Repeat("?,", len(files)-1) + "?)"
		for _, f := range files {
			args = append(args, f.RelPath)
		}
	}
	rows, err := tx.QueryContext(ctx, sqlText, args...)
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
	if err = rows.Err(); err != nil {
		return 0, 0, 0, 0, err
	}
	_ = rows.Close()

	members := map[string]RawManifestAsset{}
	if parsed != nil {
		for _, a := range parsed.Assets {
			members[strings.ToLower(a.File)] = a
		}
	}
	fingerprintChanged := false
	changedFiles := map[string]bool{}
	seen := make(map[string]struct{}, len(files))
	fileByLowerName := make(map[string]FileRecord, len(files))
	for i := range files {
		f := &files[i]
		seen[f.RelPath] = struct{}{}
		fileByLowerName[strings.ToLower(f.Name)] = *f

		probe, probeErr := tx.ExecContext(ctx, `INSERT INTO probes(rel,version,identity) VALUES(?,?,?) ON CONFLICT(rel) DO UPDATE SET version=excluded.version,identity=excluded.identity,width=NULL,height=NULL,duration=NULL WHERE version!=excluded.version OR (identity!=excluded.identity AND excluded.identity!='')`, f.RelPath, f.Version, f.identity)
		if probeErr != nil {
			return 0, 0, 0, 0, probeErr
		}
		if n, _ := probe.RowsAffected(); n > 0 {
			fingerprintChanged = true
		}
		prevVer, ok := existing[f.RelPath]
		if !ok {
			added++
		} else if prevVer != f.Version {
			updated++
		} else {
			continue
		}

		changedFiles[f.RelPath] = true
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
				sha256 = excluded.sha256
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

	fingerprint := ""
	if parsed != nil {
		payload, e := json.Marshal(parsed)
		if e != nil {
			return 0, 0, 0, 0, e
		}
		sum := sha256.Sum256(payload)
		fingerprint = hex.EncodeToString(sum[:])
	}
	if !fingerprintChanged && added+updated+removed == 0 {
		var old string
		if err = tx.QueryRowContext(ctx, "SELECT COALESCE((SELECT fingerprint FROM manifest_keys WHERE rel_dir=?),'')", relPath).Scan(&old); err != nil {
			return 0, 0, 0, 0, err
		}
		if old == fingerprint && (parsed != nil || batch) {
			revision, err = s.getRevisionTx(ctx, tx)
			if err != nil {
				return
			}
			err = tx.Commit()
			return
		}
	}
	if !batch {
		if _, err = tx.ExecContext(ctx, "DELETE FROM post_assets WHERE rel_dir=?", relPath); err != nil {
			return
		}
		if _, err = tx.ExecContext(ctx, "DELETE FROM manifest_keys WHERE rel_dir=?", relPath); err != nil {
			return
		}
		if parsed != nil {
			if _, err = tx.ExecContext(ctx, "INSERT INTO manifest_keys VALUES(?,?)", relPath, fingerprint); err != nil {
				return
			}
			for _, a := range parsed.Assets {
				if actual, ok := fileByLowerName[strings.ToLower(a.File)]; ok {
					a.File = actual.Name
				}
				if _, err = tx.ExecContext(ctx, "INSERT INTO post_assets VALUES(?,?,?,?,?,?,?,?,?,?)", relPath, a.File, a.AssetID, a.Version, a.Order, a.Kind, a.Bytes, a.SHA256, a.PairID, a.Role); err != nil {
					return
				}
			}
		}
	}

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
	} else if !batch {
		if _, err = tx.ExecContext(ctx, "DELETE FROM posts WHERE rel_dir=?", relPath); err != nil {
			return
		}
	}
	if !batch {
		// Rebuild cards for this folder only (never affects sibling folders).
		if _, err = tx.ExecContext(ctx, `DELETE FROM cards WHERE folder_path = ?`, relPath); err != nil {
			return 0, 0, 0, 0, err
		}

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
			parsed.Post.AuthorName, parsed.Post.AuthorID, parsed.Post.Title, parsed.Post.Platform, parsed.Post.PostID,
		}, " "))
		// Paired still + motion cards first.
		for _, pair := range parsed.Pairs {
			still, okS := fileByLowerName[strings.ToLower(pair.StillFile)]
			motion, okM := fileByLowerName[strings.ToLower(pair.MotionFile)]
			if !okS || !okM || still.Kind != KindImage || motion.Kind != KindVideo {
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
		if batch {
			if !changedFiles[f.RelPath] {
				continue
			}
			if _, err = tx.ExecContext(ctx, "DELETE FROM cards WHERE id=?", stableID("crd_", f.RelPath)); err != nil {
				return
			}
		}
		postPublished, postTitle, postSearch, postRelDir := postPublished, postTitle, postSearch, postRelDir
		a, member := members[strings.ToLower(f.Name)]
		member = member && a.Kind == f.Kind && (a.Bytes == 0 || a.Bytes == f.Size)
		if !member {
			postPublished, postTitle, postSearch, postRelDir = "", "", "", ""
		}
		cardKind := CardKindFile
		if member {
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
