package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"io"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"

	"github.com/ANIAN0/media-library/internal/core"
)

func bad(cmd string, j bool, msg string, cause error) int {
	return emitErr(cmd, j, core.NewError(core.ErrCodeInvalidArgument, core.ExitInvalidArgument, false, "check_params", msg, cause))
}

func handleBatch(ctx context.Context, cmd string, args []string) int {
	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
	j := fs.Bool("json", false, "output JSON")
	stdin := fs.Bool("stdin", false, "read JSON request")
	if fs.Parse(args) != nil || !*stdin || fs.NArg() != 0 {
		return bad(cmd, *j, "需要 --stdin", nil)
	}
	var req struct {
		Items   []core.AssetInput `json:"items"`
		MaxEdge int               `json:"maxEdge"`
	}
	var imp core.ImportRequest
	var target any = &req
	if cmd == "import" {
		target = &imp
	}
	const limit = 4 << 20
	raw, e := io.ReadAll(io.LimitReader(os.Stdin, limit+1))
	if e != nil || len(raw) > limit {
		return bad(cmd, *j, "请求读取失败或超过 4 MiB", e)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if e = dec.Decode(target); e != nil || dec.Decode(new(any)) != io.EOF {
		return bad(cmd, *j, "需要单个有效的 JSON 请求，请检查字段", e)
	}
	if cmd != "import" && (len(req.Items) == 0 || len(req.Items) > 256 || req.MaxEdge < 0 || req.MaxEdge > 4096 || cmd != "thumbnail" && req.MaxEdge != 0) {
		return bad(cmd, *j, "需要 1–256 个素材，缩略图最长边不超过 4096", nil)
	}
	svc, e := core.OpenService()
	if e != nil {
		return emitErr(cmd, *j, e)
	}
	defer svc.Close()
	var out []core.AssetResult
	if cmd == "import" {
		out, e = svc.Import(ctx, imp)
		if e != nil {
			return emitErr(cmd, *j, e)
		}
	} else {
		out = svc.Batch(ctx, cmd, req.Items, req.MaxEdge)
	}
	return emitOK(cmd, *j, map[string]any{"items": out}, nil)
}

func handlePick(ctx context.Context, args []string) int {
	fs := flag.NewFlagSet("pick", flag.ContinueOnError)
	j := fs.Bool("json", false, "output JSON")
	library := fs.String("library", "", "initial library")
	scope := fs.String("scope", "", "initial folder")
	kind := fs.String("type", "", "image | gif | video")
	collection := fs.String("collection", "", "smart collection id")
	only := fs.Bool("only-library", false, "restrict selection to the initial library")
	formats := fs.String("formats", "", "comma-separated allowed image formats")
	many := fs.Bool("multiple", false, "allow multiple selections")
	n := fs.Int("max", 0, "maximum number of files")
	if fs.Parse(args) != nil || fs.NArg() != 0 || *n < 0 || *n > 256 || !*many && *n > 1 || *kind != "" && *kind != "image" && *kind != "video" && *kind != "gif" {
		return bad("pick", *j, "无效的类型或选择数量", nil)
	}
	if *only && *library == "" {
		return bad("pick", *j, "限制选图范围时需要指定媒体库", nil)
	}
	if *formats != "" {
		for _, format := range strings.Split(*formats, ",") {
			if *kind != "image" || !slices.Contains([]string{"jpeg", "png", "webp", "bmp"}, format) {
				return bad("pick", *j, "无效的选图格式", nil)
			}
		}
	}
	if *n == 0 {
		*n = 1
		if *many {
			*n = 256
		}
	}
	svc, e := core.OpenService()
	if e != nil {
		return emitErr("pick", *j, e)
	}
	defer svc.Close()
	if *library == "" {
		libs, e := svc.State.ListLibraries(ctx)
		if e != nil {
			return emitErr("pick", *j, e)
		}
		for _, lib := range libs {
			if checked, err := svc.State.GetLibrary(ctx, lib.ID); err == nil && checked.State == "online" && checkCollection(ctx, svc, checked, *collection) == nil {
				*library = lib.ID
				break
			}
		}
		if *library == "" {
			return emitErr("pick", *j, core.NewError(core.ErrCodeNotRegistered, core.ExitPathOrRegistry, false, "library_add", "没有在线媒体库", nil))
		}
	}
	lib, e := svc.State.GetLibrary(ctx, *library)
	if e != nil {
		return emitErr("pick", *j, e)
	}
	if e = checkCollection(ctx, svc, lib, *collection); e != nil {
		return emitErr("pick", *j, e)
	}
	abs, e := lib.CheckedPath(*scope)
	if e != nil {
		return emitErr("pick", *j, e)
	}
	if st, e := os.Stat(abs); e != nil || !st.IsDir() {
		return bad("pick", *j, "初始范围必须为目录", e)
	}
	exe, e := core.DesktopPath()
	if e != nil {
		return emitErr("pick", *j, e)
	}
	pickArgs := []string{"--collection=" + *collection, "--pick", "--root", lib.RootPath, "--select", *scope, "--type", *kind, "--max", strconv.Itoa(*n)}
	if *only {
		pickArgs = append(pickArgs, "--allowed-library="+lib.ID)
	}
	if *formats != "" {
		pickArgs = append(pickArgs, "--formats="+*formats)
	}
	output, e := exec.CommandContext(ctx, exe, pickArgs...).Output()
	if ctx.Err() != nil {
		return emitErr("pick", *j, ctx.Err())
	}
	if e != nil {
		return emitErr("pick", *j, e)
	}
	var selection []core.AssetInput
	if e = json.Unmarshal(output, &selection); e != nil || len(selection) > *n {
		return emitErr("pick", *j, core.NewError(core.ErrCodeInternal, core.ExitInternal, false, "check_desktop", "选择器响应无效", e))
	}
	for _, selected := range selection {
		if *only && selected.LibraryID != lib.ID {
			return bad("pick", *j, "请选择指定媒体库中的文件", nil)
		}
	}
	items := svc.Batch(ctx, "resolve", selection, 0)
	for _, item := range items {
		if item.Error != nil {
			return emitErr("pick", *j, item.Error)
		}
		if item.Status != "available" || *kind != "" && item.Kind != *kind || *formats != "" && !slices.Contains(strings.Split(*formats, ","), strings.TrimPrefix(item.MIME, "image/")) {
			return emitErr("pick", *j, core.NewError(core.ErrCodePathInvalid, core.ExitPathOrRegistry, true, "retry", "所选文件已变化，请重新选择", nil))
		}
	}
	return emitOK("pick", *j, map[string]any{"cancelled": len(items) == 0, "items": items}, nil)
}
