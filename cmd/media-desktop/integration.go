package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"slices"

	"github.com/ANIAN0/media-library/internal/core"
	"github.com/egoist/mygo/ui"
	"github.com/kubai087/kubai-icons/packages/mygo/line"
)

func (a *desktopApp) receiveOpen(args []string, wd string) {
	flags := flag.NewFlagSet("open", flag.ContinueOnError)
	collection := flags.String("collection", "", "")
	root := flags.String("root", "", "")
	sel := flags.String("select", "", "")
	if flags.Parse(args) != nil {
		return
	}
	if a.win == nil {
		if *root != "" {
			a.initCollection = *collection
			a.initRoot, a.initSelect = *root, *sel
		}
		return
	}
	a.win.Update(func() {
		if a.win.IsMinimized() {
			a.win.Restore()
		}
		a.win.Show()
		a.win.Focus()
		if *root == "" {
			return
		}
		lib, e := a.svc.State.GetLibrary(a.ctx, *root)
		if e != nil && core.AsError(e).Code == core.ErrCodeNotRegistered {
			lib, e = a.svc.State.RegisterLibrary(a.ctx, *root)
		}
		if e != nil {
			a.errMsg = e.Error()
			return
		}
		a.reloadLibraries()
		a.initCollection = *collection
		a.openLibrary(lib, *sel, "", false)
	})
}

type pickerState struct {
	kind      string
	limit     int
	chosen    []core.AssetInput
	confirmed bool
}

func (p *pickerState) writeResult() {
	if !p.confirmed {
		p.chosen = []core.AssetInput{}
	}
	_ = json.NewEncoder(os.Stdout).Encode(p.chosen)
}

func (a *desktopApp) viewPicker(c *ui.Context, p appPalette) {
	pick := a.picker
	ui.Row(c).FillWidth().Height(46).AlignItems(ui.Center).Padding(0, 14).Gap(10).Background(p.surface).Children(func() {
		ui.Textf(c, "已选 %d / %d", len(pick.chosen), pick.limit).TextColor(p.text)
		if len(pick.chosen) > 0 && linkBtn(c, p, "pick-clear", line.X(), "清空") {
			pick.chosen = nil
		}
		ui.Spacer(c)
		if a.detailCard != nil && a.activeLib != nil {
			f := a.detailCard.PrimaryFile
			if a.showMotion && a.detailCard.MotionFile != nil {
				f = *a.detailCard.MotionFile
			}
			if pick.kind == "" || f.Kind == pick.kind {
				i := slices.IndexFunc(pick.chosen, func(item core.AssetInput) bool { return item.LibraryID == a.activeLib.ID && item.RelPath == f.RelPath })
				label := "选中当前文件"
				if i >= 0 {
					label = fmt.Sprintf("移除第 %d 项", i+1)
				}
				if secondaryBtn(c, p, "pick-toggle", line.Check(), label, f.RelPath).Clicked() {
					switch {
					case i >= 0:
						pick.chosen = slices.Delete(pick.chosen, i, i+1)
					case pick.limit > 1 && len(pick.chosen) >= pick.limit:
						a.errMsg = "已达选择上限，请先移除文件"
					default:
						if pick.limit == 1 {
							pick.chosen = nil
						}
						pick.chosen = append(pick.chosen, core.AssetInput{LibraryID: a.activeLib.ID, RelPath: f.RelPath, Version: f.Version})
					}
				}
			}
		}
		if secondaryBtn(c, p, "pick-cancel", line.X(), "取消", "").Clicked() {
			a.win.Close()
		}
		if len(pick.chosen) > 0 && primaryBtn(c, p, "pick-confirm", line.Check(), "确认选择", "") {
			pick.confirmed = true
			a.win.Close()
		}
	})
}
