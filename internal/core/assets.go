package core

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"image"
	"mime"
	"os"
	"path"
	"strings"
)

func invalid(msg string) error {
	return NewError(ErrCodeInvalidArgument, ExitInvalidArgument, false, "check_params", msg, nil)
}

type AssetInput struct {
	Size      *int64 `json:"size,omitempty"`
	MediaID   string `json:"mediaId,omitempty"`
	LibraryID string `json:"libraryId"`
	RelPath   string `json:"relPath,omitempty"`
	FileRef   string `json:"fileRef,omitempty"`
	SHA256    string `json:"sha256,omitempty"`
	Platform  string `json:"platform,omitempty"`
	PostID    string `json:"postId,omitempty"`
	AssetID   string `json:"assetId,omitempty"`
	Version   string `json:"version,omitempty"`
}

type AssetResult struct {
	MediaID   string `json:"mediaId,omitempty"`
	LibraryID string `json:"libraryId"`
	Status    string `json:"status"`
	FileRecord
	MIME       string   `json:"mime,omitempty"`
	Path       string   `json:"path,omitempty"`
	Candidates []string `json:"candidates,omitempty"`
	Error      *Error   `json:"error,omitempty"`
}

// A portable snapshot, never a permission to read a path. Revalidate against
// the registered root and actual content even if a caller supplies a token.
type snapshot struct {
	Library, Rel, Sum, Identity string
	Size                        int64
}

func (lib Library) Describe(f FileRecord) (AssetResult, error) {
	abs, err := lib.CheckedFile(f)
	if err != nil {
		return AssetResult{}, err
	}
	identity, err := rootIdentity(abs)
	if err != nil {
		return AssetResult{}, err
	}
	f.SHA256, err = ComputeFileSHA256(abs)
	if err != nil {
		return AssetResult{}, err
	}
	typ := mime.TypeByExtension(strings.ToLower(path.Ext(f.RelPath)))
	if f.Kind != KindVideo {
		if in, e := os.Open(abs); e == nil {
			if cfg, format, e := image.DecodeConfig(in); e == nil {
				f.Width, f.Height = cfg.Width, cfg.Height
				typ = "image/" + format
			}
			in.Close()
		}
	}
	if _, err = lib.CheckedFile(f); err != nil {
		return AssetResult{}, err
	}
	if after, e := rootIdentity(abs); e != nil || after != identity {
		return AssetResult{}, NewError(ErrCodePathInvalid, ExitPathOrRegistry, true, "retry", "读取期间文件已替换", e)
	}
	b, _ := json.Marshal(snapshot{lib.ID, f.RelPath, f.SHA256, identity, f.Size})
	f.FileRef = "v1." + base64.RawURLEncoding.EncodeToString(b)
	return AssetResult{LibraryID: lib.ID, FileRecord: f, Status: "available", MIME: typ, Path: abs}, nil
}

func unpack(ref string) (snapshot, error) {
	var snap snapshot
	b, e := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(ref, "v1."))
	if !strings.HasPrefix(ref, "v1.") || e != nil || json.Unmarshal(b, &snap) != nil || snap.Rel == "" || snap.Size < 0 || snap.Sum == "" {
		return snap, invalid("无效 fileRef")
	}
	return snap, nil
}

// Target resolves the manifest attachment, including a paired motion file.
// A whole post opens its folder. A duplicate identifier is never guessed.
func (s *IndexStore) Target(ctx context.Context, in AssetInput) (string, error) {
	if in.PostID != "" && in.Platform == "" || in.PostID == "" && in.AssetID == "" {
		return "", invalid("需要 platform + postId 或 assetId")
	}
	q := `SELECT DISTINCT p.rel_dir`
	if in.AssetID != "" {
		q += ", f.name"
	}
	q += ` FROM posts p`
	if in.AssetID != "" {
		q += ` JOIN post_assets a ON a.rel_dir=p.rel_dir
 JOIN files f ON f.rel_path=CASE WHEN p.rel_dir='' THEN a.file ELSE p.rel_dir||'/'||a.file END
 AND f.kind=a.kind AND (a.bytes=0 OR f.size=a.bytes)`
	}
	q += " WHERE 1=1"
	var args []any
	for _, filter := range []struct{ col, val string }{{"p.platform", in.Platform}, {"p.post_id", in.PostID}, {"a.asset_id", in.AssetID}} {
		if filter.val != "" {
			q += " AND " + filter.col + "=?"
			args = append(args, filter.val)
		}
	}
	rows, e := s.db.QueryContext(ctx, q+" LIMIT 2", args...)
	if e != nil {
		return "", e
	}
	defer rows.Close()
	var dir, name string
	if !rows.Next() {
		if rows.Err() != nil {
			return "", rows.Err()
		}
		return "", NewError(ErrCodeNotFound, ExitPathOrRegistry, false, "run_index", "未找到作品或附件", nil)
	}
	if in.AssetID != "" {
		e = rows.Scan(&dir, &name)
	} else {
		e = rows.Scan(&dir)
	}
	if e != nil {
		return "", e
	}
	if rows.Next() {
		return "", NewError(ErrCodeRequestConflict, ExitInvalidArgument, false, "refine_target", "目标不唯一，请补充来源或使用相对路径", nil)
	}
	if name != "" {
		dir = path.Join(dir, name)
	}
	return dir, rows.Err()
}

