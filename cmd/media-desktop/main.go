package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/video"

	"github.com/ANIAN0/media-library/internal/core"
)

const (
	thumbWorkers   = 2
	maxThumbMemory = 240
)

type thumbJob struct {
	gen       uint64
	libID     string
	rootPath  string
	fileID    string
	relPath   string
	version   string
	kind      string
	maxEdge   int
	isPreview bool
}

type desktopApp struct {
	win *mygo.Window
	svc *core.Service

	ctx    context.Context
	cancel context.CancelFunc

	// Startup args from `media open --root ... --select ...`
	initRoot   string
	initSelect string

	// Registered libraries & active session
	libraries []core.Library
	activeLib *core.Library
	activeIdx *core.IndexStore
	folders   []core.Folder
	scopeRel  string

	// Query & view state
	searchQuery  string
	lastQuery    string
	lastSearchAt time.Time
	searchDirty  bool
	typeTab      int // 0=all, 1=image, 2=gif, 3=video
	lastTypeTab  int
	cards        []core.Card
	nextCursor   string
	loading      bool
	loadingMore  bool
	statusMsg    string
	errMsg       string

	// Scanning state
	scanning   bool
	scanCancel context.CancelFunc
	scanProg   core.IndexProgress

	// Virtual grid & selection
	gridState  ui.GridState
	selectedID int
	lastSelID  int
	detailCard *core.Card
	detailRcpt []core.ExportReceipt
	showMotion bool

	// Active detail media (owned by main thread)
	previewKey string
	previewBmp *ui.Bitmap
	previewErr string
	player     *ui.VideoPlayer
	playerKey  string
	playerErr  string

	// Async thumbnail cache (main-thread map)
	gen          uint64
	thumbs       map[string]*ui.Bitmap
	thumbOrder   []string
	thumbPending map[string]bool
	thumbJobs    chan thumbJob
	wg           sync.WaitGroup
}

func newDesktopApp(initRoot, initSelect string) (*desktopApp, error) {
	svc, err := core.OpenService()
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	a := &desktopApp{
		svc:          svc,
		ctx:          ctx,
		cancel:       cancel,
		initRoot:     initRoot,
		initSelect:   initSelect,
		selectedID:   -1,
		lastSelID:    -1,
		thumbs:       make(map[string]*ui.Bitmap),
		thumbPending: make(map[string]bool),
		thumbJobs:    make(chan thumbJob, 64),
	}
	a.startThumbWorkers()
	return a, nil
}

func (a *desktopApp) startThumbWorkers() {
	for i := 0; i < thumbWorkers; i++ {
		a.wg.Add(1)
		go func() {
			defer a.wg.Done()
			for {
				select {
				case <-a.ctx.Done():
					return
				case job, ok := <-a.thumbJobs:
					if !ok {
						return
					}
					a.processThumbJob(job)
				}
			}
		}()
	}
}

func (a *desktopApp) processThumbJob(job thumbJob) {
	if job.kind == core.KindVideo {
		return
	}
	abs, _, err := core.ResolveWithinRoot(job.rootPath, job.relPath)
	if err != nil {
		a.markThumbDone(job, nil, err)
		return
	}
	tc := a.svc.ThumbsFor(job.libID)
	thumbPath, err := tc.GetOrCreate(abs, job.fileID, job.version, job.maxEdge)
	if err != nil {
		a.markThumbDone(job, nil, err)
		return
	}
	data, err := os.ReadFile(thumbPath)
	if err != nil {
		a.markThumbDone(job, nil, err)
		return
	}
	bmp, err := ui.DecodeBitmap(data)
	a.markThumbDone(job, bmp, err)
}

func (a *desktopApp) markThumbDone(job thumbJob, bmp *ui.Bitmap, err error) {
	if a.win == nil {
		return
	}
	key := thumbCacheKey(job.fileID, job.version)
	a.win.Update(func() {
		if job.isPreview {
			if a.detailCard == nil || a.previewKey != job.fileID+":"+job.version {
				return
			}
			if err != nil {
				a.previewErr = "预览解码失败: " + err.Error()
			} else {
				a.previewBmp = bmp
				a.previewErr = ""
			}
			return
		}
		delete(a.thumbPending, key)
		if job.gen != a.gen || err != nil || bmp == nil {
			return
		}
		if _, exists := a.thumbs[key]; !exists {
			a.thumbs[key] = bmp
			a.thumbOrder = append(a.thumbOrder, key)
			if len(a.thumbOrder) > maxThumbMemory {
				evict := a.thumbOrder[0]
				a.thumbOrder = a.thumbOrder[1:]
				delete(a.thumbs, evict)
			}
		}
	})
}

