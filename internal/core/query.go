package core

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"strconv"
	"strings"
	"time"
)

type queryCursor struct {
	SortBy   string `json:"b"`
	SortTime int64  `json:"t,omitempty"`
	SortSize int64  `json:"s,omitempty"`
	SortName string `json:"n,omitempty"`
	ID       string `json:"i"`
}

func encodeCursor(sortBy string, c Card) string {
	qc := queryCursor{SortBy: sortBy, ID: c.ID}
	switch sortBy {
	case "name":
		qc.SortName = c.Title
	case "size":
		qc.SortSize = c.Size
	default:
		qc.SortBy = "time"
		qc.SortTime = c.SortTime
	}
	b, _ := json.Marshal(qc)
	return base64.RawURLEncoding.EncodeToString(b)
}

func decodeCursor(raw string) (*queryCursor, error) {
	if raw == "" {
		return nil, nil
	}
	b, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return nil, NewError(ErrCodeInvalidArgument, ExitInvalidArgument, false, "restart_query", "分页游标无效", err)
	}
	var c queryCursor
	if err := json.Unmarshal(b, &c); err != nil {
		return nil, NewError(ErrCodeInvalidArgument, ExitInvalidArgument, false, "restart_query", "分页游标解析失败", err)
	}
	if c.SortBy == "" {
		c.SortBy = "time"
	}
	return &c, nil
}

