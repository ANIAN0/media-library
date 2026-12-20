package core

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"

	_ "modernc.org/sqlite"
)

// StateStore manages the persistent per-user state.sqlite (libraries + export_receipts).
// This database is never reset when rebuilding a library's search/thumbnail cache.
type StateStore struct {
	dataDir string
	db      *sql.DB
}

// OpenStateStore opens (and initializes if needed) state.sqlite under dataDir.
func OpenStateStore(dataDir string) (*StateStore, error) {
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return nil, NewError(ErrCodeInternal, ExitInternal, false, "check_permission", "无法创建应用数据目录", err)
	}
	dbPath := StateDBPath(dataDir)
	db, err := sql.Open("sqlite", dbPath+"?_pragma=busy_timeout(3000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(ON)")
	if err != nil {
		return nil, NewError(ErrCodeInternal, ExitInternal, false, "check_disk", "无法打开持久状态库", err)
	}
	db.SetMaxOpenConns(1)
	s := &StateStore{dataDir: dataDir, db: db}
	if err := s.migrate(); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

// Close closes the state database connection.
func (s *StateStore) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

func (s *StateStore) migrate() error {
	const schema = `
CREATE TABLE IF NOT EXISTS meta (
	key   TEXT PRIMARY KEY,
	value TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS libraries (
	id             TEXT PRIMARY KEY,
	root_path      TEXT NOT NULL,
	canonical_key  TEXT NOT NULL UNIQUE,
	name           TEXT NOT NULL,
	registered_at  TEXT NOT NULL,
	last_opened_at TEXT NOT NULL DEFAULT ''
);

-- Generic one-way external export receipts.
-- Keeps target-agnostic provenance for Eagle, evework:<instanceId>, or future targets.
CREATE TABLE IF NOT EXISTS export_receipts (
	id           TEXT PRIMARY KEY,
	target       TEXT NOT NULL,
	library_id   TEXT NOT NULL,
	source_key   TEXT NOT NULL,
	rel_path     TEXT NOT NULL,
	content_hash TEXT NOT NULL DEFAULT '',
	request_id   TEXT NOT NULL,
	remote_id    TEXT NOT NULL DEFAULT '',
	remote_url   TEXT NOT NULL DEFAULT '',
	state        TEXT NOT NULL,
	error        TEXT NOT NULL DEFAULT '',
	created_at   TEXT NOT NULL,
	updated_at   TEXT NOT NULL,
	UNIQUE(target, source_key),
	UNIQUE(target, request_id)
);

CREATE TABLE IF NOT EXISTS receipt_requests(
 target TEXT NOT NULL,request_id TEXT NOT NULL,source_key TEXT NOT NULL,
 PRIMARY KEY(target,request_id)
);
CREATE INDEX IF NOT EXISTS idx_receipts_library_rel ON export_receipts(library_id, rel_path);
CREATE INDEX IF NOT EXISTS idx_receipts_hash ON export_receipts(target, content_hash);
`
	if _, err := s.db.Exec(schema + organizeSchema); err != nil {
		return NewError(ErrCodeInternal, ExitInternal, false, "check_disk", "初始化状态库结构失败", err)
	}
	var existing string
	err := s.db.QueryRow(`SELECT value FROM meta WHERE key = 'format_version'`).Scan(&existing)
	if err == sql.ErrNoRows {
		_, err = s.db.Exec(`INSERT OR IGNORE INTO meta(key, value) VALUES ('format_version', ?)`, "1")
		if err != nil {
			return NewError(ErrCodeInternal, ExitInternal, false, "check_disk", "写入状态库版本失败", err)
		}
		return nil
	}
	if err != nil {
		return NewError(ErrCodeInternal, ExitInternal, false, "check_disk", "读取状态库版本失败", err)
	}
	if existing != "1" {
		return NewError(ErrCodeFormatMismatch, ExitIndexNotReady, false, "upgrade_app", "持久状态库格式版本不兼容", nil)
	}
	return nil
}

// RegisterLibrary idempotently registers a local root directory.
// Never modifies the target folder and warns if nested with another registered root.
func (s *StateStore) RegisterLibrary(ctx context.Context, rawRoot string) (Library, error) {
	abs, err := NormalizeRoot(rawRoot)
	if err != nil {
		return Library{}, err
	}
	key := CanonicalRootKey(abs)
	id := LibraryIDForRoot(abs)
	identity, err := rootIdentity(abs)
	if err != nil {
		return Library{}, err
	}
	if strings.HasPrefix(CanonicalRootKey(abs)+"/", CanonicalRootKey(s.dataDir)+"/") {
		return Library{}, NewError(ErrCodePathInvalid, ExitPathOrRegistry, false, "pick_folder", "不能将应用缓存登记为库", nil)
	}
	name := filepath.Base(abs)
	if name == "" || name == "." || name == string(filepath.Separator) {
		name = abs
	}

	existing, err := s.ListLibraries(ctx)
	if err != nil {
		return Library{}, err
	}
	var warnings []string
	for _, lib := range existing {
		if CanonicalRootKey(lib.RootPath) == key {
			return s.GetLibrary(ctx, lib.ID)
		}
		if IsNestedPath(lib.RootPath, abs) {
			warnings = append(warnings, "该目录与已登记的库存在嵌套重叠: "+lib.RootPath)
		}
	}

	now := nowISO()
	// Re-registering the same drive letter on another volume must not
	// inherit the previous volume's thumbnails, index or export receipts.
	var old string
	e := s.db.QueryRowContext(ctx, "SELECT value FROM meta WHERE key=?", "root:"+id).Scan(&old)
	if e != nil && e != sql.ErrNoRows {
		return Library{}, e
	}
	if old != "" && old != identity {
		id = stableID("lib_", key+"\x00"+identity)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Library{}, err
	}
	defer tx.Rollback()
	_, err = tx.ExecContext(ctx, `
		INSERT INTO libraries(id, root_path, canonical_key, name, registered_at, last_opened_at)
		VALUES (?, ?, ?, ?, ?, '')
	`, id, abs, key, name, now)
	if err != nil {
		return Library{}, NewError(ErrCodeInternal, ExitInternal, false, "retry", "登记库失败", err)
	}
	if _, err = tx.ExecContext(ctx, "INSERT OR REPLACE INTO meta(key,value) VALUES(?,?)", "root:"+id, identity); err != nil {
		return Library{}, err
	}
	if err = tx.Commit(); err != nil {
		return Library{}, err
	}
	return Library{identity: identity,
		ID:         id,
		RootPath:   abs,
		Name:       name,
		State:      "online",
		Registered: now,
		Warnings:   warnings,
	}, nil
}

