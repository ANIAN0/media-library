package core

import (
	"cmp"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"slices"
	"strings"
)

type Entry struct {
	ID         string   `json:"id,omitempty"`
	Kind       string   `json:"kind,omitempty"`
	Name       string   `json:"name"`
	Color      string   `json:"color,omitempty"`
	Icon       string   `json:"icon,omitempty"`
	Pinned     bool     `json:"pinned,omitempty"`
	Position   int      `json:"position,omitempty"`
	Aliases    []string `json:"aliases,omitempty"`
	GroupIDs   []string `json:"groupIds,omitempty"`
	Filter     *Rule    `json:"filter,omitempty"`
	LibraryIDs []string `json:"libraryIds,omitempty"`
	ScopeRel   string   `json:"scopeRel,omitempty"`
	SortBy     string   `json:"sortBy,omitempty"`
	Order      string   `json:"order,omitempty"`
	Count      int      `json:"count,omitempty"`
	Used       int64    `json:"lastUsedMs,omitempty"`
}

// Tag counts include zero. Groups and smart collections do not have a tag count.
func (d Entry) MarshalJSON() ([]byte, error) {
	type plain Entry
	if d.Kind != "tag" {
		return json.Marshal(plain(d))
	}
	return json.Marshal(struct {
		plain
		Count int `json:"count"`
	}{plain: plain(d), Count: d.Count})
}

func (s *StateStore) MetadataRevision(ctx context.Context) (int64, error) {
	var rev int64
	e := s.db.QueryRowContext(ctx, "SELECT revision FROM organization").Scan(&rev)
	return rev, e
}

type Catalog struct {
	Next         int            `json:"next,omitempty"`
	ByLibrary    map[string]int `json:"byLibrary,omitempty"`
	ReferencedBy []string       `json:"referencedBy,omitempty"`
	Revision     int64          `json:"metadataRevision"`
	Items        []Entry        `json:"items"`
}
type CatalogRequest struct {
	Limit    int     `json:"limit,omitempty"`
	Offset   int     `json:"offset,omitempty"`
	ID       string  `json:"id,omitempty"`
	TargetID string  `json:"targetId,omitempty"`
	Entries  []Entry `json:"entries,omitempty"`
	Revision *int64  `json:"metadataRevision,omitempty"`
	Keyword  string  `json:"keyword,omitempty"`
	Unused   bool    `json:"unused,omitempty"`
}

func catalogMap(ctx context.Context, tx *sql.Tx, prefix string, counts bool) (map[string]Entry, error) {
	count := "0"
	if counts {
		count = "(SELECT count(*) FROM " + prefix + "media_tags WHERE tag=c.id)"
	}
	rows, e := tx.QueryContext(ctx, "SELECT doc,used,"+count+" FROM "+prefix+"catalog c")
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	out := map[string]Entry{}
	for _, d := range builtins() {
		out[d.ID] = d
	}
	for rows.Next() {
		var raw string
		var d Entry
		var n int
		var used int64
		if e = rows.Scan(&raw, &used, &n); e != nil {
			return nil, e
		}
		if e = json.Unmarshal([]byte(raw), &d); e != nil {
			return nil, e
		}
		d.Used = used
		d.Count = n
		out[d.ID] = d
	}
	return out, rows.Err()
}
func builtIn(id string) bool { return id == "untagged" || id == "recent" || id == "favorites" }
func (d Entry) Matches(q string) bool {
	return strings.Contains(strings.ToLower(d.Name+" "+strings.Join(d.Aliases, " ")), strings.ToLower(q))
}
func validateEntry(d Entry, docs map[string]Entry) error {
	if d.Name == "" || len(d.Name) > 512 {
		return invalid("名称不能为空或过长")
	}
	names := map[string]bool{}
	for _, name := range append([]string{d.Name}, d.Aliases...) {
		key := strings.ToLower(strings.TrimSpace(name))
		if key == "" || names[key] {
			return invalid("名称或别名为空或重复")
		}
		names[key] = true
	}
	for _, x := range docs {
		if x.Kind != d.Kind || x.ID == d.ID {
			continue
		}
		for _, name := range append([]string{x.Name}, x.Aliases...) {
			if names[strings.ToLower(strings.TrimSpace(name))] {
				return conflict("名称或别名已存在 " + name)
			}
		}
	}
	for _, id := range d.GroupIDs {
		if docs[id].Kind != d.Kind+"-group" || strings.HasSuffix(d.Kind, "-group") {
			return invalid("分组不存在或类型不符")
		}
	}
	if d.Kind != "tag" && len(d.Aliases) > 0 {
		return invalid("只有标签支持别名")
	}
	if d.Kind == "collection" {
		if d.Filter == nil {
			return invalid("请设置集合条件")
		}
		if !slices.Contains([]string{"", "name", "size", "time"}, d.SortBy) || !slices.Contains([]string{"", "asc", "desc"}, d.Order) {
			return invalid("排序无效")
		}
		if _, e := ValidateRelativePath(d.ScopeRel); e != nil {
			return e
		}
		_, e := (&compiler{docs: docs, now: nowMS()}).compile(d.Filter, 0)
		return e
	}
	if d.Filter != nil || d.ScopeRel != "" || len(d.LibraryIDs) > 0 {
		return invalid("只有集合支持筛选范围")
	}
	return nil
}