// ListFolders returns direct child folders under parentRel ("" for root).
func (s *IndexStore) ListFolders(ctx context.Context, parentRel string) ([]Folder, error) {
	normParent, err := ValidateRelativePath(parentRel)
	if err != nil {
		return nil, err
	}
	parentID := stableID("fld_", normParent)
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, parent_id, rel_path, name, status, last_scanned_at
		FROM folders
		WHERE parent_id = ?
		ORDER BY name COLLATE NOCASE ASC
	`, parentID)
	if err != nil {
		return nil, NewError(ErrCodeInternal, ExitInternal, false, "retry", "查询目录失败", err)
	}
	defer rows.Close()
	var out []Folder
	for rows.Next() {
		var f Folder
		if err := rows.Scan(&f.ID, &f.ParentID, &f.RelPath, &f.Name, &f.Status, &f.LastScannedAt); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// ListAuthors returns authors found in indexed post.json manifests ordered by post count.
func (s *IndexStore) ListAuthors(ctx context.Context, limit int) ([]AuthorSummary, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT platform, author_id, MAX(author_name), COUNT(*) AS cnt
		FROM posts
		WHERE author_id != ''
		GROUP BY platform, author_id
		ORDER BY cnt DESC, author_id ASC
		LIMIT ?
	`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AuthorSummary
	for rows.Next() {
		var a AuthorSummary
		if err := rows.Scan(&a.Platform, &a.AuthorID, &a.AuthorName, &a.PostCount); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// QueryCards performs keyset-paginated card queries over the existing index.
// Never touches disk files or triggers scans.
func (s *IndexStore) QueryCards(ctx context.Context, p QueryParams) (QueryResult, error) {
	limit := p.Limit
	if limit <= 0 {
		limit = 80
	}
	if limit > 160 {
		limit = 160
	}
	sortBy := strings.ToLower(strings.TrimSpace(p.SortBy))
	if sortBy != "name" && sortBy != "size" {
		sortBy = "time"
	}
	order := strings.ToLower(strings.TrimSpace(p.Order))
	if order != "asc" {
		order = "desc"
	}
	scopeRel, err := ValidateRelativePath(p.ScopeRel)
	if err != nil {
		return QueryResult{}, err
	}
	cursor, err := decodeCursor(p.Cursor)
	if err != nil {
		return QueryResult{}, err
	}
	if cursor != nil && cursor.SortBy != sortBy {
		cursor = nil
	}

	var where []string
	var args []any

	if scopeRel != "" {
		where = append(where, "(c.folder_path = ? OR c.folder_path LIKE ? ESCAPE '\\')")
		escaped := escapeLike(scopeRel)
		args = append(args, scopeRel, escaped+"/%")
	}
	if author := strings.TrimSpace(p.AuthorID); author != "" {
		where = append(where, "p.author_id = ?")
		args = append(args, author)
	}
	if kind := strings.ToLower(strings.TrimSpace(p.Kind)); kind != "" {
		where = append(where, "c.kind = ?")
		args = append(args, kind)
	}
	if kw := strings.ToLower(strings.TrimSpace(p.Keyword)); kw != "" {
		where = append(where, "c.search_blob LIKE ? ESCAPE '\\'")
		args = append(args, "%"+escapeLike(kw)+"%")
	}
	if p.FromTime != "" {
		if t, ok := parseFilterTime(p.FromTime); ok {
			where = append(where, "c.sort_time >= ?")
			args = append(args, t.UnixNano())
		}
	}
	if p.ToTime != "" {
		if t, ok := parseFilterTime(p.ToTime); ok {
			where = append(where, "c.sort_time <= ?")
			args = append(args, t.UnixNano())
		}
	}

	cmp := "<"
	orderSQL := "DESC"
	if order == "asc" {
		cmp = ">"
		orderSQL = "ASC"
	}

	var sortCol, orderClause string
	switch sortBy {
	case "name":
		sortCol = "c.title COLLATE NOCASE"
		orderClause = sortCol + " " + orderSQL + ", c.id " + orderSQL
		if cursor != nil {
			where = append(where, "(c.title COLLATE NOCASE "+cmp+" ? OR (c.title COLLATE NOCASE = ? AND c.id "+cmp+" ?))")
			args = append(args, cursor.SortName, cursor.SortName, cursor.ID)
		}
	case "size":
		sortCol = "c.size"
		orderClause = sortCol + " " + orderSQL + ", c.id " + orderSQL
		if cursor != nil {
			where = append(where, "(c.size "+cmp+" ? OR (c.size = ? AND c.id "+cmp+" ?))")
			args = append(args, cursor.SortSize, cursor.SortSize, cursor.ID)
		}
	default:
		sortCol = "c.sort_time"
		orderClause = sortCol + " " + orderSQL + ", c.id " + orderSQL
		if cursor != nil {
			where = append(where, "(c.sort_time "+cmp+" ? OR (c.sort_time = ? AND c.id "+cmp+" ?))")
			args = append(args, cursor.SortTime, cursor.SortTime, cursor.ID)
		}
	}

	whereSQL := ""
	if len(where) > 0 {
		whereSQL = "WHERE " + strings.Join(where, " AND ")
	}

	query := `
SELECT
	c.id, c.card_kind, c.kind, c.title, c.rel_path, c.folder_path,
	c.sort_time, c.display_time, c.size, c.version, c.width, c.height,
	f.id, f.folder_id, f.rel_path, f.name, f.kind, f.size, f.mtime_ns, f.version, f.sha256,
	COALESCE(m.id, ''), COALESCE(m.folder_id, ''), COALESCE(m.rel_path, ''), COALESCE(m.name, ''),
	COALESCE(m.kind, ''), COALESCE(m.size, 0), COALESCE(m.mtime_ns, 0), COALESCE(m.version, ''), COALESCE(m.sha256, ''),
	COALESCE(p.platform, ''), COALESCE(p.post_id, ''), COALESCE(p.revision, 0),
	COALESCE(p.author_id, ''), COALESCE(p.author_name, ''), COALESCE(p.title, ''),
	COALESCE(p.text, ''), COALESCE(p.published_at, ''), COALESCE(p.url, ''),
	COALESCE(p.state, ''), COALESCE(p.warnings, '')
FROM cards c
JOIN files f ON f.rel_path = c.primary_rel
LEFT JOIN files m ON c.motion_rel != '' AND m.rel_path = c.motion_rel
LEFT JOIN posts p ON c.post_rel_dir != '' AND p.rel_dir = c.post_rel_dir
` + whereSQL + `
ORDER BY ` + orderClause + `
LIMIT ?`

	args = append(args, limit+1)
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return QueryResult{}, NewError(ErrCodeInternal, ExitInternal, false, "retry", "执行查询失败", err)
	}
	defer rows.Close()

	items := make([]Card, 0, limit)
	for rows.Next() {
		card, err := scanCardRow(rows)
		if err != nil {
			return QueryResult{}, err
		}
		items = append(items, card)
	}
	if err := rows.Err(); err != nil {
		return QueryResult{}, err
	}

	nextCursor := ""
	if len(items) > limit {
		items = items[:limit]
		last := items[len(items)-1]
		nextCursor = encodeCursor(sortBy, last)
	}

	var revStr, lastIdx string
	_ = s.db.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = 'revision'`).Scan(&revStr)
	_ = s.db.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = 'last_indexed_at'`).Scan(&lastIdx)
	rev, _ := strconv.ParseInt(revStr, 10, 64)

	return QueryResult{
		Items:         items,
		NextCursor:    nextCursor,
		Revision:      rev,
		TotalKnown:    false,
		LastIndexedAt: lastIdx,
		ScopeRel:      scopeRel,
	}, nil
}

