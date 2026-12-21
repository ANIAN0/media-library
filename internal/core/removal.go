package core

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// SelectedFiles resolves the same cross-page selection as the organizer.
// Only the primary file and its explicit motion companion belong to a card.
func (s *Service) SelectedFiles(ctx context.Context, idx *IndexStore, lib Library, r EditRequest) ([]FileRecord, error) {
	if r.GridSnapshot == "" || idx.libraryID != lib.ID {
		return nil, conflict("请刷新后重新选择")
	}
	ids, _, _, err := s.selection(ctx, r, &EditResult{})
	if err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return nil, invalid("没有选中文件")
	}
	files, err := idx.selectionFiles(ctx, ids, r.GridSnapshot)
	if err != nil {
		return nil, err
	}
	for i, file := range files {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		files[i], err = lib.pinFile(file)
		if err != nil {
			return nil, fmt.Errorf("%s：%w", file.RelPath, err)
		}
	}
	return files, nil
}

// Read both halves of each pair in one snapshot, released before disk checks.
func (idx *IndexStore) selectionFiles(ctx context.Context, ids []string, snapshot string) ([]FileRecord, error) {
	raw, err := json.Marshal(ids)
	if err != nil {
		return nil, err
	}
	tx, done, stamp, _, err := idx.organization(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	if stamp != snapshot {
		return nil, conflict("索引已变化，请刷新后重新选择")
	}
	rows, err := tx.QueryContext(ctx, `SELECT a.id,
 f.id,f.rel_path,f.name,f.version,coalesce(p.identity,''),
 c.motion_rel,coalesce(m.id,''),coalesce(m.name,''),coalesce(m.version,''),coalesce(mp.identity,'')
 FROM json_each(?) j CROSS JOIN org.media a ON a.id=j.value AND a.lib=? AND a.active=1
 JOIN files f ON f.rel_path=a.rel AND f.version=a.version
 JOIN cards c ON c.primary_rel=f.rel_path
 LEFT JOIN probes p ON p.rel=f.rel_path AND p.version=f.version
 LEFT JOIN files m ON c.motion_rel<>'' AND m.rel_path=c.motion_rel
 LEFT JOIN probes mp ON mp.rel=m.rel_path AND mp.version=m.version
 ORDER BY f.rel_path`, string(raw), idx.libraryID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	seen := map[string]bool{}
	included := map[string]bool{}
	files := make([]FileRecord, 0, len(ids))
	for rows.Next() {
		var id string
		var f, m FileRecord
		if err = rows.Scan(&id, &f.ID, &f.RelPath, &f.Name, &f.Version, &f.identity, &m.RelPath, &m.ID, &m.Name, &m.Version, &m.identity); err != nil {
			return nil, err
		}
		if seen[id] || (m.RelPath != "" && m.ID == "") {
			return nil, conflict("素材或实况配对已变化，请刷新后重试")
		}
		seen[id] = true
		for _, file := range []FileRecord{f, m} {
			if file.RelPath != "" && !included[file.RelPath] {
				files = append(files, file)
				included[file.RelPath] = true
			}
		}
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	if len(seen) != len(ids) {
		return nil, conflict("部分素材已失效，请重新选择")
	}
	return files, nil
}

type FolderRemoval struct {
	Path     string
	Count    int
	identity string
	digest   string
}

// InspectFolder counts all entries, including hidden and unindexed files.
// Repeating it after confirmation detects changes to the proposed subtree.
func (s *Service) InspectFolder(ctx context.Context, lib Library, rel string) (FolderRemoval, error) {
	var out FolderRemoval
	norm, err := ValidateRelativePath(rel)
	if err != nil || norm == "" || norm != rel {
		return out, invalid("只能删除库内子文件夹")
	}
	abs, err := lib.CheckedPath(norm)
	if err != nil {
		return out, err
	}
	key := CanonicalRootKey(abs)
	contains := func(parent, child string) bool { return parent == child || strings.HasPrefix(child, parent+"/") }
	data := CanonicalRootKey(s.DataDir)
	if contains(key, data) || contains(data, key) {
		return out, invalid("不能删除媒体库应用数据目录")
	}
	libs, err := s.State.ListLibraries(ctx)
	if err != nil {
		return out, err
	}
	for _, other := range libs {
		if contains(key, CanonicalRootKey(other.RootPath)) {
			return out, invalid("文件夹包含已登记的媒体库，不能删除")
		}
	}
	out.Path = abs
	h := sha256.New()
	err = filepath.WalkDir(abs, func(p string, d os.DirEntry, e error) error {
		if e != nil {
			return e
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		info, e := d.Info()
		if e != nil {
			return e
		}
		if isReparsePoint(info) || (!info.IsDir() && !info.Mode().IsRegular()) {
			return invalid("包含链接或特殊文件，无法安全删除：" + p)
		}
		id, e := rootIdentity(p)
		if e != nil {
			return e
		}
		if p == abs {
			if !info.IsDir() || id == "" {
				return invalid("目标文件夹已变化")
			}
			out.identity = id
		}
		if !info.IsDir() {
			out.Count++
		}
		fmt.Fprintf(h, "%q %q %d %d %d\n", p, id, info.Mode(), info.Size(), info.ModTime().UnixNano())
		return nil
	})
	out.digest = string(h.Sum(nil))
	return out, err
}

func (f FolderRemoval) CheckedPath(lib Library, rel string) (string, error) {
	abs, err := lib.CheckedPath(rel)
	if err != nil {
		return "", err
	}
	id, err := rootIdentity(abs)
	if err != nil || abs != f.Path || id == "" || id != f.identity {
		return "", conflict("文件夹已变化，请重新选择")
	}
	return abs, nil
}