func replaceTag(r *Rule, from, to string) bool {
	if r == nil {
		return false
	}
	hit := replaceTag(r.Not, from, to)
	for _, children := range [][]Rule{r.All, r.Any} {
		for i := range children {
			if replaceTag(&children[i], from, to) {
				hit = true
			}
		}
	}
	if r.Field == "tags" || r.Field == "group" {
		raw, _ := json.Marshal(r.Value)
		var ids []string
		if json.Unmarshal(raw, &ids) == nil && slices.Contains(ids, from) {
			hit = true
			ids = slices.DeleteFunc(ids, func(id string) bool { return id == from })
			if !slices.Contains(ids, to) {
				ids = append(ids, to)
			}
			r.Value = ids
		}
	}
	return hit
}
func beginEdit(ctx context.Context, tx *sql.Tx, expected *int64) (int64, error) {
	var rev int64
	if e := tx.QueryRowContext(ctx, "UPDATE organization SET revision=revision+1 RETURNING revision").Scan(&rev); e != nil {
		return 0, e
	}
	if expected != nil && *expected != rev-1 {
		return 0, conflict("整理数据已变化，请刷新后重试")
	}
	return rev, nil
}
func storeEntry(ctx context.Context, tx *sql.Tx, d Entry) error {
	d.Count = 0
	d.Used = 0
	raw, e := json.Marshal(d)
	if e != nil {
		return e
	}
	_, e = tx.ExecContext(ctx, "INSERT INTO catalog(id,kind,doc) VALUES(?,?,?) ON CONFLICT(id) DO UPDATE SET doc=excluded.doc", d.ID, d.Kind, string(raw))
	return e
}