// GetCardByRelPath looks up a card and its sibling files inside the same folder.
func (s *IndexStore) GetCardByRelPath(ctx context.Context, relPath string) (CardDetail, error) {
	normRel, err := ValidateRelativePath(relPath)
	if err != nil {
		return CardDetail{}, err
	}
	row := s.db.QueryRowContext(ctx, `
SELECT
	c.id, c.card_kind, c.kind, c.title, c.rel_path, c.folder_path,
	c.sort_time, c.display_time, c.size, c.version, c.width, c.height,
	f.id, f.folder_id, f.rel_path, f.name, f.kind, f.size, f.mtime_ns, f.version, f.sha256,
	COALESCE(m.id, ''), COALESCE(m.folder_id, ''), COALESCE(m.rel_path, ''), COALESCE(m.name, ''),
	COALESCE(m.kind, ''), COALESCE(m.size, 0), COALESCE(m.mtime_ns, 0), COALESCE(m.version, ''), COALESCE(m.sha256, ''),
	COALESCE(p.platform, ''), COALESCE(p.post_id, ''), COALESCE(p.revision, 0),
	COALESCE(p.author_id, ''), COALESCE(p.author_name, ''), COALESCE(p.title, ''),
	COALESCE(p.text, ''), COALESCE(p.published_at, ''), COALESCE(p.url, ''),
	COALESCE(p.state, ''), COALESCE(p.warnings, '')
FROM cards c
JOIN files f ON f.rel_path = c.primary_rel
LEFT JOIN files m ON c.motion_rel != '' AND m.rel_path = c.motion_rel
LEFT JOIN posts p ON c.post_rel_dir != '' AND p.rel_dir = c.post_rel_dir
WHERE c.primary_rel = ? OR c.motion_rel = ?
LIMIT 1
`, normRel, normRel)

	card, err := scanCardRow(row)
	if err == sql.ErrNoRows {
		return CardDetail{}, NewError(ErrCodeNotFound, ExitPathOrRegistry, false, "run_index", "索引中未找到该文件，请先刷新索引", nil)
	}
	if err != nil {
		return CardDetail{}, err
	}

	var siblings []FileRecord
	if card.FolderPath != "" || card.Post != nil {
		folderID := stableID("fld_", card.FolderPath)
		sRows, err := s.db.QueryContext(ctx, `
			SELECT id, folder_id, rel_path, name, kind, size, mtime_ns, version, sha256
			FROM files WHERE folder_id = ? ORDER BY name ASC LIMIT 64
		`, folderID)
		if err == nil {
			for sRows.Next() {
				var sf FileRecord
				if err := sRows.Scan(&sf.ID, &sf.FolderID, &sf.RelPath, &sf.Name, &sf.Kind, &sf.Size, &sf.MtimeNS, &sf.Version, &sf.SHA256); err == nil {
					siblings = append(siblings, sf)
				}
			}
			_ = sRows.Close()
		}
	}

	return CardDetail{Card: card, Siblings: siblings}, nil
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanCardRow(r rowScanner) (Card, error) {
	var c Card
	var pf, mf FileRecord
	var pPlatform, pPostID, pAuthorID, pAuthorName, pTitle, pText, pPublished, pURL, pState, pWarn string
	var pRev int64
	if err := r.Scan(
		&c.ID, &c.CardKind, &c.Kind, &c.Title, &c.RelPath, &c.FolderPath,
		&c.SortTime, &c.DisplayTime, &c.Size, &c.Version, &c.Width, &c.Height,
		&pf.ID, &pf.FolderID, &pf.RelPath, &pf.Name, &pf.Kind, &pf.Size, &pf.MtimeNS, &pf.Version, &pf.SHA256,
		&mf.ID, &mf.FolderID, &mf.RelPath, &mf.Name, &mf.Kind, &mf.Size, &mf.MtimeNS, &mf.Version, &mf.SHA256,
		&pPlatform, &pPostID, &pRev,
		&pAuthorID, &pAuthorName, &pTitle,
		&pText, &pPublished, &pURL,
		&pState, &pWarn,
	); err != nil {
		return Card{}, err
	}
	c.PrimaryFile = pf
	if mf.RelPath != "" {
		mfCopy := mf
		c.MotionFile = &mfCopy
	}
	if pPostID != "" {
		var warns []string
		if pWarn != "" {
			_ = json.Unmarshal([]byte(pWarn), &warns)
		}
		c.Post = &PostSummary{
			Platform:    pPlatform,
			PostID:      pPostID,
			RelDir:      c.FolderPath,
			Revision:    pRev,
			AuthorID:    pAuthorID,
			AuthorName:  pAuthorName,
			Title:       pTitle,
			Text:        pText,
			PublishedAt: pPublished,
			URL:         pURL,
			State:       pState,
			Warnings:    warns,
		}
	}
	return c, nil
}

func escapeLike(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(s)
}

func parseFilterTime(raw string) (time.Time, bool) {
	raw = strings.TrimSpace(raw)
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02 15:04:05", "2006-01-02"} {
		if t, err := time.Parse(layout, raw); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}
