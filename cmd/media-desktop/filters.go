package main

import (
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/ANIAN0/media-library/internal/core"
	"github.com/egoist/mygo/ui"
	"github.com/kubai087/kubai-icons/packages/mygo/line"
)

type ruleEditor struct {
	field, op, value string
	editing          bool
	revision         int64
	join             int
}
type fieldChoice struct{ key, title, kind string }

var fields = []fieldChoice{
	{"keyword", "关键词", "text"}, {"name", "名称", "text"}, {"path", "路径", "text"}, {"format", "扩展名", "format"}, {"kind", "类型", "format"}, {"platform", "平台", "text"}, {"author", "作者 ID", "text"}, {"authorName", "作者", "text"}, {"postId", "作品 ID", "text"}, {"note", "备注", "text"},
	{"width", "宽度", "number"}, {"height", "高度", "number"}, {"ratio", "宽高比", "number"}, {"size", "大小 (B)", "number"}, {"duration", "时长 (秒)", "number"}, {"rating", "评分", "number"},
	{"added", "首次收录", "date"}, {"modified", "修改时间", "date"}, {"published", "发布时间", "date"},
	{"orientation", "方向", "orientation"}, {"favorite", "收藏", "bool"}, {"live", "实况", "bool"}, {"online", "在线", "bool"},
}

