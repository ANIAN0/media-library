package core

import (
	"encoding/json"
	"slices"
	"strings"
	"time"
)

type Rule struct {
	All   []Rule `json:"all,omitempty"`
	Any   []Rule `json:"any,omitempty"`
	Not   *Rule  `json:"not,omitempty"`
	Field string `json:"field,omitempty"`
	Op    string `json:"op,omitempty"`
	Value any    `json:"value,omitempty"`
}

func Together(a, b *Rule) *Rule {
	if a == nil {
		return b
	}
	if b == nil {
		return a
	}
	if len(a.All) > 0 {
		return &Rule{All: append(slices.Clone(a.All), *b)}
	}
	return &Rule{All: []Rule{*a, *b}}
}

type compiler struct {
	docs   map[string]Entry
	args   []any
	now    int64
	count  int
	online bool
	probe  bool
}

func (b *compiler) compile(r *Rule, depth int) (string, error) {
	if r == nil {
		return "1", nil
	}
	b.count++
	if b.count > 128 || depth > 10 || len(b.args) > 2048 {
		return "", invalid("条件最多 128 个节点、10 层")
	}
	modes := 0
	for _, v := range []bool{r.All != nil, r.Any != nil, r.Not != nil, r.Field != ""} {
		if v {
			modes++
		}
	}
	if modes != 1 || r.Field == "" && (r.Op != "" || r.Value != nil) {
		return "", invalid("每个节点需要一种条件")
	}
	if r.Not != nil {
		q, e := b.compile(r.Not, depth+1)
		return "NOT (" + q + ")", e
	}
	if r.Field == "" {
		children, join := r.All, " AND "
		if children == nil {
			children, join = r.Any, " OR "
		}
		if len(children) == 0 {
			return "", invalid("条件组不能为空")
		}
		var parts []string
		for i := range children {
			q, e := b.compile(&children[i], depth+1)
			if e != nil {
				return "", e
			}
			parts = append(parts, q)
		}
		return "(" + strings.Join(parts, join) + ")", nil
	}
	if r.Field == "search" && r.Op == "eq" {
		v, ok := r.Value.(string)
		if !ok {
			return "", invalid("搜索值无效")
		}
		v = strings.ToLower(strings.TrimSpace(v))
		b.args = append(b.args, v, v)
		return "(instr(c.search_blob,?)>0 OR instr(lower(coalesce(p.text,'')),?)>0)", nil
	}
	if r.Field == "folder" && r.Op == "under" {
		v, ok := r.Value.(string)
		if !ok {
			return "", invalid("目录无效")
		}
		b.args = append(b.args, v, v+"/")
		return "(c.folder_path=? OR instr(c.folder_path,?)=1)", nil
	}
	if r.Field == "tags" || r.Field == "group" {
		const base = "SELECT 1 FROM org.media_tags mt WHERE mt.media=a.id"
		if r.Field == "tags" && r.Op == "empty" && r.Value == nil {
			return "NOT EXISTS(" + base + ")", nil
		}
		raw, _ := json.Marshal(r.Value)
		var ids []string
		if json.Unmarshal(raw, &ids) != nil || len(ids) == 0 || len(ids) > 256 || !slices.Contains([]string{"all", "any", "none"}, r.Op) {
			return "", invalid("标签条件需要 all/any/none 和 ID 数组")
		}
		var sub []string
		for _, id := range ids {
			d := b.docs[id]
			if r.Field == "tags" && d.Kind != "tag" || r.Field == "group" && d.Kind != "tag-group" {
				return "", missingEntry("标签或分组不存在 " + id)
			}
			if r.Field == "tags" {
				sub = append(sub, "EXISTS("+base+" AND mt.tag=?)")
			} else {
				sub = append(sub, "EXISTS("+base+" AND mt.tag IN (SELECT t.id FROM org.catalog t,json_each(t.doc,'$.groupIds') g WHERE t.kind='tag' AND g.value=?))")
			}
			b.args = append(b.args, id)
		}
		join := " OR "
		if r.Op == "all" {
			join = " AND "
		}
		q := "(" + strings.Join(sub, join) + ")"
		if r.Op == "none" {
			q = "NOT " + q
		}
		return q, nil
	}
	col := map[string]string{"mediaId": "a.id", "name": "f.name", "path": "f.rel_path", "kind": "c.kind", "platform": "p.platform", "author": "p.author_id", "authorName": "p.author_name", "postId": "p.post_id", "note": "a.note", "keyword": "c.search_blob||' '||coalesce(p.text,'')||' '||a.note", "orientation": "CASE WHEN pr.width>pr.height THEN 'landscape' WHEN pr.width<pr.height THEN 'portrait' WHEN pr.width>0 THEN 'square' END", "format": "f.name"}[r.Field]
	if col != "" {
		v, ok := r.Value.(string)
		if !ok {
			return "", invalid("文本条件需要字符串")
		}
		if r.Field == "orientation" {
			b.probe = true
		}
		if r.Field == "format" {
			if r.Op != "eq" || v == "" {
				return "", invalid("格式使用 eq")
			}
			b.args = append(b.args, "%."+escapeLike(strings.TrimPrefix(v, ".")))
			return `f.name LIKE ? ESCAPE '\'`, nil
		}
		b.args = append(b.args, v)
		switch r.Op {
		case "contains":
			return "instr(lower(coalesce(" + col + ",'')),lower(?))>0", nil
		case "eq":
			return "coalesce(" + col + ",'')=? COLLATE NOCASE", nil
		}
		return "", invalid("文本支持 eq、contains")
	}
	if r.Field == "favorite" || r.Field == "live" || r.Field == "online" {
		v, ok := r.Value.(bool)
		if !ok || r.Op != "eq" {
			return "", invalid("需要 eq 和布尔值")
		}
		if r.Field == "online" {
			if v == b.online {
				return "1", nil
			}
			return "0", nil
		}
		b.args = append(b.args, v)
		if r.Field == "live" {
			return "(c.motion_rel!='')=?", nil
		}
		return "a.favorite=?", nil
	}
	col = map[string]string{"size": "c.size", "rating": "a.rating", "width": "nullif(pr.width,0)", "height": "nullif(pr.height,0)", "ratio": "1.0*pr.width/nullif(pr.height,0)", "duration": "nullif(pr.duration,0)", "added": "a.added", "modified": "f.mtime_ns/1000000", "published": "unixepoch(p.published_at)*1000"}[r.Field]
	op := map[string]string{"eq": "=", "gte": ">=", "lte": "<=", "gt": ">", "lt": "<"}[r.Op]
	if col == "" {
		return "", invalid("未知条件字段 " + r.Field)
	}
	if strings.Contains(col, "pr.") {
		b.probe = true
	}
	value := r.Value
	if slices.Contains([]string{"added", "modified", "published"}, r.Field) {
		if r.Op == "lastDays" {
			d, ok := value.(float64)
			if !ok || d <= 0 || d > 36500 {
				return "", invalid("最近天数无效")
			}
			b.args = append(b.args, b.now-int64(d*86400000), b.now)
			return "coalesce((" + col + ") BETWEEN ? AND ?,0)", nil
		} else if v, ok := value.(string); ok {
			t, ok := parseFilterTime(v)
			if !ok {
				return "", invalid("日期无效")
			}
			if len(v) == 10 {
				if op == "=" {
					b.args = append(b.args, t.UnixMilli(), t.AddDate(0, 0, 1).UnixMilli()-1)
					return "coalesce((" + col + ") BETWEEN ? AND ?,0)", nil
				}
				if op == "<=" || op == ">" {
					t = t.AddDate(0, 0, 1).Add(-time.Millisecond)
				}
			}
			value = t.UnixMilli()
		}
	}
	switch value.(type) {
	case float64, int, int64:
	default:
		return "", invalid("需要数值")
	}
	if op == "" {
		return "", invalid("比较符无效")
	}
	b.args = append(b.args, value)
	return "coalesce((" + col + ")" + op + "?,0)", nil
}
func builtins() []Entry {
	return []Entry{
		{ID: "untagged", Kind: "collection", Name: "未打标签", Filter: &Rule{Field: "tags", Op: "empty"}},
		{ID: "recent", Kind: "collection", Name: "最近 7 天", Filter: &Rule{Field: "added", Op: "lastDays", Value: float64(7)}},
		{ID: "favorites", Kind: "collection", Name: "收藏", Filter: &Rule{Field: "favorite", Op: "eq", Value: true}},
	}
}
func usesField(r *Rule, name string) bool {
	if r == nil {
		return false
	}
	if r.Field == name || usesField(r.Not, name) {
		return true
	}
	for _, list := range [][]Rule{r.All, r.Any} {
		for i := range list {
			if usesField(&list[i], name) {
				return true
			}
		}
	}
	return false
}
func nowMS() int64 { return time.Now().UnixMilli() }