func thumbCacheKey(fileID, version string) string {
	return fileID + "|" + version
}

func (a *desktopApp) enqueueThumb(card core.Card) {
	if a.activeLib == nil || card.Kind == core.KindVideo {
		return
	}
	key := thumbCacheKey(card.PrimaryFile.ID, card.PrimaryFile.Version)
	if _, ok := a.thumbs[key]; ok || a.thumbPending[key] {
		return
	}
	job := thumbJob{
		gen:      a.gen,
		libID:    a.activeLib.ID,
		rootPath: a.activeLib.RootPath,
		fileID:   card.PrimaryFile.ID,
		relPath:  card.PrimaryFile.RelPath,
		version:  card.PrimaryFile.Version,
		kind:     card.Kind,
		maxEdge:  core.DefaultThumbSize,
	}
	select {
	case a.thumbJobs <- job:
		a.thumbPending[key] = true
	default:
		// Backpressure: drop oldest pending frame requests naturally; visible items retry next build.
	}
}

func (a *desktopApp) shutdown() {
	a.stopPlayer()
	a.cancelScan()
	a.cancel()
	close(a.thumbJobs)
	a.wg.Wait()
	if a.activeIdx != nil {
		_ = a.activeIdx.Close()
		a.activeIdx = nil
	}
	if a.svc != nil {
		_ = a.svc.Close()
	}
}

func (a *desktopApp) bootstrap() {
	libs, err := a.svc.State.ListLibraries(a.ctx)
	if err != nil {
		a.errMsg = err.Error()
		return
	}
	a.libraries = libs

	if a.initRoot != "" {
		lib, err := a.svc.State.RegisterLibrary(a.ctx, a.initRoot)
		if err != nil {
			a.errMsg = err.Error()
			return
		}
		a.reloadLibraries()
		a.openLibrary(lib, a.initSelect)
		return
	}
	if len(a.libraries) > 0 {
		a.openLibrary(a.libraries[0], "")
	}
}

func (a *desktopApp) reloadLibraries() {
	libs, err := a.svc.State.ListLibraries(a.ctx)
	if err == nil {
		a.libraries = libs
	}
}

func (a *desktopApp) cancelScan() {
	if a.scanCancel != nil {
		a.scanCancel()
		a.scanCancel = nil
	}
	a.scanning = false
}

func (a *desktopApp) openLibrary(lib core.Library, selectRel string) {
	a.cancelScan()
	a.closeDetail()
	if a.activeIdx != nil {
		_ = a.activeIdx.Close()
		a.activeIdx = nil
	}

	a.gen++
	a.thumbs = make(map[string]*ui.Bitmap)
	a.thumbOrder = nil
	a.thumbPending = make(map[string]bool)
	a.gridState = ui.GridState{}
	a.selectedID = -1
	a.lastSelID = -1
	a.cards = nil
	a.nextCursor = ""
	a.folders = nil
	a.scopeRel = ""
	a.errMsg = ""
	a.statusMsg = ""

	loaded, idx, err := a.svc.OpenIndex(a.ctx, lib.ID, false)
	if err != nil {
		ce := core.AsError(err)
		a.activeLib = &lib
		if ce.Code == core.ErrCodeIndexNotReady {
			// Fresh library: open index and start progressive background scan immediately.
			loaded, idx, err = a.svc.OpenIndex(a.ctx, lib.ID, true)
			if err != nil {
				a.errMsg = err.Error()
				return
			}
			a.activeLib = &loaded
			a.activeIdx = idx
			_ = a.svc.State.TouchLibraryOpened(a.ctx, loaded.ID)
			a.startScan("")
			return
		}
		a.errMsg = ce.Message
		return
	}

	a.activeLib = &loaded
	a.activeIdx = idx
	_ = a.svc.State.TouchLibraryOpened(a.ctx, loaded.ID)
	a.loadFolders("")
	a.runQuery(true)

	if selectRel != "" {
		a.selectByRelPath(selectRel)
	}
}