func (a *desktopApp) filterPanel(c *ui.Context, p appPalette) {
	o := &a.org
	ui.Row(c).Gap(4).Children(func() {
		if linkBtn(c, p, "reset-rules", nil, "清除筛选") {
			a.clearFilters()
		}
		if o.editor.editing {
			if primaryBtn(c, p, "apply-rules", nil, "使用当前条件", "") {
				a.saveRules()
			}
			if linkBtn(c, p, "discard-rules", nil, "取消") {
				o.editor.editing = false
				o.tab = 2
				o.resetFilter()
				o.advanced = o.edit.Filter
				a.scopeRel = o.edit.ScopeRel
				a.searchQuery = ""
				a.lastQuery = ""
				a.typeTab = 0
				a.authorID = ""
				a.platform = ""
				a.runQueryAsync(true, "")
			}
		} else if a.picker == nil && linkBtn(c, p, "save-rules", nil, "存为智能集合") {
			a.saveRules()
		}
	})
	if o.editor.editing {
		ui.Text(c, "编辑集合  "+o.edit.Name).FontSize(12).TextColor(p.selInk)
	} else {
		sectionLabel(c, p, "智能集合", nil)
		for _, d := range o.catalog.Items {
			if d.Kind != "collection" || len(d.LibraryIDs) > 0 && !slices.Contains(d.LibraryIDs, a.activeLib.ID) {
				continue
			}
			title := d.Name
			if len(d.GroupIDs) > 0 {
				title = o.entry(d.GroupIDs[0]).Name + " / " + title
			}
			if navRow(c, p, "collection-"+d.ID, line.Folder(), d.Icon+" "+title, "", o.collection == d.ID, false).Clicked() {
				if o.collection == d.ID {
					o.collection = ""
				} else {
					o.collection = d.ID
					if d.SortBy != "" {
						a.sortBy = d.SortBy
					}
					if d.Order != "" {
						a.order = d.Order
					}
				}
				a.runQueryAsync(true, "")
			}
		}
	}
	sectionLabel(c, p, "组合条件", nil)
	if o.advanced != nil {
		if next, changed := o.ruleRows(c, p, o.advanced, "filter", 0); changed {
			o.advanced = next
			a.runQueryAsync(true, "")
		}
	}
	ed := &o.editor
	if ed.field == "" {
		ed.field = "rating"
		ed.op = "gte"
	}
	var f fieldChoice
	for _, x := range fields {
		if x.key == ed.field {
			f = x
		}
	}
	ops := map[string]string{"eq": "等于", "contains": "包含", "gte": "至少", "lte": "至多", "gt": "大于", "lt": "小于", "lastDays": "最近天数"}
	ui.Row(c).Gap(6).Children(func() {
		secondaryBtn(c, p, "choose-field", nil, f.title, "").PopoverMenuButton(func(m *ui.Menu) {
			for _, x := range fields {
				if m.Item(x.title).Chosen() {
					ed.field = x.key
					ed.op = "eq"
					ed.value = ""
				}
			}
		}, ui.PopoverMenuButtonOptions{})
		choices := []string{"eq"}
		switch f.kind {
		case "text":
			choices = append(choices, "contains")
		case "date":
			choices = append(choices, "lastDays", "gte", "lte")
		case "number":
			choices = append(choices, "gte", "lte", "gt", "lt")
		}
		secondaryBtn(c, p, "choose-op", nil, ops[ed.op], "").PopoverMenuButton(func(m *ui.Menu) {
			for _, op := range choices {
				if m.Item(ops[op]).Chosen() {
					ed.op = op
				}
			}
		}, ui.PopoverMenuButtonOptions{})
	})
	if f.kind == "bool" || f.kind == "orientation" || f.key == "kind" {
		options := []string{"true", "false"}
		if f.kind == "orientation" {
			options = []string{"portrait", "landscape", "square"}
		} else if f.key == "kind" {
			options = []string{"image", "gif", "video"}
		}
		names := map[string]string{"true": "是", "false": "否", "portrait": "竖图", "landscape": "横图", "square": "方形", "image": "图片", "gif": "动图", "video": "视频"}
		if !slices.Contains(options, ed.value) {
			ed.value = options[0]
		}
		secondaryBtn(c, p, "filter-enum", nil, names[ed.value], "").PopoverMenuButton(func(m *ui.Menu) {
			for _, v := range options {
				if m.Item(names[v]).Chosen() {
					ed.value = v
				}
			}
		}, ui.PopoverMenuButtonOptions{})
	} else {
		hint := "条件值"
		if f.kind == "date" && ed.op != "lastDays" {
			hint = "年-月-日"
		}
		ui.TextInput(c.Key("field-value"), &ed.value).Placeholder(hint).FillWidth().Height(ctrlHeight)
	}
	ui.Row(c).Gap(4).Children(func() {
		segTabs(c, p, "add-mode", &ed.join, "且", "或", "排除")
		if primaryBtn(c, p, "add-rule", nil, "添加", "") {
			var value any = ed.value
			if f.kind == "number" || ed.op == "lastDays" {
				v, e := strconv.ParseFloat(ed.value, 64)
				if e != nil || math.IsNaN(v) || math.IsInf(v, 0) {
					a.errMsg = "请填写数值"
					return
				}
				value = v
			}
			if f.kind == "bool" {
				value = ed.value == "true"
			}
			a.addRule(&core.Rule{Field: f.key, Op: ed.op, Value: value})
		}
	})
	secondaryBtn(c, p, "filter-group", nil, "按标签组添加条件", "").PopoverMenuButton(func(m *ui.Menu) {
		for _, g := range o.catalog.Items {
			if g.Kind == "tag-group" && m.Item(g.Name).Chosen() {
				a.addRule(&core.Rule{Field: "group", Op: "any", Value: []string{g.ID}})
			}
		}
	}, ui.PopoverMenuButtonOptions{})
	sectionLabel(c, p, fmt.Sprintf("标签 · %d", len(o.tags)), nil)
	if segTabs(c, p, "tag-mode", &o.mode, "全部包含", "任一", "排除") {
		a.runQueryAsync(true, "")
	}
	a.tagList(c, p, func(d core.Entry) { o.tags = toggle(o.tags, d.ID); a.runQueryAsync(true, "") })
}
func (a *desktopApp) addRule(r *core.Rule) {
	o := &a.org
	if o.editor.join == 2 {
		r = &core.Rule{Not: r}
	}
	if o.editor.join == 1 && o.advanced != nil {
		if o.advanced.Any != nil {
			o.advanced = &core.Rule{Any: append(slices.Clone(o.advanced.Any), *r)}
		} else {
			o.advanced = &core.Rule{Any: []core.Rule{*o.advanced, *r}}
		}
	} else {
		o.advanced = core.Together(o.advanced, r)
	}
	a.runQueryAsync(true, "")
}
func (a *desktopApp) saveRules() {
	o := &a.org
	r := o.rule()
	d := o.entry(o.collection)
	r = core.Together(d.Filter, r)
	if d.ScopeRel != "" {
		r = core.Together(r, &core.Rule{Field: "folder", Op: "under", Value: d.ScopeRel})
	}
	for _, pair := range [][2]string{{"kind", a.kindFilter()}, {"author", a.authorID}, {"platform", a.platform}, {"search", a.searchQuery}} {
		if pair[1] != "" {
			r = core.Together(r, &core.Rule{Field: pair[0], Op: "eq", Value: pair[1]})
		}
	}
	if r == nil {
		r = &core.Rule{Field: "size", Op: "gte", Value: float64(0)}
	}
	if o.editor.editing {
		o.edit.Filter = r
		o.edit.ScopeRel = a.scopeRel
		o.edit.SortBy = a.sortBy
		o.edit.Order = a.order
		o.editor.editing = false
		o.tab = 2
		return
	}
	o.startEntry(core.Entry{Kind: "collection", Filter: r, LibraryIDs: []string{a.activeLib.ID}, ScopeRel: a.scopeRel, SortBy: a.sortBy, Order: a.order})
}
func (o *organizer) startEntry(d core.Entry) {
	o.tab = 2
	o.edit = d
	o.aliases = strings.Join(d.Aliases, ", ")
	o.merge = ""
	o.confirm = ""
	o.editor.editing = false
	o.editor.revision = o.catalog.Revision
}
func (a *desktopApp) managePanel(c *ui.Context, p appPalette) {
	o := &a.org
	ui.Row(c).Gap(2).Children(func() {
		for _, item := range [][2]string{{"tag", "新标签"}, {"tag-group", "标签组"}, {"collection-group", "集合组"}} {
			if linkBtn(c, p, "new-"+item[0], nil, item[1]) {
				o.startEntry(core.Entry{Kind: item[0]})
			}
		}
	})
	d := &o.edit
	if d.Kind != "" {
		hint := "名称"
		if d.Kind == "tag" && d.ID == "" {
			hint = "标签名，逗号分隔可批量新增"
		}
		ui.TextInput(c.Key("org-name"), &d.Name).Placeholder(hint).FillWidth().Height(ctrlHeight)
		ui.TextInput(c.Key("org-color"), &d.Color).Placeholder("颜色 #RRGGBB").FillWidth().Height(ctrlHeight)
		if d.Kind == "tag" {
			ui.TextInput(c.Key("org-alias"), &o.aliases).Placeholder("别名，逗号分隔").FillWidth().Height(ctrlHeight)
		}
		if d.Kind == "collection" {
			ui.TextInput(c.Key("org-icon"), &d.Icon).Placeholder("图标").FillWidth().Height(ctrlHeight)
			ui.TextInput(c.Key("org-scope"), &d.ScopeRel).Placeholder("目录范围，留空为根目录").FillWidth().Height(ctrlHeight)
			secondaryBtn(c, p, "org-libraries", nil, fmt.Sprintf("限定媒体库 · %d（0 为全部）", len(d.LibraryIDs)), "").PopoverMenuButton(func(m *ui.Menu) {
				for _, lib := range a.libraries {
					if m.Item(mark(slices.Contains(d.LibraryIDs, lib.ID)) + lib.Name).Chosen() {
						d.LibraryIDs = toggle(d.LibraryIDs, lib.ID)
					}
				}
			}, ui.PopoverMenuButtonOptions{})
			if d.Filter != nil {
				if next, changed := o.ruleRows(c, p, d.Filter, "collection", 0); changed {
					d.Filter = next
				}
			}
			if linkBtn(c, p, "load-rule", nil, "编辑条件并预览") {
				if len(d.LibraryIDs) > 0 && !slices.Contains(d.LibraryIDs, a.activeLib.ID) {
					a.errMsg = "请先切换到此集合包含的媒体库"
					return
				}
				o.resetFilter()
				o.editor.editing = true
				o.advanced = d.Filter
				o.tab = 0
				a.scopeRel = d.ScopeRel
				a.searchQuery = ""
				a.lastQuery = ""
				a.authorID = ""
				a.platform = ""
				a.typeTab = 0
				if d.SortBy != "" {
					a.sortBy = d.SortBy
				}
				if d.Order != "" {
					a.order = d.Order
				}
				a.runQueryAsync(true, "")
			}
		}
		for _, g := range o.catalog.Items {
			if g.Kind == d.Kind+"-group" && linkBtn(c, p, "group-member-"+g.ID, nil, mark(slices.Contains(d.GroupIDs, g.ID))+shortName(g.Name)) {
				d.GroupIDs = toggle(d.GroupIDs, g.ID)
			}
		}
		ui.Row(c).Gap(2).Children(func() {
			if linkBtn(c, p, "pin", nil, mark(d.Pinned)+"置顶") {
				d.Pinned = !d.Pinned
			}
			if linkBtn(c, p, "up", nil, "前移") {
				d.Position--
			}
			if linkBtn(c, p, "down", nil, "后移") {
				d.Position++
			}
			if primaryBtn(c, p, "save-entry", nil, "保存", "") {
				entries := []core.Entry{*d}
				action := "update"
				if d.ID == "" {
					action = "create"
				}
				if d.Kind == "tag" {
					entries[0].Aliases = splitNames(o.aliases)
					if d.ID == "" {
						names := splitNames(d.Name)
						if len(names) > 1 {
							entries = nil
							for _, n := range names {
								x := *d
								x.Name = n
								entries = append(entries, x)
							}
						}
					}
				}
				if d.Kind == "collection" && d.Filter == nil {
					a.errMsg = "请先添加集合条件"
					return
				}
				a.mutateCatalog(action, entries)
			}
		})
		if d.ID != "" && d.Kind == "tag" {
			secondaryBtn(c, p, "merge-to", nil, "合并到 "+shortName(o.entry(o.merge).Name), "").PopoverMenuButton(func(m *ui.Menu) {
				for _, t := range o.catalog.Items {
					if t.Kind == "tag" && t.ID != d.ID && m.Item(t.Name).Chosen() {
						o.merge = t.ID
						o.confirm = ""
					}
				}
			}, ui.PopoverMenuButtonOptions{})
		}
		if d.ID != "" {
			ui.Row(c).Gap(2).Children(func() {
				if linkBtn(c, p, "delete-entry", nil, "删除") {
					o.confirm = "delete"
				}
				if o.merge != "" && linkBtn(c, p, "merge-entry", nil, "合并") {
					o.confirm = "merge"
				}
				if d.Kind == "collection" && linkBtn(c, p, "copy-entry", nil, "复制") {
					d.ID = ""
					d.Name += " 副本"
					o.confirm = ""
				}
			})
			if o.confirm != "" {
				ui.Textf(c, "将%s「%s」，关联 %d 项", map[string]string{"delete": "删除", "merge": "合并"}[o.confirm], d.Name, d.Count).FontSize(12).TextColor(p.text)
				if primaryBtn(c, p, "confirm", nil, "确认操作", "") {
					a.mutateCatalog(o.confirm, nil)
				}
				if linkBtn(c, p, "cancel-org", nil, "取消") {
					o.confirm = ""
				}
			}
		}
	}
	sectionLabel(c, p, "分组与智能集合", nil)
	for _, x := range o.catalog.Items {
		if x.Kind == "tag" || !strings.Contains(x.ID, "_") {
			continue
		}
		if navRow(c, p, "manage-"+x.ID, line.Folder(), x.Name, map[string]string{"collection": "集合", "collection-group": "集合组", "tag-group": "标签组"}[x.Kind], x.ID == d.ID, false).Clicked() {
			o.startEntry(x)
		}
	}
	a.tagList(c, p, func(x core.Entry) { o.startEntry(x) })
}
func (a *desktopApp) mutateCatalog(action string, entries []core.Entry) {
	o := &a.org
	if o.busy {
		return
	}
	rev := o.editor.revision
	r := core.CatalogRequest{ID: o.edit.ID, TargetID: o.merge, Entries: entries, Revision: &rev}
	kind, gen, ctx := o.edit.Kind, a.currentGen(), a.session
	o.busy = true
	o.progress = "正在保存…"
	a.wg.Add(1)
	go func() {
		defer a.wg.Done()
		_, e := a.svc.State.Catalog(ctx, kind, action, r)
		a.win.Update(func() {
			if gen != a.currentGen() {
				return
			}
			o.busy = false
			if e != nil {
				a.errMsg = core.AsError(e).Message
				return
			}
			o.startEntry(core.Entry{})
			o.group = ""
			a.errMsg = ""
			if action == "delete" || action == "merge" {
				o.resetFilter()
			}
			a.runQueryAsync(true, "")
		})
	}()
}
