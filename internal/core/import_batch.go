package core

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
)

type ImportInput struct {
	Source string `json:"source"`
}

type ImportRequest struct {
	LibraryID string        `json:"libraryId"`
	Scope     string        `json:"scope"`
	RequestID string        `json:"requestId"`
	Dedup     string        `json:"dedup"`
	Items     []ImportInput `json:"items"`
}

// Serialize copy decisions per library. A retry after a crash rediscovers the
// published content even when the previous process never reached indexing.
func (s *Service) Import(ctx context.Context, req ImportRequest) ([]AssetResult, error) {
	if len(req.Items) == 0 || len(req.Items) > 256 || req.LibraryID == "" || req.Dedup != "" && req.Dedup != "folder" && req.Dedup != "name" {
		return nil, invalid("需要 libraryId、1–256 个文件及有效的 dedup")
	}
	scope, e := ValidateRelativePath(req.Scope)
	if e != nil {
		return nil, e
	}
	lib, idx, e := s.OpenIndex(ctx, req.LibraryID, true)
	if e != nil {
		return nil, e
	}
	defer idx.Close()
	dir, e := lib.CheckedPath(scope)
	if e != nil {
		return nil, e
	}
	if strings.HasPrefix(CanonicalRootKey(dir)+"/", CanonicalRootKey(s.DataDir)+"/") {
		return nil, invalid("不能导入到媒体库私有缓存")
	}
	for _, part := range strings.Split(scope, "/") {
		if ShouldIgnoreEntry(part) {
			return nil, invalid("目标目录不在索引范围内")
		}
	}
	lock, e := lease(ctx, LibraryCacheDir(s.DataDir, lib.ID), "import", true)
	if e != nil {
		return nil, e
	}
	defer lock.Close()
	dest, e := os.OpenRoot(dir)
	if e != nil {
		return nil, e
	}
	defer dest.Close()
	if req.RequestID != "" {
		raw, _ := json.Marshal(req)
		if e = s.claim(ctx, "import:"+lib.ID+":"+req.RequestID, fmt.Sprintf("%x", sha256.Sum256(raw))); e != nil {
			return nil, e
		}
	}
	entries, e := os.ReadDir(dir)
	if e != nil {
		return nil, e
	}
	bySize := map[int64][]string{}
	for _, entry := range entries {
		if _, ok := detectMediaKind(entry.Name()); !ok || ShouldIgnoreEntry(entry.Name()) {
			continue
		}
		if info, err := entry.Info(); err == nil && info.Mode().IsRegular() && !isReparsePoint(info) {
			bySize[info.Size()] = append(bySize[info.Size()], entry.Name())
		}
	}
	results := make([]AssetResult, len(req.Items))
	for i, in := range req.Items {
		r := AssetResult{LibraryID: lib.ID, Status: "error"}
		if req.RequestID != "" {
			// Replaying a completed slot must never create a second copy, even
			// when the source is gone or the destination was moved.
			var token string
			err := s.State.db.QueryRowContext(ctx, "SELECT value FROM meta WHERE key=?", importResultKey(lib.ID, req.RequestID, i)).Scan(&token)
			if err == nil {
				replay, e := idx.resolve(ctx, lib, AssetInput{LibraryID: lib.ID, FileRef: token}, "resolve", 0, &reverseLookup{})
				if e == nil {
					idx.linkResult(ctx, &replay)
					results[i] = replay
					continue
				}
				err = e
			}
			if !errors.Is(err, sql.ErrNoRows) {
				r.Error = AsError(err)
				results[i] = r
				continue
			}
		}
		rel, sum, err := s.copyAsset(ctx, lib, scope, dest, in.Source, req.Dedup, bySize, req.RequestID, i)
		if err != nil {
			r.Error = AsError(err)
		} else {
			r.RelPath = rel
			r.SHA256 = sum
			r.Status = "pending"
		}
		results[i] = r
	}
	pending := false
	for _, r := range results {
		if r.Status == "pending" {
			pending = true
			break
		}
	}
	if !pending {
		return results, nil
	}
	report, scanErr := idx.ScanLibrary(ctx, lib, IndexOptions{ScopeRel: scope, folderOnly: true}, nil)
	if scanErr == nil && report.Partial {
		scanErr = NewError(ErrCodePartial, ExitPartial, true, "rerun_index", "文件已复制，索引未完成，请核对后以原请求重试", nil)
	}
	for i, r := range results {
		if r.Status != "pending" {
			continue
		}
		err := scanErr
		if err == nil {
			var f FileRecord
			f, err = idx.indexedFile(ctx, r.RelPath)
			if err == nil {
				var result AssetResult
				result, err = lib.Describe(f)
				if err == nil && result.SHA256 != r.SHA256 {
					err = invalid("导入期间文件内容已变更")
				}
				if err == nil && req.RequestID != "" {
					err = s.claim(ctx, importResultKey(lib.ID, req.RequestID, i), result.FileRef)
				}
				if err == nil {
					idx.linkResult(ctx, &result)
					results[i] = result
					continue
				}
			}
		}
		results[i].Status = "error"
		results[i].Error = AsError(err)
	}
	return results, nil
}

func importResultKey(lib, request string, i int) string {
	return fmt.Sprintf("import-result:%s:%d:%s", lib, i, request)
}

func (s *Service) claim(ctx context.Context, key, value string) error {
	if _, e := s.State.db.ExecContext(ctx, "INSERT OR IGNORE INTO meta(key,value) VALUES(?,?)", key, value); e != nil {
		return e
	}
	var got string
	if e := s.State.db.QueryRowContext(ctx, "SELECT value FROM meta WHERE key=?", key).Scan(&got); e != nil {
		return e
	}
	if got != value {
		return NewError(ErrCodeRequestConflict, ExitInvalidArgument, false, "new_request_id", "请求 ID 已用于其他参数或内容", nil)
	}
	return nil
}

func (s *Service) copyAsset(ctx context.Context, lib Library, scope string, dest *os.Root, src, policy string, files map[int64][]string, request string, i int) (string, string, error) {
	if err := checkLocalPath(src); err != nil {
		return "", "", err
	}
	base := filepath.Base(src)
	info, err := os.Lstat(src)
	if err != nil {
		return "", "", err
	}
	if _, ok := detectMediaKind(base); !ok || !info.Mode().IsRegular() || ShouldIgnoreEntry(base) || ValidateSingleFilename(base) != nil {
		return "", "", invalid("需要支持的本地媒体文件")
	}
	sum, err := ComputeFileSHA256(src)
	if err != nil {
		return "", "", err
	}
	if request != "" {
		if err = s.claim(ctx, fmt.Sprintf("import-item:%s:%d:%s", lib.ID, i, request), sum); err != nil {
			return "", "", err
		}
	}
	ext := filepath.Ext(base)
	for _, name := range files[info.Size()] {
		if policy == "name" && name != base && !(strings.HasPrefix(name, strings.TrimSuffix(base, ext)+" (") && strings.HasSuffix(name, ")"+ext)) {
			continue
		}
		rel := path.Join(scope, name)
		abs, e := lib.CheckedPath(rel)
		if e != nil {
			return "", "", e
		}
		existing, e := ComputeFileSHA256(abs)
		if e != nil {
			return "", "", e
		}
		if existing == sum {
			return rel, sum, nil
		}
	}
	var published string
	if err = copyFileAtomic(ctx, src, dest, base, sum, &published); err != nil {
		return "", "", err
	}
	files[info.Size()] = append(files[info.Size()], published)
	return path.Join(scope, published), sum, nil
}
