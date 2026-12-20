package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"slices"
	"sort"
	"strings"
)

type Change struct {
	Add      []string  `json:"add,omitempty"`
	Remove   []string  `json:"remove,omitempty"`
	Replace  *[]string `json:"replace,omitempty"`
	Rating   *int      `json:"rating,omitempty"`
	Favorite *bool     `json:"favorite,omitempty"`
	Note     *string   `json:"note,omitempty"`
}
type EditRequest struct {
	GridSnapshot string         `json:"-"`
	From         string         `json:"fromMediaId,omitempty"`
	To           string         `json:"toMediaId,omitempty"`
	After        string         `json:"after,omitempty"`
	MediaIDs     []string       `json:"mediaIds,omitempty"`
	Query        *QueryRequest  `json:"query,omitempty"`
	Exclude      []string       `json:"exclude,omitempty"`
	Change       Change         `json:"change,omitempty"`
	RequestID    string         `json:"requestId,omitempty"`
	Source       string         `json:"source,omitempty"`
	Revision     *int64         `json:"metadataRevision,omitempty"`
	Snapshot     string         `json:"snapshot,omitempty"`
	Progress     func(int, int) `json:"-"`
}
type SharedValues struct {
	Rating   *int    `json:"rating,omitempty"`
	Favorite *bool   `json:"favorite,omitempty"`
	Note     *string `json:"note,omitempty"`
}
type EditResult struct {
	ByLibrary map[string]int `json:"byLibrary,omitempty"`
	Offline   []string       `json:"offline,omitempty"`
	Excluded  int            `json:"excluded"`
	Shared    *SharedValues  `json:"shared,omitempty"`
	Missing   []LostMedia    `json:"missing,omitempty"`
	Next      string         `json:"next,omitempty"`
	Revision  int64          `json:"metadataRevision"`
	RequestID string         `json:"requestId,omitempty"`
	Count     int            `json:"count"`
	Snapshot  string         `json:"snapshot,omitempty"`
	Items     []Metadata     `json:"items,omitempty"`
	Counts    map[string]int `json:"tagCounts,omitempty"`
	Undone    bool           `json:"undone"`
	Source    string         `json:"source,omitempty"`
}

func (s *Service) selection(ctx context.Context, r EditRequest, out *EditResult) ([]string, string, map[string]string, error) {
	if (r.Query == nil) == (len(r.MediaIDs) == 0) {
		return nil, "", nil, invalid("指定 mediaIds 或 query 其中一项")
	}
	ids := slices.Clone(r.MediaIDs)
	stamp := ""
	var versions map[string]string
	if r.Query != nil {
		q := *r.Query
		if q.Cursor != "" {
			return nil, "", nil, invalid("全选不能带分页游标")
		}
		q.Limit = 160
		q.Summary = true
		skip := map[string]bool{}
		for _, id := range r.Exclude {
			skip[id] = true
		}
		for {
			page, e := s.Query(ctx, q)
			if e != nil {
				return nil, "", nil, e
			}
			if len(page.Failed) > 0 {
				return nil, "", nil, conflict("部分媒体库无法查询，请修复或明确缩小范围后再预览")
			}
			out.Offline = page.Offline
			stamp = page.Snapshot
			versions = page.librarySnapshots
			if r.GridSnapshot != "" && (len(versions) != 1 || len(q.LibraryIDs) != 1 || versions[q.LibraryIDs[0]] != r.GridSnapshot) {
				return nil, "", nil, conflict("当前网格已过期，请刷新后重新选择")
			}
			for _, item := range page.Items {
				if !skip[item.MediaID] {
					ids = append(ids, item.MediaID)
				} else {
					out.Excluded++
				}
			}
			if page.NextCursor == "" {
				break
			}
			q.Cursor = page.NextCursor
		}
	} else if len(r.Exclude) > 0 {
		return nil, "", nil, invalid("仅按查询选择支持排除")
	}
	slices.Sort(ids)
	ids = slices.Compact(ids)
	raw, _ := json.Marshal(ids)
	return ids, stableID("selection_", stamp+string(raw)), versions, nil
}
func readEdit(ctx context.Context, db interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, id, signature string) (EditResult, error) {
	out := EditResult{RequestID: id}
	var stored string
	e := db.QueryRowContext(ctx, "SELECT signature,revision,source,amount,undone FROM edits WHERE request=?", id).Scan(&stored, &out.Revision, &out.Source, &out.Count, &out.Undone)
	if e == nil && signature != "" && stored != signature {
		return out, conflict("requestId 已被其他操作使用")
	}
	return out, e
}