// ListLibraries returns registered libraries without scanning directory trees.
// Probes only the root stat to report online/offline cleanly.
func (s *StateStore) ListLibraries(ctx context.Context) ([]Library, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, root_path, name, registered_at, last_opened_at
		FROM libraries
		ORDER BY CASE WHEN last_opened_at = '' THEN registered_at ELSE last_opened_at END DESC
	`)
	if err != nil {
		return nil, NewError(ErrCodeInternal, ExitInternal, false, "retry", "读取库列表失败", err)
	}
	defer rows.Close()

	var libs []Library
	for rows.Next() {
		var lib Library
		if err := rows.Scan(&lib.ID, &lib.RootPath, &lib.Name, &lib.Registered, &lib.LastOpened); err != nil {
			return nil, NewError(ErrCodeInternal, ExitInternal, false, "retry", "解析库记录失败", err)
		}
		lib.State = "unknown"
		libs = append(libs, lib)
	}
	return libs, rows.Err()
}

// GetLibrary returns a library by ID or canonical root path, checking root availability.
func (s *StateStore) GetLibrary(ctx context.Context, idOrPath string) (Library, error) {
	idOrPath = strings.TrimSpace(idOrPath)
	if idOrPath == "" {
		return Library{}, NewError(ErrCodeInvalidArgument, ExitInvalidArgument, false, "select_library", "必须指定库 ID 或根目录", nil)
	}
	var lib Library
	err := s.db.QueryRowContext(ctx, `
		SELECT id, root_path, name, registered_at, last_opened_at
		FROM libraries
		WHERE id = ? OR canonical_key = ?
	`, idOrPath, CanonicalRootKey(idOrPath)).Scan(&lib.ID, &lib.RootPath, &lib.Name, &lib.Registered, &lib.LastOpened)
	if err == sql.ErrNoRows {
		return Library{}, NewError(ErrCodeNotRegistered, ExitPathOrRegistry, false, "library_add", "该媒体库尚未登记", nil)
	}
	if err != nil {
		return Library{}, NewError(ErrCodeInternal, ExitInternal, false, "retry", "读取库信息失败", err)
	}
	lib.State = "offline"
	if checkLocalPath(lib.RootPath) == nil && probeRootState(lib.RootPath) == "online" {
		identity, e := rootIdentity(lib.RootPath)
		if e != nil {
			return Library{}, e
		}
		key := "root:" + lib.ID
		e = s.db.QueryRowContext(ctx, "SELECT value FROM meta WHERE key=?", key).Scan(&lib.identity)
		if e == sql.ErrNoRows {
			if _, e = s.db.ExecContext(ctx, "INSERT OR IGNORE INTO meta(key,value) VALUES(?,?)", key, identity); e != nil {
				return Library{}, e
			}
			e = s.db.QueryRowContext(ctx, "SELECT value FROM meta WHERE key=?", key).Scan(&lib.identity)
		}
		if e != nil {
			return Library{}, e
		}
		if lib.identity != identity {
			return Library{}, NewError(ErrCodeRootOffline, ExitPathOrRegistry, false, "check_root", "库根目录已变化，请核对原目录", nil)
		}
		lib.State = "online"
	}
	return lib, nil
}

// TouchLibraryOpened updates the last_opened_at timestamp.
func (s *StateStore) TouchLibraryOpened(ctx context.Context, libraryID string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE libraries SET last_opened_at = ? WHERE id = ?`, nowISO(), libraryID)
	return err
}

// ForgetLibrary unregisters a library without touching original media files or export receipts.
func (s *StateStore) ForgetLibrary(ctx context.Context, libraryID string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM libraries WHERE id = ?`, libraryID)
	if err != nil {
		return NewError(ErrCodeInternal, ExitInternal, false, "retry", "移除库登记失败", err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return NewError(ErrCodeNotRegistered, ExitPathOrRegistry, false, "library_list", "未找到指定媒体库", nil)
	}
	return nil
}

// GetPref reads a small persisted UI preference from the meta table.
func (s *StateStore) GetPref(ctx context.Context, key string) string {
	var val string
	if err := s.db.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = ?`, "pref:"+key).Scan(&val); err != nil {
		return ""
	}
	return val
}

// SetPref saves a small persisted UI preference into the meta table.
func (s *StateStore) SetPref(ctx context.Context, key, value string) {
	_, _ = s.db.ExecContext(ctx, `
		INSERT INTO meta(key, value) VALUES (?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value
	`, "pref:"+key, value)
}

func probeRootState(root string) string {
	info, err := os.Lstat(root)
	if err != nil || !info.IsDir() || isReparsePoint(info) {
		return "offline"
	}
	return "online"
}
