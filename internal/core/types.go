package core

import "time"

// MediaKind identifies supported media asset categories.
const (
	KindImage = "image"
	KindGIF   = "gif"
	KindVideo = "video"
)

// CardKind distinguishes plain files, post assets, and paired still/motion items.
const (
	CardKindFile = "file"
	CardKindPost = "post"
	CardKindPair = "pair"
)

// Library represents a registered local media root.
type Library struct {
	identity   string
	ID         string   `json:"id"`
	RootPath   string   `json:"rootPath"`
	Name       string   `json:"name"`
	State      string   `json:"state"` // online, offline
	Registered string   `json:"registeredAt"`
	LastOpened string   `json:"lastOpenedAt,omitempty"`
	Warnings   []string `json:"warnings,omitempty"`
}

// Folder represents an indexed directory inside a library.
type Folder struct {
	ID            string `json:"id"`
	ParentID      string `json:"parentId"`
	RelPath       string `json:"relPath"`
	Name          string `json:"name"`
	LastScannedAt string `json:"lastScannedAt,omitempty"`
	Status        string `json:"status"` // ok, partial, error
}

// FileRecord represents an indexed media file on disk.
type FileRecord struct {
	identity  string
	FileRef   string  `json:"fileRef,omitempty"`
	AssetID   string  `json:"assetId,omitempty"`
	ID        string  `json:"id"`
	FolderID  string  `json:"folderId"`
	RelPath   string  `json:"relPath"`
	Name      string  `json:"name"`
	Kind      string  `json:"kind"`
	Size      int64   `json:"size"`
	MtimeNS   int64   `json:"mtimeNs,string"`
	Version   string  `json:"version"`
	Width     int     `json:"width,omitempty"`
	Height    int     `json:"height,omitempty"`
	DurationS float64 `json:"durationSeconds,omitempty"`
	SHA256    string  `json:"sha256,omitempty"`
}

// PostSummary represents parsed metadata from a read-only post.json manifest.
type PostSummary struct {
	Platform    string   `json:"platform"`
	PostID      string   `json:"postId"`
	RelDir      string   `json:"relDir"`
	Revision    int64    `json:"revision"`
	AuthorID    string   `json:"authorId"`
	AuthorName  string   `json:"authorName,omitempty"`
	Title       string   `json:"title,omitempty"`
	Text        string   `json:"text,omitempty"`
	PublishedAt string   `json:"publishedAt,omitempty"`
	URL         string   `json:"url,omitempty"`
	State       string   `json:"state"` // partial, complete
	Warnings    []string `json:"warnings,omitempty"`
}

// Card represents a browsable grid entry (single file or paired still+motion).
type Card struct {
	LibraryID string `json:"libraryId"`
	Metadata
	ID          string       `json:"id"`
	CardKind    string       `json:"cardKind"` // file, post, pair
	Kind        string       `json:"kind"`     // image, gif, video
	Title       string       `json:"title"`
	RelPath     string       `json:"relPath"`
	FolderPath  string       `json:"folderPath"`
	SortTime    int64        `json:"sortTime,string"`
	DisplayTime string       `json:"displayTime"`
	Size        int64        `json:"size"`
	Version     string       `json:"version"`
	Width       int          `json:"width,omitempty"`
	Height      int          `json:"height,omitempty"`
	PrimaryFile FileRecord   `json:"primaryFile"`
	MotionFile  *FileRecord  `json:"motionFile,omitempty"`
	Post        *PostSummary `json:"post,omitempty"`
}

// CardDetail holds full details for a single card or file, including receipts.
type CardDetail struct {
	MatchedFile FileRecord         `json:"matchedFile"`
	Assets      []RawManifestAsset `json:"assets,omitempty"`
	Card        Card               `json:"card"`
	Siblings    []FileRecord       `json:"siblings,omitempty"`
	Receipts    []ExportReceipt    `json:"receipts,omitempty"`
}

// AuthorSummary summarizes a discovered author inside a library from post.json manifests.
type AuthorSummary struct {
	Platform   string `json:"platform"`
	AuthorID   string `json:"authorId"`
	AuthorName string `json:"authorName"`
	PostCount  int    `json:"postCount"`
}

// QueryParams configures folder, author, type, keyword, time, sort, and cursor pagination queries.
type QueryParams struct {
	Filter       *Rule  `json:"filter,omitempty"`
	CollectionID string `json:"collectionId,omitempty"`
	probed       bool
	asOf         int64
	online       *bool
	PostID       string `json:"postId,omitempty"`
	AssetID      string `json:"assetId,omitempty"`
	Platform     string `json:"platform,omitempty"`
	Summary      bool   `json:"summary,omitempty"`
	ScopeRel     string `json:"scopeRel,omitempty"`
	AuthorID     string `json:"authorId,omitempty"`
	Keyword      string `json:"keyword,omitempty"`
	Kind         string `json:"kind,omitempty"` // "", image, gif, video
	FromTime     string `json:"fromTime,omitempty"`
	ToTime       string `json:"toTime,omitempty"`
	SortBy       string `json:"sortBy,omitempty"` // time (default), name, size
	Order        string `json:"order,omitempty"`  // desc (default), asc
	Limit        int    `json:"limit,omitempty"`
	Cursor       string `json:"cursor,omitempty"`
}

