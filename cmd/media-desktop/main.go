package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/video"
	"github.com/kubai087/kubai-icons/packages/mygo/kubai"
	"github.com/kubai087/kubai-icons/packages/mygo/line"

	"github.com/ANIAN0/media-library/internal/core"
)

const (
	imageThumbWorkers = 2
	videoThumbWorkers = 1
	maxThumbMemory    = 320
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

	initRoot   string
	initSelect string

	// Registered libraries & active session
	libraries []core.Library
	activeLib *core.Library
	activeIdx *core.IndexStore
	watcher   *core.RootWatcher
	folders   []core.Folder
	authors   []core.AuthorSummary
	scopeRel  string
	authorID  string

	// Query & view state
	searchQuery  string
	lastQuery    string
	lastSearchAt time.Time
	searchDirty  bool
	typeTab      int    // 0=all, 1=image, 2=gif, 3=video
	sortBy       string // time, name, size
	order        string // desc, asc
	cards        []core.Card
	nextCursor   string
	queryGen     uint64
	loading      bool
	loadingMore  bool
	statusMsg    string
	errMsg       string

	// Scanning state
	scanning   bool
	scanCancel context.CancelFunc

	// Grid & selection
	gridState  ui.GridState
	selectedID int
	lastSelID  int
	detailCard *core.Card
	detailRcpt []core.ExportReceipt
	showMotion bool
	lightbox   bool
	fillStage  bool
	copiedAt   time.Time

	// Active detail media (main thread owned)
	previewKey string
	previewBmp *ui.Bitmap
	previewErr string
	player     *ui.VideoPlayer
	playerKey  string
	playerErr  string

	// Separate image and video thumbnail queues so video frames never stall images
	gen           uint64
	genMu         sync.RWMutex
	thumbs        map[string]*ui.Bitmap
	thumbOrder    []string
	thumbPending  map[string]bool
	thumbFailed   map[string]bool
	imgThumbJobs  chan thumbJob
	vidThumbJobs  chan thumbJob
	previewJobs   chan thumbJob
	wg            sync.WaitGroup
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
		sortBy:       "time",
		order:        "desc",
		selectedID:   -1,
		lastSelID:    -1,
		thumbs:       make(map[string]*ui.Bitmap),
		thumbPending: make(map[string]bool),
		thumbFailed:  make(map[string]bool),
		imgThumbJobs: make(chan thumbJob, 96),
		vidThumbJobs: make(chan thumbJob, 48),
		previewJobs:  make(chan thumbJob, 8),
	}
	a.startWorkers()
	return a, nil
}

func (a *desktopApp) currentGen() uint64 {
	a.genMu.RLock()
	defer a.genMu.RUnlock()
	return a.gen
}

func (a *desktopApp) bumpGen() uint64 {
	a.genMu.Lock()
	a.gen++
	g := a.gen
	a.genMu.Unlock()
	return g
}

func (a *desktopApp) startWorkers() {
	for i := 0; i < imageThumbWorkers; i++ {
		a.wg.Add(1)
		go a.thumbWorker(a.imgThumbJobs)
	}
	for i := 0; i < videoThumbWorkers; i++ {
		a.wg.Add(1)
		go a.thumbWorker(a.vidThumbJobs)
	}
	// Dedicated high-priority worker for the active detail preview
	a.wg.Add(1)
	go a.thumbWorker(a.previewJobs)
}

func (a *desktopApp) thumbWorker(ch <-chan thumbJob) {
	defer a.wg.Done()
	for {
		select {
		case <-a.ctx.Done():
			return
		case job, ok := <-ch:
			if !ok {
				return
			}
			// Drop stale off-screen/old-library work before touching disk.
			if !job.isPreview && job.gen != a.currentGen() {
				continue
			}
			a.processThumbJob(job)
		}
	}
}

func (a *desktopApp) processThumbJob(job thumbJob) {
	abs, _, err := core.ResolveWithinRoot(job.rootPath, job.relPath)
	if err != nil {
		a.markThumbDone(job, nil, err)
		return
	}
	tc := a.svc.ThumbsFor(job.libID)
	thumbPath, err := tc.GetOrCreate(abs, job.fileID, job.version, job.kind, job.maxEdge)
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
				a.previewErr = "预览解码失败"
			} else {
				a.previewBmp = bmp
				a.previewErr = ""
			}
			return
		}
		delete(a.thumbPending, key)
		if job.gen != a.currentGen() {
			return
		}
		if err != nil || bmp == nil {
			a.thumbFailed[key] = true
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
	if a.activeLib == nil {
		return
	}
	key := thumbCacheKey(card.PrimaryFile.ID, card.PrimaryFile.Version)
	if _, ok := a.thumbs[key]; ok || a.thumbPending[key] || a.thumbFailed[key] {
		return
	}
	job := thumbJob{
		gen:      a.currentGen(),
		libID:    a.activeLib.ID,
		rootPath: a.activeLib.RootPath,
		fileID:   card.PrimaryFile.ID,
		relPath:  card.PrimaryFile.RelPath,
		version:  card.PrimaryFile.Version,
		kind:     card.Kind,
		maxEdge:  core.DefaultThumbSize,
	}
	ch := a.imgThumbJobs
	if card.Kind == core.KindVideo {
		ch = a.vidThumbJobs
	}
	select {
	case ch <- job:
		a.thumbPending[key] = true
	default:
	}
}

