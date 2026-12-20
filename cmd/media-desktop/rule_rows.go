package main

import (
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/ANIAN0/media-library/internal/core"
	"github.com/egoist/mygo/ui"
	"github.com/kubai087/kubai-icons/packages/mygo/line"
)

func (o *organizer) conditionLabel(r *core.Rule) string {
	field := map[string]string{"tags": "标签", "group": "标签组", "folder": "目录", "search": "搜索", "mediaId": "素材"}[r.Field]
	for _, f := range fields {
		if f.key == r.Field {
			field = f.title
			break
		}
	}
	if field == "" {
		field = r.Field
	}
	op := map[string]string{"eq": "等于", "contains": "包含", "gte": "至少", "lte": "至多", "gt": "大于", "lt": "小于", "lastDays": "最近天数", "all": "全部包含", "any": "包含任一", "none": "排除", "under": "在此范围"}[r.Op]
	if r.Op == "empty" {
		return "未打标签"
	}
	value := fmt.Sprint(r.Value)
	if r.Field == "tags" || r.Field == "group" {
		var ids []string
		raw, _ := json.Marshal(r.Value)
		if json.Unmarshal(raw, &ids) == nil {
			for i, id := range ids {
				if name := o.entry(id).Name; name != "" {
					ids[i] = name
				}
			}
			value = strings.Join(ids, "、")
		}
	} else if b, ok := r.Value.(bool); ok {
		if b {
			value = "是"
		} else {
			value = "否"
		}
	} else if r.Field == "kind" || r.Field == "orientation" {
		if label := map[string]string{"portrait": "竖图", "landscape": "横图", "square": "方形", "image": "图片", "gif": "动图", "video": "视频"}[value]; label != "" {
			value = label
		}
	}
	return strings.Join([]string{field, op, value}, " ")
}

// Copy only the edited branch. A running query and the saved catalog may still
// reference the original nodes.
func (o *organizer) ruleRows(c *ui.Context, p appPalette, r *core.Rule, key string, depth int) (*core.Rule, bool) {
	if r == nil {
		return nil, false
	}
	children := r.All
	if r.Any != nil {
		children = r.Any
	}
	var remove, invert, flip bool
	ui.Row(c.Key(key)).FillWidth().Padding(0, 0, 0, float32(min(depth, 5)*9)).AlignItems(ui.Center).Gap(2).Children(func() {
		switch {
		case r.Not != nil:
			ui.Text(c, "排除以下条件").FontSize(12).TextColor(p.textMuted).Grow(1)
		case r.Field != "":
			ui.Text(c, o.conditionLabel(r)).FontSize(12).TextColor(p.text).Grow(1)
		default:
			label := "全部满足"
			if r.Any != nil {
				label = "满足任一"
			}
			flip = secondaryBtn(c, p, key+"-logic", nil, label, "切换全部 / 任一").Clicked()
			ui.Spacer(c)
		}
		label := "排除"
		if r.Not != nil {
			label = "取消排除"
		}
		invert = linkBtn(c, p, key+"-negate", nil, label)
		remove = miniIconBtn(c, p, key+"-remove", line.X(), 13, p.textMuted, "移除此条件")
	})
	if remove {
		return nil, true
	}
	if invert {
		if r.Not != nil {
			return r.Not, true
		}
		return &core.Rule{Not: r}, true
	}
	if flip {
		return &core.Rule{Any: r.All, All: r.Any}, true
	}
	if r.Not != nil {
		next, changed := o.ruleRows(c, p, r.Not, key+"-not", depth+1)
		if changed {
			if next == nil {
				return nil, true
			}
			return &core.Rule{Not: next}, true
		}
	}
	for i := range children {
		next, changed := o.ruleRows(c, p, &children[i], key+"-"+strconv.Itoa(i), depth+1)
		if !changed {
			continue
		}
		updated := slices.Clone(children)
		if next == nil {
			updated = slices.Delete(updated, i, i+1)
		} else {
			updated[i] = *next
		}
		if len(updated) == 0 {
			return nil, true
		}
		if len(updated) == 1 {
			return &updated[0], true
		}
		if r.Any != nil {
			return &core.Rule{Any: updated}, true
		}
		return &core.Rule{All: updated}, true
	}
	return r, false
}