func (s *StateStore) Catalog(ctx context.Context, kind, action string, r CatalogRequest) (Catalog, error) {
	var out Catalog
	if !slices.Contains([]string{"", "tag", "tag-group", "collection", "collection-group"}, kind) {
		return out, invalid("未知类型")
	}
	if (action == "usage" || action == "merge" || r.Unused) && kind != "tag" {
		return out, invalid("usage、merge 和 unused 仅适用于标签")
	}
	if r.Limit < 0 || r.Limit > 256 || r.Offset < 0 {
		return out, invalid("分页范围无效")
	}
	read := action == "list" || action == "get" || action == "usage"
	if (action == "update" || action == "delete" || action == "merge") && r.Revision == nil {
		return out, invalid("请先读取条目并提供 metadataRevision")
	}
	if !read && kind == "" {
		return out, invalid("缺少类型")
	}
	tx, e := s.db.BeginTx(ctx, nil)
	if e != nil {
		return out, e
	}
	defer tx.Rollback()
	if read {
		e = tx.QueryRowContext(ctx, "SELECT revision FROM organization").Scan(&out.Revision)
	} else {
		out.Revision, e = beginEdit(ctx, tx, r.Revision)
	}
	if e != nil {
		return out, e
	}
	docs, e := catalogMap(ctx, tx, "", (read || action == "update") && (kind == "" || kind == "tag"))
	if e != nil {
		return out, e
	}
	if read {
		out.Items = []Entry{}
		for _, d := range docs {
			if kind != "" && d.Kind != kind || r.ID != "" && r.ID != d.ID || !d.Matches(r.Keyword) || r.Unused && d.Count != 0 {
				continue
			}
			out.Items = append(out.Items, d)
		}
		if action != "list" && (r.ID == "" || len(out.Items) == 0) {
			return out, missingEntry("条目不存在")
		}
		slices.SortFunc(out.Items, func(a, b Entry) int {
			if a.Pinned != b.Pinned {
				if a.Pinned {
					return -1
				}
				return 1
			}
			return cmp.Or(cmp.Compare(a.Position, b.Position), cmp.Compare(b.Used, a.Used), cmp.Compare(a.Name, b.Name), cmp.Compare(a.ID, b.ID))
		})
		if action == "usage" {
			out.ByLibrary = map[string]int{}
			rows, err := tx.QueryContext(ctx, "SELECT m.lib,count(*) FROM media_tags t JOIN media m ON m.id=t.media WHERE t.tag=? GROUP BY m.lib", r.ID)
			if err != nil {
				return out, err
			}
			defer rows.Close()
			for rows.Next() {
				var id string
				var n int
				if err = rows.Scan(&id, &n); err != nil {
					return out, err
				}
				out.ByLibrary[id] = n
			}
			if err = rows.Err(); err != nil {
				return out, err
			}
			for _, d := range docs {
				if d.Kind == "collection" && replaceTag(d.Filter, r.ID, r.ID) {
					out.ReferencedBy = append(out.ReferencedBy, d.ID)
				}
			}
			slices.Sort(out.ReferencedBy)
		}
		if action == "list" {
			if r.Offset > 0 && r.Revision == nil {
				return out, invalid("翻页需要 metadataRevision")
			}
			if r.Revision != nil && *r.Revision != out.Revision {
				return out, conflict("列表已变化，请从头读取")
			}
			out.Items = out.Items[min(r.Offset, len(out.Items)):]
			if r.Limit > 0 && len(out.Items) > r.Limit {
				out.Items = out.Items[:r.Limit]
				out.Next = r.Offset + r.Limit
			}
		}
		return out, nil
	}
	switch action {
	case "create", "update":
		if len(r.Entries) < 1 || len(r.Entries) > 256 {
			return out, invalid("entries 需要 1–256 项")
		}
		for _, d := range r.Entries {
			d.Kind = kind
			d.Used = 0
			d.Count = 0
			d.Name = strings.TrimSpace(d.Name)
			if action == "create" {
				d.ID = kind + "_" + rand.Text()
			} else if docs[d.ID].Kind != kind || builtIn(d.ID) {
				return out, missingEntry("无法编辑内置或不存在的条目")
			}
			if d.ScopeRel != "" {
				d.ScopeRel, e = ValidateRelativePath(d.ScopeRel)
				if e != nil {
					return out, e
				}
			}
			if e = validateEntry(d, docs); e != nil {
				return out, e
			}
			for _, id := range d.LibraryIDs {
				var found int
				if tx.QueryRowContext(ctx, "SELECT 1 FROM libraries WHERE id=?", id).Scan(&found) != nil {
					return out, missingEntry("媒体库不存在")
				}
			}
			if e = storeEntry(ctx, tx, d); e != nil {
				return out, e
			}
			d.Count = docs[d.ID].Count
			d.Used = docs[d.ID].Used
			docs[d.ID] = d
			out.Items = append(out.Items, d)
		}
	case "merge", "delete":
		src := docs[r.ID]
		if src.Kind != kind || builtIn(src.ID) {
			return out, missingEntry("无法移除内置或不存在的条目")
		}
		to := ""
		if action == "merge" {
			to = r.TargetID
			dst := docs[to]
			if kind != "tag" || dst.Kind != "tag" || src.ID == to {
				return out, invalid("需要两个不同的标签")
			}
			dst.Aliases = append(append(dst.Aliases, src.Name), src.Aliases...)
			for _, g := range src.GroupIDs {
				if !slices.Contains(dst.GroupIDs, g) {
					dst.GroupIDs = append(dst.GroupIDs, g)
				}
			}
			if e = storeEntry(ctx, tx, dst); e != nil {
				return out, e
			}
			if _, e = tx.ExecContext(ctx, "INSERT OR IGNORE INTO media_tags SELECT media,? FROM media_tags WHERE tag=?", to, src.ID); e != nil {
				return out, e
			}
		}
		for _, d := range docs {
			changed := replaceTag(d.Filter, src.ID, to)
			if changed && to == "" {
				return out, conflict("智能集合「" + d.Name + "」仍引用此条目")
			}
			if slices.Contains(d.GroupIDs, src.ID) {
				d.GroupIDs = slices.DeleteFunc(d.GroupIDs, func(id string) bool { return id == src.ID })
				changed = true
			}
			if changed {
				if e = storeEntry(ctx, tx, d); e != nil {
					return out, e
				}
			}
		}
		if _, e = tx.ExecContext(ctx, "UPDATE media SET edited=? WHERE id IN (SELECT media FROM media_tags WHERE tag=?)", out.Revision, src.ID); e != nil {
			return out, e
		}
		if _, e = tx.ExecContext(ctx, "DELETE FROM media_tags WHERE tag=?", src.ID); e != nil {
			return out, e
		}
		if _, e = tx.ExecContext(ctx, "DELETE FROM catalog WHERE id=?", src.ID); e != nil {
			return out, e
		}
	default:
		return out, invalid("不支持的整理命令")
	}
	return out, tx.Commit()
}
