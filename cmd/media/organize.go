package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"github.com/ANIAN0/media-library/internal/core"
	"io"
	"os"
	"slices"
	"strings"
)

func checkCollection(ctx context.Context, svc *core.Service, lib core.Library, id string) error {
	if id == "" {
		return nil
	}
	cat, e := svc.State.Catalog(ctx, "collection", "get", core.CatalogRequest{ID: id})
	if e != nil {
		return e
	}
	ids := cat.Items[0].LibraryIDs
	if len(ids) > 0 && !slices.Contains(ids, lib.ID) {
		return core.NewError(core.ErrCodeInvalidArgument, core.ExitInvalidArgument, false, "select_library", "指定库不在集合范围内", nil)
	}
	return nil
}
func checkFields(kind, action string, raw []byte) error {
	// Each command has its own shape even when Go shares a transport struct.
	if kind == "query" || kind == "collection" && (action == "query" || action == "preview") {
		return nil
	}
	fields := map[string]string{"list": "keyword unused offset limit metadataRevision", "get": "id", "usage": "id", "create": "entries metadataRevision", "update": "entries metadataRevision", "merge": "id targetId metadataRevision", "delete": "id metadataRevision"}
	if kind == "metadata" {
		selection := "mediaIds query exclude"
		write := selection + " requestId source metadataRevision snapshot change"
		fields = map[string]string{"get": selection, "preview": selection + " change", "tags": write, "update": write, "status": "requestId", "undo": "requestId metadataRevision", "missing": "after", "relink": "fromMediaId toMediaId metadataRevision"}
	}
	allowed, ok := fields[action]
	if !ok {
		return core.NewError(core.ErrCodeInvalidArgument, core.ExitInvalidArgument, false, "check_params", "该类型不支持此操作", nil)
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return err
	}
	for key := range obj {
		if !slices.Contains(strings.Fields(allowed), key) {
			return core.NewError(core.ErrCodeInvalidArgument, core.ExitInvalidArgument, false, "check_params", "当前操作不接受字段 "+key, nil)
		}
	}
	return nil
}

func handleOrganize(ctx context.Context, kind string, args []string) int {
	cmd, action := kind, "query"
	if kind != "query" {
		if len(args) == 0 {
			return bad(kind, true, "需要子命令", nil)
		}
		action = args[0]
		cmd += " " + action
		args = args[1:]
	}
	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
	j := fs.Bool("json", false, "output JSON")
	stdin := fs.Bool("stdin", false, "read JSON")
	if fs.Parse(args) != nil || fs.NArg() != 0 {
		return bad(cmd, *j, "无效参数", nil)
	}
	var q core.QueryRequest
	var r core.CatalogRequest
	var edit core.EditRequest
	var target any = &r
	query := kind == "query" || kind == "collection" && (action == "query" || action == "preview")
	if query {
		target = &q
	} else if kind == "metadata" {
		target = &edit
	}
	if *stdin {
		const maxBytes = 4 << 20
		raw, e := io.ReadAll(io.LimitReader(os.Stdin, maxBytes+1))
		if e != nil || len(raw) > maxBytes {
			return bad(cmd, *j, "请求超过 4 MiB 或读取失败", e)
		}
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.DisallowUnknownFields()
		if e = dec.Decode(target); e != nil || dec.Decode(new(any)) != io.EOF || !bytes.HasPrefix(bytes.TrimSpace(raw), []byte("{")) {
			return bad(cmd, *j, "需要单个 JSON 对象", e)
		}
		if e = checkFields(kind, action, raw); e != nil {
			return emitErr(cmd, *j, e)
		}
	} else if action != "list" {
		return bad(cmd, *j, "需要 --stdin", nil)
	}
	svc, e := core.OpenService()
	if e != nil {
		return emitErr(cmd, *j, e)
	}
	defer svc.Close()
	var data any
	switch {
	case query:
		if kind == "collection" && action == "query" && q.CollectionID == "" {
			return bad(cmd, *j, "需要 collectionId", nil)
		}
		data, e = svc.Query(ctx, q)
	case kind == "metadata":
		data, e = svc.Edit(ctx, action, edit)
	default:
		data, e = svc.State.Catalog(ctx, kind, action, r)
	}
	if e != nil {
		return emitErr(cmd, *j, e)
	}
	return emitOK(cmd, *j, data, nil)
}
