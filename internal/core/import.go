package core

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// ImportReport summarizes a copy-import operation into a library directory.
type ImportReport struct {
	Imported int      `json:"imported"`
	Skipped  int      `json:"skipped"`
	Errors   []string `json:"errors,omitempty"`
}

// ImportFilesToFolder safely copies supported media files into lib.RootPath/scopeRel.
// Never moves or modifies source files, writes via .part temp files, and avoids overwriting existing names.
func ImportFilesToFolder(ctx context.Context, lib Library, scopeRel string, srcPaths []string) (ImportReport, error) {
	if lib.State == "offline" {
		return ImportReport{}, NewError(ErrCodeRootOffline, ExitPathOrRegistry, true, "reconnect_root", "库目录不可访问，无法导入", nil)
	}
	destDir, _, err := ResolveWithinRoot(lib.RootPath, scopeRel)
	if err != nil {
		return ImportReport{}, err
	}
	if err := os.MkdirAll(destDir, 0o755); err != nil {
		return ImportReport{}, NewError(ErrCodeInternal, ExitInternal, false, "check_permission", "无法访问目标目录", err)
	}

	var rep ImportReport
	for _, src := range srcPaths {
		select {
		case <-ctx.Done():
			rep.Errors = append(rep.Errors, "已取消剩余文件导入")
			return rep, ctx.Err()
		default:
		}

		cleanSrc := filepath.Clean(strings.TrimSpace(src))
		if cleanSrc == "" {
			continue
		}
		info, err := os.Lstat(cleanSrc)
		if err != nil {
			rep.Errors = append(rep.Errors, fmt.Sprintf("无法读取: %s", filepath.Base(cleanSrc)))
			continue
		}
		if info.IsDir() || isReparsePoint(info) || !info.Mode().IsRegular() {
			rep.Skipped++
			continue
		}
		base := filepath.Base(cleanSrc)
		if _, ok := detectMediaKind(base); !ok {
			rep.Skipped++
			continue
		}
		if CanonicalRootKey(filepath.Dir(cleanSrc)) == CanonicalRootKey(destDir) {
			rep.Skipped++
			continue
		}

		dstPath := uniqueDestPath(destDir, base)
		if err := copyFileAtomic(cleanSrc, dstPath); err != nil {
			rep.Errors = append(rep.Errors, fmt.Sprintf("复制失败 (%s): %v", base, err))
			continue
		}
		rep.Imported++
	}
	return rep, nil
}

func uniqueDestPath(dir, filename string) string {
	candidate := filepath.Join(dir, filename)
	if _, err := os.Stat(candidate); os.IsNotExist(err) {
		return candidate
	}
	ext := filepath.Ext(filename)
	stem := strings.TrimSuffix(filename, ext)
	for i := 1; i < 10000; i++ {
		name := fmt.Sprintf("%s (%d)%s", stem, i, ext)
		p := filepath.Join(dir, name)
		if _, err := os.Stat(p); os.IsNotExist(err) {
			return p
		}
	}
	return filepath.Join(dir, stem+"_"+strconv.FormatInt(int64(os.Getpid()), 10)+ext)
}

func copyFileAtomic(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	tmp := dst + ".part"
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, dst); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}
