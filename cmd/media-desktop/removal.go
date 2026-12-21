package main

import (
	"context"
	"fmt"
	"path"
	"path/filepath"
	"strings"

	"github.com/ANIAN0/media-library/internal/core"
	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"
)

type removalJob struct {
	ctx      context.Context
	cancel   context.CancelFunc
	lib      core.Library
	folder   string
	tree     core.FolderRemoval
	files    []core.FileRecord
	batch    bool
	done     int
	progress string
	started  bool
}

func (a *desktopApp) deletePreview() {
	if a.detailCard == nil {
		return
	}
	f := a.detailCard.PrimaryFile
	if a.showMotion && a.detailCard.MotionFile != nil {
		f = *a.detailCard.MotionFile
	}
	a.deleteFile(f)
}

func (a *desktopApp) deleteFile(f core.FileRecord) {
	if !a.org.open {
		a.beginRemoval(&f, nil, "")
	}
}

func (a *desktopApp) deleteFolder(rel string) {
	if rel != "" {
		a.beginRemoval(nil, nil, rel)
	}
}

func (a *desktopApp) deleteSelected() {
	o := &a.org
	if !o.editing() || a.activeLib == nil || a.loading || o.gridSnapshot == "" || o.loaded.Keyword != a.searchQuery || (!o.all && o.selected.Len() == 0) {
		return
	}
	r := core.EditRequest{GridSnapshot: o.gridSnapshot}
	o.fillSelection(&r, a.activeLib.ID)
	a.beginRemoval(nil, &r, "")
}

func (a *desktopApp) beginRemoval(single *core.FileRecord, selection *core.EditRequest, folder string) {
	if a.removal != nil || a.activeLib == nil || a.activeIdx == nil || a.picker != nil || a.org.busy {
		return
	}
	if a.importing {
		a.errMsg = "请等待导入完成后再删除"
		return
	}
	ctx, cancel := context.WithCancel(a.session)
	j := &removalJob{ctx: ctx, cancel: cancel, lib: *a.activeLib, folder: folder, batch: selection != nil, progress: "正在核对删除范围…"}
	a.removal = j
	a.win.Invalidate()
	idx := a.activeIdx
	a.wg.Add(1)
	go func() {
		defer a.wg.Done()
		var err error
		switch {
		case folder != "":
			j.tree, err = a.svc.InspectFolder(ctx, j.lib, folder)
		case selection != nil:
			j.files, err = a.svc.SelectedFiles(ctx, idx, j.lib, *selection)
		default:
			var file core.FileRecord
			file, err = idx.DeletionTarget(ctx, j.lib, *single)
			j.files = []core.FileRecord{file}
		}
		a.win.Update(func() {
			if a.removal != j {
				return
			}
			if err != nil || ctx.Err() != nil {
				a.finishRemoval(j, err)
				return
			}
			a.confirmRemoval(j)
		})
	}()
}

func (a *desktopApp) confirmRemoval(j *removalJob) {
	var message, detail string
	if j.folder != "" {
		message = fmt.Sprintf("将文件夹「%s」及其中 %d 个文件移到回收站？", path.Base(j.folder), j.tree.Count)
		detail = j.tree.Path + "\n包括全部子目录、隐藏文件和未入库的文件。"
	} else {
		message = fmt.Sprintf("将 %d 个磁盘文件移到回收站？", len(j.files))
		if !j.batch {
			message = "将「" + j.files[0].Name + "」移到回收站？"
		}
		var b strings.Builder
		if j.batch {
			b.WriteString("包括跨页选中的文件及配对的实况视频。\n")
		}
		for _, f := range j.files[:min(6, len(j.files))] {
			b.WriteString(filepath.Join(j.lib.RootPath, f.RelPath) + "\n")
		}
		if len(j.files) > 6 {
			fmt.Fprintf(&b, "另有 %d 个文件", len(j.files)-6)
		}
		detail = b.String()
	}
	res, err := mygo.Dialog.Message(mygo.MessageOptions{
		Parent: a.win, Type: mygo.MessageWarning, Title: "删除确认",
		Message: message, Detail: detail,
		Buttons: []string{"移到回收站", "取消"}, DefaultButton: 1, CancelButton: 1, DestructiveButtons: []int{0},
	})
	if a.removal != j {
		return
	}
	if err != nil || res.Button != 0 || j.ctx.Err() != nil {
		a.finishRemoval(j, err)
		return
	}
	if j.folder == "" {
		a.recycleNext(j)
		return
	}
	j.progress = "正在复核文件夹内容…"
	a.wg.Add(1)
	go func() {
		defer a.wg.Done()
		tree, err := a.svc.InspectFolder(j.ctx, j.lib, j.folder)
		if err == nil && tree != j.tree {
			err = fmt.Errorf("文件夹内容已变化，请重新确认")
		}
		a.win.Update(func() {
			if a.removal != j {
				return
			}
			if err != nil {
				a.finishRemoval(j, err)
				return
			}
			a.recycleNext(j)
		})
	}()
}

