package core

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"time"

	"modernc.org/sqlite"
)

const organizeSchema = `
CREATE TABLE IF NOT EXISTS organization(revision INTEGER NOT NULL);
INSERT INTO organization SELECT 0 WHERE NOT EXISTS(SELECT 1 FROM organization);
CREATE TABLE IF NOT EXISTS library_sync(lib TEXT PRIMARY KEY, stamp TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS media(
 id TEXT PRIMARY KEY,lib TEXT NOT NULL,rel TEXT NOT NULL,version TEXT NOT NULL,identity TEXT NOT NULL,
 active INTEGER NOT NULL,added INTEGER NOT NULL, favorite INTEGER NOT NULL DEFAULT 0,
 rating INTEGER NOT NULL DEFAULT 0,note TEXT NOT NULL DEFAULT '',edited INTEGER NOT NULL DEFAULT 0);
CREATE UNIQUE INDEX IF NOT EXISTS media_live ON media(lib,rel) WHERE active=1;
CREATE INDEX IF NOT EXISTS media_identity ON media(lib,identity,version);
CREATE INDEX IF NOT EXISTS media_history ON media(lib,rel,version);
CREATE TABLE IF NOT EXISTS catalog(id TEXT PRIMARY KEY,kind TEXT NOT NULL,doc TEXT NOT NULL,used INTEGER NOT NULL DEFAULT 0);
CREATE INDEX IF NOT EXISTS catalog_kind ON catalog(kind);
CREATE TABLE IF NOT EXISTS media_tags(media TEXT NOT NULL REFERENCES media(id),tag TEXT NOT NULL REFERENCES catalog(id),PRIMARY KEY(media,tag));
CREATE INDEX IF NOT EXISTS tag_media ON media_tags(tag,media);
CREATE TABLE IF NOT EXISTS edits(request TEXT PRIMARY KEY,signature TEXT NOT NULL,revision INTEGER NOT NULL,source TEXT NOT NULL,amount INTEGER NOT NULL,undone INTEGER DEFAULT 0);
CREATE TABLE IF NOT EXISTS edit_items(request TEXT NOT NULL,media TEXT NOT NULL,previous TEXT NOT NULL,PRIMARY KEY(request,media));
`

type Metadata struct {
	MediaID  string   `json:"mediaId"`
	TagIDs   []string `json:"tagIds"`
	Rating   int      `json:"rating"`
	Favorite bool     `json:"favorite"`
	Note     string   `json:"note,omitempty"`
	Added    int64    `json:"addedAtMs"`
}

const metadataColumns = `a.id,coalesce((SELECT json_group_array(tag) FROM org.media_tags WHERE media=a.id),'[]'),a.rating,a.favorite,a.note,a.added`
const mediaJoin = ` JOIN org.media a ON a.lib=? AND a.rel=f.rel_path AND a.version=f.version AND a.active=1
LEFT JOIN probes pr ON pr.rel=f.rel_path AND pr.version=f.version `

func conflict(msg string) error {
	return NewError(ErrCodeRequestConflict, ExitInvalidArgument, false, "refresh", msg, nil)
}
func missingEntry(msg string) error {
	return NewError(ErrCodeNotFound, ExitPathOrRegistry, false, "refresh", msg, nil)
}