func (a *desktopApp) stopWatcher() {
	if a.watcher != nil {
		a.watcher.Close()
		a.watcher = nil
	}
}

func (a *desktopApp) shutdown() {
	a.stopPlayer()
	a.stopWatcher()
	a.cancelScan()
	a.cancel()
	close(a.imgThumbJobs)
	close(a.vidThumbJobs)
	close(a.previewJobs)
	a.wg.Wait()
	if a.activeIdx != nil {
		_ = a.activeIdx.Close()
		a.activeIdx = nil
	}
	if a.svc != nil {
		_ = a.svc.Close()
	}
}

func (a *desktopApp) loadPrefs() core.AppPrefs {
	var p core.AppPrefs
	p.LastLibraryID = a.svc.State.GetPref(a.ctx, "last_library_id")
	p.LastScopeRel = a.svc.State.GetPref(a.ctx, "last_scope_rel")
	p.LastSortBy = a.svc.State.GetPref(a.ctx, "last_sort_by")
	p.LastOrder = a.svc.State.GetPref(a.ctx, "last_order")
	if v, err := strconv.Atoi(a.svc.State.GetPref(a.ctx, "last_type_tab")); err == nil && v >= 0 && v <= 3 {
		p.LastTypeTab = v
	}
	return p
}

func (a *desktopApp) savePrefs() {
	libID := ""
	if a.activeLib != nil {
		libID = a.activeLib.ID
	}
	a.svc.State.SetPref(a.ctx, "last_library_id", libID)
	a.svc.State.SetPref(a.ctx, "last_scope_rel", a.scopeRel)
	a.svc.State.SetPref(a.ctx, "last_sort_by", a.sortBy)
	a.svc.State.SetPref(a.ctx, "last_order", a.order)
	a.svc.State.SetPref(a.ctx, "last_type_tab", strconv.Itoa(a.typeTab))
}

func (a *desktopApp) bootstrap() {
	libs, err := a.svc.State.ListLibraries(a.ctx)
	if err != nil {
		a.errMsg = err.Error()
		return
	}
	a.libraries = libs

	prefs := a.loadPrefs()
	if prefs.LastSortBy == "name" || prefs.LastSortBy == "size" || prefs.LastSortBy == "time" {
		a.sortBy = prefs.LastSortBy
	}
	if prefs.LastOrder == "asc" || prefs.LastOrder == "desc" {
		a.order = prefs.LastOrder
	}
	a.typeTab = prefs.LastTypeTab

	if a.initRoot != "" {
		lib, err := a.svc.State.RegisterLibrary(a.ctx, a.initRoot)
		if err != nil {
			a.errMsg = err.Error()
			return
		}
		a.reloadLibraries()
		a.openLibrary(lib, a.initSelect, "")
		return
	}

	if len(a.libraries) > 0 {
		chosen := a.libraries[0]
		scope := ""
		for _, lib := range a.libraries {
			if lib.ID == prefs.LastLibraryID {
				chosen = lib
				scope = prefs.LastScopeRel
				break
			}
		}
		a.openLibrary(chosen, "", scope)
	}
}

