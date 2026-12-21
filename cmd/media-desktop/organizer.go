package main

import (
	"context"
	"crypto/rand"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/ANIAN0/media-library/internal/core"
	"github.com/egoist/mygo/ui"
	"github.com/kubai087/kubai-icons/packages/mygo/line"
)

type organizer struct {
	boxDragged                         bool
	selectionRevision                  uint64
	overwriteNote                      bool
	gridSnapshot                       string
	open, all, busy                    bool
	tab, mode                          int
	collection, search, undo, progress string
	loaded                             core.QueryParams
	catalog                            core.Catalog
	tags, clipboard                    []string
	advanced                           *core.Rule
	selected                           ui.Selection[string]
	prepared                           *core.EditResult
	pending                            core.Change
	note                               string
	cancel                             context.CancelFunc
	edit                               core.Entry
	aliases, confirm, merge            string
	group                              string
	unused                             bool
	editor                             ruleEditor
	box                                ui.Rect
	boxing                             bool
}

func (o *organizer) resetPatch() {
	o.pending = core.Change{}
	o.overwriteNote = false
	o.note = ""
	if o.prepared != nil && o.prepared.Shared != nil && o.prepared.Shared.Note != nil {
		o.note = *o.prepared.Shared.Note
	}
}
func (o *organizer) editing() bool   { return o.open && o.tab == 1 }
func (o *organizer) resetFilter()    { o.collection = ""; o.tags = nil; o.advanced = nil; o.mode = 0 }
func (o *organizer) resetSelection() { o.all = false; o.selected.Clear(); o.selectionChanged() }
func (o *organizer) selectionChanged() {
	o.selectionRevision++
	o.prepared = nil
	o.pending = core.Change{}
	o.note = ""
}
func (o *organizer) rule() *core.Rule {
	if len(o.tags) == 0 {
		return o.advanced
	}
	return core.Together(o.advanced, &core.Rule{Field: "tags", Op: []string{"all", "any", "none"}[o.mode], Value: slices.Clone(o.tags)})
}
func (a *desktopApp) organizeQuery() core.QueryParams {
	return core.QueryParams{ScopeRel: a.scopeRel, AuthorID: a.authorID, Platform: a.platform, Summary: true, Keyword: a.searchQuery, Kind: a.kindFilter(), SortBy: a.sortBy, Order: a.order, Limit: 80, Filter: a.org.rule(), CollectionID: a.org.collection}
}
func toggle(ids []string, id string) []string {
	out := slices.Clone(ids)
	if i := slices.Index(out, id); i >= 0 {
		return slices.Delete(out, i, i+1)
	}
	return append(out, id)
}
func (o *organizer) entry(id string) core.Entry {
	for _, d := range o.catalog.Items {
		if d.ID == id {
			return d
		}
	}
	return core.Entry{}
}
func (a *desktopApp) openOrganizer(tab int) {
	o := &a.org
	o.open = true
	o.tab = tab
	o.resetSelection()
	if tab == 1 && a.detailCard != nil && a.detailCard.MediaID != "" {
		o.selected.Add(a.detailCard.MediaID)
	}
	a.closeDetail()
}
func (a *desktopApp) organizerPanel(c *ui.Context, p appPalette) {
	o := &a.org
	w, _ := c.Size()
	width := min(w, 312)
	if w < 620 {
		width = w
	}
	ui.Column(c).Width(width).FillHeight().Background(p.surface).BorderWidth(0, 0, 0, 1).BorderColor(p.border).Padding(12).Gap(10).Children(func() {
		ui.Row(c).FillWidth().AlignItems(ui.Center).Children(func() {
			tabs := []string{"筛选", "整理", "管理"}
			if a.picker != nil {
				tabs = tabs[:1]
			}
			if segTabs(c, p, "organize-tabs", &o.tab, tabs...) {
				o.search = ""
				o.group = ""
				o.unused = false
				if !o.busy {
					if o.tab != 0 {
						o.editor.editing = false
					}
					a.openOrganizer(o.tab)
				}
			}
			ui.Spacer(c)
			if miniIconBtn(c, p, "close-org", line.X(), 14, p.textMuted, "关闭") {
				o.open = false
			}
		})
		if o.busy {
			ui.Spinner(c)
			ui.Text(c, o.progress).FontSize(12).TextColor(p.text)
			if o.cancel != nil && linkBtn(c, p, "stop-org", nil, "取消操作") {
				o.cancel()
			}
			return
		}
		if a.errMsg != "" {
			ui.Text(c, a.errMsg).FontSize(12).TextColor(p.text)
			if linkBtn(c, p, "retry-org", nil, "重新加载") {
				a.errMsg = ""
				o.startEntry(core.Entry{})
				o.tab = 0
				o.resetFilter()
				a.runQueryAsync(true, "")
			}
		}
		ui.Scroll(c).Grow(1).Children(func() {
			ui.Column(c).FillWidth().Gap(8).Children(func() {
				switch o.tab {
				case 0:
					a.filterPanel(c, p)
				case 1:
					a.editPanel(c, p)
				case 2:
					a.managePanel(c, p)
				}
			})
		})
	})
}
func (a *desktopApp) tagList(c *ui.Context, p appPalette, click func(core.Entry)) {
	o := &a.org
	ui.SearchField(c.Key("org-search"), &o.search).Placeholder("搜索标签或别名").FillWidth().Height(ctrlHeight)
	label := "全部标签"
	if o.group != "" {
		label = o.entry(o.group).Name
	}
	ui.Row(c).Gap(4).Children(func() {
		secondaryBtn(c, p, "group-menu", nil, shortName(label), "").PopoverMenuButton(func(m *ui.Menu) {
			if m.Item("全部标签").Chosen() {
				o.group = ""
			}
			for _, g := range o.catalog.Items {
				if g.Kind == "tag-group" && m.Item(g.Name).Chosen() {
					o.group = g.ID
				}
			}
		}, ui.PopoverMenuButtonOptions{})
		if linkBtn(c, p, "unused", nil, mark(o.unused)+"未使用") {
			o.unused = !o.unused
		}
	})
	shown := 0
	for _, d := range o.catalog.Items {
		if d.Kind != "tag" || !d.Matches(o.search) || o.unused && d.Count > 0 || o.group != "" && !slices.Contains(d.GroupIDs, o.group) {
			continue
		}
		shown++
		selected := slices.Contains(o.tags, d.ID)
		name := d.Name
		if d.Pinned {
			name = "★ " + name
		}
		if o.tab == 1 {
			selected = false
			if v := o.prepared; v != nil {
				n := v.Counts[d.ID]
				if o.pending.Replace != nil {
					n = 0
					if slices.Contains(*o.pending.Replace, d.ID) {
						n = v.Count
					}
				}
				if slices.Contains(o.pending.Add, d.ID) {
					n = v.Count
				}
				if slices.Contains(o.pending.Remove, d.ID) {
					n = 0
				}
				selected = n == v.Count && n > 0
				if selected {
					name = "✓ " + name
				} else if n > 0 {
					name = "− " + name
				}
			}
		}
		if o.tab == 2 {
			selected = d.ID == o.edit.ID
		}
		ui.Row(c.Key("row-" + d.ID)).FillWidth().AlignItems(ui.Center).Gap(4).Children(func() {
			color := d.Color
			if color == "" && len(d.GroupIDs) > 0 {
				color = o.entry(d.GroupIDs[0]).Color
			}
			if len(color) == 7 && color[0] == '#' {
				if _, e := strconv.ParseUint(color[1:], 16, 24); e == nil {
					ui.Box(c).Size(8, 8).Radius(4).Background(ui.Hex(color))
				}
			}
			ui.Column(c).Grow(1).Children(func() {
				row := navRow(c, p, "tag-"+d.ID, line.Image(), name, strconv.Itoa(d.Count), selected, false)
				if row.Clicked() {
					click(d)
				}
			})
		})
	}
	if shown == 0 {
		ui.Text(c, "没有匹配的标签").FontSize(12).TextColor(p.caption)
	}
}
func shortName(s string) string {
	r := []rune(s)
	if len(r) > 10 {
		return string(r[:9]) + "…"
	}
	return s
}
func mark(v bool) string {
	if v {
		return "✓ "
	}
	return ""
}
func (a *desktopApp) editPanel(c *ui.Context, p appPalette) {
	o := &a.org
	if a.loading || (o.gridSnapshot != "" && a.searchQuery != o.loaded.Keyword) {
		ui.Spinner(c)
		return
	}
	if o.gridSnapshot == "" {
		ui.Text(c, "请刷新当前结果后再整理").FontSize(12).TextColor(p.caption)
		if linkBtn(c, p, "refresh-selection", nil, "刷新") {
			a.runQueryAsync(true, "")
		}
		return
	}
	ui.Row(c).Gap(4).Children(func() {
		if secondaryBtn(c, p, "all-results", nil, "全选查询结果", "跨页选择，Ctrl 点击排除").Clicked() {
			o.resetSelection()
			o.all = true
		}
		if linkBtn(c, p, "reset-sel", nil, "清空选择") {
			o.resetSelection()
		}
		if o.undo != "" && linkBtn(c, p, "undo-org", nil, "撤销") {
			a.runEdit("undo")
		}
	})
	if o.all {
		ui.Textf(c, "全部结果，已排除 %d 项", o.selected.Len()).FontSize(12).TextColor(p.text)
	} else {
		shown := 0
		for _, card := range a.cards {
			if o.selected.Has(card.MediaID) {
				shown++
			}
		}
		ui.Textf(c, "已选 %d 项，当前列表外 %d 项", o.selected.Len(), o.selected.Len()-shown).FontSize(12).TextColor(p.text)
	}
	if !o.all && o.selected.Len() == 0 {
		ui.Text(c, "在网格中点选、框选或按 Ctrl / Shift 多选").FontSize(12).TextColor(p.caption)
		return
	}
	if secondaryBtn(c, p, "delete-selected", line.Trash(), "删除选中项", "移到回收站 (Delete)").Clicked() {
		a.deleteSelected()
	}
	if o.prepared == nil {
		if primaryBtn(c, p, "prepare", nil, "预览选中素材", "") {
			a.runEdit("preview")
		}
		return
	}
	if o.prepared.Count == 0 {
		ui.Text(c, "没有可整理的素材").TextColor(p.caption)
		return
	}
	if len(o.prepared.Offline) > 0 {
		ui.Text(c, "包含离线库中的索引记录").FontSize(12).TextColor(p.caption)
	}
	ch := &o.pending
	ui.Row(c).Gap(4).Children(func() {
		hasChange := ch.Replace != nil || len(ch.Add)+len(ch.Remove) > 0 || ch.Rating != nil || ch.Note != nil || ch.Favorite != nil
		if !hasChange {
			ui.Text(c, "选择要修改的标签或属性").FontSize(12).TextColor(p.caption)
		} else if primaryBtn(c, p, "apply-edit", nil, fmt.Sprintf("应用到 %d 项", o.prepared.Count), "") {
			a.runEdit("update")
		}
		if linkBtn(c, p, "reset-patch", nil, "重置") {
			o.resetPatch()
		}
	})
	shared := o.prepared.Shared
	if shared == nil {
		return
	}
	ui.Row(c).Gap(4).AlignItems(ui.Center).Children(func() {
		fav := shared.Favorite
		if ch.Favorite != nil {
			fav = ch.Favorite
		}
		if fav == nil {
			ui.Text(c, "部分收藏").FontSize(12).TextColor(p.caption)
		}
		for _, choice := range []bool{true, false} {
			label := "收藏"
			if !choice {
				label = "不收藏"
			}
			if linkBtn(c, p, "favorite-"+label, nil, mark(fav != nil && *fav == choice)+label) {
				if ch.Favorite != nil && *ch.Favorite == choice || shared.Favorite != nil && *shared.Favorite == choice {
					ch.Favorite = nil
				} else {
					v := choice
					ch.Favorite = &v
				}
			}
		}
	})
	rating := shared.Rating
	if ch.Rating != nil {
		rating = ch.Rating
	}
	if rating == nil {
		ui.Text(c, "评分不一致").FontSize(12).TextColor(p.caption)
	}
	ui.Row(c).Gap(2).Children(func() {
		for i := 0; i <= 5; i++ {
			if linkBtn(c, p, fmt.Sprint("rating", i), nil, mark(rating != nil && *rating == i)+strconv.Itoa(i)+"★") {
				if ch.Rating != nil && *ch.Rating == i || shared.Rating != nil && *shared.Rating == i {
					ch.Rating = nil
				} else {
					v := i
					ch.Rating = &v
				}
			}
		}
	})
	hint := "备注"
	if shared.Note == nil {
		hint = "备注不一致，勾选后统一覆盖"
	}
	ui.TextArea(c.Key("edit-note"), &o.note).Placeholder(hint).Height(68).FillWidth()
	if shared.Note != nil {
		if o.note == *shared.Note {
			ch.Note = nil
		} else {
			ch.Note = &o.note
		}
	} else {
		if linkBtn(c, p, "write-note", nil, mark(o.overwriteNote)+"统一覆盖备注") {
			o.overwriteNote = !o.overwriteNote
		}
		if o.overwriteNote {
			ch.Note = &o.note
		} else {
			ch.Note = nil
		}
	}
	ui.Row(c).Gap(2).Children(func() {
		if linkBtn(c, p, "copy-tags", nil, "复制共有") {
			o.clipboard = []string{}
			for id, n := range o.prepared.Counts {
				if n == o.prepared.Count {
					o.clipboard = append(o.clipboard, id)
				}
			}
		}
		if len(o.clipboard) > 0 && linkBtn(c, p, "paste-tags", nil, "粘贴替换") {
			ids := slices.Clone(o.clipboard)
			ch.Replace = &ids
			ch.Add = nil
			ch.Remove = nil
		}
		if linkBtn(c, p, "clear-tags", nil, "清空标签") {
			ids := []string{}
			ch.Replace = &ids
			ch.Add = nil
			ch.Remove = nil
		}
	})
	if ch.Replace != nil {
		ui.Textf(c, "将替换为 %d 个标签", len(*ch.Replace)).FontSize(12).TextColor(p.text)
	}
	a.tagList(c, p, func(d core.Entry) {
		if ch.Replace != nil {
			ids := toggle(*ch.Replace, d.ID)
			ch.Replace = &ids
			return
		}
		if o.prepared.Counts[d.ID] == o.prepared.Count {
			ch.Remove = toggle(ch.Remove, d.ID)
		} else if slices.Contains(ch.Add, d.ID) && o.prepared.Counts[d.ID] > 0 {
			ch.Add = toggle(ch.Add, d.ID)
			ch.Remove = toggle(ch.Remove, d.ID)
		} else if slices.Contains(ch.Remove, d.ID) {
			ch.Remove = toggle(ch.Remove, d.ID)
		} else {
			ch.Add = toggle(ch.Add, d.ID)
		}
	})
}
func (a *desktopApp) runEdit(action string) {
	o := &a.org
	if o.busy {
		return
	}
	ctx, cancel := context.WithCancel(a.session)
	o.cancel = cancel
	o.busy = true
	o.progress = "正在整理…"
	gen := a.currentGen()
	gridSnapshot, selectionRevision := o.gridSnapshot, o.selectionRevision
	r := core.EditRequest{Source: "desktop", RequestID: rand.Text(), Change: o.pending}
	if r.Change.Note != nil {
		v := *r.Change.Note
		r.Change.Note = &v
	}
	if action == "undo" {
		r = core.EditRequest{RequestID: o.undo}
	} else {
		o.fillSelection(&r, a.activeLib.ID)
		if v := o.prepared; v != nil {
			r.Revision = &v.Revision
			r.Snapshot = v.Snapshot
		}
	}
	r.Progress = func(i, n int) {
		a.win.Update(func() {
			if gen == a.currentGen() {
				o.progress = fmt.Sprintf("%d / %d", i, n)
			}
		})
	}
	a.wg.Add(1)
	go func() {
		defer a.wg.Done()
		defer cancel()
		v, e := a.svc.Edit(ctx, action, r)
		a.win.Update(func() {
			if gen != a.currentGen() {
				return
			}
			o.busy = false
			o.cancel = nil
			if e != nil {
				a.errMsg = core.AsError(e).Message
				o.selectionChanged()
				return
			}
			a.errMsg = ""
			if action == "preview" {
				if gridSnapshot != "" && gridSnapshot == o.gridSnapshot && selectionRevision == o.selectionRevision {
					o.prepared = &v
					o.resetPatch()
				}
				return
			}
			o.undo = v.RequestID
			if v.Undone {
				o.undo = ""
			}
			a.statusMsg = fmt.Sprintf("已更新 %d 项", v.Count)
			if v.Undone {
				a.statusMsg = fmt.Sprintf("已撤销 %d 项", v.Count)
			}
			a.runQueryAsync(true, "")
		})
	}()
}