func (s *Service) Edit(ctx context.Context, action string, r EditRequest) (EditResult, error) {
	if action == "missing" || action == "relink" {
		return s.recoverMedia(ctx, action, r)
	}
	out := EditResult{RequestID: r.RequestID, Source: r.Source}
	read := action == "get" || action == "preview"
	if !read && strings.TrimSpace(r.RequestID) == "" {
		return out, invalid("需要 requestId")
	}
	if action == "status" || action == "undo" {
		prior, e := readEdit(ctx, s.State.db, r.RequestID, "")
		if e == sql.ErrNoRows {
			return out, missingEntry("操作记录不存在")
		}
		if e != nil || action == "status" || prior.Undone {
			return prior, e
		}
		return s.undo(ctx, r, prior)
	}
	if !read && action != "tags" && action != "update" {
		return out, invalid("未知元数据操作")
	}
	raw, _ := json.Marshal(r)
	signature := stableID("edit_", action+string(raw))
	if !read {
		if prior, e := readEdit(ctx, s.State.db, r.RequestID, signature); e != sql.ErrNoRows {
			return prior, e
		}
		if (r.Query != nil || len(r.MediaIDs) > 1 || r.Change.Replace != nil || r.Change.Note != nil || r.Source == "moon") && (r.Snapshot == "" || r.Revision == nil) {
			return out, invalid("本次整理需要 preview 的 snapshot 和 metadataRevision")
		}
	}
	ids, snapshot, versions, e := s.selection(ctx, r, &out)
	if e != nil {
		return out, e
	}
	out.Count = len(ids)
	out.Snapshot = snapshot
	if r.Query != nil && r.Snapshot != "" && snapshot != r.Snapshot {
		return out, conflict("选择范围已变化，请重新预览")
	}
	if !read && len(ids) == 0 {
		return out, invalid("没有选中素材")
	}
	if action == "get" && len(ids) > 256 {
		return out, invalid("get 最多读取 256 项")
	}
	// State uses one connection. Probe outside the edit transaction.
	if r.Query == nil && action != "get" {
		seen := map[string]bool{}
		for _, id := range ids {
			var libID string
			if err := s.State.db.QueryRowContext(ctx, "SELECT lib FROM media WHERE id=?", id).Scan(&libID); err != nil {
				if err == sql.ErrNoRows {
					return out, missingEntry("素材不存在 " + id)
				}
				return out, err
			}
			if seen[libID] {
				continue
			}
			seen[libID] = true
			lib, err := s.State.GetLibrary(ctx, libID)
			if err != nil {
				return out, err
			}
			if lib.State != "online" {
				out.Offline = append(out.Offline, libID)
			}
		}
		sort.Strings(out.Offline)
	}
	tx, e := s.State.db.BeginTx(ctx, nil)
	if e != nil {
		return out, e
	}
	defer tx.Rollback()
	if read {
		e = tx.QueryRowContext(ctx, "SELECT revision FROM organization").Scan(&out.Revision)
	} else {
		out.Revision, e = beginEdit(ctx, tx, r.Revision)
		if prior, err := readEdit(ctx, tx, r.RequestID, signature); err != sql.ErrNoRows {
			return prior, err
		}
	}
	if e != nil {
		return out, e
	}
	// A scan can finish after the last page but before the write transaction.
	// Compare the exact per-library snapshots under the same lock as the edit.
	beforeRevision := out.Revision
	if !read {
		beforeRevision--
	}
	for lib, stamp := range versions {
		var matches bool
		if e = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM library_sync s JOIN libraries l ON l.id=s.lib WHERE s.lib=? AND (s.stamp||'/'||?)=?)`, lib, beforeRevision, stamp).Scan(&matches); e != nil {
			return out, e
		}
		if !matches {
			return out, conflict("查询结果已变化，请重新预览")
		}
	}
	change := r.Change
	if action == "tags" && (change.Rating != nil || change.Note != nil || change.Favorite != nil) {
		return out, invalid("tags 仅接受标签变更，其他修改请用 update")
	}
	if change.Replace != nil && (len(change.Add)+len(change.Remove) > 0) {
		return out, invalid("replace 不能与 add/remove 混用")
	}
	if !read && change.Replace == nil && len(change.Add)+len(change.Remove) == 0 && change.Favorite == nil && change.Rating == nil && change.Note == nil {
		return out, invalid("需要 change")
	}
	if change.Rating != nil && (*change.Rating < 0 || *change.Rating > 5) || change.Note != nil && len(*change.Note) > 65536 {
		return out, invalid("评分范围 0–5，备注最长 64 KiB")
	}
	tags := append(slices.Clone(change.Add), change.Remove...)
	if change.Replace != nil {
		tags = *change.Replace
	}
	for _, id := range tags {
		var n int
		if e = tx.QueryRowContext(ctx, "SELECT count(*) FROM catalog WHERE kind='tag' AND id=?", id).Scan(&n); e != nil {
			return out, e
		}
		if n != 1 {
			return out, missingEntry("标签不存在 " + id)
		}
		if slices.Contains(change.Add, id) && slices.Contains(change.Remove, id) {
			return out, invalid("不能同时增删同一标签")
		}
	}
	out.ByLibrary = map[string]int{}
	// A relink may preserve a media ID while changing its physical target.
	var targets []string
	out.Counts = map[string]int{}
	for i, id := range ids {
		if r.Progress != nil && i%128 == 0 {
			r.Progress(i, len(ids))
		}
		var item Metadata
		var values, libID, rel, version, identity string
		e = tx.QueryRowContext(ctx, `SELECT a.lib,a.rel,a.version,a.identity,a.id,coalesce((SELECT json_group_array(tag) FROM media_tags WHERE media=a.id),'[]'),rating,favorite,note,added FROM media a WHERE a.id=? AND active=1 AND EXISTS(SELECT 1 FROM libraries WHERE id=a.lib)`, id).Scan(&libID, &rel, &version, &identity, &item.MediaID, &values, &item.Rating, &item.Favorite, &item.Note, &item.Added)
		if e == sql.ErrNoRows {
			return out, missingEntry("素材不存在或已失效 " + id)
		}
		if e != nil {
			return out, e
		}
		out.ByLibrary[libID]++
		if r.Query == nil {
			targets = append(targets, libID, rel, version, identity)
		}
		if e = json.Unmarshal([]byte(values), &item.TagIDs); e != nil {
			return out, e
		}
		for _, tag := range item.TagIDs {
			out.Counts[tag]++
		}
		if read {
			if action == "preview" {
				if i == 0 {
					out.Shared = &SharedValues{Rating: &item.Rating, Favorite: &item.Favorite, Note: &item.Note}
				} else {
					if v := out.Shared.Rating; v != nil && *v != item.Rating {
						out.Shared.Rating = nil
					}
					if v := out.Shared.Favorite; v != nil && *v != item.Favorite {
						out.Shared.Favorite = nil
					}
					if v := out.Shared.Note; v != nil && *v != item.Note {
						out.Shared.Note = nil
					}
				}
			}
			if action == "get" {
				out.Items = append(out.Items, item)
			}
			continue
		}
		before, _ := json.Marshal(item)
		if _, e = tx.ExecContext(ctx, "INSERT INTO edit_items VALUES(?,?,?)", r.RequestID, id, string(before)); e != nil {
			return out, e
		}
		if change.Replace != nil {
			item.TagIDs = slices.Clone(*change.Replace)
		} else {
			item.TagIDs = slices.DeleteFunc(item.TagIDs, func(t string) bool { return slices.Contains(change.Remove, t) })
			item.TagIDs = append(item.TagIDs, change.Add...)
		}
		if change.Favorite != nil {
			item.Favorite = *change.Favorite
		}
		if change.Note != nil {
			item.Note = *change.Note
		}
		if change.Rating != nil {
			item.Rating = *change.Rating
		}
		if e = writeMetadata(ctx, tx, item, out.Revision); e != nil {
			return out, e
		}
	}
	if r.Query == nil && action != "get" {
		binding, _ := json.Marshal([][]string{targets, out.Offline})
		out.Snapshot = stableID("selection_", snapshot+string(binding))
		if r.Snapshot != "" && out.Snapshot != r.Snapshot {
			return out, conflict("目标或在线状态已变化，请重新预览")
		}
	}
	if read {
		return out, nil
	}
	for _, id := range tags {
		if !slices.Contains(change.Remove, id) {
			if _, e = tx.ExecContext(ctx, "UPDATE catalog SET used=? WHERE id=?", nowMS(), id); e != nil {
				return out, e
			}
		}
	}
	if _, e = tx.ExecContext(ctx, "INSERT INTO edits(request,signature,revision,source,amount) VALUES(?,?,?,?,?)", r.RequestID, signature, out.Revision, r.Source, len(ids)); e != nil {
		return out, e
	}
	out.Counts = nil
	out.Snapshot = ""
	return out, tx.Commit()
}
func writeMetadata(ctx context.Context, tx *sql.Tx, item Metadata, rev int64) error {
	if _, e := tx.ExecContext(ctx, "UPDATE media SET favorite=?,rating=?,note=?,edited=? WHERE id=?", item.Favorite, item.Rating, item.Note, rev, item.MediaID); e != nil {
		return e
	}
	if _, e := tx.ExecContext(ctx, "DELETE FROM media_tags WHERE media=?", item.MediaID); e != nil {
		return e
	}
	for _, id := range item.TagIDs {
		if _, e := tx.ExecContext(ctx, "INSERT OR IGNORE INTO media_tags(media,tag) VALUES(?,?)", item.MediaID, id); e != nil {
			return e
		}
	}
	return nil
}
func (s *Service) undo(ctx context.Context, r EditRequest, out EditResult) (EditResult, error) {
	tx, e := s.State.db.BeginTx(ctx, nil)
	if e != nil {
		return out, e
	}
	defer tx.Rollback()
	rev, e := beginEdit(ctx, tx, r.Revision)
	if e != nil {
		return out, e
	}
	rows, e := tx.QueryContext(ctx, `SELECT i.previous,a.edited FROM edit_items i JOIN media a ON a.id=i.media WHERE i.request=?`, r.RequestID)
	if e != nil {
		return out, e
	}
	defer rows.Close()
	restored := 0
	for rows.Next() {
		restored++
		var raw string
		var edited int64
		var m Metadata
		if e = rows.Scan(&raw, &edited); e != nil {
			return out, e
		}
		if edited != out.Revision {
			return out, conflict("素材已被其他操作修改，无法撤销")
		}
		if e = json.Unmarshal([]byte(raw), &m); e != nil {
			return out, e
		}
		for _, id := range m.TagIDs {
			var n int
			if e = tx.QueryRowContext(ctx, "SELECT count(*) FROM catalog WHERE id=?", id).Scan(&n); e != nil {
				return out, e
			}
			if n == 0 {
				return out, conflict("原标签已删除或合并")
			}
		}
		if e = writeMetadata(ctx, tx, m, rev); e != nil {
			return out, e
		}
	}
	if e = rows.Err(); e != nil {
		return out, e
	}
	if restored != out.Count {
		return out, conflict("撤销记录不完整，未恢复任何素材")
	}
	if _, e = tx.ExecContext(ctx, "UPDATE edits SET undone=1 WHERE request=?", r.RequestID); e != nil {
		return out, e
	}
	out.Revision = rev
	out.Undone = true
	return out, tx.Commit()
}