// File batches need neither full post text nor the sibling list.
func (s *IndexStore) indexedFile(ctx context.Context, rel string) (FileRecord, error) {
	var f FileRecord
	err := s.db.QueryRowContext(ctx, `SELECT f.id,f.folder_id,f.rel_path,f.name,f.kind,f.size,f.mtime_ns,f.version,COALESCE(a.asset_id,''),coalesce(pr.identity,'')
 FROM files f JOIN folders d ON d.id=f.folder_id
 LEFT JOIN probes pr ON pr.rel=f.rel_path AND pr.version=f.version
 LEFT JOIN post_assets a ON a.rel_dir=d.rel_path AND a.file=f.name AND a.kind=f.kind AND (a.bytes=0 OR a.bytes=f.size)
 WHERE f.rel_path=?`, rel).Scan(&f.ID, &f.FolderID, &f.RelPath, &f.Name, &f.Kind, &f.Size, &f.MtimeNS, &f.Version, &f.AssetID, &f.identity)
	return f, err
}

func (s *IndexStore) resolve(ctx context.Context, lib Library, in AssetInput, mode string, edge int, lookup *reverseLookup) (AssetResult, error) {
	r := AssetResult{LibraryID: lib.ID, Status: "missing"}
	if in.Size != nil && (*in.Size < 0 || mode != "locate" || in.SHA256 == "" || in.FileRef != "" || in.RelPath != "" || in.MediaID != "" || in.AssetID != "") {
		return r, invalid("size 仅用于按摘要定位，必须为非负字节数")
	}
	if in.MediaID != "" {
		if in.RelPath != "" || in.FileRef != "" || in.AssetID != "" {
			return r, invalid("mediaId 不能与其他定位方式混用")
		}
		page, e := s.QueryCards(ctx, QueryParams{Filter: &Rule{Field: "mediaId", Op: "eq", Value: in.MediaID}, Limit: 1})
		if e != nil {
			return r, e
		}
		if len(page.Items) == 0 {
			return r, nil
		}
		in.RelPath = page.Items[0].PrimaryFile.RelPath
	}
	var snap snapshot
	var err error
	if in.FileRef != "" {
		snap, err = unpack(in.FileRef)
		if err != nil || snap.Library != lib.ID || in.SHA256 != "" && !strings.EqualFold(in.SHA256, snap.Sum) {
			return r, invalid("fileRef 与媒体库或摘要不匹配")
		}
		in.SHA256 = snap.Sum
		if in.RelPath == "" {
			in.RelPath = snap.Rel
		}
	}
	if in.AssetID != "" || in.PostID != "" || in.Platform != "" {
		if in.AssetID == "" || in.RelPath != "" {
			return r, invalid("请指定单个附件 assetId，不能混用路径")
		}
		in.RelPath, err = s.Target(ctx, in)
		if err != nil {
			return r, err
		}
	}
	in.SHA256 = strings.ToLower(in.SHA256)
	if in.SHA256 != "" {
		if _, e := hex.DecodeString(in.SHA256); e != nil || len(in.SHA256) != 64 {
			return r, invalid("无效 sha256")
		}
	}
	if in.RelPath == "" && in.SHA256 == "" {
		return r, invalid("需要 relPath、fileRef、assetId 或 sha256")
	}
	if mode == "locate" && in.SHA256 == "" {
		return r, invalid("locate 需要 fileRef 或 sha256")
	}
	if in.RelPath != "" {
		rel, e := ValidateRelativePath(in.RelPath)
		if e != nil {
			return r, e
		}
		if rel == "" {
			return r, invalid("需要文件路径")
		}
		r.RelPath = rel
		f, e := s.indexedFile(ctx, rel)
		if e != nil && !errors.Is(e, sql.ErrNoRows) {
			return r, e
		}
		if e == nil {

			abs, check := lib.CheckedFile(f)
			if check == nil {
				if in.Version != "" && in.Version != f.Version {
					r.Status = "modified"
					return r, nil
				}
				if mode == "thumbnail" && in.SHA256 == "" {
					return s.thumbnail(lib, f, abs, edge)
				}
				current, e := lib.Describe(f)
				if e != nil {
					return r, e
				}
				if in.SHA256 == "" || current.SHA256 == in.SHA256 {
					if in.FileRef != "" {
						found, _ := unpack(current.FileRef)
						if found.Identity != snap.Identity {
							r.Status = "ambiguous"
							r.Candidates = []string{rel}
							return r, nil
						}
						current.FileRef = in.FileRef
					}
					if mode == "thumbnail" {
						return s.thumbnail(lib, current.FileRecord, abs, edge)
					}
					if mode != "locate" {
						return current, nil
					}
				} else {
					r.Status = "modified"
				}
			} else if !errors.Is(check, os.ErrNotExist) {
				if _, e = lib.CheckedPath(rel); e != nil {
					return r, e
				}
				r.Status = "modified"
			}
		}
		if in.SHA256 == "" || r.Status == "modified" && mode != "locate" {
			return r, nil
		}
	}
	// Only a missing path or an explicit lookup requires a reverse search.
	if in.FileRef == "" && !lookup.scanned {
		lookup.scanned = true
		lookup.err = s.findContent(ctx, lib, in.Size, lookup.matches)
	} else if in.FileRef != "" && !lookup.scanned {
		matches := map[string][]string{in.SHA256: nil}
		if e := s.findContent(ctx, lib, &snap.Size, matches); e != nil {
			return r, e
		}
		r.Candidates = matches[in.SHA256]
	}
	if lookup.scanned {
		if lookup.err != nil {
			return r, lookup.err
		}
		r.Candidates = lookup.matches[in.SHA256]
	}
	if len(r.Candidates) == 0 {
		return r, nil
	}
	if len(r.Candidates) > 1 || r.Status == "modified" {
		r.Status = "ambiguous"
		return r, nil
	}
	f, e := s.indexedFile(ctx, r.Candidates[0])
	if e != nil {
		return r, e
	}
	match, e := lib.Describe(f)
	if e != nil {
		return r, e
	}
	if match.SHA256 != in.SHA256 {
		return r, NewError(ErrCodePathInvalid, ExitPathOrRegistry, true, "retry", "查找期间文件变化", nil)
	}
	if in.FileRef != "" {
		found, _ := unpack(match.FileRef)
		if snap.Identity != found.Identity {
			r.Status = "ambiguous"
			return r, nil
		}
		match.FileRef = in.FileRef
	}
	if in.RelPath != "" && in.RelPath != match.RelPath {
		match.Status = "moved"
	}
	if mode == "thumbnail" {
		thumb, e := s.thumbnail(lib, match.FileRecord, match.Path, edge)
		thumb.Status = match.Status
		return thumb, e
	}
	return match, nil
}