func (a *desktopApp) selectByRelPath(rel string) {
	if a.activeIdx == nil {
		return
	}
	detail, err := a.activeIdx.GetCardByRelPath(a.ctx, rel)
	if err == nil {
		a.showDetail(detail.Card)
		return
	}
	// If --select points to a folder, scope into it.
	a.scopeRel = rel
	a.loadFolders(rel)
	a.runQuery(true)
}

func (a *desktopApp) pickAndAddLibrary() {
	paths, err := mygo.Dialog.Open(mygo.OpenDialogOptions{
		Parent:    a.win,
		Title:     "选择本地媒体库目录",
		Directory: true,
	})
	if err != nil || len(paths) == 0 {
		return
	}
	lib, err := a.svc.State.RegisterLibrary(a.ctx, paths[0])
	if err != nil {
		a.errMsg = err.Error()
		return
	}
	a.reloadLibraries()
	a.openLibrary(lib, "")
}

func (a *desktopApp) forgetActiveLibrary() {
	if a.activeLib == nil {
		return
	}
	id := a.activeLib.ID
	a.cancelScan()
	a.closeDetail()
	if a.activeIdx != nil {
		_ = a.activeIdx.Close()
		a.activeIdx = nil
	}
	_ = a.svc.State.ForgetLibrary(a.ctx, id)
	a.activeLib = nil
	a.cards = nil
	a.folders = nil
	a.reloadLibraries()
	if len(a.libraries) > 0 {
		a.openLibrary(a.libraries[0], "")
	}
}

func (a *desktopApp) startScan(scopeRel string) {
	if a.activeLib == nil || a.activeIdx == nil || a.scanning {
		return
	}
	lib := *a.activeLib
	idx := a.activeIdx
	gen := a.gen

	scanCtx, cancel := context.WithCancel(a.ctx)
	a.scanCancel = cancel
	a.scanning = true
	a.scanProg = core.IndexProgress{ScopeRel: scopeRel}
	a.statusMsg = "正在扫描目录…"

	go func() {
		report, err := idx.ScanLibrary(scanCtx, lib, core.IndexOptions{ScopeRel: scopeRel}, func(p core.IndexProgress) {
			if a.win == nil {
				return
			}
			a.win.Update(func() {
				if a.gen != gen {
					return
				}
				a.scanProg = p
				a.statusMsg = fmt.Sprintf("扫描中：已访问 %d 目录 · +%d ~%d -%d", p.FoldersVisited, p.FilesAdded, p.FilesUpdated, p.FilesRemoved)
				// Progressive first-screen fill: show items as soon as first media lands.
				if len(a.cards) == 0 && p.FilesAdded > 0 {
					a.runQuery(true)
				}
			})
		})
		if a.win == nil {
			return
		}
		a.win.Update(func() {
			if a.gen != gen {
				return
			}
			a.scanning = false
			a.scanCancel = nil
			if err != nil {
				a.errMsg = core.AsError(err).Message
			} else {
				a.errMsg = ""
				a.statusMsg = fmt.Sprintf("已索引 %d 目录 · +%d ~%d -%d (rev %d)", report.FoldersVisited, report.FilesAdded, report.FilesUpdated, report.FilesRemoved, report.Revision)
			}
			a.loadFolders(a.scopeRel)
			a.runQuery(true)
		})
	}()
}

func (a *desktopApp) loadFolders(parentRel string) {
	if a.activeIdx == nil {
		return
	}
	folders, err := a.activeIdx.ListFolders(a.ctx, parentRel)
	if err == nil {
		a.folders = folders
	}
}

func (a *desktopApp) kindFilter() string {
	switch a.typeTab {
	case 1:
		return core.KindImage
	case 2:
		return core.KindGIF
	case 3:
		return core.KindVideo
	default:
		return ""
	}
}

func (a *desktopApp) runQuery(reset bool) {
	if a.activeIdx == nil {
		return
	}
	cursor := ""
	if !reset {
		if a.nextCursor == "" || a.loadingMore {
			return
		}
		cursor = a.nextCursor
		a.loadingMore = true
	} else {
		a.loading = true
		a.nextCursor = ""
	}

	res, err := a.activeIdx.QueryCards(a.ctx, core.QueryParams{
		ScopeRel: a.scopeRel,
		Keyword:  a.searchQuery,
		Kind:     a.kindFilter(),
		Limit:    80,
		Cursor:   cursor,
	})
	a.loading = false
	a.loadingMore = false
	if err != nil {
		a.errMsg = core.AsError(err).Message
		return
	}
	if reset {
		a.cards = res.Items
		a.selectedID = -1
		a.lastSelID = -1
	} else {
		a.cards = append(a.cards, res.Items...)
	}
	a.nextCursor = res.NextCursor
}

