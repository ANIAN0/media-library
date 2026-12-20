package core

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"unicode/utf8"
)

const (
	// ManifestFilename is the read-only per-post manifest produced by social tools.
	ManifestFilename = "post.json"
	// MaxManifestBytes limits untrusted manifest reads.
	MaxManifestBytes = 2 * 1024 * 1024
	// MaxManifestAssets limits asset count per post.
	MaxManifestAssets = 1024
)

// DefaultDataDir returns the private per-user application data directory.
// Never infers cache location from the current working directory or media roots.
func DefaultDataDir() (string, error) {
	if override := strings.TrimSpace(os.Getenv("MEDIA_LIBRARY_DATA_DIR")); override != "" {
		return filepath.Clean(override), nil
	}
	if runtime.GOOS == "windows" {
		if local := strings.TrimSpace(os.Getenv("LOCALAPPDATA")); local != "" {
			return filepath.Join(local, AppName), nil
		}
	}
	base, err := os.UserCacheDir()
	if err != nil {
		return "", NewError(ErrCodeInternal, ExitInternal, false, "set_env", "无法确定本地应用数据目录", err)
	}
	return filepath.Join(base, AppName), nil
}

// StateDBPath returns the path to state.sqlite inside dataDir.
func StateDBPath(dataDir string) string {
	return filepath.Join(dataDir, "state.sqlite")
}

// LibraryCacheDir returns cache/<libraryID> inside dataDir.
func LibraryCacheDir(dataDir, libraryID string) string {
	return filepath.Join(dataDir, "cache", libraryID)
}

// ThumbsDir returns the thumbnail cache root for a library.
func ThumbsDir(dataDir, libraryID string) string {
	return filepath.Join(LibraryCacheDir(dataDir, libraryID), "thumbs")
}

// NormalizeRoot validates and normalizes a local library root directory.
// Rejects UNC paths, empty paths, and non-directory targets.
func NormalizeRoot(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", NewError(ErrCodePathInvalid, ExitPathOrRegistry, false, "pick_folder", "目录路径不能为空", nil)
	}
	if strings.HasPrefix(raw, `\\`) || strings.HasPrefix(raw, "//") {
		return "", NewError(ErrCodePathInvalid, ExitPathOrRegistry, false, "use_local_folder", "首期仅支持本地目录，不支持 UNC 网络路径", nil)
	}
	abs, err := filepath.Abs(raw)
	if err != nil {
		return "", NewError(ErrCodePathInvalid, ExitPathOrRegistry, false, "check_path", "无法解析目录路径", err)
	}
	abs = filepath.Clean(abs)
	if strings.HasPrefix(abs, `\\`) {
		return "", NewError(ErrCodePathInvalid, ExitPathOrRegistry, false, "use_local_folder", "首期仅支持本地目录，不支持 UNC 网络路径", nil)
	}
	if err := checkLocalPath(abs); err != nil {
		return "", err
	}
	info, err := os.Lstat(abs)
	if err != nil {
		if os.IsNotExist(err) {
			return "", NewError(ErrCodeRootOffline, ExitPathOrRegistry, true, "check_path", "目录不存在或不可访问", err)
		}
		return "", NewError(ErrCodePathInvalid, ExitPathOrRegistry, false, "check_permission", "无法访问目录", err)
	}
	if isReparsePoint(info) {
		return "", NewError(ErrCodePathInvalid, ExitPathOrRegistry, false, "use_real_folder", "不支持将符号链接或重解析点作为库根目录", nil)
	}
	if !info.IsDir() {
		return "", NewError(ErrCodePathInvalid, ExitPathOrRegistry, false, "pick_folder", "目标路径不是目录", nil)
	}
	return abs, nil
}

// CanonicalRootKey returns a stable comparison key for root deduplication and nesting checks.
func CanonicalRootKey(absPath string) string {
	clean := filepath.ToSlash(filepath.Clean(absPath))
	clean = strings.TrimRight(clean, "/")
	if runtime.GOOS == "windows" {
		clean = strings.ToLower(clean)
	}
	return clean
}

// LibraryIDForRoot derives a deterministic short ID from a canonical root path.
func LibraryIDForRoot(absPath string) string {
	sum := sha256.Sum256([]byte(CanonicalRootKey(absPath)))
	return "lib_" + hex.EncodeToString(sum[:8])
}

// IsNestedPath reports whether a and b are nested (either direction, excluding equality).
func IsNestedPath(a, b string) bool {
	ka := CanonicalRootKey(a)
	kb := CanonicalRootKey(b)
	if ka == kb {
		return false
	}
	return strings.HasPrefix(kb, ka+"/") || strings.HasPrefix(ka, kb+"/")
}

