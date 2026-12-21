package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"path"
	"path/filepath"
	"slices"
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
	lib       core.Library
	seq       uint64
	fileID    string
	relPath   string
	version   string
	kind      string
	maxEdge   int
	isPreview bool
}

type desktopApp struct {
	removal        *removalJob
	org            organizer
	initCollection string
	picker         *pickerState
	win            *mygo.Window
	svc            *core.Service

	ctx    context.Context
	cancel context.CancelFunc

	initRoot   string
	initSelect string

	// Registered libraries & active session
	libraries      []core.Library
	activeLib      *core.Library
	activeIdx      *core.IndexStore
	session        context.Context
	endSession     context.CancelFunc
	queryCancel    context.CancelFunc
	dirty          map[string]bool
	pendingSelect  string
	libraryNotice  string
	platform       string
	lastRevision   int64
	pageStarts     []string
	previousPages  []string
	previous       bool
	advance        bool
	detailSeq      uint64
	searchTimer    *time.Timer
	tree           folderTree
	authors        []core.AuthorSummary
	totalFileCount int64
	scopeRel       string
	authorID       string
	sidebarOpen    bool
	sidebarTouched bool

	// Query & view state
	searchQuery string
	lastQuery   string

	typeTab     int    // 0=all, 1=image, 2=gif, 3=video
	sortBy      string // time, name, size
	order       string // desc, asc
	cards       []core.Card
	nextCursor  string
	queryGen    uint64
	loading     bool
	loadingMore bool
	importing   bool
	statusMsg   string
	errMsg      string

	// Scanning state
	scanning   bool
	scanCancel context.CancelFunc
	scanID     uint64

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
	thumbFailed  map[string]time.Time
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
		thumbFailed:  make(map[string]time.Time),
		imgThumbJobs: make(chan thumbJob, 96),
		vidThumbJobs: make(chan thumbJob, 48),
		previewJobs:  make(chan thumbJob, 1),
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
			if job.gen != a.currentGen() {
				continue
			}
			a.processThumbJob(job)
		}
	}
}