func (s *IndexStore) thumbnail(lib Library, f FileRecord, abs string, edge int) (AssetResult, error) {
	cache := NewThumbCache(s.dataDir, lib.ID)
	version := f.Version
	if f.SHA256 != "" {
		version += ":" + f.SHA256
	}
	dst, e := cache.GetOrCreate(abs, f.ID, version, f.Kind, edge)
	if e != nil {
		return AssetResult{}, e
	}
	if _, e = lib.CheckedFile(f); e != nil {
		return AssetResult{}, e
	}
	return AssetResult{LibraryID: lib.ID, FileRecord: f, Status: "available", Path: dst, MIME: mime.TypeByExtension(path.Ext(dst))}, nil
}

func (s *Service) Batch(ctx context.Context, mode string, items []AssetInput, edge int) []AssetResult {
	out := make([]AssetResult, len(items))
	groups := map[string][]int{}
	for i, in := range items {
		groups[in.LibraryID] = append(groups[in.LibraryID], i)
	}
	for id, indices := range groups {
		lib, idx, err := s.OpenIndex(ctx, id, false)
		lookups := map[int64]*reverseLookup{}
		bySize := func(in AssetInput) *reverseLookup {
			key := int64(-1)
			if in.Size != nil {
				key = *in.Size
			}
			if lookups[key] == nil {
				lookups[key] = &reverseLookup{matches: make(map[string][]string)}
			}
			return lookups[key]
		}
		for _, i := range indices {
			in := items[i]
			lookup := bySize(in)
			if in.FileRef != "" {
				snap, _ := unpack(in.FileRef)
				lookup.matches[snap.Sum] = nil
			} else if in.SHA256 != "" {
				lookup.matches[strings.ToLower(in.SHA256)] = nil
			}
		}
		for _, i := range indices {
			if lib.State == "offline" || err != nil && AsError(err).Code == ErrCodeRootOffline {
				out[i] = AssetResult{LibraryID: id, Status: "offline"}
				continue
			}
			e := err
			if e == nil {
				out[i], e = idx.resolve(ctx, lib, items[i], mode, edge, bySize(items[i]))
				if e == nil && out[i].RelPath != "" && mode != "thumbnail" && (out[i].Status == "available" || out[i].Status == "moved") {
					idx.linkResult(ctx, &out[i])
				}
			}
			if e != nil {
				out[i] = AssetResult{LibraryID: id, Status: "error", Error: AsError(e)}
			}
		}
		if idx != nil {
			idx.Close()
		}
	}
	return out
}