func (a *desktopApp) reloadLibraries() {
	if libs, err := a.svc.State.ListLibraries(a.ctx); err == nil {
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

func (a *desktopApp) openLibrary(lib core.Library, selectRel, initialScope string) {
	a.cancelScan()
	a.stopWatcher()
	a.closeDetail()
	if a.activeIdx != nil {
		_ = a.activeIdx.Close()
		a.activeIdx = nil
	}

	a.bumpGen()
	a.thumbs = make(map[string]*ui.Bitmap)
	a.thumbOrder = nil
	a.thumbPending = make(map[string]bool)
	a.thumbFailed = make(map[string]bool)
	a.gridState = ui.GridState{}
	a.selectedID = -1
	a.lastSelID = -1
	a.cards = nil
	a.nextCursor = ""
	a.folders = nil
	a.authors = nil
	a.scopeRel = initialScope
	a.authorID = ""
	a.errMsg = ""
	a.statusMsg = ""

	loaded, idx, err := a.svc.OpenIndex(a.ctx, lib.ID, false)
	if err != nil {
		ce := core.AsError(err)
		a.activeLib = &lib
		if ce.Code == core.ErrCodeIndexNotReady {
			loaded, idx, err = a.svc.OpenIndex(a.ctx, lib.ID, true)
			if err != nil {
				a.errMsg = err.Error()
				return
			}
			a.activeLib = &loaded
			a.activeIdx = idx
			_ = a.svc.State.TouchLibraryOpened(a.ctx, loaded.ID)
			a.savePrefs()
			a.startWatcher(loaded)
			a.startScan("")
			return
		}
		a.errMsg = ce.Message
		return
	}

	a.activeLib = &loaded
	a.activeIdx = idx
	_ = a.svc.State.TouchLibraryOpened(a.ctx, loaded.ID)
	a.savePrefs()
	a.startWatcher(loaded)
	a.runQueryAsync(true, selectRel)
}

func (a *desktopApp) startWatcher(lib core.Library) {
	if lib.State != "online" {
		return
	}
	gen := a.currentGen()
	idx := a.activeIdx
	go func() {
		w, err := core.StartRootWatcher(a.ctx, lib.RootPath, func(dirtyDirs []string) {
			if a.currentGen() != gen || idx == nil {
				return
			}
			// Incrementally scan only the changed folders in background.
			changed := false
			for _, rel := range dirtyDirs {
				if a.currentGen() != gen {
					return
				}
				rep, serr := idx.ScanLibrary(a.ctx, lib, core.IndexOptions{ScopeRel: rel}, nil)
				if serr == nil && (rep.FilesAdded > 0 || rep.FilesUpdated > 0 || rep.FilesRemoved > 0) {
					changed = true
				}
			}
			if changed && a.win != nil {
				a.win.Update(func() {
					if a.currentGen() != gen {
						return
					}
					a.statusMsg = "检测到目录变更，已自动更新"
					a.runQueryAsync(true, "")
				})
			}
		})
		if err != nil || a.win == nil {
			if w != nil {
				w.Close()
			}
			return
		}
		a.win.Update(func() {
			if a.currentGen() != gen {
				w.Close()
				return
			}
			a.watcher = w
		})
	}()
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
	a.openLibrary(lib, "", "")
}

func (a *desktopApp) forgetActiveLibrary() {
	if a.activeLib == nil {
		return
	}
	id := a.activeLib.ID
	a.cancelScan()
	a.stopWatcher()
	a.closeDetail()
	if a.activeIdx != nil {
		_ = a.activeIdx.Close()
		a.activeIdx = nil
	}
	_ = a.svc.State.ForgetLibrary(a.ctx, id)
	a.activeLib = nil
	a.cards = nil
	a.folders = nil
	a.authors = nil
	a.scopeRel = ""
	a.authorID = ""
	a.savePrefs()
	a.reloadLibraries()
	if len(a.libraries) > 0 {
		a.openLibrary(a.libraries[0], "", "")
	}
}

func (a *desktopApp) startScan(scopeRel string) {
	if a.activeLib == nil || a.activeIdx == nil || a.scanning {
		return
	}
	lib := *a.activeLib
	idx := a.activeIdx
	gen := a.currentGen()

	scanCtx, cancel := context.WithCancel(a.ctx)
	a.scanCancel = cancel
	a.scanning = true
	a.statusMsg = "正在扫描目录…"

	go func() {
		report, err := idx.ScanLibrary(scanCtx, lib, core.IndexOptions{ScopeRel: scopeRel}, func(p core.IndexProgress) {
			if a.win == nil {
				return
			}
			a.win.Update(func() {
				if a.currentGen() != gen {
					return
				}
				a.statusMsg = fmt.Sprintf("扫描中 · %d 目录 · +%d ~%d -%d", p.FoldersVisited, p.FilesAdded, p.FilesUpdated, p.FilesRemoved)
				if len(a.cards) == 0 && p.FilesAdded > 0 {
					a.runQueryAsync(true, "")
				}
			})
		})
		if a.win == nil {
			return
		}
		a.win.Update(func() {
			if a.currentGen() != gen {
				return
			}
			a.scanning = false
			a.scanCancel = nil
			if err != nil {
				a.errMsg = core.AsError(err).Message
			} else {
				a.errMsg = ""
				if report.FilesAdded == 0 && report.FilesUpdated == 0 && report.FilesRemoved == 0 {
					a.statusMsg = fmt.Sprintf("已核对 %d 目录，无新增变更", report.FoldersVisited)
				} else {
					a.statusMsg = fmt.Sprintf("已更新 %d 目录 · +%d ~%d -%d", report.FoldersVisited, report.FilesAdded, report.FilesUpdated, report.FilesRemoved)
				}
			}
			a.runQueryAsync(true, "")
		})
	}()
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

func (a *desktopApp) runQueryAsync(reset bool, selectRel string) {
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

	a.queryGen++
	qGen := a.queryGen
	libGen := a.currentGen()
	idx := a.activeIdx
	params := core.QueryParams{
		ScopeRel: a.scopeRel,
		AuthorID: a.authorID,
		Keyword:  a.searchQuery,
		Kind:     a.kindFilter(),
		SortBy:   a.sortBy,
		Order:    a.order,
		Limit:    80,
		Cursor:   cursor,
	}

	go func() {
		res, err := idx.QueryCards(a.ctx, params)
		var folders []core.Folder
		var authors []core.AuthorSummary
		if reset && err == nil {
			folders, _ = idx.ListFolders(a.ctx, params.ScopeRel)
			authors, _ = idx.ListAuthors(a.ctx, 40)
		}
		var initDetail *core.CardDetail
		if selectRel != "" && err == nil {
			if d, derr := idx.GetCardByRelPath(a.ctx, selectRel); derr == nil {
				initDetail = &d
			}
		}
		if a.win == nil {
			return
		}
		a.win.Update(func() {
			if a.currentGen() != libGen || a.queryGen != qGen {
				return
			}
			a.loading = false
			a.loadingMore = false
			if err != nil {
				a.errMsg = core.AsError(err).Message
				return
			}
			if reset {
				a.cards = res.Items
				a.folders = folders
				a.authors = authors
				a.selectedID = -1
				a.lastSelID = -1
			} else {
				a.cards = append(a.cards, res.Items...)
			}
			a.nextCursor = res.NextCursor
			if initDetail != nil {
				a.showDetail(initDetail.Card)
			} else if selectRel != "" {
				a.scopeRel = selectRel
				a.savePrefs()
				a.runQueryAsync(true, "")
			}
		})
	}()
}

func (a *desktopApp) stepSelection(delta int) {
	if len(a.cards) == 0 {
		return
	}
	cur := a.selectedID
	if cur < 0 && a.detailCard != nil {
		for i, c := range a.cards {
			if c.ID == a.detailCard.ID {
				cur = i
				break
			}
		}
	}
	next := cur + delta
	if next < 0 {
		next = 0
	}
	if next >= len(a.cards) {
		if a.nextCursor != "" {
			a.runQueryAsync(false, "")
		}
		next = len(a.cards) - 1
	}
	if next >= 0 && next < len(a.cards) {
		a.selectedID = next
		a.lastSelID = next
		a.showDetail(a.cards[next])
	}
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
	a.lightbox = false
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

func (a *desktopApp) activeTargetFile() (core.FileRecord, string, error) {
	target := a.detailCard.PrimaryFile
	if a.showMotion && a.detailCard.MotionFile != nil {
		target = *a.detailCard.MotionFile
	}
	abs, _, err := core.ResolveWithinRoot(a.activeLib.RootPath, target.RelPath)
	return target, abs, err
}

func (a *desktopApp) loadActiveDetailMedia() {
	if a.detailCard == nil || a.activeLib == nil {
		return
	}
	a.stopPlayer()
	a.previewBmp = nil
	a.previewErr = ""

	target, abs, err := a.activeTargetFile()
	if err != nil {
		a.previewErr = err.Error()
		return
	}

	if target.Kind == core.KindVideo {
		p, err := video.Open(abs)
		if err != nil {
			a.playerErr = "系统无法直接解码该视频，可用外部播放器打开"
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

	a.previewKey = target.ID + ":" + target.Version
	job := thumbJob{
		gen:       a.currentGen(),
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
	case a.previewJobs <- job:
	default:
	}
}

func (a *desktopApp) view(c *ui.Context) {
	if a.detailCard != nil && c.Shortcut(0, ui.KeyEscape) {
		if a.lightbox {
			a.lightbox = false
		} else {
			a.closeDetail()
		}
	}
	if a.detailCard != nil && c.Shortcut(0, ui.KeyLeft) {
		a.stepSelection(-1)
	}
	if a.detailCard != nil && c.Shortcut(0, ui.KeyRight) {
		a.stepSelection(1)
	}
	if a.player != nil && c.Shortcut(0, ui.KeySpace) {
		if a.player.Playing() {
			a.player.Pause()
		} else {
			a.player.Play()
		}
	}

	// Debounce search text changes and run off main thread.
	if a.searchQuery != a.lastQuery {
		a.lastQuery = a.searchQuery
		a.lastSearchAt = time.Now()
		a.searchDirty = true
	}
	if a.searchDirty && time.Since(a.lastSearchAt) >= 180*time.Millisecond {
		a.searchDirty = false
		a.runQueryAsync(true, "")
	}

	t := c.Theme()
	ui.Row(c).Fill().Background(t.Background).Children(func() {
		if a.lightbox && a.detailCard != nil {
			a.viewDetail(c, t, true)
			return
		}
		a.viewSidebar(c, t)
		ui.Divider(c)
		a.viewMain(c, t)
		if a.detailCard != nil {
			ui.Divider(c)
			a.viewDetail(c, t, false)
		}
	})
}

func lineIcon(c *ui.Context, ic *line.Icon, size float32, color ui.Color) {
	ic.View(c, line.Options{
		Size:        size,
		Color:       color,
		StrokeWidth: 1.75,
		Still:       true,
	})
}

func (a *desktopApp) viewSidebar(c *ui.Context, t *ui.Theme) {
	ui.Column(c).Width(232).FillHeight().Background(t.Surface).Padding(12).Gap(10).Children(func() {
		// Header
		ui.Row(c).AlignItems(ui.Center).Gap(8).Children(func() {
			kubai.Images().View(c, kubai.Options{Size: 22, NoShadow: true})
			ui.Text(c, "媒体库").FontSize(15).Bold()
			ui.Spacer(c)
			if ui.Button(c.Key("add-lib"), "").Tooltip("添加本地目录").Padding(5, 7).Children(func() {
				lineIcon(c, line.FolderPlus(), 15, t.Text)
			}).Clicked() {
				a.pickAndAddLibrary()
			}
		})

		if len(a.libraries) == 0 {
			ui.Text(c, "尚未登记目录").FontSize(12).TextColor(t.TextMuted).Padding(4, 2)
			return
		}

		// Libraries
		ui.Column(c).Gap(3).Children(func() {
			for _, lib := range a.libraries {
				libCopy := lib
				active := a.activeLib != nil && a.activeLib.ID == lib.ID
				labelColor := t.Text
				bg := t.Surface
				if active {
					bg = t.Selection
				}
				if lib.State == "offline" {
					labelColor = t.Danger
				}
				row := ui.Row(c.Key("lib-"+lib.ID)).FillWidth().AlignItems(ui.Center).Gap(6).Padding(6, 8).Radius(6).Background(bg)
				if active {
					row.Border(1, t.Border)
				}
				if row.Children(func() {
					lineIcon(c, line.HardDrive(), 14, labelColor)
					ui.Text(c, lib.Name).FontSize(12).TextColor(labelColor).SingleLine().Grow(1)
					if lib.State == "offline" {
						ui.Text(c, "离线").FontSize(10).TextColor(t.Danger)
					}
				}).Clicked() {
					a.openLibrary(libCopy, "", "")
				}
			}
		})

		if a.activeLib != nil {
			ui.Row(c).AlignItems(ui.Center).Gap(6).Children(func() {
				if ui.Button(c.Key("forget-lib"), "").Tooltip("仅移除登记，不删除原文件").Disabled(a.scanning).Padding(4, 8).Children(func() {
					lineIcon(c, line.Trash(), 13, t.TextMuted)
					ui.Text(c, "移除登记").FontSize(11).TextColor(t.TextMuted)
				}).Clicked() {
					a.forgetActiveLibrary()
				}
			})
		}

		ui.Divider(c)

		// Authors (from post.json)
		if len(a.authors) > 0 {
			ui.Row(c).AlignItems(ui.Center).Gap(4).Children(func() {
				lineIcon(c, line.User(), 12, t.TextMuted)
				ui.Text(c, "作者").FontSize(11).Bold().TextColor(t.TextMuted)
				ui.Spacer(c)
				if a.authorID != "" {
					if ui.Button(c.Key("clr-author"), "").Tooltip("显示全部作者").Padding(2, 4).Children(func() {
						lineIcon(c, line.X(), 11, t.TextMuted)
					}).Clicked() {
						a.authorID = ""
						a.runQueryAsync(true, "")
					}
				}
			})
			ui.Column(c).Gap(2).Children(func() {
				limit := min(6, len(a.authors))
				for i := 0; i < limit; i++ {
					au := a.authors[i]
					name := au.AuthorName
					if strings.TrimSpace(name) == "" {
						name = au.AuthorID
					}
					active := a.authorID == au.AuthorID
					bg := t.Surface
					if active {
						bg = t.Selection
					}
					if ui.Row(c.Key("au-"+au.AuthorID)).FillWidth().AlignItems(ui.Center).Gap(6).Padding(4, 8).Radius(6).Background(bg).Children(func() {
						ui.Text(c, name).FontSize(12).SingleLine().Grow(1)
						ui.Textf(c, "%d", au.PostCount).FontSize(10).TextColor(t.TextMuted)
					}).Clicked() {
						if active {
							a.authorID = ""
						} else {
							a.authorID = au.AuthorID
						}
						a.runQueryAsync(true, "")
					}
				}
			})
			ui.Divider(c)
		}

		// Folder navigation
		ui.Row(c).AlignItems(ui.Center).Gap(4).Children(func() {
			lineIcon(c, line.FolderOpen(), 12, t.TextMuted)
			ui.Text(c, "目录").FontSize(11).Bold().TextColor(t.TextMuted)
			ui.Spacer(c)
			if a.scopeRel != "" {
				if ui.Button(c.Key("dir-up"), "").Tooltip("返回上级目录").Padding(2, 5).Children(func() {
					lineIcon(c, line.ArrowUp(), 12, t.Text)
				}).Clicked() {
					parent := path.Dir(a.scopeRel)
					if parent == "." || parent == "/" {
						parent = ""
					}
					a.scopeRel = parent
					a.savePrefs()
					a.runQueryAsync(true, "")
				}
			}
		})

		if a.scopeRel != "" {
			if ui.Row(c.Key("dir-all")).FillWidth().AlignItems(ui.Center).Gap(6).Padding(4, 8).Radius(6).Background(t.Background).Children(func() {
				lineIcon(c, line.LayoutGrid(), 12, t.TextMuted)
				ui.Text(c, "全部文件").FontSize(12).TextColor(t.TextMuted)
			}).Clicked() {
				a.scopeRel = ""
				a.savePrefs()
				a.runQueryAsync(true, "")
			}
		}

		ui.Scroll(c).Grow(1).Children(func() {
			ui.Column(c).Gap(2).Children(func() {
				for _, f := range a.folders {
					fCopy := f
					if ui.Row(c.Key("fld-"+f.ID)).FillWidth().AlignItems(ui.Center).Gap(6).Padding(5, 8).Radius(6).Children(func() {
						lineIcon(c, line.Folder(), 13, t.TextMuted)
						ui.Text(c, f.Name).FontSize(12).SingleLine().Grow(1)
					}).Clicked() {
						a.scopeRel = fCopy.RelPath
						a.savePrefs()
						a.runQueryAsync(true, "")
					}
				}
				if len(a.folders) == 0 && a.activeLib != nil {
					ui.Text(c, "无子目录").FontSize(11).TextColor(t.TextMuted).Padding(4, 8)
				}
			})
		})
	})
}

func (a *desktopApp) viewMain(c *ui.Context, t *ui.Theme) {
	ui.Column(c).Grow(1).FillHeight().Padding(14).Gap(10).Children(func() {
		// Top toolbar
		ui.Row(c).AlignItems(ui.Center).Gap(8).Children(func() {
			ui.SearchField(c.Key("search"), &a.searchQuery).Placeholder("搜索文件名、作者、正文…").Width(240)

			prevTab := a.typeTab
			ui.Segmented(c.Key("kind"), &a.typeTab, "全部", "图片", "GIF", "视频")
			if a.typeTab != prevTab {
				a.savePrefs()
				a.runQueryAsync(true, "")
			}

			sortLabel := "时间"
			switch a.sortBy {
			case "name":
				sortLabel = "名称"
			case "size":
				sortLabel = "大小"
			}
			if ui.Button(c.Key("sort-by"), "").Tooltip("切换排序字段").Padding(5, 8).Children(func() {
				lineIcon(c, line.Sort(), 13, t.Text)
				ui.Text(c, sortLabel).FontSize(12)
			}).Clicked() {
				switch a.sortBy {
				case "time":
					a.sortBy = "name"
				case "name":
					a.sortBy = "size"
				default:
					a.sortBy = "time"
				}
				a.savePrefs()
				a.runQueryAsync(true, "")
			}

			ordLabel := "降序"
			if a.order == "asc" {
				ordLabel = "升序"
			}
			if ui.Button(c.Key("sort-ord"), ordLabel).Tooltip("切换升降序").Clicked() {
				if a.order == "desc" {
					a.order = "asc"
				} else {
					a.order = "desc"
				}
				a.savePrefs()
				a.runQueryAsync(true, "")
			}

			ui.Spacer(c)

			if a.activeLib != nil {
				if a.scanning {
					ui.Spinner(c)
					if ui.Button(c.Key("cancel-scan"), "").Tooltip("停止扫描").Padding(5, 8).Children(func() {
						lineIcon(c, line.CircleStop(), 14, t.Danger)
						ui.Text(c, "停止").FontSize(12)
					}).Clicked() {
						a.cancelScan()
					}
				} else {
					if ui.PrimaryButton(c.Key("rescan"), "").Tooltip("重新扫描当前范围").Padding(5, 10).Children(func() {
						lineIcon(c, line.RotateCcw(), 13, t.AccentText)
						ui.Text(c, "刷新").FontSize(12).TextColor(t.AccentText)
					}).Clicked() {
						a.startScan(a.scopeRel)
					}
				}
			}
		})

		// Filter chips & status strip
		if a.scopeRel != "" || a.authorID != "" || a.statusMsg != "" || a.errMsg != "" {
			ui.Row(c).AlignItems(ui.Center).Gap(8).Children(func() {
				if a.scopeRel != "" {
					if ui.Row(c.Key("chip-scope")).AlignItems(ui.Center).Gap(4).Padding(2, 8).Radius(12).Background(t.Surface).Border(1, t.Border).Children(func() {
						lineIcon(c, line.Folder(), 11, t.TextMuted)
						ui.Text(c, a.scopeRel).FontSize(11).TextColor(t.Text)
						lineIcon(c, line.X(), 11, t.TextMuted)
					}).Clicked() {
						a.scopeRel = ""
						a.savePrefs()
						a.runQueryAsync(true, "")
					}
				}
				if a.authorID != "" {
					if ui.Row(c.Key("chip-author")).AlignItems(ui.Center).Gap(4).Padding(2, 8).Radius(12).Background(t.Surface).Border(1, t.Border).Children(func() {
						lineIcon(c, line.User(), 11, t.TextMuted)
						ui.Text(c, a.authorID).FontSize(11).TextColor(t.Text)
						lineIcon(c, line.X(), 11, t.TextMuted)
					}).Clicked() {
						a.authorID = ""
						a.runQueryAsync(true, "")
					}
				}
				if a.statusMsg != "" {
					ui.Text(c, a.statusMsg).FontSize(11).TextColor(t.TextMuted).SingleLine()
				}
				if a.errMsg != "" {
					ui.Text(c, a.errMsg).FontSize(11).TextColor(t.Danger).SingleLine()
				}
			})
		}

		// Onboarding empty state
		if a.activeLib == nil {
			ui.Column(c).Fill().Center().Gap(14).Children(func() {
				kubai.Images().View(c, kubai.Options{Size: 56})
				ui.Text(c, "选择一个本地目录作为媒体库").FontSize(17).Bold()
				if ui.PrimaryButton(c.Key("empty-add"), "").Padding(8, 16).Children(func() {
					lineIcon(c, line.FolderPlus(), 15, t.AccentText)
					ui.Text(c, "添加本地目录").FontSize(13).TextColor(t.AccentText)
				}).Clicked() {
					a.pickAndAddLibrary()
				}
			})
			return
		}

		if len(a.cards) == 0 {
			ui.Column(c).Fill().Center().Gap(10).Children(func() {
				if a.scanning || a.loading {
					ui.Spinner(c)
					ui.Text(c, "正在加载首批媒体…").FontSize(13).TextColor(t.TextMuted)
				} else {
					lineIcon(c, line.SearchX(), 32, t.TextMuted)
					ui.Text(c, "没有匹配的媒体").FontSize(14).TextColor(t.TextMuted)
					if a.searchQuery != "" || a.typeTab != 0 || a.authorID != "" || a.scopeRel != "" {
						if ui.Button(c.Key("clear-filter"), "清除筛选").Clicked() {
							a.searchQuery = ""
							a.typeTab = 0
							a.authorID = ""
							a.scopeRel = ""
							a.savePrefs()
							a.runQueryAsync(true, "")
						}
					}
				}
			})
			return
		}

		// Virtualized media grid
		a.gridState.Key = func(i int) any { return a.cards[i].ID }
		a.gridState.Label = func(i int) string { return a.cards[i].Title }
		a.gridState.Selected = &a.selectedID

		ui.GridView(c, &a.gridState, len(a.cards), 168, 196, func(i int) {
			card := a.cards[i]
			a.enqueueThumb(card)
			key := thumbCacheKey(card.PrimaryFile.ID, card.PrimaryFile.Version)
			bmp := a.thumbs[key]
			selected := a.detailCard != nil && a.detailCard.ID == card.ID

			cardEl := ui.Column(c).Fill().Padding(6).Gap(5).Radius(8).Background(t.Surface)
			if selected {
				cardEl.Border(2, t.Accent)
			} else {
				cardEl.Border(1, t.Border)
			}

			cardEl.Children(func() {
				ui.Box(c).Grow(1).FillWidth().Clip().Radius(6).Background(t.Background).Children(func() {
					if bmp != nil {
						ui.Image(c, bmp).Fill().Fit(ui.Cover)
						bmp.ReleasePixels()
					} else {
						ui.Box(c).Fill().Center().Children(func() {
							switch card.Kind {
							case core.KindVideo:
								lineIcon(c, line.Video(), 22, t.TextMuted)
							case core.KindGIF:
								lineIcon(c, line.Sparkles(), 20, t.TextMuted)
							default:
								lineIcon(c, line.Image(), 20, t.TextMuted)
							}
						})
					}

					// Compact floating corner badge (video / GIF / live photo)
					if card.CardKind == core.CardKindPair {
						ui.Row(c).Absolute().Top(6).Left(6).AlignItems(ui.Center).Gap(3).Padding(2, 6).Radius(10).Background(ui.Hex("#111827")).Opacity(0.82).Children(func() {
							lineIcon(c, line.ImagePlay(), 11, ui.Hex("#FFFFFF"))
							ui.Text(c, "实况").FontSize(10).TextColor(ui.Hex("#FFFFFF"))
						})
					} else if card.Kind == core.KindVideo {
						ui.Row(c).Absolute().Top(6).Right(6).AlignItems(ui.Center).Gap(2).Padding(2, 6).Radius(10).Background(ui.Hex("#111827")).Opacity(0.82).Children(func() {
							lineIcon(c, line.Play(), 10, ui.Hex("#FFFFFF"))
						})
					} else if card.Kind == core.KindGIF {
						ui.Row(c).Absolute().Top(6).Right(6).Padding(2, 6).Radius(10).Background(ui.Hex("#111827")).Opacity(0.82).Children(func() {
							ui.Text(c, "GIF").FontSize(9).Bold().TextColor(ui.Hex("#FFFFFF"))
						})
					}
				})

				ui.Text(c, card.Title).FontSize(12).SingleLine()
				ui.Row(c).AlignItems(ui.Center).Gap(6).Children(func() {
					ui.Text(c, card.DisplayTime).FontSize(10).TextColor(t.TextMuted).SingleLine().Grow(1)
					ui.Text(c, formatBytes(card.Size)).FontSize(10).TextColor(t.TextMuted).SingleLine()
				})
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
					a.runQueryAsync(false, "")
				}
			})
		}
	})
}

func (a *desktopApp) viewDetail(c *ui.Context, t *ui.Theme, full bool) {
	card := a.detailCard
	panel := ui.Column(c).FillHeight().Background(t.Surface).Padding(12).Gap(10)
	if full {
		panel.Fill()
	} else {
		panel.Width(380)
	}

	panel.Children(func() {
		// Header
		ui.Row(c).AlignItems(ui.Center).Gap(6).Children(func() {
			ui.Text(c, card.Title).FontSize(14).Bold().SingleLine().Grow(1)
			if ui.Button(c.Key("toggle-lb"), "").Tooltip("切换大图模式").Padding(4, 6).Children(func() {
				if full {
					lineIcon(c, line.Minimize(), 14, t.Text)
				} else {
					lineIcon(c, line.Maximize(), 14, t.Text)
				}
			}).Clicked() {
				a.lightbox = !a.lightbox
			}
			if ui.Button(c.Key("close-detail"), "").Tooltip("关闭 (Esc)").Padding(4, 6).Children(func() {
				lineIcon(c, line.X(), 14, t.Text)
			}).Clicked() {
				a.closeDetail()
				return
			}
		})
		if a.detailCard == nil {
			return
		}

		// Quick action bar
		copied := !a.copiedAt.IsZero() && time.Since(a.copiedAt) < 1500*time.Millisecond
		ui.Row(c).AlignItems(ui.Center).Gap(6).Children(func() {
			if ui.Button(c.Key("prev-item"), "").Tooltip("上一张 (←)").Padding(4, 6).Children(func() {
				lineIcon(c, line.ChevronLeft(), 14, t.Text)
			}).Clicked() {
				a.stepSelection(-1)
			}
			if ui.Button(c.Key("next-item"), "").Tooltip("下一张 (→)").Padding(4, 6).Children(func() {
				lineIcon(c, line.ChevronRight(), 14, t.Text)
			}).Clicked() {
				a.stepSelection(1)
			}
			ui.Spacer(c)
			if ui.Button(c.Key("copy-path"), "").Tooltip("复制文件绝对路径").Padding(4, 8).Children(func() {
				if copied {
					lineIcon(c, line.Check(), 13, t.Success)
					ui.Text(c, "已复制").FontSize(11).TextColor(t.Success)
				} else {
					lineIcon(c, line.Copy(), 13, t.Text)
					ui.Text(c, "复制路径").FontSize(11)
				}
			}).Clicked() {
				if _, abs, err := a.activeTargetFile(); err == nil {
					c.WriteClipboard(abs)
					a.copiedAt = time.Now()
				}
			}
			if ui.Button(c.Key("reveal-exp"), "").Tooltip("在资源管理器中定位").Padding(4, 6).Children(func() {
				lineIcon(c, line.FolderOpen(), 14, t.Text)
			}).Clicked() {
				if _, abs, err := a.activeTargetFile(); err == nil {
					_ = core.RevealInExplorer(abs)
				}
			}
			if ui.Button(c.Key("open-ext"), "").Tooltip("用系统默认程序打开").Padding(4, 6).Children(func() {
				lineIcon(c, line.ExternalLink(), 14, t.Text)
			}).Clicked() {
				if _, abs, err := a.activeTargetFile(); err == nil {
					_ = core.OpenWithSystem(abs)
				}
			}
		})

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
		stage := ui.Box(c).FillWidth().Center().Clip().Radius(8).Background(t.Background).Border(1, t.Border)
		if full {
			stage.Grow(1)
		} else {
			stage.Height(290)
		}
		fit := ui.Contain
		if a.fillStage {
			fit = ui.Cover
		}
		stage.Children(func() {
			if a.player != nil {
				ui.Video(c, a.player).Fill().Fit(ui.Contain)
			} else if a.playerErr != "" {
				ui.Column(c).Center().Gap(8).Padding(12).Children(func() {
					lineIcon(c, line.VideoOff(), 28, t.Danger)
					ui.Text(c, a.playerErr).FontSize(12).TextColor(t.Danger)
					if ui.Button(c.Key("fallback-ext"), "用系统播放器打开").Clicked() {
						if _, abs, err := a.activeTargetFile(); err == nil {
							_ = core.OpenWithSystem(abs)
						}
					}
				})
			} else if a.previewBmp != nil {
				if ui.Image(c, a.previewBmp).Fill().Fit(fit).Tooltip("点击切换适应/填充").Clicked() {
					a.fillStage = !a.fillStage
				}
			} else if a.previewErr != "" {
				ui.Text(c, a.previewErr).FontSize(12).TextColor(t.Danger).Padding(12)
			} else {
				ui.Spinner(c)
			}
		})

		// Video controls
		if a.player != nil && a.player.Duration() > 0 && (a.showMotion || card.Kind == core.KindVideo) {
			ui.Row(c).AlignItems(ui.Center).Gap(6).Children(func() {
				if ui.Button(c.Key("vid-play"), "").Tooltip("播放/暂停 (Space)").Padding(4, 6).Children(func() {
					if a.player.Playing() {
						lineIcon(c, line.Pause(), 14, t.Text)
					} else {
						lineIcon(c, line.Play(), 14, t.Text)
					}
				}).Clicked() {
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
				ui.Textf(c, "%s / %s", formatDur(a.player.Position()), formatDur(a.player.Duration())).FontSize(10).TextColor(t.TextMuted)
				if ui.Button(c.Key("vid-mute"), "").Tooltip("静音切换").Padding(4, 6).Children(func() {
					if a.player.Muted() {
						lineIcon(c, line.VolumeX(), 14, t.TextMuted)
					} else {
						lineIcon(c, line.Volume(), 14, t.Text)
					}
				}).Clicked() {
					a.player.SetMuted(!a.player.Muted())
				}
			})
		}

		if full {
			return
		}

		ui.Divider(c)

		ui.Scroll(c).Grow(1).Children(func() {
			ui.Column(c).Gap(6).Children(func() {
				metaRow(c, t, line.File(), filepath.ToSlash(card.PrimaryFile.RelPath))
				metaRow(c, t, line.HardDrive(), fmt.Sprintf("%s · %s", strings.ToUpper(card.Kind), formatBytes(card.Size)))
				metaRow(c, t, line.Clock(), card.DisplayTime)

				if card.Post != nil {
					ui.Divider(c)
					author := card.Post.AuthorName
					if strings.TrimSpace(author) == "" {
						author = card.Post.AuthorID
					}
					metaRow(c, t, line.User(), fmt.Sprintf("%s · %s", card.Post.Platform, author))
					if card.Post.Text != "" {
						ui.Text(c, card.Post.Text).FontSize(12)
					}
					if card.Post.URL != "" {
						ui.Text(c, card.Post.URL).FontSize(11).TextColor(t.TextMuted)
					}
				}

				if len(a.detailRcpt) > 0 {
					ui.Divider(c)
					ui.Row(c).AlignItems(ui.Center).Gap(4).Children(func() {
						lineIcon(c, line.Check(), 12, t.Success)
						ui.Text(c, "外部发布回执").FontSize(12).Bold()
					})
					for _, r := range a.detailRcpt {
						ui.Textf(c, "%s · %s", r.Target, r.State).FontSize(11).TextColor(t.TextMuted)
					}
				}
			})
		})
	})
}

func metaRow(c *ui.Context, t *ui.Theme, ic *line.Icon, val string) {
	ui.Row(c).AlignItems(ui.Center).Gap(6).Children(func() {
		lineIcon(c, ic, 12, t.TextMuted)
		ui.Text(c, val).FontSize(11).TextColor(t.TextMuted).Grow(1)
	})
}

func formatDur(d time.Duration) string {
	sec := int(d.Seconds())
	if sec < 0 {
		sec = 0
	}
	return fmt.Sprintf("%d:%02d", sec/60, sec%60)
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
			Width:   1280,
			Height:  820,
			Content: ui.View(app.view),
		})
		app.win.OnClose(func(_ *mygo.CloseEvent) {
			app.stopPlayer()
			app.stopWatcher()
			app.cancelScan()
		})
		app.bootstrap()
	})
	if err := mygo.App.Run(); err != nil {
		log.Fatal(err)
	}
}
