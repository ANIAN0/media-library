package core

import (
	"context"
	"database/sql"
	"os"
	"strconv"

	_ "modernc.org/sqlite"
)

// IndexStore manages one library's rebuildable index.sqlite (WAL, short transactions).
type IndexStore struct {
	dataDir   string
	libraryID string
	dbPath    string
	db        *sql.DB
}

// OpenIndexStore opens or initializes cache/<libraryID>/index.sqlite.
// When create is false and the DB does not yet exist, returns ErrCodeIndexNotReady.
func OpenIndexStore(dataDir, libraryID string, create bool) (*IndexStore, error) {
	dir := LibraryCacheDir(dataDir, libraryID)
	dbPath := IndexDBPath(dataDir, libraryID)
	if !create {
		if _, err := os.Stat(dbPath); os.IsNotExist(err) {
			return nil, NewError(ErrCodeIndexNotReady, ExitIndexNotReady, false, "run_index", "该媒体库尚未建立索引，请先执行 index", nil)
		}
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, NewError(ErrCodeInternal, ExitInternal, false, "check_disk", "无法创建索引缓存目录", err)
	}
	db, err := sql.Open("sqlite", dbPath+"?_pragma=busy_timeout(3000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)")
	if err != nil {
		return nil, NewError(ErrCodeInternal, ExitInternal, false, "check_disk", "无法打开索引数据库", err)
	}
	db.SetMaxOpenConns(1)
	s := &IndexStore{
		dataDir:   dataDir,
		libraryID: libraryID,
		dbPath:    dbPath,
		db:        db,
	}
	if err := s.migrate(); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

// Close closes the index database connection.
func (s *IndexStore) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

func (s *IndexStore) migrate() error {
	const schema = `
CREATE TABLE IF NOT EXISTS meta (
	key   TEXT PRIMARY KEY,
	value TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS folders (
	id              TEXT PRIMARY KEY,
	parent_id       TEXT NOT NULL,
	rel_path        TEXT NOT NULL UNIQUE,
	name            TEXT NOT NULL,
	status          TEXT NOT NULL,
	last_scanned_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_folders_parent ON folders(parent_id, name);

CREATE TABLE IF NOT EXISTS files (
	id         TEXT PRIMARY KEY,
	folder_id  TEXT NOT NULL,
	rel_path   TEXT NOT NULL UNIQUE,
	name       TEXT NOT NULL,
	kind       TEXT NOT NULL,
	size       INTEGER NOT NULL,
	mtime_ns   INTEGER NOT NULL,
	version    TEXT NOT NULL,
	width      INTEGER NOT NULL DEFAULT 0,
	height     INTEGER NOT NULL DEFAULT 0,
	duration_s REAL NOT NULL DEFAULT 0,
	sha256     TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_files_folder ON files(folder_id, name);

CREATE TABLE IF NOT EXISTS posts (
	rel_dir      TEXT PRIMARY KEY,
	platform     TEXT NOT NULL,
	post_id      TEXT NOT NULL,
	revision     INTEGER NOT NULL,
	author_id    TEXT NOT NULL,
	author_name  TEXT NOT NULL DEFAULT '',
	title        TEXT NOT NULL DEFAULT '',
	text         TEXT NOT NULL DEFAULT '',
	published_at TEXT NOT NULL DEFAULT '',
	url          TEXT NOT NULL DEFAULT '',
	state        TEXT NOT NULL,
	warnings     TEXT NOT NULL DEFAULT ''
);

CREATE TABLE IF NOT EXISTS cards (
	id             TEXT PRIMARY KEY,
	card_kind      TEXT NOT NULL,
	kind           TEXT NOT NULL,
	title          TEXT NOT NULL,
	rel_path       TEXT NOT NULL,
	folder_path    TEXT NOT NULL,
	sort_time      INTEGER NOT NULL,
	display_time   TEXT NOT NULL,
	size           INTEGER NOT NULL,
	version        TEXT NOT NULL,
	width          INTEGER NOT NULL DEFAULT 0,
	height         INTEGER NOT NULL DEFAULT 0,
	primary_rel    TEXT NOT NULL,
	motion_rel     TEXT NOT NULL DEFAULT '',
	post_rel_dir   TEXT NOT NULL DEFAULT '',
	search_blob    TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_cards_sort ON cards(sort_time DESC, id DESC);
CREATE INDEX IF NOT EXISTS idx_cards_kind_sort ON cards(kind, sort_time DESC, id DESC);
CREATE INDEX IF NOT EXISTS idx_cards_folder_sort ON cards(folder_path, sort_time DESC, id DESC);
`
	if _, err := s.db.Exec(schema); err != nil {
		return NewError(ErrCodeInternal, ExitInternal, false, "check_disk", "初始化索引结构失败", err)
	}
	var existing string
	err := s.db.QueryRow(`SELECT value FROM meta WHERE key = 'format_version'`).Scan(&existing)
	if err == sql.ErrNoRows {
		_, err = s.db.Exec(`INSERT INTO meta(key, value) VALUES ('format_version', '1'), ('revision', '0'), ('last_indexed_at', '')`)
		if err != nil {
			return NewError(ErrCodeInternal, ExitInternal, false, "check_disk", "写入索引元数据失败", err)
		}
		return nil
	}
	if err != nil {
		return NewError(ErrCodeInternal, ExitInternal, false, "check_disk", "读取索引元数据失败", err)
	}
	if existing != "1" {
		return NewError(ErrCodeFormatMismatch, ExitIndexNotReady, false, "rebuild_index", "索引格式版本不兼容，请执行重建", nil)
	}
	return nil
}

// ClearAll wipes derived index rows for an explicit full rebuild.
// Never touches state.sqlite or original media files.
func (s *IndexStore) ClearAll(ctx context.Context) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, stmt := range []string{
		`DELETE FROM cards`,
		`DELETE FROM posts`,
		`DELETE FROM files`,
		`DELETE FROM folders`,
		`UPDATE meta SET value = '0' WHERE key = 'revision'`,
		`UPDATE meta SET value = '' WHERE key = 'last_indexed_at'`,
	} {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// DataVersion returns SQLite PRAGMA data_version to detect cross-process writes cheaply.
func (s *IndexStore) DataVersion(ctx context.Context) (int64, error) {
	var v int64
	if err := s.db.QueryRowContext(ctx, `PRAGMA data_version`).Scan(&v); err != nil {
		return 0, err
	}
	return v, nil
}

// Status returns current index summary counts and revision.
func (s *IndexStore) Status(ctx context.Context, lib Library) (IndexStatus, error) {
	st := IndexStatus{
		LibraryID:          lib.ID,
		RootPath:           lib.RootPath,
		RootState:          lib.State,
		IndexReady:         true,
		IndexFormatVersion: IndexFormatVersion,
	}
	var revStr string
	if err := s.db.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = 'revision'`).Scan(&revStr); err == nil {
		st.Revision, _ = strconv.ParseInt(revStr, 10, 64)
	}
	_ = s.db.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = 'last_indexed_at'`).Scan(&st.LastIndexedAt)
	_ = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM files`).Scan(&st.FileCount)
	_ = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM cards`).Scan(&st.CardCount)
	_ = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM posts`).Scan(&st.PostCount)
	return st, nil
}

func (s *IndexStore) getRevisionTx(ctx context.Context, tx *sql.Tx) int64 {
	var raw string
	if err := tx.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = 'revision'`).Scan(&raw); err != nil {
		return 0
	}
	v, _ := strconv.ParseInt(raw, 10, 64)
	return v
}

func (s *IndexStore) bumpRevisionTx(ctx context.Context, tx *sql.Tx, finishedAt string) (int64, error) {
	rev := s.getRevisionTx(ctx, tx) + 1
	if _, err := tx.ExecContext(ctx, `UPDATE meta SET value = ? WHERE key = 'revision'`, strconv.FormatInt(rev, 10)); err != nil {
		return 0, err
	}
	if finishedAt != "" {
		if _, err := tx.ExecContext(ctx, `UPDATE meta SET value = ? WHERE key = 'last_indexed_at'`, finishedAt); err != nil {
			return 0, err
		}
	}
	return rev, nil
}