// AppPrefs stores lightweight UI preferences in state.sqlite (survives cache rebuilds).
type AppPrefs struct {
	LastLibraryID string `json:"lastLibraryId,omitempty"`
	LastScopeRel  string `json:"lastScopeRel,omitempty"`
	LastSortBy    string `json:"lastSortBy,omitempty"`
	LastOrder     string `json:"lastOrder,omitempty"`
	LastTypeTab   int    `json:"lastTypeTab,omitempty"`
}

// QueryResult returns a page of cards and index coverage metadata.
type QueryResult struct {
	Failed           map[string]*Error `json:"failed,omitempty"`
	librarySnapshots map[string]string
	filterKey        string
	MetadataRevision int64    `json:"metadataRevision"`
	Snapshot         string   `json:"snapshot"`
	Offline          []string `json:"offline,omitempty"`
	Items            []Card   `json:"items"`
	NextCursor       string   `json:"nextCursor,omitempty"`
	Revision         int64    `json:"revision"`
	TotalKnown       bool     `json:"totalKnown"`
	TotalCount       int64    `json:"totalCount,omitempty"`
	LastIndexedAt    string   `json:"lastIndexedAt,omitempty"`
	ScopeRel         string   `json:"scopeRel,omitempty"`
}

// IndexOptions controls a scan/reconcile run.
type IndexOptions struct {
	folderOnly bool
	ScopeRel   string `json:"scopeRel,omitempty"`
	Rebuild    bool   `json:"rebuild,omitempty"`
}

// IndexProgress reports bounded progress snapshots during indexing.
type IndexProgress struct {
	ScopeRel        string `json:"scopeRel,omitempty"`
	FoldersVisited  int    `json:"foldersVisited"`
	FilesAdded      int    `json:"filesAdded"`
	FilesUpdated    int    `json:"filesUpdated"`
	FilesRemoved    int    `json:"filesRemoved"`
	FilesSkipped    int    `json:"filesSkipped"`
	ManifestsParsed int    `json:"manifestsParsed"`
	Errors          int    `json:"errors"`
	Done            bool   `json:"done"`
	CurrentFolder   string `json:"currentFolder,omitempty"`
}

// IndexReport summarizes a completed or partial scan.
type IndexReport struct {
	LibraryID       string   `json:"libraryId"`
	ScopeRel        string   `json:"scopeRel,omitempty"`
	Revision        int64    `json:"revision"`
	FoldersVisited  int      `json:"foldersVisited"`
	FilesAdded      int      `json:"filesAdded"`
	FilesUpdated    int      `json:"filesUpdated"`
	FilesRemoved    int      `json:"filesRemoved"`
	FilesSkipped    int      `json:"filesSkipped"`
	ManifestsParsed int      `json:"manifestsParsed"`
	Errors          []string `json:"errors,omitempty"`
	Partial         bool     `json:"partial"`
	FinishedAt      string   `json:"finishedAt"`
}

// IndexStatus summarizes the current persisted index state.
type IndexStatus struct {
	LibraryID          string `json:"libraryId"`
	RootPath           string `json:"rootPath"`
	RootState          string `json:"rootState"`
	IndexReady         bool   `json:"indexReady"`
	IndexFormatVersion int    `json:"indexFormatVersion"`
	Revision           int64  `json:"revision"`
	FileCount          int64  `json:"fileCount"`
	CardCount          int64  `json:"cardCount"`
	PostCount          int64  `json:"postCount"`
	LastIndexedAt      string `json:"lastIndexedAt,omitempty"`
}

// ExportReceipt is the generic one-way external target receipt model.
// Target examples: "eagle:<fingerprint>", "evework:<instanceId>".
type ExportReceipt struct {
	ID          string `json:"id"`
	Target      string `json:"target"`
	LibraryID   string `json:"libraryId"`
	SourceKey   string `json:"sourceKey"`
	RelPath     string `json:"relPath"`
	ContentHash string `json:"contentHash,omitempty"`
	RequestID   string `json:"requestId"`
	RemoteID    string `json:"remoteId,omitempty"`
	RemoteURL   string `json:"remoteUrl,omitempty"`
	State       string `json:"state"` // planned, pending, confirmed, unknown, failed
	Error       string `json:"error,omitempty"`
	CreatedAt   string `json:"createdAt"`
	UpdatedAt   string `json:"updatedAt"`
}

func nowISO() string {
	return time.Now().UTC().Format(time.RFC3339)
}
