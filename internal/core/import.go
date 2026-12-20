package core

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// ImportReport summarizes a copy-import operation into a library directory.
type ImportReport struct {
	Imported int      `json:"imported"`
	Skipped  int      `json:"skipped"`
	Errors   []string `json:"errors,omitempty"`
}

func (s *Service) importDirectory(lib Library, scope string) (string, error) {
	rel, err := ValidateRelativePath(scope)
	if err != nil {
		return "", err
	}
	dir, err := lib.CheckedPath(rel)
	if err != nil {
		if rel != "" && errors.Is(err, os.ErrNotExist) {
			if _, rootErr := lib.CheckedPath(""); rootErr == nil {
				return "", NewError(ErrCodeNotFound, ExitPathOrRegistry, false, "check_directory", "导入目录不存在，请先创建："+rel, err)
			}
		}
		return "", err
	}
	if strings.HasPrefix(CanonicalRootKey(dir)+"/", CanonicalRootKey(s.DataDir)+"/") {
		return "", invalid("不能导入到媒体库私有缓存")
	}
	for _, part := range strings.Split(rel, "/") {
		if ShouldIgnoreEntry(part) {
			return "", invalid("目标目录不在索引范围内")
		}
	}
	return dir, nil
}

// ImportFilesToFolder safely copies supported media files into lib.RootPath/scopeRel.
// Never moves or modifies source files, writes via .part temp files, and avoids overwriting existing names.
func (s *Service) ImportFilesToFolder(ctx context.Context, lib Library, scopeRel string, srcPaths []string) (ImportReport, error) {
	if lib.State == "offline" {
		return ImportReport{}, NewError(ErrCodeRootOffline, ExitPathOrRegistry, true, "reconnect_root", "库目录不可访问，无法导入", nil)
	}
	destDir, err := s.importDirectory(lib, scopeRel)
	if err != nil {
		return ImportReport{}, err
	}
	dest, err := os.OpenRoot(destDir)
	if err != nil {
		return ImportReport{}, NewError(ErrCodeInternal, ExitInternal, false, "check_permission", "无法访问目标目录", err)
	}

	defer dest.Close()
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
		if err := checkLocalPath(cleanSrc); err != nil {
			rep.Errors = append(rep.Errors, err.Error())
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
		if _, ok := detectMediaKind(base); !ok || ShouldIgnoreEntry(base) || ValidateSingleFilename(base) != nil {
			rep.Skipped++
			continue
		}
		if CanonicalRootKey(filepath.Dir(cleanSrc)) == CanonicalRootKey(destDir) {
			rep.Skipped++
			continue
		}

		if err := copyFileAtomic(ctx, cleanSrc, dest, base, "", nil); err != nil {
			rep.Errors = append(rep.Errors, fmt.Sprintf("复制失败 (%s): %v", base, err))
			continue
		}
		rep.Imported++
	}
	return rep, nil
}

// Never reuse a downloader's .part or replace a concurrent writer's target.
// Linking the fully written, same-directory temp file publishes without replacement.
func copyFileAtomic(ctx context.Context, src string, dest *os.Root, base, expected string, published *string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	info, err := in.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return errors.New("源文件不可用")
	}
	tmp := ".media-" + rand.Text() + ".part"
	out, err := dest.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer dest.Remove(tmp)
	defer out.Close()
	var writer io.Writer = out
	digest := sha256.New()
	if expected != "" {
		writer = io.MultiWriter(out, digest)
	}
	buf := make([]byte, 256<<10)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, rerr := in.Read(buf)
		if n > 0 {
			if _, err = writer.Write(buf[:n]); err != nil {
				return err
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return rerr
		}
	}
	if err = out.Close(); err != nil {
		return err
	}
	after, err := in.Stat()
	if err != nil {
		return err
	}
	if info.Size() != after.Size() || !info.ModTime().Equal(after.ModTime()) {
		return errors.New("复制期间源文件已变化")
	}
	if expected != "" && hex.EncodeToString(digest.Sum(nil)) != expected {
		return errors.New("复制期间源文件内容变化")
	}
	ext := filepath.Ext(base)
	for i := 0; i < 10000; i++ {
		if err = ctx.Err(); err != nil {
			return err
		}
		name := base
		if i > 0 {
			name = fmt.Sprintf("%s (%d)%s", strings.TrimSuffix(base, ext), i, ext)
		}
		err = dest.Link(tmp, name)
		if err == nil && published != nil {
			*published = name
		}
		if !errors.Is(err, os.ErrExist) {
			return err
		}
	}
	return errors.New("同名文件过多")
}