// Run each native Shell operation on the UI thread, yielding between files.
func (a *desktopApp) recycleNext(j *removalJob) {
	if a.removal != j {
		return
	}
	if j.ctx.Err() != nil {
		a.finishRemoval(j, nil)
		return
	}
	var abs, rel string
	var err error
	if j.folder != "" {
		rel = j.folder
		abs, err = j.tree.CheckedPath(j.lib, rel)
	} else {
		file := j.files[j.done]
		rel = file.RelPath
		abs, err = j.lib.CheckedFile(file)
	}
	if err == nil {
		if !j.started {
			a.stopPlayer()
			j.started = true
		}
		err = mygo.Shell.TrashItem(abs)
	}
	if err != nil {
		a.finishRemoval(j, fmt.Errorf("%s：%w", rel, err))
		return
	}
	j.done++
	if j.folder != "" || j.done == len(j.files) {
		a.finishRemoval(j, nil)
		return
	}
	j.progress = fmt.Sprintf("已移入回收站 %d / %d", j.done, len(j.files))
	a.win.Update(func() { a.recycleNext(j) })
}

func (a *desktopApp) finishRemoval(j *removalJob, err error) {
	if a.removal != j {
		return
	}
	stopped := j.ctx.Err() != nil
	j.cancel()
	a.removal = nil
	if j.started {
		if j.done > 0 {
			a.closeDetail()
			a.org.resetSelection()
		} else if a.detailCard != nil {
			a.loadActiveDetailMedia()
		}
		scope := ""
		if j.folder != "" {
			scope = parentFolder(j.folder)
			if j.done > 0 && (a.scopeRel == j.folder || strings.HasPrefix(a.scopeRel, j.folder+"/")) {
				a.scopeRel = scope
				a.savePrefs()
				a.runQueryAsync(true, "")
			}
			for dir := range a.dirty {
				if dir == j.folder || strings.HasPrefix(dir, j.folder+"/") {
					delete(a.dirty, dir)
				}
			}
		} else if !j.batch {
			scope = parentFolder(j.files[0].RelPath)
		}
		a.queueScan(scope)
	} else {
		a.nextScan()
	}
	if stopped && j.done == 0 {
		return
	}
	if err != nil || stopped {
		msg := "未执行删除"
		if j.started {
			msg = fmt.Sprintf("已移入回收站 %d 项，操作已停止", j.done)
		}
		detail := ""
		if err != nil {
			detail = err.Error()
		}
		if j.started && err != nil {
			detail += "\n请检查原目录和系统回收站。"
		}
		_, _ = mygo.Dialog.Message(mygo.MessageOptions{Parent: a.win, Title: "删除文件", Type: mygo.MessageWarning, Message: msg, Detail: detail})
	}
}

func (a *desktopApp) viewRemoval(c *ui.Context, p appPalette) {
	j := a.removal
	ui.Column(c).Fill().Center().AlignItems(ui.Center).Gap(12).Background(p.canvas).Children(func() {
		ui.Spinner(c)
		ui.Text(c, j.progress).FontSize(13).TextColor(p.text)
		if linkBtn(c, p, "stop-removal", nil, "停止") || c.Shortcut(0, ui.KeyEscape) {
			j.cancel()
			j.progress = "正在停止…"
		}
	})
}
