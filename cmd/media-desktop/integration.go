package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"image"
	"os"
	"path"
	"slices"
	"strings"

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
		a.initCollection = *collection
		a.openRegistered(lib, *sel)
	})
}

type pickerState struct {
	library, formats string
	kind             string
	limit            int
	chosen           []core.AssetInput
	confirmed        bool
}

func (p *pickerState) writeResult() {
	if !p.confirmed {
		p.chosen = []core.AssetInput{}
	}
	_ = json.NewEncoder(os.Stdout).Encode(p.chosen)
}

// Validate the actual image header before changing the selection. A renamed
// bitmap must not discard the other selections after the window closes.
func (p *pickerState) acceptsImage(lib core.Library, f core.FileRecord) bool {
	if p.formats == "" {
		return true
	}
	abs, err := lib.CheckedFile(f)
	if err != nil {
		return false
	}
	file, err := os.Open(abs)
	if err != nil {
		return false
	}
	defer file.Close()
	_, format, err := image.DecodeConfig(file)
	return err == nil && slices.Contains(strings.Split(p.formats, ","), format)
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
			format := strings.TrimPrefix(strings.ToLower(path.Ext(f.RelPath)), ".")
			if format == "jpg" {
				format = "jpeg"
			}
			if pick.library != "" && a.activeLib.ID != pick.library {
				ui.Text(c, "仅可选择指定库中的文件").TextColor(p.textMuted)
			} else if pick.formats != "" && !slices.Contains(strings.Split(pick.formats, ","), format) {
				ui.Text(c, "可选 "+strings.ToUpper(strings.ReplaceAll(pick.formats, ",", "、"))).TextColor(p.textMuted)
			} else if pick.kind == "" || f.Kind == pick.kind {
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
					case !pick.acceptsImage(*a.activeLib, f):
						a.errMsg = "图片无法读取或实际格式不符合要求，请重新选择"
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
