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
	libraries      []core.Library
	activeLib      *core.Library
	activeIdx      *core.IndexStore
	watcher        *core.RootWatcher
	folders        []core.Folder
	authors        []core.AuthorSummary
	totalFileCount int64
	scopeRel       string
	authorID       string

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
	importing    bool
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

	// Separate queues so video cover extraction never stalls image thumbnails
	gen          uint64
	genMu        sync.RWMutex
	thumbs       map[string]*ui.Bitmap
	thumbOrder   []string
	thumbPending map[string]bool
	thumbFailed  map[string]bool
	imgThumbJobs chan thumbJob
	vidThumbJobs chan thumbJob
	previewJobs  chan thumbJob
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
		a.openLibrary(lib, a.initSelect, "", false)
		return
	}

	if len(a.libraries) > 0 {
		chosen := a.libraries[0]
		scope := ""
		restoreFilters := false
		for _, lib := range a.libraries {
			if lib.ID == prefs.LastLibraryID {
				chosen = lib
				scope = prefs.LastScopeRel
				restoreFilters = true
				break
			}
		}
		a.openLibrary(chosen, "", scope, restoreFilters)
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

func (a *desktopApp) openLibrary(lib core.Library, selectRel, initialScope string, keepFilters bool) {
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
	a.totalFileCount = 0
	a.scopeRel = initialScope
	a.authorID = ""
	if !keepFilters {
		a.typeTab = 0
		a.searchQuery = ""
		a.lastQuery = ""
		a.searchDirty = false
	}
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
					a.statusMsg = "已自动同步目录变动"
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
	a.openLibrary(lib, "", "", false)
}

func (a *desktopApp) pickAndImportFiles() {
	if a.activeLib == nil {
		return
	}
	paths, err := mygo.Dialog.Open(mygo.OpenDialogOptions{
		Parent:   a.win,
		Title:    "选择要导入的图片或视频（将复制到当前库目录）",
		Multiple: true,
		Filters: []mygo.FileFilter{
			{Name: "图片和视频", Extensions: []string{"jpg", "jpeg", "png", "webp", "bmp", "gif", "mp4", "mov", "m4v", "webm", "mkv"}},
		},
	})
	if err != nil || len(paths) == 0 {
		return
	}
	a.importFilesAsync(paths)
}

func (a *desktopApp) importFilesAsync(paths []string) {
	if a.activeLib == nil || a.activeIdx == nil || a.importing || len(paths) == 0 {
		return
	}
	lib := *a.activeLib
	idx := a.activeIdx
	scope := a.scopeRel
	gen := a.currentGen()
	a.importing = true
	a.statusMsg = fmt.Sprintf("正在复制 %d 个文件…", len(paths))
	a.errMsg = ""

	go func() {
		rep, err := core.ImportFilesToFolder(a.ctx, lib, scope, paths)
		if rep.Imported > 0 && a.currentGen() == gen {
			_, _ = idx.ScanLibrary(a.ctx, lib, core.IndexOptions{ScopeRel: scope}, nil)
		}
		if a.win == nil {
			return
		}
		a.win.Update(func() {
			if a.currentGen() != gen {
				return
			}
			a.importing = false
			if err != nil {
				a.errMsg = err.Error()
			} else if len(rep.Errors) > 0 {
				a.errMsg = rep.Errors[0]
			}
			if rep.Imported > 0 {
				a.statusMsg = fmt.Sprintf("已导入 %d 个文件", rep.Imported)
				if rep.Skipped > 0 {
					a.statusMsg += fmt.Sprintf("（跳过 %d）", rep.Skipped)
				}
				a.runQueryAsync(true, "")
			} else if rep.Skipped > 0 {
				a.statusMsg = fmt.Sprintf("跳过 %d 个不支持或已存在的文件", rep.Skipped)
			}
		})
	}()
}

func (a *desktopApp) openActiveFolder() {
	if a.activeLib == nil {
		return
	}
	abs, _, err := core.ResolveWithinRoot(a.activeLib.RootPath, a.scopeRel)
	if err == nil {
		_ = core.OpenWithSystem(abs)
	}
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
		a.openLibrary(a.libraries[0], "", "", false)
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

func (a *desktopApp) clearFilters() {
	a.searchQuery = ""
	a.lastQuery = ""
	a.searchDirty = false
	a.typeTab = 0
	a.authorID = ""
	a.savePrefs()
	a.runQueryAsync(true, "")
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
		var totalCount int64
		if reset && err == nil {
			folders, _ = idx.ListFolders(a.ctx, params.ScopeRel)
			authors, _ = idx.ListAuthors(a.ctx, 40)
			if a.activeLib != nil {
				if st, serr := idx.Status(a.ctx, *a.activeLib); serr == nil {
					totalCount = st.FileCount
				}
			}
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
				a.totalFileCount = totalCount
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
	p := applyMoonTheme(c)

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

	if a.searchQuery != a.lastQuery {
		a.lastQuery = a.searchQuery
		a.lastSearchAt = time.Now()
		a.searchDirty = true
	}
	if a.searchDirty && time.Since(a.lastSearchAt) >= 180*time.Millisecond {
		a.searchDirty = false
		a.runQueryAsync(true, "")
	}

	ui.Row(c).Fill().Background(p.bg).Children(func() {
		if a.lightbox && a.detailCard != nil {
			a.viewDetail(c, p, true)
			return
		}
		a.viewSidebar(c, p)
		a.viewMain(c, p)
		if a.detailCard != nil {
			a.viewDetail(c, p, false)
		}
	})
}

func (a *desktopApp) viewSidebar(c *ui.Context, p moonPalette) {
	ui.Column(c).Width(236).FillHeight().Background(p.sidebar).BorderWidth(0, 1, 0, 0).BorderColor(p.border).Children(func() {
		// 52px header strip aligned with main toolbar
		ui.Row(c).Height(52).FillWidth().AlignItems(ui.Center).Padding(0, 12, 0, 14).Gap(8).BorderWidth(0, 0, 1, 0).BorderColor(p.border).Children(func() {
			kubai.Images().View(c, kubai.Options{Size: 20, NoShadow: true})
			ui.Text(c, "媒体库").FontSize(14).FontWeight(600).TextColor(p.text)
			ui.Spacer(c)
			if iconGhostBtn(c, p, "add-lib", line.FolderPlus(), 15, p.textMuted, "添加本地目录") {
				a.pickAndAddLibrary()
			}
		})

		ui.Scroll(c).Grow(1).Children(func() {
			ui.Column(c).FillWidth().Padding(12, 8).Gap(16).Children(func() {
				// Libraries section
				ui.Column(c).FillWidth().Gap(4).Children(func() {
					sectionLabel(c, p, "已挂载目录", nil)
					if len(a.libraries) == 0 {
						ui.Text(c, "点击右上角挂载本地目录").FontSize(12).TextColor(p.caption).Padding(6, 8)
					}
					for _, lib := range a.libraries {
						libCopy := lib
						active := a.activeLib != nil && a.activeLib.ID == lib.ID
						suffix := ""
						danger := lib.State == "offline"
						if danger {
							suffix = "离线"
						} else if active {
							suffix = strconv.FormatInt(a.totalFileCount, 10)
						}
						if navRow(c, p, "lib-"+lib.ID, line.HardDrive(), lib.Name, suffix, active, danger) {
							a.openLibrary(libCopy, "", "", false)
						}
					}
				})

				// Authors section (only shown when post.json authors exist)
				if len(a.authors) > 0 {
					ui.Column(c).FillWidth().Gap(3).Children(func() {
						sectionLabel(c, p, "作者", func() {
							if a.authorID != "" {
								if iconGhostBtn(c, p, "clr-author", line.X(), 11, p.caption, "显示全部作者") {
									a.authorID = ""
									a.runQueryAsync(true, "")
								}
							}
						})
						limit := min(8, len(a.authors))
						for i := 0; i < limit; i++ {
							au := a.authors[i]
							name := au.AuthorName
							if strings.TrimSpace(name) == "" {
								name = au.AuthorID
							}
							active := a.authorID == au.AuthorID
							if navRow(c, p, "au-"+au.AuthorID, line.User(), name, strconv.Itoa(au.PostCount), active, false) {
								if active {
									a.authorID = ""
								} else {
									a.authorID = au.AuthorID
								}
								a.runQueryAsync(true, "")
							}
						}
					})
				}

				// Subfolders section (only shown when subfolders exist or navigating inside one)
				if a.activeLib != nil && (len(a.folders) > 0 || a.scopeRel != "") {
					ui.Column(c).FillWidth().Gap(3).Children(func() {
						sectionLabel(c, p, "子目录", func() {
							if a.scopeRel != "" {
								if iconGhostBtn(c, p, "dir-up", line.ArrowUp(), 12, p.textMuted, "返回上级") {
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
							if navRow(c, p, "dir-all", line.LayoutGrid(), "全部文件", "", false, false) {
								a.scopeRel = ""
								a.savePrefs()
								a.runQueryAsync(true, "")
							}
						}
						for _, f := range a.folders {
							fCopy := f
							if navRow(c, p, "fld-"+f.ID, line.Folder(), f.Name, "", false, false) {
								a.scopeRel = fCopy.RelPath
								a.savePrefs()
								a.runQueryAsync(true, "")
							}
						}
					})
				}
			})
		})

		// Pinned sidebar footer: shows active mounted path + labeled actions (no orphan icons!)
		if a.activeLib != nil {
			ui.Column(c).FillWidth().Padding(10, 10).Gap(6).BorderWidth(1, 0, 0, 0).BorderColor(p.border).Background(p.sidebar).Children(func() {
				ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(5).Padding(0, 2).Tooltip(a.activeLib.RootPath).Children(func() {
					lineIcon(c, line.Folder(), 11, p.caption)
					ui.Text(c, filepath.ToSlash(a.activeLib.RootPath)).FontSize(10).TextColor(p.caption).SingleLine().Grow(1)
				})
				ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(4).Children(func() {
					if footerActionBtn(c, p, "open-root-sb", line.FolderOpen(), "打开目录", false, "在资源管理器打开此目录") {
						a.openActiveFolder()
					}
					if !a.scanning {
						if footerActionBtn(c, p, "forget-lib", line.Trash(), "移除登记", true, "仅解除登记，不删除原文件") {
							a.forgetActiveLibrary()
						}
					}
				})
			})
		}
	})
}

func (a *desktopApp) viewMain(c *ui.Context, p moonPalette) {
	mainEl := ui.Column(c).Grow(1).FillHeight().Background(p.bg)

	// Whole-stage native file drop target (copies dropped images/videos into current folder)
	dragOver := false
	if a.activeLib != nil {
		if files := mainEl.DroppedFiles(); len(files) > 0 {
			a.importFilesAsync(files)
		}
		dragOver = mainEl.FileDragOver()
	}

	mainEl.Children(func() {
		// 52px Moon-style top toolbar
		ui.Row(c).Height(52).FillWidth().AlignItems(ui.Center).Padding(0, 14).Gap(8).Background(p.surface).BorderWidth(0, 0, 1, 0).BorderColor(p.border).Children(func() {
			ui.SearchField(c.Key("search"), &a.searchQuery).Placeholder("搜索文件名、作者、正文…").Width(200)

			if segTabs(c, p, &a.typeTab, "全部", "图片", "GIF", "视频") {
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
			if softBtn(c, p, "sort-by", line.Sort(), sortLabel, "切换排序字段") {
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
			if softBtn(c, p, "sort-ord", nil, ordLabel, "切换升降序") {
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
				if softBtn(c, p, "import-files", line.Upload(), "导入文件", "复制选中的图片/视频到当前目录") {
					a.pickAndImportFiles()
				}
				if a.scanning || a.importing {
					ui.Spinner(c)
					if a.scanning {
						if softBtn(c, p, "cancel-scan", line.CircleStop(), "停止", "停止扫描") {
							a.cancelScan()
						}
					}
				} else {
					if primaryBtn(c, p, "rescan", line.RotateCcw(), "刷新", "重新核对当前目录") {
						a.startScan(a.scopeRel)
					}
				}
			}
		})

		// Filter chips & status bar
		if a.scopeRel != "" || a.authorID != "" || a.statusMsg != "" || a.errMsg != "" {
			ui.Row(c).FillWidth().AlignItems(ui.Center).Padding(8, 14, 0, 14).Gap(8).Children(func() {
				if a.scopeRel != "" {
					if filterChip(c, p, "chip-scope", line.Folder(), a.scopeRel) {
						a.scopeRel = ""
						a.savePrefs()
						a.runQueryAsync(true, "")
					}
				}
				if a.authorID != "" {
					if filterChip(c, p, "chip-author", line.User(), a.authorID) {
						a.authorID = ""
						a.runQueryAsync(true, "")
					}
				}
				if a.statusMsg != "" {
					ui.Text(c, a.statusMsg).FontSize(11).TextColor(p.caption).SingleLine()
				}
				if a.errMsg != "" {
					ui.Text(c, a.errMsg).FontSize(11).TextColor(p.danger).SingleLine()
				}
			})
		}

		// Content canvas
		canvas := ui.Box(c).Grow(1).FillWidth()
		canvas.Children(func() {
			if a.activeLib == nil {
				ui.Column(c).Fill().Center().Gap(14).Padding(24).Children(func() {
					kubai.Images().View(c, kubai.Options{Size: 60})
					ui.Text(c, "选择一个本地目录开始").FontSize(17).FontWeight(600).TextColor(p.text)
					ui.Text(c, "直接浏览已有图片和视频，不搬移、不改动原文件").FontSize(12).TextColor(p.textMuted)
					if primaryBtn(c, p, "empty-add", line.FolderPlus(), "选择本地目录", "") {
						a.pickAndAddLibrary()
					}
				})
				return
			}

			if len(a.cards) == 0 {
				ui.Column(c).Fill().Center().Gap(14).Padding(24).Children(func() {
					if a.scanning || a.loading || a.importing {
						ui.Spinner(c)
						ui.Text(c, "正在加载媒体…").FontSize(13).TextColor(p.textMuted)
						return
					}
					kubai.FolderOpen().View(c, kubai.Options{Size: 52})
					filtered := a.searchQuery != "" || a.typeTab != 0 || a.authorID != ""
					if filtered && a.totalFileCount > 0 {
						filterName := map[int]string{1: "图片", 2: "GIF", 3: "视频"}[a.typeTab]
						msg := fmt.Sprintf("当前筛选下暂无媒体（库内共 %d 项）", a.totalFileCount)
						if filterName != "" {
							msg = fmt.Sprintf("「%s」筛选下暂无媒体（库内共 %d 项）", filterName, a.totalFileCount)
						}
						ui.Text(c, msg).FontSize(14).FontWeight(500).TextColor(p.text)
						ui.Row(c).Center().AlignItems(ui.Center).Gap(8).Children(func() {
							if softBtn(c, p, "clear-filter", line.X(), "清除筛选", "恢复显示全部媒体") {
								a.clearFilters()
							}
							if primaryBtn(c, p, "empty-import-f", line.Upload(), "导入文件", "复制选中的图片/视频进当前目录") {
								a.pickAndImportFiles()
							}
						})
					} else {
						ui.Text(c, "当前目录还没有图片或视频").FontSize(15).FontWeight(500).TextColor(p.text)
						ui.Text(c, "拖入文件到此窗口，或选择下面任意方式添加").FontSize(12).TextColor(p.textMuted)
						ui.Row(c).Center().AlignItems(ui.Center).Gap(8).Children(func() {
							if primaryBtn(c, p, "empty-import", line.Upload(), "导入文件（复制）", "复制选中的图片/视频进当前目录") {
								a.pickAndImportFiles()
							}
							if softBtn(c, p, "empty-open-dir", line.FolderOpen(), "打开此目录", "放入文件后将自动显示") {
								a.openActiveFolder()
							}
							if filtered {
								if softBtn(c, p, "clear-filter-e", line.X(), "清除筛选", "切换回全部类型") {
									a.clearFilters()
								}
							} else {
								if softBtn(c, p, "empty-add-other", line.FolderPlus(), "挂载已有目录", "") {
									a.pickAndAddLibrary()
								}
							}
						})
					}
				})
				return
			}

			ui.Column(c).Fill().Padding(14).Gap(10).Children(func() {
				a.gridState.Key = func(i int) any { return a.cards[i].ID }
				a.gridState.Label = func(i int) string { return a.cards[i].Title }
				a.gridState.Selected = &a.selectedID

				ui.GridView(c, &a.gridState, len(a.cards), 174, 200, func(i int) {
					card := a.cards[i]
					a.enqueueThumb(card)
					key := thumbCacheKey(card.PrimaryFile.ID, card.PrimaryFile.Version)
					bmp := a.thumbs[key]
					selected := a.detailCard != nil && a.detailCard.ID == card.ID

					cardEl := ui.Column(c).Fill().Padding(6).Gap(6).Radius(10).Background(p.surface).Cursor(ui.CursorPointer)
					if selected {
						cardEl.Border(2, p.accent)
					} else {
						cardEl.Border(1, p.border).Shadow(0, 1, 3, 0, p.cardShadow)
					}

					cardEl.Children(func() {
						ui.Box(c).Grow(1).FillWidth().Clip().Radius(7).Background(p.muted).Children(func() {
							if bmp != nil {
								ui.Image(c, bmp).Fill().Fit(ui.Cover)
								bmp.ReleasePixels()
							} else {
								ui.Box(c).Fill().Center().Children(func() {
									switch card.Kind {
									case core.KindVideo:
										lineIcon(c, line.Video(), 22, p.caption)
									case core.KindGIF:
										lineIcon(c, line.Sparkles(), 20, p.caption)
									default:
										lineIcon(c, line.Image(), 20, p.caption)
									}
								})
							}

							if card.CardKind == core.CardKindPair {
								ui.Row(c).Absolute().Top(6).Left(6).AlignItems(ui.Center).Gap(3).Padding(2, 6).Radius(10).Background(p.badgeBg).Children(func() {
									lineIcon(c, line.ImagePlay(), 11, p.badgeInk)
									ui.Text(c, "实况").FontSize(10).TextColor(p.badgeInk)
								})
							} else if card.Kind == core.KindVideo {
								ui.Row(c).Absolute().Top(6).Right(6).AlignItems(ui.Center).Padding(3, 5).Radius(10).Background(p.badgeBg).Children(func() {
									lineIcon(c, line.Play(), 10, p.badgeInk)
								})
							} else if card.Kind == core.KindGIF {
								ui.Row(c).Absolute().Top(6).Right(6).Padding(2, 6).Radius(10).Background(p.badgeBg).Children(func() {
									ui.Text(c, "GIF").FontSize(9).FontWeight(600).TextColor(p.badgeInk)
								})
							}
						})

						ui.Column(c).FillWidth().Padding(0, 2).Gap(1).Children(func() {
							ui.Text(c, card.Title).FontSize(12).FontWeight(500).TextColor(p.text).SingleLine()
							ui.Row(c).AlignItems(ui.Center).Gap(6).Children(func() {
								ui.Text(c, card.DisplayTime).FontSize(10).TextColor(p.caption).SingleLine().Grow(1)
								ui.Text(c, formatBytes(card.Size)).FontSize(10).TextColor(p.caption).SingleLine()
							})
						})
					})
				}).Grow(1).Gap(12)

				if a.selectedID != a.lastSelID {
					a.lastSelID = a.selectedID
					if a.selectedID >= 0 && a.selectedID < len(a.cards) {
						a.showDetail(a.cards[a.selectedID])
					}
				}

				if a.nextCursor != "" {
					ui.Row(c).Center().Padding(4).Children(func() {
						if softBtn(c, p, "load-more", line.ChevronRight(), "加载更多", "") && !a.loadingMore {
							a.runQueryAsync(false, "")
						}
					})
				}
			})

			// Live drag-over visual feedback overlay
			if dragOver {
				ui.Box(c).Absolute().Top(12).Left(12).Right(12).Bottom(12).Radius(12).
					Background(p.dropOverlay).Border(2, p.accent).BorderStyle(ui.BorderDashed).
					Center().Children(func() {
					ui.Column(c).Center().Gap(8).Children(func() {
						lineIcon(c, line.Upload(), 32, p.accent)
						ui.Text(c, "松开以复制导入到当前目录").FontSize(15).FontWeight(600).TextColor(p.selInk)
					})
				})
			}
		})
	})
}

func (a *desktopApp) viewDetail(c *ui.Context, p moonPalette, full bool) {
	card := a.detailCard
	panel := ui.Column(c).FillHeight().Background(p.surface)
	if full {
		panel.Fill()
	} else {
		panel.Width(372).BorderWidth(0, 0, 0, 1).BorderColor(p.border)
	}

	panel.Children(func() {
		// 52px header strip aligned with sidebar & toolbar
		ui.Row(c).Height(52).FillWidth().AlignItems(ui.Center).Padding(0, 12, 0, 14).Gap(6).BorderWidth(0, 0, 1, 0).BorderColor(p.border).Children(func() {
			ui.Text(c, card.Title).FontSize(13).FontWeight(600).TextColor(p.text).SingleLine().Grow(1)
			if iconGhostBtn(c, p, "prev-item", line.ChevronLeft(), 15, p.textMuted, "上一张 (←)") {
				a.stepSelection(-1)
			}
			if iconGhostBtn(c, p, "next-item", line.ChevronRight(), 15, p.textMuted, "下一张 (→)") {
				a.stepSelection(1)
			}
			lbIcon := line.Maximize()
			if full {
				lbIcon = line.Minimize()
			}
			if iconGhostBtn(c, p, "toggle-lb", lbIcon, 14, p.textMuted, "切换大图模式") {
				a.lightbox = !a.lightbox
			}
			if iconGhostBtn(c, p, "close-detail", line.X(), 15, p.textMuted, "关闭 (Esc)") {
				a.closeDetail()
				return
			}
		})
		if a.detailCard == nil {
			return
		}

		body := ui.Column(c).Grow(1).FillWidth().Padding(14).Gap(12)
		body.Children(func() {
			// Action bar
			copied := !a.copiedAt.IsZero() && time.Since(a.copiedAt) < 1500*time.Millisecond
			ui.Row(c).AlignItems(ui.Center).Gap(6).Children(func() {
				copyLabel := "复制路径"
				copyIc := line.Copy()
				if copied {
					copyLabel = "已复制"
					copyIc = line.Check()
				}
				if softBtn(c, p, "copy-path", copyIc, copyLabel, "复制文件绝对路径") {
					if _, abs, err := a.activeTargetFile(); err == nil {
						c.WriteClipboard(abs)
						a.copiedAt = time.Now()
					}
				}
				if softBtn(c, p, "reveal-exp", line.FolderOpen(), "定位", "在资源管理器中显示") {
					if _, abs, err := a.activeTargetFile(); err == nil {
						_ = core.RevealInExplorer(abs)
					}
				}
				if softBtn(c, p, "open-ext", line.ExternalLink(), "打开", "用系统默认程序打开") {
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
				if segTabs(c, p, &mode, "静图", "实况视频") {
					a.showMotion = mode == 1
					a.loadActiveDetailMedia()
				}
			}

			// Preview stage
			stage := ui.Box(c).FillWidth().Center().Clip().Radius(8).Background(p.bg).Border(1, p.border)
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
					ui.Column(c).Center().Gap(10).Padding(16).Children(func() {
						lineIcon(c, line.VideoOff(), 28, p.danger)
						ui.Text(c, a.playerErr).FontSize(12).TextColor(p.danger)
						if softBtn(c, p, "fallback-ext", line.ExternalLink(), "用系统播放器打开", "") {
							if _, abs, err := a.activeTargetFile(); err == nil {
								_ = core.OpenWithSystem(abs)
							}
						}
					})
				} else if a.previewBmp != nil {
					if ui.Image(c, a.previewBmp).Fill().Fit(fit).Tooltip("点击切换适应/填充").Cursor(ui.CursorPointer).Clicked() {
						a.fillStage = !a.fillStage
					}
				} else if a.previewErr != "" {
					ui.Text(c, a.previewErr).FontSize(12).TextColor(p.danger).Padding(12)
				} else {
					ui.Spinner(c)
				}
			})

			// Video controls
			if a.player != nil && a.player.Duration() > 0 && (a.showMotion || card.Kind == core.KindVideo) {
				ui.Row(c).AlignItems(ui.Center).Gap(6).Children(func() {
					playIc := line.Play()
					if a.player.Playing() {
						playIc = line.Pause()
					}
					if iconGhostBtn(c, p, "vid-play", playIc, 14, p.text, "播放/暂停 (Space)") {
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
					ui.Textf(c, "%s / %s", formatDur(a.player.Position()), formatDur(a.player.Duration())).FontSize(10).TextColor(p.caption)
					muteIc := line.Volume()
					if a.player.Muted() {
						muteIc = line.VolumeX()
					}
					if iconGhostBtn(c, p, "vid-mute", muteIc, 14, p.textMuted, "静音切换") {
						a.player.SetMuted(!a.player.Muted())
					}
				})
			}

			if full {
				return
			}

			// Metadata panel
			ui.Scroll(c).Grow(1).Children(func() {
				ui.Column(c).FillWidth().Gap(8).Children(func() {
					ui.Column(c).FillWidth().Padding(10, 12).Gap(6).Radius(8).Background(p.bg).Border(1, p.border).Children(func() {
						metaRow(c, p, line.File(), filepath.ToSlash(card.PrimaryFile.RelPath))
						metaRow(c, p, line.HardDrive(), fmt.Sprintf("%s · %s", strings.ToUpper(card.Kind), formatBytes(card.Size)))
						metaRow(c, p, line.Clock(), card.DisplayTime)
					})

					if card.Post != nil {
						ui.Column(c).FillWidth().Padding(10, 12).Gap(6).Radius(8).Background(p.bg).Border(1, p.border).Children(func() {
							author := card.Post.AuthorName
							if strings.TrimSpace(author) == "" {
								author = card.Post.AuthorID
							}
							metaRow(c, p, line.User(), fmt.Sprintf("%s · %s", card.Post.Platform, author))
							if card.Post.Text != "" {
								ui.Text(c, card.Post.Text).FontSize(12).TextColor(p.text)
							}
							if card.Post.URL != "" {
								ui.Text(c, card.Post.URL).FontSize(11).TextColor(p.caption)
							}
						})
					}

					if len(a.detailRcpt) > 0 {
						ui.Column(c).FillWidth().Padding(10, 12).Gap(5).Radius(8).Background(p.bg).Border(1, p.border).Children(func() {
							ui.Row(c).AlignItems(ui.Center).Gap(5).Children(func() {
								lineIcon(c, line.Check(), 12, p.success)
								ui.Text(c, "外部发布回执").FontSize(12).FontWeight(500).TextColor(p.text)
							})
							for _, r := range a.detailRcpt {
								ui.Textf(c, "%s · %s", r.Target, r.State).FontSize(11).TextColor(p.textMuted)
							}
						})
					}
				})
			})
		})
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
			Title:   "媒体库",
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