// Keep the attachment private to a checked-out connection. Reconciliation writes
// only org, never the rebuildable index. A generation distinguishes rebuilds.
func (s *IndexStore) syncMedia(ctx context.Context) error {
	_, done, _, _, e := s.organization(ctx)
	if e == nil {
		done()
	}
	return e
}
func (s *IndexStore) organization(ctx context.Context) (*sql.Tx, func(), string, int64, error) {
	for attempt := 0; ; attempt++ {
		tx, done, stamp, rev, e := s.openOrganization(ctx)
		var se *sqlite.Error
		if !errors.As(e, &se) || se.Code()&255 != 5 {
			return tx, done, stamp, rev, e
		}
		if attempt >= 3 {
			return nil, nil, "", 0, NewError(ErrCodeBusy, ExitBusy, true, "retry", "媒体库正在更新", e)
		}
		select {
		case <-ctx.Done():
			return nil, nil, "", 0, ctx.Err()
		case <-time.After(time.Duration(25<<attempt) * time.Millisecond):
		}
	}
}
func (s *IndexStore) openOrganization(ctx context.Context) (*sql.Tx, func(), string, int64, error) {
	conn, e := s.db.Conn(ctx)
	if e != nil {
		return nil, nil, "", 0, e
	}
	if _, e = conn.ExecContext(ctx, "ATTACH DATABASE ? AS org", StateDBPath(s.dataDir)); e != nil {
		conn.Close()
		return nil, nil, "", 0, e
	}
	tx, e := conn.BeginTx(ctx, nil)
	closeAll := func() {
		if tx != nil {
			tx.Rollback()
		}
		if _, err := conn.ExecContext(context.Background(), "DETACH DATABASE org"); err != nil {
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		}
		conn.Close()
	}
	fail := func(err error) (*sql.Tx, func(), string, int64, error) { closeAll(); return nil, nil, "", 0, err }
	if e != nil {
		return fail(e)
	}
	var stamp, prior string
	var rev int64
	if e = tx.QueryRowContext(ctx, `SELECT (SELECT value FROM main.meta WHERE key='generation')||':'||(SELECT value FROM main.meta WHERE key='revision'),coalesce((SELECT stamp FROM org.library_sync WHERE lib=?),''),revision FROM org.organization`, s.libraryID).Scan(&stamp, &prior, &rev); e != nil {
		return fail(e)
	}
	if stamp != prior {
		// Retain missing records. Match moves only for unique volume/file identities
		// with unchanged version. A copied file or ambiguous hard link gets its own ID.
		const prepare = `
 CREATE TEMP TABLE incoming AS
 SELECT f.rel_path rel,f.version,coalesce(p.identity,'') identity
 FROM files f LEFT JOIN probes p ON p.rel=f.rel_path AND p.version=f.version
 WHERE EXISTS(SELECT 1 FROM cards c WHERE c.primary_rel=f.rel_path);
 CREATE UNIQUE INDEX temp.in_rel ON incoming(rel);
 CREATE INDEX temp.in_key ON incoming(identity,version);`
		if _, e = tx.ExecContext(ctx, prepare); e != nil {
			return fail(e)
		}
		if e = s.dropMovedPaths(ctx, tx); e != nil {
			return fail(e)
		}
		steps := []struct {
			q    string
			args []any
		}{
			{`INSERT OR REPLACE INTO org.library_sync(lib,stamp) VALUES(?,?)`, []any{s.libraryID, stamp}},
			{`UPDATE org.media AS a SET active=0 WHERE lib=? AND active=1 AND NOT EXISTS(SELECT 1 FROM incoming i WHERE i.rel=a.rel AND i.version=a.version AND (i.identity='' OR a.identity='' OR i.identity=a.identity))`, []any{s.libraryID}},
			{`UPDATE org.media AS a SET identity=i.identity FROM incoming i WHERE a.lib=? AND a.active=1 AND a.identity='' AND i.identity!='' AND a.rel=i.rel`, []any{s.libraryID}},
			{`UPDATE org.media AS a SET rel=i.rel,active=1 FROM incoming i WHERE a.lib=? AND a.active=0 AND i.identity!='' AND a.identity=i.identity AND a.version=i.version AND (SELECT count(*) FROM incoming WHERE identity=i.identity AND version=i.version)=1 AND (SELECT count(*) FROM org.media WHERE lib=a.lib AND identity=i.identity AND version=i.version)=1 AND NOT EXISTS(SELECT 1 FROM org.media WHERE lib=a.lib AND rel=i.rel AND active=1)`, []any{s.libraryID}},
			{`INSERT INTO org.media(id,lib,rel,version,identity,active,added) SELECT 'med_'||lower(hex(randomblob(16))),?,i.rel,i.version,i.identity,1,? FROM incoming i WHERE NOT EXISTS(SELECT 1 FROM org.media WHERE lib=? AND rel=i.rel AND active=1)`, []any{s.libraryID, time.Now().UnixMilli(), s.libraryID}},
			{"DROP TABLE temp.incoming", nil},
		}
		for _, step := range steps {
			if _, e = tx.ExecContext(ctx, step.q, step.args...); e != nil {
				return fail(e)
			}
		}
		if e = tx.Commit(); e != nil {
			return fail(e)
		}
		tx, e = conn.BeginTx(ctx, nil)
		if e != nil {
			return fail(e)
		}
		var matched bool
		if e = tx.QueryRowContext(ctx, `SELECT revision, (SELECT stamp FROM org.library_sync WHERE lib=?)=? AND (SELECT value FROM main.meta WHERE key='generation')||':'||(SELECT value FROM main.meta WHERE key='revision')=? FROM org.organization`, s.libraryID, stamp, stamp).Scan(&rev, &matched); e != nil {
			return fail(e)
		}
		if !matched {
			return fail(conflict("索引已变化，请刷新"))
		}
	}
	return tx, closeAll, fmt.Sprintf("%s/%d", stamp, rev), rev, nil
}