func (a *desktopApp) processThumbJob(job thumbJob) {
	abs, err := job.lib.CheckedFile(core.FileRecord{RelPath: job.relPath, Version: job.version})
	if err != nil {
		a.markThumbDone(job, nil, err)
		return
	}
	if job.isPreview && job.kind == core.KindGIF {
		if data, e := core.ReadAnimation(abs); e == nil {
			if decoder, e := ui.NewGIFDecoder(data); e == nil {
				a.win.Update(func() {
					if job.gen != a.currentGen() || job.seq != a.detailSeq || a.detailCard == nil {
						return
					}
					p, e := ui.NewVideoPlayer(decoder)
					if e != nil {
						a.previewErr = "无法播放动图"
						return
					}
					p.SetLoop(true).SetMuted(true)
					a.player = p
					a.playerKey = a.previewKey
				})
				return
			}
		}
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
		if job.gen != a.currentGen() {
			return
		}
		if job.isPreview {
			if job.seq != a.detailSeq {
				return
			}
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
		if err != nil || bmp == nil {
			a.thumbFailed[key] = time.Now().Add(time.Minute)
			return
		}
		delete(a.thumbFailed, key)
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
	if _, ok := a.thumbs[key]; ok || a.thumbPending[key] || time.Now().Before(a.thumbFailed[key]) {
		return
	}
	job := thumbJob{
		gen:   a.currentGen(),
		libID: a.activeLib.ID,
		lib:   *a.activeLib, seq: a.detailSeq,
		fileID:  card.PrimaryFile.ID,
		relPath: card.PrimaryFile.RelPath,
		version: card.PrimaryFile.Version,
		kind:    card.Kind,
		maxEdge: core.DefaultThumbSize,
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
	a.bumpGen()
	a.removal = nil
	if a.searchTimer != nil {
		a.searchTimer.Stop()
	}
	if a.endSession != nil {
		a.endSession()
		a.endSession = nil
	}
	if a.queryCancel != nil {
		a.queryCancel()
		a.queryCancel = nil
	}
	a.importing = false
	a.loading = false
	a.loadingMore = false
	a.pendingSelect = ""
	a.lastRevision = 0
	a.previousPages = nil
	a.pageStarts = nil
	a.advance = false
	a.previous = false
	a.dirty = make(map[string]bool)
}

func (a *desktopApp) shutdown() {
	a.stopPlayer()
	a.stopWatcher()
	a.cancelScan()
	a.cancel()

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
	if a.picker != nil {
		return
	}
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

func (a *desktopApp) syncAutoSidebar() {
	if a.sidebarTouched {
		return
	}
	// Show sidebar automatically only when there is meaningful navigation structure.
	a.sidebarOpen = len(a.libraries) > 1 || len(a.authors) > 0 || len(a.tree.children) > 0 || a.scopeRel != ""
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
		lib, err := a.svc.State.GetLibrary(a.ctx, a.initRoot)
		if a.picker == nil && err != nil && core.AsError(err).Code == core.ErrCodeNotRegistered {
			lib, err = a.svc.State.RegisterLibrary(a.ctx, a.initRoot)
		}
		if err != nil {
			a.errMsg = err.Error()
			return
		}
		a.openRegistered(lib, a.initSelect)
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

func (a *desktopApp) openRegistered(lib core.Library, selection string) {
	if !a.reloadLibraries() {
		lib.Warnings = append(lib.Warnings, a.libraryNotice)
	}
	a.openLibrary(lib, selection, "", false)
}

func (a *desktopApp) reloadLibraries() bool {
	if libs, err := a.svc.State.ListLibraries(a.ctx); err == nil {
		a.libraries = libs
		return true
	}
	a.libraryNotice = "读取媒体库列表失败，请重试"
	return false
}

func (a *desktopApp) cancelScan() {
	a.scanID++
	clear(a.dirty)
	if a.scanCancel != nil {
		a.scanCancel()
		a.scanCancel = nil
	}
	a.scanning = false
	a.statusMsg = ""
}

func (a *desktopApp) openLibrary(lib core.Library, selectRel, initialScope string, keepFilters bool) {
	a.cancelScan()
	a.stopWatcher()
	a.closeDetail()
	if a.activeIdx != nil {
		_ = a.activeIdx.Close()
		a.activeIdx = nil
	}

	a.session, a.endSession = context.WithCancel(a.ctx)
	a.thumbs = make(map[string]*ui.Bitmap)
	a.thumbOrder = nil
	a.thumbPending = make(map[string]bool)
	a.thumbFailed = make(map[string]time.Time)
	a.gridState = ui.GridState{}
	a.selectedID = -1
	a.lastSelID = -1
	a.cards = nil
	a.nextCursor = ""
	a.tree = folderTree{}
	a.authors = nil
	a.totalFileCount = 0
	a.libraryNotice = strings.Join(lib.Warnings, "  ")
	a.org = organizer{collection: a.initCollection, open: a.initCollection != ""}
	a.initCollection = ""
	a.scopeRel = initialScope
	a.authorID = ""
	a.platform = ""
	if !keepFilters {
		a.typeTab = 0
		a.searchQuery = ""
		a.lastQuery = ""
	}
	a.errMsg = ""
	a.statusMsg = ""

	loaded, idx, err := a.svc.OpenIndex(a.session, lib.ID, true)
	a.activeLib = &lib
	if err != nil {
		a.errMsg = core.AsError(err).Message
		return
	}
	a.activeLib = &loaded
	a.activeIdx = idx
	if a.picker == nil {
		_ = a.svc.State.TouchLibraryOpened(a.session, loaded.ID)
	}
	if selectRel != "" {
		norm, e := core.ValidateRelativePath(selectRel)
		if e == nil {
			p, pe := loaded.CheckedPath(norm)
			if pe == nil {
				if st, se := os.Stat(p); se == nil && st.IsDir() {
					a.scopeRel = norm
				} else {
					a.pendingSelect = norm
					a.scopeRel = path.Dir(norm)
					if a.scopeRel == "." {
						a.scopeRel = ""
					}
				}
			} else {
				a.errMsg = pe.Error()
			}
		} else {
			a.errMsg = e.Error()
		}
	}
	a.savePrefs()
	a.syncAutoSidebar()
	a.runQueryAsync(true, a.pendingSelect)
	if loaded.State == "online" {
		a.startWatcher(loaded)
		if a.scopeRel != "" {
			a.dirty[""] = true
		}
		a.startScan(a.scopeRel)
	} else {
		a.errMsg = "库目录离线，正在显示缓存"
	}
}

// The event reader never scans. Coalesce scopes on the UI thread while a
// cancellable scan is running. A full scan subsumes pending child scopes.
func (a *desktopApp) queueScan(rel string) {
	if rel == "" {
		clear(a.dirty)
	}
	if !a.dirty[""] {
		a.dirty[rel] = true
	}
	if len(a.dirty) > 32 {
		clear(a.dirty)
		a.dirty[""] = true
	}
	a.nextScan()
}
func (a *desktopApp) nextScan() {
	if a.scanning || a.removal != nil {
		return
	}
	for rel := range a.dirty {
		delete(a.dirty, rel)
		a.startScan(rel)
		return
	}
}
func (a *desktopApp) startWatcher(lib core.Library) {
	ctx, idx, gen := a.session, a.activeIdx, a.currentGen()
	a.wg.Add(1)
	go func() {
		defer a.wg.Done()
		dirty := func(dirs []string) {
			if ctx.Err() != nil {
				return
			}
			a.win.Update(func() {
				if gen != a.currentGen() {
					return
				}
				for _, dir := range dirs {
					a.queueScan(dir)
				}
			})
		}
		w, err := core.StartRootWatcher(ctx, lib.RootPath, dirty, a.svc.DataDir)
		if err == nil {
			defer w.Close()
		} else {
			a.win.Update(func() {
				if gen == a.currentGen() {
					a.errMsg = "监听不可用，使用定期校准"
				}
			})
		}
		tick := time.NewTicker(2 * time.Second)
		defer tick.Stop()
		lastFull := time.Now()
		var observed, observedMetadata int64 = -1, -1
		lastTrim := time.Now().Add(-59 * time.Minute)
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				if time.Since(lastTrim) > time.Hour {
					a.svc.ThumbsFor(lib.ID).Trim(ctx)
					lastTrim = time.Now()
				}
				if err != nil && time.Since(lastFull) > 5*time.Minute {
					dirty([]string{""})
					lastFull = time.Now()
				}
				rev, e := idx.Revision(ctx)
				meta, me := a.svc.State.MetadataRevision(ctx)
				if e != nil || me != nil || observed == rev && observedMetadata == meta {
					continue
				}
				observed = rev
				observedMetadata = meta
				a.win.Update(func() {
					if gen == a.currentGen() && !a.scanning && !a.loading && !a.org.busy && (a.lastRevision != rev || a.org.catalog.Revision != meta) {
						if a.org.prepared != nil || a.org.open && (a.org.tab == 2 || a.org.editor.editing) && a.org.edit.ID != "" {
							a.errMsg = "素材或标签已变化，请重新加载后再编辑"
							return
						}
						a.runQueryAsync(true, a.pendingSelect)
					}
				})
			}
		}
	}()
}

func (a *desktopApp) pickAndAddLibrary() {
	paths, err := mygo.Dialog.Open(mygo.OpenDialogOptions{
		Parent:    a.win,
		Title:     "选择本地媒体目录",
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
	a.openRegistered(lib, "")
}

func (a *desktopApp) pickAndImportFiles() {
	if a.activeLib == nil {
		return
	}
	paths, err := mygo.Dialog.Open(mygo.OpenDialogOptions{
		Parent:   a.win,
		Title:    "选择图片或视频",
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
	scope := a.scopeRel
	gen := a.currentGen()
	ctx := a.session
	a.importing = true
	a.statusMsg = fmt.Sprintf("正在导入 %d 项…", len(paths))
	a.errMsg = ""

	a.wg.Add(1)
	go func() {
		defer a.wg.Done()
		rep, err := a.svc.ImportFilesToFolder(ctx, lib, scope, paths)
		if ctx.Err() != nil {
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
				a.statusMsg = fmt.Sprintf("已导入 %d 项", rep.Imported)
				a.queueScan(scope)
			} else if rep.Skipped > 0 {
				a.statusMsg = fmt.Sprintf("已跳过 %d 个不支持或已存在的文件", rep.Skipped)
			}
		})
	}()
}

func (a *desktopApp) openActiveFolder() {
	if a.activeLib == nil {
		return
	}
	abs, err := a.activeLib.CheckedPath(a.scopeRel)
	if err == nil {
		err = core.OpenWithSystem(abs)
	}
	if err != nil {
		a.errMsg = err.Error()
	}
}

func (a *desktopApp) forgetLibrary(id string) {
	if id == "" {
		return
	}
	if err := a.svc.State.ForgetLibrary(a.ctx, id); err != nil {
		a.libraryNotice = core.AsError(err).Message
		return
	}
	a.libraryNotice = ""
	wasActive := a.activeLib != nil && a.activeLib.ID == id
	if wasActive {
		a.cancelScan()
		a.stopWatcher()
		a.closeDetail()
		if a.activeIdx != nil {
			_ = a.activeIdx.Close()
			a.activeIdx = nil
		}
		a.activeLib = nil
		a.cards = nil
		a.tree = folderTree{}
		a.authors = nil
		a.totalFileCount = 0
		a.scopeRel = ""
		a.authorID = ""
		a.platform = ""
	}
	if !a.reloadLibraries() {
		a.libraries = slices.DeleteFunc(a.libraries, func(lib core.Library) bool { return lib.ID == id })
		a.syncAutoSidebar()
		return
	}
	if wasActive && len(a.libraries) > 0 {
		a.openLibrary(a.libraries[0], "", "", false)
	} else {
		a.savePrefs()
		a.syncAutoSidebar()
	}
}

func (a *desktopApp) startScan(scopeRel string) {
	if a.activeLib == nil || a.activeIdx == nil || a.scanning {
		return
	}
	lib := *a.activeLib
	idx := a.activeIdx
	gen := a.currentGen()

	a.scanID++
	scanID := a.scanID
	scanCtx, cancel := context.WithCancel(a.session)
	a.scanCancel = cancel
	a.scanning = true
	a.statusMsg = "正在扫描…"

	a.wg.Add(1)
	go func() {
		defer a.wg.Done()
		defer cancel()
		report, err := idx.ScanLibrary(scanCtx, lib, core.IndexOptions{ScopeRel: scopeRel}, func(p core.IndexProgress) {
			if a.win == nil {
				return
			}
			a.win.Update(func() {
				if a.currentGen() != gen || scanID != a.scanID {
					return
				}
				a.statusMsg = fmt.Sprintf("扫描中 · +%d ~%d -%d", p.FilesAdded, p.FilesUpdated, p.FilesRemoved)
				if len(a.cards) == 0 && !a.loading && p.FilesAdded > 0 {
					a.runQueryAsync(true, "")
				}
			})
		})
		if a.win == nil {
			return
		}
		a.win.Update(func() {
			if a.currentGen() != gen || scanID != a.scanID || !a.scanning {
				return
			}
			a.scanning = false
			a.scanCancel = nil
			if err != nil {
				a.errMsg = core.AsError(err).Message
			} else {
				if report.Partial {
					a.errMsg = "部分目录未完成，请重新扫描"
				}
				if report.FilesAdded == 0 && report.FilesUpdated == 0 && report.FilesRemoved == 0 {
					a.statusMsg = ""
				} else {
					a.statusMsg = fmt.Sprintf("已更新 +%d ~%d -%d", report.FilesAdded, report.FilesUpdated, report.FilesRemoved)
				}
			}
			if err != nil && core.AsError(err).Code == core.ErrCodeBusy {
				time.AfterFunc(time.Second, func() {
					a.win.Update(func() {
						if gen == a.currentGen() {
							a.queueScan(scopeRel)
						}
					})
				})
			}
			if a.pendingSelect != "" || a.lastRevision != report.Revision || len(a.cards) == 0 {
				a.runQueryAsync(true, a.pendingSelect)
			}
			a.nextScan()
		})
	}()
}

func (a *desktopApp) clearFilters() {
	a.org.resetFilter()
	a.searchQuery = ""
	a.lastQuery = ""

	a.typeTab = 0
	a.authorID = ""
	a.platform = ""
	a.savePrefs()
	a.runQueryAsync(true, "")
}

func (a *desktopApp) kindFilter() string {
	if a.picker != nil && a.picker.kind != "" {
		return a.picker.kind
	}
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
	if a.activeIdx == nil || a.activeLib == nil {
		return
	}
	cursor := ""
	prev := a.previous
	a.previous = false
	if prev && len(a.previousPages) > 0 {
		cursor = a.previousPages[len(a.previousPages)-1]
	} else if !reset {
		if a.nextCursor == "" || a.loadingMore || a.loading {
			return
		}
		cursor = a.nextCursor
	}
	if a.queryCancel != nil {
		a.queryCancel()
	}
	ctx, cancel := context.WithCancel(a.session)
	a.queryCancel = cancel
	a.loading = reset
	a.loadingMore = !reset
	if reset {
		a.nextCursor = ""
		a.advance = false
	}
	a.queryGen++
	qGen, gen, idx, lib := a.queryGen, a.currentGen(), a.activeIdx, *a.activeLib
	treeRevision, treeLoaded := a.tree.revision, a.tree.children != nil
	params := a.organizeQuery()
	params.Cursor = cursor
	if reset {
		a.org.gridSnapshot = ""
	}
	if reset && !prev {
		// Explicit IDs survive filtering; query-wide selections are bound to their filter.
		if a.org.editing() && !a.org.all {
			a.org.selectionChanged()
		} else {
			a.org.resetSelection()
		}
	}
	a.wg.Add(1)
	go func() {
		defer a.wg.Done()
		res, err := idx.QueryCards(ctx, params)
		var catalog core.Catalog
		if reset && err == nil {
			catalog, err = a.svc.State.Catalog(ctx, "", "list", core.CatalogRequest{})
			if err == nil && catalog.Revision != res.MetadataRevision {
				res, err = idx.QueryCards(ctx, params)
			}
		}
		var initDetail *core.CardDetail
		if selectRel != "" && err == nil {
			if d, e := idx.GetCardByRelPath(ctx, selectRel); e == nil {
				if _, check := lib.CheckedFile(d.MatchedFile); check == nil {
					initDetail = &d
				}
			}
		}
		if ctx.Err() != nil {
			return
		}
		a.win.Update(func() {
			if gen != a.currentGen() || a.queryGen != qGen {
				return
			}
			a.loading = false
			a.loadingMore = false
			if err != nil {
				a.org.gridSnapshot = ""
				a.org.resetSelection()
				if reset {
					a.cards = nil
					a.closeDetail()
					a.selectedID = -1
					a.lastSelID = -1
				}
				a.nextCursor = ""
				if cursor != "" && core.AsError(err).Action == "restart_query" {
					a.runQueryAsync(true, "")
					return
				}
				a.errMsg = core.AsError(err).Message
				return
			}
			if !reset && a.lastRevision != res.Revision {
				a.runQueryAsync(true, "")
				return
			}
			a.lastRevision = res.Revision
			if reset {
				a.errMsg = ""
				a.org.catalog = catalog
				a.org.gridSnapshot = res.Snapshot
				a.org.loaded = params
				a.org.loaded.Cursor = ""
				a.pageStarts = []string{cursor}
				if prev {
					a.previousPages = a.previousPages[:len(a.previousPages)-1]
				} else {
					a.previousPages = nil
				}
				a.cards = res.Items
				if len(a.cards) == 0 && initDetail == nil {
					a.closeDetail()
				}
				a.gridState = ui.GridState{}
				a.selectedID = -1
				a.lastSelID = -1
			} else {
				a.pageStarts = append(a.pageStarts, cursor)
				a.cards = append(a.cards, res.Items...)
				if len(a.pageStarts) > 5 {
					a.previousPages = append(a.previousPages, a.pageStarts[0])
					a.pageStarts = a.pageStarts[1:]
					a.cards = append([]core.Card(nil), a.cards[80:]...)
					a.selectedID = max(-1, a.selectedID-80)
					a.lastSelID = a.selectedID
					a.gridState.ScrollIntoView(max(0, len(a.cards)-81))
				}
			}
			a.nextCursor = res.NextCursor
			if initDetail != nil {
				a.pendingSelect = ""
				a.showDetailMode(initDetail.Card, initDetail.Card.MotionFile != nil && initDetail.MatchedFile.ID == initDetail.Card.MotionFile.ID)
			} else if selectRel != "" && !a.scanning && len(a.dirty) == 0 {
				a.pendingSelect = ""
				a.errMsg = "未找到所选文件，请检查文件或刷新索引"
			}
			if a.advance {
				a.advance = false
				if len(res.Items) > 0 {
					a.selectedID = len(a.cards) - len(res.Items)
					a.lastSelID = a.selectedID
					if !a.org.editing() {
						if a.org.open && a.picker != nil {
							a.org.open = false
						}
						a.showDetail(a.cards[a.selectedID])
					}
				}
			}
		})
		if !reset || err != nil {
			return
		}
		var folders map[string][]string
		var folderErr error
		if err == nil && (!treeLoaded || treeRevision != res.Revision) {
			folders, folderErr = idx.FolderTree(ctx)
		}
		authors, authorErr := idx.ListAuthors(ctx, 40)
		st, statusErr := idx.Status(ctx, lib)
		if ctx.Err() != nil {
			return
		}
		a.win.Update(func() {
			if gen != a.currentGen() || a.queryGen != qGen {
				return
			}
			if folders != nil && folderErr == nil {
				a.tree.revision = res.Revision
				a.tree.update(folders, a.scopeRel)
			}
			if authorErr == nil {
				a.authors = authors
			}
			if statusErr == nil {
				a.totalFileCount = st.FileCount
			}
			if folderErr != nil || authorErr != nil || statusErr != nil {
				a.errMsg = "读取索引信息失败，请刷新重试，持续失败时重建索引"
			}
			a.syncAutoSidebar()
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
			a.advance = true
			a.runQueryAsync(false, "")
			return
		}
		next = len(a.cards) - 1
	}
	if next >= 0 && next < len(a.cards) {
		a.selectedID = next
		a.lastSelID = next
		a.showDetail(a.cards[next])
	}
}

func (a *desktopApp) showDetail(card core.Card) { a.showDetailMode(card, false) }
func (a *desktopApp) showDetailMode(card core.Card, motion bool) {
	a.stopPlayer()
	cardCopy := card
	a.detailCard = &cardCopy
	a.showMotion = motion
	a.previewBmp = nil
	a.previewErr = ""
	a.detailRcpt = nil

	a.loadActiveDetailMedia()
}

func (a *desktopApp) closeDetail() {
	a.detailSeq++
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
	abs, err := a.activeLib.CheckedFile(target)
	return target, abs, err
}

func (a *desktopApp) loadActiveDetailMedia() {
	if a.detailCard == nil || a.activeLib == nil {
		return
	}
	a.stopPlayer()
	a.detailSeq++
	a.previewBmp = nil
	a.previewErr = ""

	target, abs, err := a.activeTargetFile()
	if err != nil {
		a.previewErr = err.Error()
		return
	}

	seq, gen, idx, lib, ctx := a.detailSeq, a.currentGen(), a.activeIdx, *a.activeLib, a.session
	a.detailRcpt = nil
	a.previewKey = target.ID + ":" + target.Version
	a.wg.Add(1)
	go func() {
		defer a.wg.Done()
		d, e := idx.GetCardByRelPath(ctx, target.RelPath)
		receipts, _ := a.svc.State.ListReceipts(ctx, lib.ID, target.RelPath, "", 20)
		if ctx.Err() != nil {
			return
		}
		a.win.Update(func() {
			if gen == a.currentGen() && seq == a.detailSeq && a.detailCard != nil {
				a.detailRcpt = receipts
				if e == nil && d.Card.ID == a.detailCard.ID {
					a.detailCard.Post = d.Card.Post
					a.detailCard.Metadata = d.Card.Metadata
				}
			}
		})
	}()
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

	a.previewKey = target.ID + ":" + target.Version
	job := thumbJob{
		gen:   a.currentGen(),
		libID: a.activeLib.ID,
		lib:   *a.activeLib, seq: a.detailSeq,
		fileID:    target.ID,
		relPath:   target.RelPath,
		version:   target.Version,
		kind:      target.Kind,
		maxEdge:   core.DefaultPreviewSize,
		isPreview: true,
	}
	// Only the latest selection can consume the next preview slot.
	select {
	case <-a.previewJobs:
	default:
	}
	select {
	case a.previewJobs <- job:
	case <-a.ctx.Done():
	}
}

func (a *desktopApp) view(c *ui.Context) {
	p := applyAppTheme(c)
	if a.removal != nil {
		a.viewRemoval(c, p)
		return
	}
	if a.activeLib != nil && a.picker == nil && !a.org.busy && !c.FocusTakesText() {
		if (a.org.editing() || a.detailCard != nil) && c.Shortcut(0, ui.KeyDelete) {
			if a.org.editing() {
				a.deleteSelected()
			} else {
				a.deletePreview()
			}
		}
		if c.Shortcut(ui.Cmd|ui.Shift, ui.KeyT) {
			a.openOrganizer(1)
		}
		if c.Shortcut(ui.Cmd|ui.Shift, ui.KeyF) {
			a.openOrganizer(0)
		}
		if !a.lightbox && (!a.org.open || a.org.editing()) && !a.loading && a.org.gridSnapshot != "" && c.Shortcut(ui.Cmd, ui.KeyA) {
			if !a.org.editing() {
				a.openOrganizer(1)
			}
			a.org.resetSelection()
			a.org.all = true
		}
		if a.org.editing() && a.org.undo != "" && c.Shortcut(ui.Cmd, ui.KeyZ) {
			a.runEdit("undo")
		}
	}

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

	ui.Column(c).Fill().Background(p.canvas).Children(func() {
		if a.lightbox && a.detailCard != nil {
			a.viewDetail(c, p, true)
			return
		}
		a.viewToolbar(c, p)
		if a.picker != nil {
			a.viewPicker(c, p)
		}
		w, h := c.Size()
		if w < 620 && a.org.open && a.activeLib != nil {
			if a.org.tab != 2 {
				ui.Column(c).FillWidth().Height(min(285, h*0.42)).Children(func() { a.viewMain(c, p) })
			}
			ui.Column(c).Grow(1).FillWidth().Children(func() { a.organizerPanel(c, p) })
			return
		}
		if w < 620 && a.detailCard != nil {
			a.viewDetail(c, p, false)
			return
		}
		ui.Row(c).Grow(1).FillWidth().Children(func() {
			if a.sidebarOpen && a.activeLib != nil && (!a.org.open || w > 1040) {
				a.viewSidebar(c, p)
			}
			a.viewMain(c, p)
			if a.org.open && a.activeLib != nil {
				a.organizerPanel(c, p)
			} else if a.detailCard != nil {
				a.viewDetail(c, p, false)
			}
		})
	})
}

func (a *desktopApp) buildSortMenu(m *ui.Menu) {
	setSort := func(by string) {
		a.sortBy = by
		a.savePrefs()
		a.runQueryAsync(true, "")
	}
	setOrder := func(ord string) {
		a.order = ord
		a.savePrefs()
		a.runQueryAsync(true, "")
	}
	if m.Item("按时间").Radio(a.sortBy == "time").Chosen() {
		setSort("time")
	}
	if m.Item("按名称").Radio(a.sortBy == "name").Chosen() {
		setSort("name")
	}
	if m.Item("按大小").Radio(a.sortBy == "size").Chosen() {
		setSort("size")
	}
	m.Separator()
	if m.Item("降序").Radio(a.order == "desc").Chosen() {
		setOrder("desc")
	}
	if m.Item("升序").Radio(a.order == "asc").Chosen() {
		setOrder("asc")
	}
}

func (a *desktopApp) buildLibraryMenu(m *ui.Menu, lib core.Library) {
	if m.Item("打开所在目录").Chosen() {
		_ = core.OpenWithSystem(lib.RootPath)
	}
	if m.Item("刷新索引").Disabled(a.scanning).Chosen() {
		if a.activeLib == nil || a.activeLib.ID != lib.ID {
			a.openLibrary(lib, "", "", false)
		}
		a.startScan("")
	}
	m.Separator()
	if m.Item("添加其他目录…").Chosen() {
		a.pickAndAddLibrary()
	}
	if m.Item("移除媒体库（保留文件）").Disabled(a.scanning).Chosen() {
		a.forgetLibrary(lib.ID)
	}
}

func (a *desktopApp) viewToolbar(c *ui.Context, p appPalette) {
	w, _ := c.Size()
	ui.Row(c).Height(52).FillWidth().AlignItems(ui.Center).Padding(0, 14).Gap(10).
		Background(p.surface).BorderWidth(0, 0, 1, 0).BorderColor(p.border).Children(func() {

		// Left: sidebar toggle + active library name
		if a.activeLib != nil {
			sbIc := line.PanelLeftOpen()
			sbTip := "展开侧栏"
			if a.sidebarOpen {
				sbIc = line.PanelLeftClose()
				sbTip = "收起侧栏"
			}
			if iconBtn(c, p, "sb-toggle", sbIc, 16, p.textMuted, sbTip).Clicked() {
				a.sidebarOpen = !a.sidebarOpen
				a.sidebarTouched = true
			}
			ui.Text(c, shortName(a.activeLib.Name)).FontSize(14).FontWeight(600).TextColor(p.text).SingleLine().Tooltip(a.activeLib.RootPath)
		} else {
			kubai.Images().View(c, kubai.Options{Size: 20, NoShadow: true})
			ui.Text(c, "媒体库").FontSize(14).FontWeight(600).TextColor(p.text)
		}

		// Center controls only when a library has content or an active filter
		if w >= 470 && a.activeLib != nil && (a.totalFileCount > 0 || a.searchQuery != "" || a.typeTab != 0 || a.authorID != "") {
			ui.Row(c).AlignItems(ui.Center).Gap(8).Padding(0, 0, 0, 8).Children(func() {
				ui.SearchField(c.Key("search"), &a.searchQuery).Placeholder("搜索…").Width(min(200, max(98, w-430))).Height(ctrlHeight)
				if a.searchQuery != a.lastQuery {
					a.lastQuery = a.searchQuery
					if a.searchTimer != nil {
						a.searchTimer.Stop()
					}
					gen, q := a.currentGen(), a.searchQuery
					a.searchTimer = time.AfterFunc(180*time.Millisecond, func() {
						a.win.Update(func() {
							if a.currentGen() == gen && a.searchQuery == q {
								a.runQueryAsync(true, "")
							}
						})
					})
				}
				if w >= 1030 && (a.picker == nil || a.picker.kind == "") && segTabs(c, p, "kind", &a.typeTab, "全部", "图片", "GIF", "视频") {
					a.savePrefs()
					a.runQueryAsync(true, "")
				}
			})
		}

		ui.Spacer(c)

		if a.activeLib != nil {
			if a.picker == nil && !a.org.open && a.totalFileCount > 0 && iconBtn(c, p, "multi-select", line.Check(), 15, p.textMuted, "多选与批量删除 (Ctrl+Shift+T)").Clicked() {
				a.openOrganizer(1)
			}
			if secondaryBtn(c, p, "organize", nil, "标签与筛选", "智能集合与素材整理").Clicked() {
				if a.org.open {
					a.org.open = false
				} else if a.detailCard != nil && a.picker == nil {
					a.openOrganizer(1)
				} else {
					a.openOrganizer(0)
				}
			}
			if a.scanning || a.importing {
				ui.Row(c).AlignItems(ui.Center).Gap(6).Children(func() {
					ui.Spinner(c)
					if a.statusMsg != "" {
						ui.Text(c, a.statusMsg).FontSize(11).TextColor(p.textMuted).SingleLine()
					}
					if a.scanning {
						if secondaryBtn(c, p, "cancel-scan", line.CircleStop(), "停止", "停止扫描").Clicked() {
							a.cancelScan()
						}
					}
				})
			}

			if w >= 760 && a.totalFileCount > 0 {
				sortLabel := map[string]string{"time": "时间", "name": "名称", "size": "大小"}[a.sortBy]
				sortTrigger := ui.Row(c.Key("sort-menu")).Height(ctrlHeight).Center().AlignItems(ui.Center).Gap(4).Padding(0, 10).
					Radius(ctrlRadius).Background(p.surface).Border(1, p.border).Cursor(ui.CursorPointer).Tooltip("排序方式")
				if sortTrigger.Hovered() {
					sortTrigger.Background(p.track)
				}
				sortTrigger.PopoverMenuButton(a.buildSortMenu, ui.PopoverMenuButtonOptions{
					At: ui.AnchorBottomEnd, Self: ui.AnchorTopEnd,
				}).Children(func() {
					ui.Text(c, sortLabel).FontSize(12).FontWeight(500).TextColor(p.text).SingleLine()
					lineIcon(c, line.ChevronDown(), 13, p.caption)
				})

				if a.picker == nil && primaryBtn(c, p, "import-tb", line.Plus(), "导入", "添加图片或视频到当前目录") {
					a.pickAndImportFiles()
				}
			}

			if a.picker != nil {
				return
			}
			moreBtn := iconBtn(c, p, "more-menu", line.MoreHorizontal(), 16, p.textMuted, "更多操作")
			moreBtn.PopoverMenuButton(func(m *ui.Menu) {
				a.buildLibraryMenu(m, *a.activeLib)
			}, ui.PopoverMenuButtonOptions{
				At: ui.AnchorBottomEnd, Self: ui.AnchorTopEnd,
			})
		}
	})
}

func (a *desktopApp) viewSidebar(c *ui.Context, p appPalette) {
	ui.Column(c).Width(216).FillHeight().Background(p.surface).BorderWidth(0, 1, 0, 0).BorderColor(p.border).Children(func() {
		_, h := c.Size()
		top := float32(48 + 35*len(a.libraries))
		if len(a.authors) > 0 {
			top += float32(40 + 35*min(10, len(a.authors)))
		}
		ui.Scroll(c).Height(min(top, h*0.38)).FillWidth().Children(func() {
			ui.Column(c).FillWidth().Padding(12, 8).Gap(16).Children(func() {
				// Libraries section
				ui.Column(c).FillWidth().Gap(3).Children(func() {
					sectionLabel(c, p, "媒体库", func() {
						if a.picker == nil && miniIconBtn(c, p, "add-lib", line.FolderPlus(), 13, p.textMuted, "添加媒体库") {
							a.pickAndAddLibrary()
						}
					})
					var pendingForget string
					for _, lib := range a.libraries {
						libCopy := lib
						active := a.activeLib != nil && a.activeLib.ID == lib.ID
						count := ""
						offline := lib.State == "offline"
						if offline {
							count = "离线"
						} else if active {
							count = strconv.FormatInt(a.totalFileCount, 10)
						}
						row := navRow(c, p, "lib-"+lib.ID, line.HardDrive(), lib.Name, count, active, offline)
						row.Tooltip(lib.RootPath).PopoverMenu(func(m *ui.Menu) {
							if m.Item("打开所在目录").Chosen() {
								_ = core.OpenWithSystem(libCopy.RootPath)
							}
							if m.Item("刷新索引").Disabled(a.scanning).Chosen() {
								if a.activeLib == nil || a.activeLib.ID != libCopy.ID {
									a.openLibrary(libCopy, "", "", false)
								}
								a.startScan("")
							}
							if a.picker != nil {
								return
							}
							m.Separator()
							if m.Item("移除媒体库（保留文件）").Disabled(a.scanning).Chosen() {
								pendingForget = libCopy.ID
							}
						})
						if row.Clicked() {
							if active {
								a.selectFolder("")
							} else {
								a.openLibrary(libCopy, "", "", false)
							}
						}
					}
					if pendingForget != "" {
						a.forgetLibrary(pendingForget)
					}
				})

				// Authors section (only when post.json authors exist)
				if len(a.authors) > 0 {
					ui.Column(c).FillWidth().Gap(3).Children(func() {
						sectionLabel(c, p, "作者", func() {
							if a.authorID != "" {
								if miniIconBtn(c, p, "clr-author", line.X(), 11, p.caption, "显示全部") {
									a.authorID = ""
									a.platform = ""
									a.runQueryAsync(true, "")
								}
							}
						})
						limit := min(10, len(a.authors))
						for i := 0; i < limit; i++ {
							au := a.authors[i]
							name := au.AuthorName
							if strings.TrimSpace(name) == "" {
								name = au.AuthorID
							}
							active := a.authorID == au.AuthorID && a.platform == au.Platform
							if navRow(c, p, "au-"+au.Platform+":"+au.AuthorID, line.User(), name, strconv.Itoa(au.PostCount), active, false).Clicked() {
								if active {
									a.authorID = ""
									a.platform = ""
								} else {
									a.authorID = au.AuthorID
									a.platform = au.Platform
								}
								a.runQueryAsync(true, "")
							}
						}
					})
				}

			})
		})
		a.viewFolders(c, p)
	})
}

func (a *desktopApp) viewMain(c *ui.Context, p appPalette) {
	mainEl := ui.Column(c).Grow(1).FillHeight().Background(p.canvas)

	dragOver := false
	if a.activeLib != nil && a.picker == nil {
		if files := mainEl.DroppedFiles(); len(files) > 0 {
			a.importFilesAsync(files)
		}
		dragOver = mainEl.FileDragOver()
	}

	mainEl.Children(func() {
		if a.libraryNotice != "" {
			ui.Row(c).FillWidth().AlignItems(ui.Center).Padding(10, 16, 0, 16).Gap(8).Children(func() {
				ui.Text(c, a.libraryNotice).FontSize(12).TextColor(p.danger).SingleLine().Tooltip(a.libraryNotice)
				if linkBtn(c, p, "dismiss-library-notice", line.X(), "关闭") {
					a.libraryNotice = ""
				}
			})
		}
		// Compact filter/error strip only when actually active
		showError := a.errMsg != "" && !a.org.open
		showStatus := a.statusMsg != "" && !a.scanning && !a.importing && a.errMsg == ""
		if a.org.collection != "" || a.org.rule() != nil || a.scopeRel != "" || a.authorID != "" || showError || showStatus {
			ui.Row(c).FillWidth().AlignItems(ui.Center).Padding(10, 16, 0, 16).Gap(8).Children(func() {
				if a.org.collection != "" || a.org.rule() != nil {
					title := a.org.entry(a.org.collection).Name
					if title == "" {
						title = "组合筛选"
					}
					if filterChip(c, p, "chip-rules", line.Folder(), shortName(title)) {
						a.org.resetFilter()
						a.runQueryAsync(true, "")
					}
				}
				if a.scopeRel != "" {
					if filterChip(c, p, "chip-scope", line.Folder(), shortName(path.Base(a.scopeRel))) {
						a.selectFolder("")
					}
				}
				if a.authorID != "" {
					if filterChip(c, p, "chip-author", line.User(), a.authorID) {
						a.authorID = ""
						a.platform = ""
						a.runQueryAsync(true, "")
					}
				}
				if showStatus {
					ui.Text(c, a.statusMsg).FontSize(11).TextColor(p.caption).SingleLine()
				}
				if showError {
					ui.Text(c, a.errMsg).FontSize(11).TextColor(p.danger).SingleLine()
				}
			})
		}

		canvas := ui.Box(c).Grow(1).FillWidth()
		canvas.Children(func() {
			// No library registered yet
			if a.activeLib == nil {
				ui.Column(c).Fill().Center().Padding(32).Children(func() {
					ui.Column(c).Width(420).Center().AlignItems(ui.Center).Padding(40, 32).Gap(12).
						Radius(14).Background(p.surface).Border(1, p.border).Shadow(0, 2, 10, 0, p.cardShadow).Children(func() {
						kubai.Images().View(c, kubai.Options{Size: 56})
						ui.Text(c, "选择一个本地目录开始").FontSize(16).FontWeight(600).TextColor(p.text)
						ui.Text(c, "直接浏览已有图片和视频，不搬移、不改动原文件").FontSize(12).TextColor(p.textMuted)
						ui.Box(c).Height(4)
						if primaryBtn(c, p, "empty-add", line.FolderPlus(), "选择目录", "") {
							a.pickAndAddLibrary()
						}
					})
				})
				return
			}

			// Empty results
			if len(a.cards) == 0 {
				ui.Column(c).Fill().Center().Padding(32).Children(func() {
					if a.scanning || a.loading || a.importing {
						ui.Column(c).Center().Gap(10).Children(func() {
							ui.Spinner(c)
							ui.Text(c, "正在加载…").FontSize(13).TextColor(p.textMuted)
						})
						return
					}

					filtered := a.org.collection != "" || a.org.rule() != nil || a.searchQuery != "" || a.typeTab != 0 || a.authorID != ""
					if filtered && a.totalFileCount > 0 {
						filterName := map[int]string{1: "图片", 2: "GIF", 3: "视频"}[a.typeTab]
						title := "没有符合条件的内容"
						if filterName != "" {
							title = fmt.Sprintf("「%s」下暂无内容", filterName)
						}
						ui.Column(c).Center().AlignItems(ui.Center).Gap(10).Children(func() {
							lineIcon(c, line.SearchX(), 34, p.caption)
							ui.Text(c, title).FontSize(15).FontWeight(600).TextColor(p.text)
							ui.Textf(c, "当前目录共 %d 项", a.totalFileCount).FontSize(12).TextColor(p.textMuted)
							ui.Box(c).Height(2)
							if secondaryBtn(c, p, "clear-filter", line.X(), "清除筛选", "").Clicked() {
								a.clearFilters()
							}
						})
						return
					}

					if a.picker != nil {
						ui.Text(c, "此处没有可选素材").TextColor(p.textMuted)
						return
					}
					// Serene single drop-zone card for blank library
					ui.Column(c).Width(420).Center().AlignItems(ui.Center).Padding(40, 32).Gap(10).
						Radius(14).Background(p.surface).Border(1.5, p.borderDash).BorderStyle(ui.BorderDashed).
						Shadow(0, 2, 10, 0, p.cardShadow).Children(func() {
						kubai.Images().View(c, kubai.Options{Size: 52})
						ui.Text(c, "拖入图片或视频到这里").FontSize(16).FontWeight(600).TextColor(p.text)
						ui.Text(c, "支持 JPG、PNG、WebP、GIF、MP4、MOV 等格式").FontSize(12).TextColor(p.textMuted)
						ui.Box(c).Height(6)
						ui.Row(c).Center().AlignItems(ui.Center).Gap(8).Children(func() {
							if primaryBtn(c, p, "empty-import", line.Upload(), "选择文件", "") {
								a.pickAndImportFiles()
							}
							if linkBtn(c, p, "empty-open-dir", line.FolderOpen(), "打开目录") {
								a.openActiveFolder()
							}
						})
					})
				})
				return
			}

			// Gallery grid
			ui.Column(c).Fill().Padding(16).Gap(12).Children(func() {
				a.gridState.Key = func(i int) any { return a.cards[i].MediaID }
				if a.org.editing() && !a.org.busy {
					a.gridState.Selection = &a.org.selected
				} else {
					a.gridState.Selection = nil
				}
				a.gridState.Label = func(i int) string { return a.cards[i].Title }
				a.gridState.Selected = &a.selectedID

				cells := map[string]ui.Rect{}
				var down bool
				var dx, dy float32
				clicked := -1
				var mods ui.Modifiers
				height := float32(206)
				if w, h := c.Size(); w < 620 && a.org.open {
					height = max(110, min(186, h*0.42-124))
				}
				grid := ui.GridView(c, &a.gridState, len(a.cards), 178, height, func(i int) {
					card := a.cards[i]
					a.enqueueThumb(card)
					if i >= len(a.cards)-8 && a.nextCursor != "" && !a.loadingMore && !a.loading {
						a.runQueryAsync(false, "")
					}
					key := thumbCacheKey(card.PrimaryFile.ID, card.PrimaryFile.Version)
					bmp := a.thumbs[key]
					selected := a.detailCard != nil && a.detailCard.ID == card.ID
					if a.org.editing() {
						selected = a.org.selected.Has(card.MediaID) != a.org.all
					}

					cardEl := ui.Column(c).Fill().Padding(6).Gap(6).Radius(10).Background(p.surface).Cursor(ui.CursorPointer)
					if a.org.editing() && selected && !a.org.busy {
						cardEl.PopoverMenu(func(m *ui.Menu) {
							if m.Item("删除选中项…").Chosen() {
								a.deleteSelected()
							}
						})
					} else if a.picker == nil && !a.org.open {
						cardEl.PopoverMenu(func(m *ui.Menu) {
							if m.Item("在资源管理器中显示").Chosen() {
								if abs, err := a.activeLib.CheckedFile(card.PrimaryFile); err == nil {
									_ = core.RevealInExplorer(abs)
								} else {
									a.errMsg = err.Error()
								}
							}
							m.Separator()
							if m.Item("删除「" + shortName(card.PrimaryFile.Name) + "」…").Chosen() {
								a.deleteFile(card.PrimaryFile)
							}
							if card.MotionFile != nil && m.Item("删除实况视频…").Chosen() {
								a.deleteFile(*card.MotionFile)
							}
						})
					}
					if a.org.editing() {
						cells[card.MediaID] = cardEl.Bounds()
						if !a.org.busy {
							if x, y, held := cardEl.Dragged(); held {
								dx, dy, down = x, y, true
							}
							if cardEl.Clicked() {
								clicked = i
								mods = cardEl.ClickModifiers()
							}
						}
					}
					if selected {
						cardEl.Border(2, p.accent)
					} else {
						cardEl.Shadow(0, 1, 3, 0, p.cardShadow)
					}

					cardEl.Children(func() {
						ui.Box(c).Grow(1).FillWidth().Clip().Radius(7).Background(p.track).Children(func() {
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
							title := card.Title
							if card.Favorite {
								title = "♥  " + title
							}
							if a.picker != nil {
								for n, item := range a.picker.chosen {
									if item.LibraryID == a.activeLib.ID && (item.RelPath == card.PrimaryFile.RelPath || card.MotionFile != nil && item.RelPath == card.MotionFile.RelPath) {
										title = fmt.Sprintf("✓ %d  %s", n+1, title)
										break
									}
								}
							}
							ui.Text(c, title).FontSize(12).FontWeight(500).TextColor(p.text).SingleLine()
							ui.Row(c).AlignItems(ui.Center).Gap(6).Children(func() {
								ui.Text(c, card.DisplayTime).FontSize(10).TextColor(p.caption).SingleLine().Grow(1)
								ui.Text(c, formatBytes(card.Size)).FontSize(10).TextColor(p.caption).SingleLine()
							})
						})
					})
				}).Grow(1).Gap(14)

				if a.org.editing() && !a.org.busy {
					if grid.Changed() {
						a.org.selectionChanged()
					}
					if clicked >= 0 && !a.org.boxDragged {
						a.clickOrganizeCard(clicked, mods)
						grid.Focus()
					}
					a.org.dragSelect(c, p, grid, cells, dx, dy, down)
				}
				if a.selectedID != a.lastSelID {
					a.lastSelID = a.selectedID
					if !a.org.editing() && a.selectedID >= 0 && a.selectedID < len(a.cards) {
						if a.org.open {
							a.org.open = false
						}
						a.showDetail(a.cards[a.selectedID])
					}
				}

				if len(a.previousPages) > 0 && !a.loading && !a.loadingMore {
					if secondaryBtn(c, p, "previous", line.ChevronLeft(), "上一页", "").Clicked() {
						a.previous = true
						a.runQueryAsync(true, "")
					}
				}
				if a.nextCursor != "" {
					ui.Row(c).Center().Padding(4).Children(func() {
						if secondaryBtn(c, p, "load-more", line.ChevronRight(), "加载更多", "").Clicked() && !a.loadingMore {
							a.runQueryAsync(false, "")
						}
					})
				}
			})

			if dragOver {
				ui.Box(c).Absolute().Top(14).Left(14).Right(14).Bottom(14).Radius(14).
					Background(p.dropOverlay).Border(2, p.accent).BorderStyle(ui.BorderDashed).
					Center().Children(func() {
					ui.Column(c).Center().Gap(8).Children(func() {
						lineIcon(c, line.Upload(), 34, p.accent)
						ui.Text(c, "松开以导入到当前目录").FontSize(15).FontWeight(600).TextColor(p.selInk)
					})
				})
			}
		})
	})
}

func (a *desktopApp) viewDetail(c *ui.Context, p appPalette, full bool) {
	card := a.detailCard
	panel := ui.Column(c).FillHeight().Background(p.surface)
	if full {
		panel.Fill()
	} else {
		w, _ := c.Size()
		if w < 620 {
			panel.FillWidth()
		} else {
			panel.Width(368)
		}
		panel.BorderWidth(0, 0, 0, 1).BorderColor(p.border)
	}

	panel.Children(func() {
		ui.Row(c).Height(52).FillWidth().AlignItems(ui.Center).Padding(0, 12, 0, 14).Gap(4).BorderWidth(0, 0, 1, 0).BorderColor(p.border).Children(func() {
			ui.Text(c, card.Title).FontSize(13).FontWeight(600).TextColor(p.text).SingleLine().Grow(1)
			if iconBtn(c, p, "prev-item", line.ChevronLeft(), 15, p.textMuted, "上一张 (←)").Clicked() {
				a.stepSelection(-1)
			}
			if iconBtn(c, p, "next-item", line.ChevronRight(), 15, p.textMuted, "下一张 (→)").Clicked() {
				a.stepSelection(1)
			}
			lbIcon := line.Maximize()
			if full {
				lbIcon = line.Minimize()
			}
			if iconBtn(c, p, "toggle-lb", lbIcon, 14, p.textMuted, "切换大图模式").Clicked() {
				a.lightbox = !a.lightbox
			}
			if iconBtn(c, p, "close-detail", line.X(), 15, p.textMuted, "关闭 (Esc)").Clicked() {
				a.closeDetail()
				return
			}
		})
		if a.detailCard == nil {
			return
		}

		ui.Column(c).Grow(1).FillWidth().Padding(14).Gap(12).Children(func() {
			copied := !a.copiedAt.IsZero() && time.Since(a.copiedAt) < 1500*time.Millisecond
			ui.Row(c).AlignItems(ui.Center).Gap(6).Children(func() {
				copyLabel := "复制路径"
				copyIc := line.Copy()
				if copied {
					copyLabel = "已复制"
					copyIc = line.Check()
				}
				if secondaryBtn(c, p, "copy-path", copyIc, copyLabel, "").Clicked() {
					if _, abs, err := a.activeTargetFile(); err == nil {
						c.WriteClipboard(abs)
						a.copiedAt = time.Now()
					}
				}
				if secondaryBtn(c, p, "reveal-exp", line.FolderOpen(), "定位", "在资源管理器中显示").Clicked() {
					if _, abs, err := a.activeTargetFile(); err == nil {
						_ = core.RevealInExplorer(abs)
					}
				}
				if secondaryBtn(c, p, "open-ext", line.ExternalLink(), "打开", "用系统默认程序打开").Clicked() {
					if _, abs, err := a.activeTargetFile(); err == nil {
						_ = core.OpenWithSystem(abs)
					}
				}
				if a.picker == nil && iconBtn(c, p, "delete-file", line.Trash(), 15, p.danger, "删除当前文件，移到回收站").Clicked() {
					a.deletePreview()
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
				if segTabs(c, p, "pair-mode", &mode, "静图", "实况视频") {
					a.showMotion = mode == 1
					a.loadActiveDetailMedia()
				}
			}

			stage := ui.Box(c).FillWidth().Center().Clip().Radius(10).Background(p.canvas)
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
						if secondaryBtn(c, p, "fallback-ext", line.ExternalLink(), "用系统播放器打开", "").Clicked() {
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

			if a.player != nil && a.player.Duration() > 0 && (a.showMotion || card.Kind == core.KindVideo) {
				ui.Row(c).AlignItems(ui.Center).Gap(6).Children(func() {
					playIc := line.Play()
					if a.player.Playing() {
						playIc = line.Pause()
					}
					if iconBtn(c, p, "vid-play", playIc, 14, p.text, "播放/暂停 (Space)").Clicked() {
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
					if iconBtn(c, p, "vid-mute", muteIc, 14, p.textMuted, "静音切换").Clicked() {
						a.player.SetMuted(!a.player.Muted())
					}
				})
			}

			if full {
				return
			}

			ui.Scroll(c).Grow(1).Children(func() {
				ui.Column(c).FillWidth().Gap(8).Children(func() {
					ui.Column(c).FillWidth().Padding(10, 12).Gap(6).Radius(8).Background(p.canvas).Children(func() {
						target := card.PrimaryFile
						if a.showMotion && card.MotionFile != nil {
							target = *card.MotionFile
						}
						metaRow(c, p, line.File(), filepath.ToSlash(target.RelPath))
						metaRow(c, p, line.HardDrive(), fmt.Sprintf("%s · %s", strings.ToUpper(target.Kind), formatBytes(target.Size)))
						metaRow(c, p, line.Clock(), card.DisplayTime)
						var labels []string
						if card.Favorite {
							labels = append(labels, "♥ 收藏")
						}
						if card.Rating > 0 {
							labels = append(labels, strings.Repeat("★", card.Rating))
						}
						for _, id := range card.TagIDs {
							if name := a.org.entry(id).Name; name != "" {
								labels = append(labels, name)
							}
						}
						if len(labels) > 0 {
							ui.Text(c, strings.Join(labels, "  ·  ")).FontSize(12).TextColor(p.selInk)
						}
						if card.Note != "" {
							ui.Text(c, card.Note).FontSize(12).TextColor(p.textMuted)
						}
						if a.picker == nil && linkBtn(c, p, "edit-card", nil, "编辑标签与评分") {
							a.openOrganizer(1)
						}
					})

					if card.Post != nil {
						ui.Column(c).FillWidth().Padding(10, 12).Gap(6).Radius(8).Background(p.canvas).Children(func() {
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
						ui.Column(c).FillWidth().Padding(10, 12).Gap(5).Radius(8).Background(p.canvas).Children(func() {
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
	collection := flag.String("collection", "", "smart collection id")
	pick := flag.Bool("pick", false, "return selection")
	kind := flag.String("type", "", "picker filter")
	allowedLibrary := flag.String("allowed-library", "", "restrict picker to library ID")
	formats := flag.String("formats", "", "allowed image formats")
	limit := flag.Int("max", 1, "selection limit")
	flag.Parse()
	if !*pick && !mygo.App.RequestSingleInstanceLock() {
		return
	}

	go warmGraphics()
	app, err := newDesktopApp(*rootFlag, *selectFlag)
	if err != nil {
		log.Fatal(err)
	}
	app.initCollection = *collection
	defer app.shutdown()
	title := "媒体库"
	if *pick {
		title = "选择媒体素材"
		app.picker = &pickerState{kind: *kind, limit: *limit, library: *allowedLibrary, formats: *formats}
	} else {
		mygo.App.OnSecondInstance(app.receiveOpen)
	}

	mygo.App.WhenReady(func() {
		app.win = mygo.NewWindow(mygo.WindowOptions{
			Title:   title,
			Width:   1240,
			Height:  800,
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
	if app.picker != nil {
		app.picker.writeResult()
	}
}
