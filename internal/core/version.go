package core

const (
	AppName            = "MediaLibrary"
	CoreVersion        = "0.1.0"
	IndexFormatVersion = 1
	StateFormatVersion = 1
	ProtocolVersion    = 1
)

// AppVersion and Commit can be overridden at build time via -ldflags.
var (
	AppVersion = "0.1.0-dev"
	Commit     = ""
)

// VersionInfo reports build, core, storage format, and CLI protocol versions.
type VersionInfo struct {
	Capabilities       []string `json:"capabilities"`
	AppVersion         string   `json:"appVersion"`
	Commit             string   `json:"commit,omitempty"`
	CoreVersion        string   `json:"coreVersion"`
	IndexFormatVersion int      `json:"indexFormatVersion"`
	StateFormatVersion int      `json:"stateFormatVersion"`
	ProtocolVersion    int      `json:"protocolVersion"`
}

// GetVersionInfo returns the current version metadata without touching disk.
func GetVersionInfo() VersionInfo {
	return VersionInfo{
		Capabilities:       []string{"search", "info", "open", "index", "postLookup", "windowReuse", "resolve", "thumbnail", "locate", "locateSize", "pick", "pickFilters", "import", "mediaId", "tags", "tagGroups", "metadata", "query", "smartCollections", "undo", "summary", "catalogPages", "usageByLibrary", "relink"},
		AppVersion:         AppVersion,
		Commit:             Commit,
		CoreVersion:        CoreVersion,
		IndexFormatVersion: IndexFormatVersion,
		StateFormatVersion: StateFormatVersion,
		ProtocolVersion:    ProtocolVersion,
	}
}