func (a *desktopApp) showDetail(card core.Card) {
	a.stopPlayer()
	cardCopy := card
	a.detailCard = &cardCopy
	a.showMotion = false
	a.previewBmp = nil
	a.previewErr = ""
	a.detailRcpt = nil

	if a.activeLib != nil {
		if rcpts, err := a.svc.State.ListReceipts(a.ctx, a.activeLib.ID, card.PrimaryFile.RelPath, "", 20); err == nil {
			a.detailRcpt = rcpts
		}
	}
	a.loadActiveDetailMedia()
}

func (a *desktopApp) closeDetail() {
	a.stopPlayer()
	a.detailCard = nil
	a.previewBmp = nil
	a.previewKey = ""
	a.previewErr = ""
	a.detailRcpt = nil
	a.selectedID = -1
	a.lastSelID = -1
}

func (a *desktopApp) stopPlayer() {
	if a.player != nil {
		a.player.Close()
		a.player = nil
	}
	a.playerKey = ""
	a.playerErr = ""
}

func (a *desktopApp) loadActiveDetailMedia() {
	if a.detailCard == nil || a.activeLib == nil {
		return
	}
	a.stopPlayer()
	a.previewBmp = nil
	a.previewErr = ""

	target := a.detailCard.PrimaryFile
	if a.showMotion && a.detailCard.MotionFile != nil {
		target = *a.detailCard.MotionFile
	}
	abs, _, err := core.ResolveWithinRoot(a.activeLib.RootPath, target.RelPath)
	if err != nil {
		a.previewErr = err.Error()
		return
	}

	if target.Kind == core.KindVideo {
		p, err := video.Open(abs)
		if err != nil {
			a.playerErr = "无法打开视频（检查编解码器支持）: " + err.Error()
			return
		}
		a.player = p
		a.playerKey = target.ID + ":" + target.Version
		return
	}

	if target.Kind == core.KindGIF {
		data, err := os.ReadFile(abs)
		if err == nil {
			if dec, derr := ui.NewGIFDecoder(data); derr == nil {
				if p, perr := ui.NewVideoPlayer(dec); perr == nil {
					p.SetLoop(true).SetMuted(true)
					a.player = p
					a.playerKey = target.ID + ":" + target.Version
					return
				}
			}
		}
	}

	// Still image (or fallback GIF frame): async high-res preview.
	a.previewKey = target.ID + ":" + target.Version
	job := thumbJob{
		gen:       a.gen,
		libID:     a.activeLib.ID,
		rootPath:  a.activeLib.RootPath,
		fileID:    target.ID,
		relPath:   target.RelPath,
		version:   target.Version,
		kind:      target.Kind,
		maxEdge:   core.DefaultPreviewSize,
		isPreview: true,
	}
	select {
	case a.thumbJobs <- job:
	default:
	}
}

func (a *desktopApp) view(c *ui.Context) {
	// Keyboard shortcuts: Esc closes detail, Space toggles video playback.
	if a.detailCard != nil && c.Shortcut(0, ui.KeyEscape) {
		a.closeDetail()
	}
	if a.player != nil && c.Shortcut(0, ui.KeySpace) {
		if a.player.Playing() {
			a.player.Pause()
		} else {
			a.player.Play()
		}
	}

	// Debounce search text changes.
	if a.searchQuery != a.lastQuery {
		a.lastQuery = a.searchQuery
		a.lastSearchAt = time.Now()
		a.searchDirty = true
	}
	if a.searchDirty && time.Since(a.lastSearchAt) >= 180*time.Millisecond {
		a.searchDirty = false
		a.runQuery(true)
	}
	if a.typeTab != a.lastTypeTab {
		a.lastTypeTab = a.typeTab
		a.runQuery(true)
	}

	t := c.Theme()
	ui.Row(c).Fill().Background(t.Background).Children(func() {
		a.viewSidebar(c, t)
		ui.Divider(c)
		a.viewMain(c, t)
		if a.detailCard != nil {
			ui.Divider(c)
			a.viewDetail(c, t)
		}
	})
}

