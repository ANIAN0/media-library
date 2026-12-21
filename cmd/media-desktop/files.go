package main

import (
	"path"
	"strings"

	"github.com/egoist/mygo/ui"
	"github.com/kubai087/kubai-icons/packages/mygo/line"
)

type folderTree struct {
	revision int64
	children map[string][]string
	expanded map[string]bool
	rows     []string
	list     ui.ListState
}

func parentFolder(rel string) string {
	if dir := path.Dir(rel); dir != "." && dir != rel {
		return dir
	}
	return ""
}

func (t *folderTree) update(children map[string][]string, scope string) {
	first := t.expanded == nil
	t.children = children
	if first {
		t.expanded = make(map[string]bool)
		for dir := scope; dir != ""; dir = parentFolder(dir) {
			t.expanded[dir] = true
		}
	}
	t.rebuild()
	if first && scope != "" {
		for i, rel := range t.rows {
			if rel == scope {
				t.list.ScrollIntoView(i)
				break
			}
		}
	}
}

func (t *folderTree) rebuild() {
	var rows []string
	var visit func(string)
	visit = func(parent string) {
		for _, rel := range t.children[parent] {
			rows = append(rows, rel)
			if t.expanded[rel] {
				visit(rel)
			}
		}
	}
	visit("")
	t.rows = rows
}

func (a *desktopApp) selectFolder(rel string) {
	if rel == a.scopeRel {
		return
	}
	a.closeDetail()
	a.scopeRel = rel
	a.savePrefs()
	a.runQueryAsync(true, "")
}

func (a *desktopApp) viewFolders(c *ui.Context, p appPalette) {
	t := &a.tree
	ui.Column(c).Grow(1).FillWidth().Padding(6, 8).Gap(3).Children(func() {
		sectionLabel(c, p, "文件夹", func() {
			if a.scopeRel != "" && miniIconBtn(c, p, "dir-up", line.ArrowUp(), 13, p.textMuted, "上一级") {
				a.selectFolder(parentFolder(a.scopeRel))
			}
			if miniIconBtn(c, p, "dir-open", line.FolderOpen(), 13, p.textMuted, "在资源管理器中打开当前文件夹") {
				a.openActiveFolder()
			}
		})
		if navRow(c, p, "dir-all", line.LayoutGrid(), "全部文件", "", a.scopeRel == "", false).Clicked() {
			a.selectFolder("")
		}
		if len(t.rows) == 0 {
			label := "没有子文件夹"
			if a.loading || a.scanning {
				label = "正在读取文件夹…"
			} else if a.errMsg != "" {
				if linkBtn(c, p, "retry-folders", line.FolderOpen(), "重新读取文件夹") {
					a.runQueryAsync(true, "")
				}
				return
			}
			ui.Text(c, label).FontSize(12).TextColor(p.caption)
			return
		}
		rows := t.rows
		t.list.Key = func(i int) any { return rows[i] }
		ui.List(c, &t.list, len(rows), func(i int) {
			rel := rows[i]
			open := t.expanded[rel]
			branch := len(t.children[rel]) > 0
			ui.Row(c.Key("folder-"+rel)).Height(34).FillWidth().AlignItems(ui.Center).Padding(0, 0, 0, float32(min(5, strings.Count(rel, "/"))*13)).Children(func() {
				if branch {
					arrow, tip := line.ChevronRight(), "展开"
					if open {
						arrow, tip = line.ChevronDown(), "收起"
					}
					if miniIconBtn(c, p, "toggle-"+rel, arrow, 13, p.textMuted, tip) {
						t.expanded[rel] = !open
						t.rebuild()
					}
				} else {
					ui.Box(c).Size(24, 24)
				}
				icon := line.Folder()
				if branch && open {
					icon = line.FolderOpen()
				}
				ui.Column(c).Grow(1).Children(func() {
					row := navRow(c, p, "fld-"+rel, icon, path.Base(rel), "", a.scopeRel == rel || (!open && strings.HasPrefix(a.scopeRel, rel+"/")), false).Tooltip(rel)
					if a.picker == nil && !a.org.busy {
						row.Focusable().PopoverMenu(func(m *ui.Menu) {
							if m.Item("删除文件夹…").Chosen() {
								a.deleteFolder(rel)
							}
						})
						if !a.org.editing() && a.detailCard == nil {
							row.OnShortcut(0, ui.KeyDelete, func() { a.deleteFolder(rel) })
						}
					}
					if row.Clicked() {
						if a.picker == nil && !a.org.busy {
							row.Focus()
						}
						if branch && !open {
							t.expanded[rel] = true
							t.rebuild()
						}
						a.selectFolder(rel)
					}
				})
			})
		}).Grow(1).FillWidth()
	})
}