func (s *IndexStore) linkResult(ctx context.Context, r *AssetResult) {
	if r.RelPath == "" {
		return
	}
	tx, done, _, _, e := s.organization(ctx)
	if e != nil {
		return
	}
	defer done()
	_ = tx.QueryRowContext(ctx, `SELECT a.id FROM files f JOIN cards c ON c.primary_rel=f.rel_path OR c.motion_rel=f.rel_path JOIN org.media a ON a.lib=? AND a.rel=c.primary_rel AND a.active=1 WHERE f.rel_path=? AND f.version=? LIMIT 1`, s.libraryID, r.RelPath, r.Version).Scan(&r.MediaID)
}

// A batch of digest-only lookups streams the library once. Remember only
// requested matches, never every hash or file in the library.
type reverseLookup struct {
	matches map[string][]string
	scanned bool
	err     error
}

func (s *IndexStore) findContent(ctx context.Context, lib Library, size *int64, matches map[string][]string) error {
	q := "SELECT id,folder_id,rel_path,name,kind,size,mtime_ns,version FROM files"
	var args []any
	if size != nil {
		q += " WHERE size=?"
		args = append(args, *size)
	}
	rows, e := s.db.QueryContext(ctx, q+" ORDER BY rel_path", args...)
	if e != nil {
		return e
	}
	defer rows.Close()

	for rows.Next() {
		var f FileRecord
		if e = rows.Scan(&f.ID, &f.FolderID, &f.RelPath, &f.Name, &f.Kind, &f.Size, &f.MtimeNS, &f.Version); e != nil {
			return e
		}
		abs, e := lib.CheckedFile(f)
		if errors.Is(e, os.ErrNotExist) {
			continue
		}
		if e != nil {
			return e
		}
		sum, e := ComputeFileSHA256(abs)
		if e != nil {
			return e
		}
		if _, wanted := matches[sum]; !wanted {
			continue
		}
		if _, e = lib.CheckedFile(f); e != nil {
			return e
		}

		matches[sum] = append(matches[sum], f.RelPath)
	}
	return rows.Err()
}

// DeletionTarget pins the indexed file identity across the confirmation dialog.
func (s *IndexStore) DeletionTarget(ctx context.Context, lib Library, shown FileRecord) (FileRecord, error) {
	if lib.ID != s.libraryID {
		return FileRecord{}, invalid("媒体库已切换")
	}
	f, err := s.indexedFile(ctx, shown.RelPath)
	if err != nil || f.ID != shown.ID || f.Version != shown.Version {
		return FileRecord{}, invalid("文件已变化，请刷新索引后重试")
	}
	return lib.pinFile(f)
}

func (lib Library) pinFile(f FileRecord) (FileRecord, error) {
	abs, err := lib.CheckedFile(f)
	if err != nil {
		return FileRecord{}, err
	}
	if f.identity == "" {
		info, err := os.Lstat(abs)
		if err != nil {
			return FileRecord{}, err
		}
		f.identity, err = mediaFileIdentity(abs, info)
		if err != nil || f.identity == "" {
			return FileRecord{}, invalid("无法确认文件身份，请刷新索引后重试")
		}
	}
	return f, nil
}