func (a *desktopApp) viewSidebar(c *ui.Context, t *ui.Theme) {
	ui.Column(c).Width(220).FillHeight().Background(t.Surface).Padding(12).Gap(10).Children(func() {
		ui.Row(c).AlignItems(ui.Center).Gap(6).Children(func() {
			ui.Text(c, "媒体库").FontSize(14).Bold()
			ui.Spacer(c)
			if ui.Button(c.Key("add-lib"), "+ 添加").Clicked() {
				a.pickAndAddLibrary()
			}
		})

		if len(a.libraries) == 0 {
			ui.Text(c, "尚未登记本地目录").FontSize(12).TextColor(t.TextMuted)
			return
		}

		ui.Column(c).Gap(4).Children(func() {
			for _, lib := range a.libraries {
				libCopy := lib
				active := a.activeLib != nil && a.activeLib.ID == lib.ID
				label := lib.Name
				if lib.State == "offline" {
					label += " (离线)"
				}
				btn := ui.Button(c.Key("lib-"+lib.ID), label).FillWidth()
				if active {
					btn.Background(t.Selection)
				}
				if btn.Clicked() {
					a.openLibrary(libCopy, "")
				}
			}
		})

		if a.activeLib != nil {
			ui.Row(c).Gap(6).Children(func() {
				if ui.Button(c.Key("forget-lib"), "移除登记").Disabled(a.scanning).Clicked() {
					a.forgetActiveLibrary()
				}
			})
		}

		ui.Divider(c)

		ui.Row(c).AlignItems(ui.Center).Gap(4).Children(func() {
			ui.Text(c, "目录").FontSize(12).TextColor(t.TextMuted)
			ui.Spacer(c)
			if a.scopeRel != "" {
				if ui.Button(c.Key("dir-up"), "上级").Clicked() {
					parent := filepath.ToSlash(filepath.Dir(a.scopeRel))
					if parent == "." || parent == "/" {
						parent = ""
					}
					a.scopeRel = parent
					a.loadFolders(parent)
					a.runQuery(true)
				}
			}
		})

		if a.scopeRel != "" {
			if ui.Button(c.Key("dir-all"), "全部文件").FillWidth().Clicked() {
				a.scopeRel = ""
				a.loadFolders("")
				a.runQuery(true)
			}
		}

		ui.Scroll(c).Grow(1).Children(func() {
			ui.Column(c).Gap(2).Children(func() {
				for _, f := range a.folders {
					fCopy := f
					if ui.Button(c.Key("fld-"+f.ID), f.Name).FillWidth().Clicked() {
						a.scopeRel = fCopy.RelPath
						a.loadFolders(fCopy.RelPath)
						a.runQuery(true)
					}
				}
				if len(a.folders) == 0 && a.activeLib != nil {
					ui.Text(c, "无子目录").FontSize(12).TextColor(t.TextMuted).Padding(4)
				}
			})
		})
	})
}