// ValidateRelativePath validates a slash-normalized relative path inside a library root.
// Empty string represents the library root itself.
func ValidateRelativePath(rel string) (string, error) {
	if rel == "" || rel == "." {
		return "", nil
	}
	if !utf8.ValidString(rel) {
		return "", NewError(ErrCodePathInvalid, ExitPathOrRegistry, false, "check_path", "相对路径包含无效 UTF-8", nil)
	}
	if strings.ContainsRune(rel, 0) {
		return "", NewError(ErrCodePathInvalid, ExitPathOrRegistry, false, "check_path", "相对路径包含空字符", nil)
	}
	if strings.HasPrefix(rel, "/") || strings.HasPrefix(rel, `\`) || strings.Contains(rel, ":") {
		return "", NewError(ErrCodePathInvalid, ExitPathOrRegistry, false, "check_path", "不允许绝对路径、盘符或备用数据流", nil)
	}
	slash := strings.ReplaceAll(rel, `\`, "/")
	parts := strings.Split(slash, "/")
	cleanParts := make([]string, 0, len(parts))
	for _, p := range parts {
		if p == "" || p == "." {
			continue
		}
		if p == ".." || !filepath.IsLocal(p) || strings.TrimRight(p, " .") != p {
			return "", NewError(ErrCodePathInvalid, ExitPathOrRegistry, false, "check_path", "相对路径不允许越界跳转 (..)", nil)
		}
		cleanParts = append(cleanParts, p)
	}
	return strings.Join(cleanParts, "/"), nil
}

// ValidateSingleFilename validates that name is a safe single filename inside a directory (used for untrusted post.json).
func ValidateSingleFilename(name string) error {
	if name == "" || name == "." || name == ".." {
		return NewError(ErrCodePathInvalid, ExitPathOrRegistry, false, "check_manifest", "清单文件名无效", nil)
	}
	if !utf8.ValidString(name) {
		return NewError(ErrCodePathInvalid, ExitPathOrRegistry, false, "check_manifest", "清单文件名包含无效 UTF-8", nil)
	}
	if strings.ContainsAny(name, `/\:`) || strings.ContainsRune(name, 0) {
		return NewError(ErrCodePathInvalid, ExitPathOrRegistry, false, "check_manifest", "清单文件名不允许包含分隔符、盘符或备用数据流", nil)
	}
	return nil
}

// ResolveWithinRoot safely joins a validated relative path under root.
func ResolveWithinRoot(root, rel string) (string, string, error) {
	normRel, err := ValidateRelativePath(rel)
	if err != nil {
		return "", "", err
	}
	if normRel == "" {
		return filepath.Clean(root), "", nil
	}
	full := filepath.Join(root, filepath.FromSlash(normRel))
	cleanRoot := filepath.Clean(root)
	cleanFull := filepath.Clean(full)
	rk := CanonicalRootKey(cleanRoot)
	fk := CanonicalRootKey(cleanFull)
	if fk != rk && !strings.HasPrefix(fk, rk+"/") {
		return "", "", NewError(ErrCodePathInvalid, ExitPathOrRegistry, false, "check_path", "目标路径超出库根目录边界", nil)
	}
	return cleanFull, normRel, nil
}

// ShouldIgnoreEntry reports whether a directory entry should be skipped during scanning.
func ShouldIgnoreEntry(name string) bool {
	if name == ".moon" || strings.HasPrefix(name, ".moon.") {
		return true
	}
	lower := strings.ToLower(name)
	if strings.HasSuffix(lower, ".part") || strings.HasSuffix(lower, ".tmp") {
		return true
	}
	if lower == "desktop.ini" || lower == "thumbs.db" || lower == ".ds_store" {
		return true
	}
	return false
}

func isReparsePoint(info os.FileInfo) bool {
	if info.Mode()&os.ModeSymlink != 0 {
		return true
	}
	return isPlatformReparsePoint(info)
}
func checkLocalPath(p string) error {
	if !filepath.IsAbs(p) || !localVolume(p) {
		return NewError(ErrCodePathInvalid, ExitPathOrRegistry, false, "use_local_folder", "仅允许本机路径", nil)
	}
	for {
		info, err := os.Lstat(p)
		if err != nil || isReparsePoint(info) {
			return NewError(ErrCodePathInvalid, ExitPathOrRegistry, false, "check_path", "路径失效或包含重解析点", err)
		}
		parent := filepath.Dir(p)
		if parent == p {
			return nil
		}
		p = parent
	}
}
func (lib Library) CheckedPath(rel string) (string, error) {
	p, _, err := ResolveWithinRoot(lib.RootPath, rel)
	if err != nil {
		return "", err
	}
	if err = checkLocalPath(p); err != nil {
		return "", err
	}
	if id, e := rootIdentity(lib.RootPath); e != nil || lib.identity == "" || id != lib.identity {
		return "", NewError(ErrCodeRootOffline, ExitPathOrRegistry, false, "check_root", "库根目录身份变化，请核对后重新登记", e)
	}
	return p, nil
}
func (lib Library) CheckedFile(f FileRecord) (string, error) {
	p, err := lib.CheckedPath(f.RelPath)
	if err != nil {
		return "", err
	}
	info, err := os.Lstat(p)
	if err != nil || !info.Mode().IsRegular() || fileVersion(info.Size(), info.ModTime().UnixNano()) != f.Version {
		return "", NewError(ErrCodePathInvalid, ExitPathOrRegistry, true, "run_index", "文件已变化，请刷新索引", err)
	}
	if f.identity != "" {
		if identity, e := mediaFileIdentity(p, info); e != nil || identity != f.identity {
			return "", NewError(ErrCodePathInvalid, ExitPathOrRegistry, true, "run_index", "原件已被替换，请刷新索引", e)
		}
	}
	return p, nil
}
