package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
)

// A missing source stays recoverable. Only an untouched target may be replaced.
// This operation changes the catalog association, never the original files.
type LostMedia struct {
	Metadata
	LibraryID string `json:"libraryId"`
	RelPath   string `json:"relPath"`
	Version   string `json:"version"`
}

func (s *Service) recoverMedia(ctx context.Context, action string, r EditRequest) (EditResult, error) {
	var out EditResult
	tx, e := s.State.db.BeginTx(ctx, nil)
	if e != nil {
		return out, e
	}
	defer tx.Rollback()
	if action == "missing" {
		if e = tx.QueryRowContext(ctx, "SELECT revision FROM organization").Scan(&out.Revision); e != nil {
			return out, e
		}
		rows, e := tx.QueryContext(ctx, `SELECT a.id,a.lib,a.rel,a.version,a.added,a.rating,a.favorite,a.note,
 (SELECT json_group_array(tag) FROM media_tags WHERE media=a.id) FROM media a WHERE a.active=0 AND a.id>? AND (a.edited>0 OR EXISTS(SELECT 1 FROM media_tags WHERE media=a.id)) ORDER BY a.id LIMIT 161`, r.After)
		if e != nil {
			return out, e
		}
		defer rows.Close()
		for rows.Next() {
			if len(out.Missing) == 160 {
				out.Next = out.Missing[159].MediaID
				break
			}
			var x LostMedia
			var raw string
			if e = rows.Scan(&x.MediaID, &x.LibraryID, &x.RelPath, &x.Version, &x.Added, &x.Rating, &x.Favorite, &x.Note, &raw); e != nil {
				return out, e
			}
			if e = json.Unmarshal([]byte(raw), &x.TagIDs); e != nil {
				return out, e
			}
			out.Missing = append(out.Missing, x)
		}
		out.Count = len(out.Missing)
		return out, rows.Err()
	}
	if r.From == "" || r.To == "" || r.Revision == nil {
		return out, invalid("重关联需要 fromMediaId、toMediaId 和 metadataRevision")
	}
	// Read the target root with the same transaction to avoid re-entering the state connection.
	rev, e := beginEdit(ctx, tx, r.Revision)
	if e != nil {
		return out, e
	}
	var lib, rel, version, identity string
	e = tx.QueryRowContext(ctx, `SELECT lib,rel,version,identity FROM media WHERE id=? AND active=1 AND edited=0 AND lib IN (SELECT id FROM libraries) AND NOT EXISTS(SELECT 1 FROM media_tags WHERE media=?)`, r.To, r.To).Scan(&lib, &rel, &version, &identity)
	if e == sql.ErrNoRows {
		return out, conflict("目标已整理或不可用")
	}
	if e != nil {
		return out, e
	}
	var target Library
	if e = tx.QueryRowContext(ctx, "SELECT root_path,value FROM libraries JOIN meta ON key='root:'||libraries.id WHERE libraries.id=?", lib).Scan(&target.RootPath, &target.identity); e != nil {
		return out, conflict("目标库不存在或尚未确认")
	}
	abs, err := target.CheckedFile(FileRecord{RelPath: rel, Version: version})
	if err != nil {
		return out, err
	}
	stat, err := os.Lstat(abs)
	if err != nil {
		return out, err
	}
	actual, err := mediaFileIdentity(abs, stat)
	if err != nil || actual == "" || actual != identity {
		return out, conflict("目标文件身份变化，请刷新后重新选择")
	}
	if _, e = tx.ExecContext(ctx, "DELETE FROM media WHERE id=?", r.To); e != nil {
		return out, e
	}
	result, e := tx.ExecContext(ctx, `UPDATE media SET active=1,lib=?,rel=?,version=?,identity=?,edited=? WHERE id=? AND active=0`, lib, rel, version, identity, rev, r.From)
	if e != nil {
		return out, e
	}
	if n, _ := result.RowsAffected(); n != 1 {
		return out, conflict("原素材仍可用或不存在")
	}
	out.Count = 1
	out.Revision = rev
	return out, tx.Commit()
}