func (a *desktopApp) viewMain(c *ui.Context, t *ui.Theme) {
	ui.Column(c).Grow(1).FillHeight().Padding(12).Gap(10).Children(func() {
		// Top toolbar
		ui.Row(c).AlignItems(ui.Center).Gap(8).Children(func() {
			ui.SearchField(c.Key("search"), &a.searchQuery).Placeholder("搜索文件名、作者、正文…").Width(240)
			ui.Segmented(c.Key("kind"), &a.typeTab, "全部", "图片", "GIF", "视频")
			ui.Spacer(c)
			if a.activeLib != nil {
				if a.scanning {
					ui.Spinner(c)
					if ui.Button(c.Key("cancel-scan"), "停止").Clicked() {
						a.cancelScan()
					}
				} else {
					if ui.PrimaryButton(c.Key("rescan"), "刷新索引").Clicked() {
						a.startScan(a.scopeRel)
					}
				}
			}
		})

		// Scope / status bar
		if a.scopeRel != "" || a.statusMsg != "" || a.errMsg != "" {
			ui.Row(c).AlignItems(ui.Center).Gap(8).Children(func() {
				if a.scopeRel != "" {
					ui.Badge(c, a.scopeRel)
				}
				if a.statusMsg != "" {
					ui.Text(c, a.statusMsg).FontSize(12).TextColor(t.TextMuted)
				}
				if a.errMsg != "" {
					ui.Text(c, a.errMsg).FontSize(12).TextColor(t.Danger)
				}
			})
		}

		// Empty / onboarding states
		if a.activeLib == nil {
			ui.Column(c).Fill().Center().Gap(12).Children(func() {
				ui.Text(c, "选择一个本地目录作为媒体库").FontSize(16).Bold()
				ui.Text(c, "只读扫描原目录，不搬移、不修改原文件").FontSize(12).TextColor(t.TextMuted)
				if ui.PrimaryButton(c.Key("empty-add"), "添加本地目录").Clicked() {
					a.pickAndAddLibrary()
				}
			})
			return
		}

		if len(a.cards) == 0 {
			ui.Column(c).Fill().Center().Gap(8).Children(func() {
				if a.scanning {
					ui.Spinner(c)
					ui.Text(c, "正在扫描首批媒体…").FontSize(13).TextColor(t.TextMuted)
				} else {
					ui.Text(c, "当前范围没有匹配的媒体").FontSize(14).TextColor(t.TextMuted)
					if a.searchQuery != "" || a.typeTab != 0 {
						if ui.Button(c.Key("clear-filter"), "清除筛选").Clicked() {
							a.searchQuery = ""
							a.typeTab = 0
							a.runQuery(true)
						}
					}
				}
			})
			return
		}

		// Virtual grid
		a.gridState.Key = func(i int) any { return a.cards[i].ID }
		a.gridState.Label = func(i int) string { return a.cards[i].Title }
		a.gridState.Selected = &a.selectedID

		ui.GridView(c, &a.gridState, len(a.cards), 160, 188, func(i int) {
			card := a.cards[i]
			a.enqueueThumb(card)
			key := thumbCacheKey(card.PrimaryFile.ID, card.PrimaryFile.Version)
			bmp := a.thumbs[key]

			ui.Column(c).Fill().Padding(6).Gap(4).Radius(6).Background(t.Surface).Children(func() {
				ui.Box(c).Grow(1).FillWidth().Center().Clip().Radius(4).Background(t.Background).Children(func() {
					if bmp != nil {
						ui.Image(c, bmp).Fill().Fit(ui.Cover)
						bmp.ReleasePixels()
					} else if card.Kind == core.KindVideo {
						ui.Badge(c, "视频")
					} else if card.Kind == core.KindGIF {
						ui.Badge(c, "GIF")
					} else {
						ui.Text(c, "…").FontSize(12).TextColor(t.TextMuted)
					}
				})
				ui.Row(c).AlignItems(ui.Center).Gap(4).Children(func() {
					if card.CardKind == core.CardKindPair {
						ui.Badge(c, "实况")
					}
					ui.Text(c, card.Title).FontSize(12).SingleLine().Grow(1)
				})
				ui.Text(c, card.DisplayTime).FontSize(11).TextColor(t.TextMuted).SingleLine()
			})
		}).Grow(1).Gap(10)

		if a.selectedID != a.lastSelID {
			a.lastSelID = a.selectedID
			if a.selectedID >= 0 && a.selectedID < len(a.cards) {
				a.showDetail(a.cards[a.selectedID])
			}
		}

		if a.nextCursor != "" {
			ui.Row(c).Center().Padding(4).Children(func() {
				if ui.Button(c.Key("load-more"), "加载更多").Disabled(a.loadingMore).Clicked() {
					a.runQuery(false)
				}
			})
		}
	})
}

