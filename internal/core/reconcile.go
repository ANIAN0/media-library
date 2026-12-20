package core

import (
	"context"
	"os"
)

// Only run after a complete enumeration. Recheck absent names before deleting
// derived rows: a concurrent rename may have put the path back already.
func missing(lib Library, rel string) bool {
	p, _, err := ResolveWithinRoot(lib.RootPath, rel)
	if err != nil {
		return false
	}
	_, err = os.Lstat(p)
	return os.IsNotExist(err)
}
func (s *IndexStore) finishPlain(ctx context.Context, lib Library, id, parent, rel, name string, seen map[string]bool) (int, int64, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, 0, err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `INSERT INTO folders(id,parent_id,rel_path,name,status,last_scanned_at) VALUES(?,?,?,?,'ok',?) ON CONFLICT(rel_path) DO UPDATE SET last_scanned_at=excluded.last_scanned_at,status='ok'`, id, parent, rel, name, nowISO()); err != nil {
		return 0, 0, err
	}
	rows, err := tx.QueryContext(ctx, "SELECT rel_path FROM files WHERE folder_id=?", id)
	if err != nil {
		return 0, 0, err
	}
	var gone []string
	for rows.Next() {
		var p string
		if err = rows.Scan(&p); err != nil {
			rows.Close()
			return 0, 0, err
		}
		if !seen[p] && missing(lib, p) {
			gone = append(gone, p)
		}
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return 0, 0, err
	}
	for _, p := range gone {
		if _, err = tx.ExecContext(ctx, "DELETE FROM cards WHERE id=?", stableID("crd_", p)); err != nil {
			return 0, 0, err
		}
		if _, err = tx.ExecContext(ctx, "DELETE FROM files WHERE rel_path=?", p); err != nil {
			return 0, 0, err
		}
	}
	rev, err := s.getRevisionTx(ctx, tx)
	if err != nil {
		return 0, 0, err
	}
	if len(gone) > 0 {
		if _, err = lib.CheckedPath(rel); err != nil {
			return 0, 0, err
		}
		rev, err = s.bumpRevisionTx(ctx, tx, nowISO())
		if err != nil {
			return 0, 0, err
		}
	}
	return len(gone), rev, tx.Commit()
}

func (s *IndexStore) pruneMissingFolders(ctx context.Context, lib Library, parent string, children []string) (int, int64, error) {
	live := map[string]bool{}
	for _, p := range children {
		live[p] = true
	}
	rows, err := s.db.QueryContext(ctx, "SELECT rel_path FROM folders WHERE parent_id=?", parent)
	if err != nil {
		return 0, 0, err
	}
	var gone []string
	for rows.Next() {
		var p string
		if err = rows.Scan(&p); err != nil {
			rows.Close()
			return 0, 0, err
		}
		if !live[p] && missing(lib, p) {
			gone = append(gone, p)
		}
	}
	rows.Close()
	if err = rows.Err(); err != nil || len(gone) == 0 {
		return 0, 0, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, 0, err
	}
	defer tx.Rollback()
	n := 0
	for _, p := range gone {
		if !missing(lib, p) {
			continue
		}
		for _, q := range []struct{ table, col string }{{"cards", "folder_path"}, {"files", "rel_path"}, {"posts", "rel_dir"}, {"manifest_keys", "rel_dir"}, {"post_assets", "rel_dir"}, {"folders", "rel_path"}} {
			// Under SQLite BINARY collation [p+"/",p+"0") is exactly the
			// descendant prefix. Use indexed ranges, not a table scan per directory.
			predicate := q.col + ">=? AND " + q.col + "<?"
			args := []any{p + "/", p + "0"}
			if q.table != "files" {
				predicate += " OR " + q.col + "=?"
				args = append(args, p)
			}
			res, e := tx.ExecContext(ctx, "DELETE FROM "+q.table+" WHERE "+predicate, args...)
			if e != nil {
				return 0, 0, e
			}
			if q.table == "files" {
				c, _ := res.RowsAffected()
				n += int(c)
			}
		}
	}
	if _, err = lib.CheckedPath(""); err != nil {
		return 0, 0, err
	}
	rev, err := s.bumpRevisionTx(ctx, tx, nowISO())
	if err != nil {
		return 0, 0, err
	}
	return n, rev, tx.Commit()
}