func splitNames(raw string) []string {
	return strings.FieldsFunc(raw, func(r rune) bool { return strings.ContainsRune(",，、\n", r) })
}

// GridView handles keyboard navigation. Card surfaces receive pointer input
// so a marquee can start on an image as well as in the grid gutter.
func (a *desktopApp) clickOrganizeCard(i int, mods ui.Modifiers) {
	o := &a.org
	id := a.cards[i].MediaID
	switch {
	case mods&ui.Shift != 0 && a.selectedID >= 0 && a.selectedID < len(a.cards):
		o.all = false
		o.selected.Clear()
		for j := min(i, a.selectedID); j <= max(i, a.selectedID); j++ {
			o.selected.Add(a.cards[j].MediaID)
		}
	case mods&ui.Cmd != 0:
		if o.selected.Has(id) {
			o.selected.Remove(id)
		} else {
			o.selected.Add(id)
		}
	default:
		o.all = false
		o.selected.Clear()
		o.selected.Add(id)
	}
	a.selectedID = i
	o.selectionChanged()
}
func (o *organizer) dragSelect(c *ui.Context, p appPalette, grid ui.Element, cells map[string]ui.Rect, dx, dy float32, held bool) {
	gx, gy, gridDown := grid.Dragged()
	if !held {
		dx, dy, held = gx, gy, gridDown
	}
	if !held {
		o.boxing = false
		o.boxDragged = false
		return
	}
	x, y, _ := grid.PointerPosition()
	bounds := grid.Bounds()
	if !o.boxing {

		o.boxing = true
		o.box = ui.Rect{X: x - dx, Y: y - dy}
	}
	x = max(float32(0), min(x, bounds.W))
	y = max(float32(0), min(y, bounds.H))
	left, top := min(x, o.box.X), min(y, o.box.Y)
	width, height := max(x, o.box.X)-left, max(y, o.box.Y)-top
	if width < 4 && height < 4 {
		return
	}
	o.boxDragged = true
	o.all = false
	o.selected.Clear()
	o.selectionChanged()
	for id, r := range cells {
		if r.W > 0 && r.X < bounds.X+left+width && r.X+r.W > bounds.X+left && r.Y < bounds.Y+top+height && r.Y+r.H > bounds.Y+top {
			o.selected.Add(id)
		}
	}
	ui.Box(c).Absolute().Left(left+16).Top(top+16).Size(width, height).Border(1, p.accent).Background(p.dropOverlay)
}

func (o *organizer) fillSelection(r *core.EditRequest, libraryID string) {
	ids := slices.Collect(o.selected.All())
	if o.all {
		r.GridSnapshot = o.gridSnapshot
		r.Query = &core.QueryRequest{QueryParams: o.loaded, LibraryIDs: []string{libraryID}}
		r.Exclude = ids
	} else {
		r.MediaIDs = ids
	}
}