func (s *IndexStore) hydrate(ctx context.Context, c *Card) error {
	tx, done, _, _, e := s.organization(ctx)
	if e != nil {
		return e
	}
	defer done()
	var tags string
	e = tx.QueryRowContext(ctx, "SELECT "+metadataColumns+",coalesce(pr.width,0),coalesce(pr.height,0),coalesce(pr.duration,0) FROM files f "+mediaJoin+" WHERE f.rel_path=? AND f.version=?", s.libraryID, c.PrimaryFile.RelPath, c.PrimaryFile.Version).Scan(&c.MediaID, &tags, &c.Rating, &c.Favorite, &c.Note, &c.Added, &c.Width, &c.Height, &c.PrimaryFile.DurationS)
	if e != nil {
		return e
	}
	c.LibraryID = s.libraryID
	c.PrimaryFile.Width = c.Width
	c.PrimaryFile.Height = c.Height
	return json.Unmarshal([]byte(tags), &c.TagIDs)
}

// A destination scan may arrive before the source directory is reconciled.
// Ignore stale paths only when a single live file can be positively identified.
// Real hard links, inaccessible folders and disconnected roots stay ambiguous.
func (s *IndexStore) dropMovedPaths(ctx context.Context, tx *sql.Tx) error {
	rows, err := tx.QueryContext(ctx, `SELECT i.identity,i.version,i.rel FROM incoming i
 JOIN (SELECT identity,version FROM incoming WHERE identity!='' GROUP BY identity,version HAVING count(*)>1) dup
 USING(identity,version)`)
	if err != nil {
		return err
	}
	defer rows.Close()
	type key struct{ identity, version string }
	paths := map[key][]string{}
	for rows.Next() {
		var k key
		var rel string
		if err = rows.Scan(&k.identity, &k.version, &rel); err != nil {
			return err
		}
		paths[k] = append(paths[k], rel)
	}
	if err = rows.Err(); err != nil || len(paths) == 0 {
		return err
	}
	lib := Library{ID: s.libraryID}
	err = tx.QueryRowContext(ctx, `SELECT l.root_path,m.value FROM org.libraries l JOIN org.meta m ON m.key='root:'||l.id WHERE l.id=?`, s.libraryID).Scan(&lib.RootPath, &lib.identity)
	if err == sql.ErrNoRows {
		return nil
	}
	if err != nil {
		return err
	}
	if _, err = lib.CheckedPath(""); err != nil {
		return nil
	}
	for k, rels := range paths {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var stale []string
		live := 0
		for _, rel := range rels {
			path, e := lib.CheckedPath(rel)
			if errors.Is(e, os.ErrNotExist) {
				stale = append(stale, rel)
				continue
			}
			if e != nil {
				continue
			}
			info, e := os.Lstat(path)
			if e != nil || !info.Mode().IsRegular() || fileVersion(info.Size(), info.ModTime().UnixNano()) != k.version {
				continue
			}
			if id, e := mediaFileIdentity(path, info); e == nil && id == k.identity {
				live++
			}
		}
		if live != 1 || len(stale) != len(rels)-1 {
			continue
		}
		for _, rel := range stale {
			if _, err = tx.ExecContext(ctx, "DELETE FROM incoming WHERE rel=?", rel); err != nil {
				return err
			}
		}
	}
	return nil
}