func (a *desktopApp) viewDetail(c *ui.Context, t *ui.Theme) {
	card := a.detailCard
	ui.Column(c).Width(360).FillHeight().Background(t.Surface).Padding(12).Gap(10).Children(func() {
		ui.Row(c).AlignItems(ui.Center).Gap(6).Children(func() {
			ui.Text(c, card.Title).FontSize(14).Bold().SingleLine().Grow(1)
			if ui.Button(c.Key("close-detail"), "关闭").Clicked() {
				a.closeDetail()
				return
			}
		})
		if a.detailCard == nil {
			return
		}

		if card.CardKind == core.CardKindPair && card.MotionFile != nil {
			mode := 0
			if a.showMotion {
				mode = 1
			}
			prev := mode
			ui.Segmented(c.Key("pair-mode"), &mode, "静图", "实况视频")
			if mode != prev {
				a.showMotion = mode == 1
				a.loadActiveDetailMedia()
			}
		}

		// Preview stage
		ui.Box(c).Height(260).FillWidth().Center().Clip().Radius(6).Background(t.Background).Children(func() {
			if a.player != nil {
				ui.Video(c, a.player).Fill().Fit(ui.Contain)
			} else if a.playerErr != "" {
				ui.Text(c, a.playerErr).FontSize(12).TextColor(t.Danger).Padding(8)
			} else if a.previewBmp != nil {
				ui.Image(c, a.previewBmp).Fill().Fit(ui.Contain)
			} else if a.previewErr != "" {
				ui.Text(c, a.previewErr).FontSize(12).TextColor(t.Danger).Padding(8)
			} else {
				ui.Spinner(c)
			}
		})

		// Video controls when playing system video or live-photo motion clip
		if a.player != nil && a.player.Duration() > 0 && (a.showMotion || card.Kind == core.KindVideo) {
			ui.Row(c).AlignItems(ui.Center).Gap(6).Children(func() {
				label := "播放"
				if a.player.Playing() {
					label = "暂停"
				}
				if ui.Button(c.Key("vid-play"), label).Clicked() {
					if a.player.Playing() {
						a.player.Pause()
					} else {
						a.player.Play()
					}
				}
				pos := a.player.Position().Seconds()
				dur := a.player.Duration().Seconds()
				if ui.Slider(c.Key("vid-seek"), &pos, 0, dur).Grow(1).Changed() {
					a.player.Seek(time.Duration(pos * float64(time.Second)))
				}
				muteLabel := "静音"
				if a.player.Muted() {
					muteLabel = "取消静音"
				}
				if ui.Button(c.Key("vid-mute"), muteLabel).Clicked() {
					a.player.SetMuted(!a.player.Muted())
				}
			})
		}

		ui.Divider(c)

		ui.Scroll(c).Grow(1).Children(func() {
			ui.Column(c).Gap(6).Children(func() {
				ui.Textf(c, "相对路径: %s", card.PrimaryFile.RelPath).FontSize(12).TextColor(t.TextMuted)
				ui.Textf(c, "类型: %s · 大小: %s", strings.ToUpper(card.Kind), formatBytes(card.Size)).FontSize(12).TextColor(t.TextMuted)
				ui.Textf(c, "时间: %s", card.DisplayTime).FontSize(12).TextColor(t.TextMuted)

				if card.Post != nil {
					ui.Divider(c)
					ui.Textf(c, "来源: %s · %s", card.Post.Platform, firstNonEmpty(card.Post.AuthorName, card.Post.AuthorID)).FontSize(12).Bold()
					if card.Post.Text != "" {
						ui.Text(c, card.Post.Text).FontSize(12)
					}
					if card.Post.URL != "" {
						ui.Text(c, card.Post.URL).FontSize(11).TextColor(t.TextMuted)
					}
				}

				if len(a.detailRcpt) > 0 {
					ui.Divider(c)
					ui.Text(c, "外部发布回执").FontSize(12).Bold()
					for _, r := range a.detailRcpt {
						ui.Textf(c, "%s · %s", r.Target, r.State).FontSize(11).TextColor(t.TextMuted)
					}
				}
			})
		})
	})
}

func firstNonEmpty(a, b string) string {
	if strings.TrimSpace(a) != "" {
		return a
	}
	return b
}

func formatBytes(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GiB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KiB", float64(n)/(1<<10))
	default:
		return fmt.Sprintf("%d B", n)
	}
}

func main() {
	rootFlag := flag.String("root", "", "initial root directory to register/open")
	selectFlag := flag.String("select", "", "initial relative path to select")
	flag.Parse()

	app, err := newDesktopApp(*rootFlag, *selectFlag)
	if err != nil {
		log.Fatal(err)
	}
	defer app.shutdown()

	mygo.App.WhenReady(func() {
		app.win = mygo.NewWindow(mygo.WindowOptions{
			Title:   "独立媒体库",
			Width:   1220,
			Height:  780,
			Content: ui.View(app.view),
		})
		app.win.OnClose(func(_ *mygo.CloseEvent) {
			app.stopPlayer()
			app.cancelScan()
		})
		app.bootstrap()
	})
	if err := mygo.App.Run(); err != nil {
		log.Fatal(err)
	}
}
