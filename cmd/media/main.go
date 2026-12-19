package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/ANIAN0/media-library/internal/core"
)

type cliEnvelope struct {
	SchemaVersion int         `json:"schemaVersion"`
	Command       string      `json:"command"`
	OK            bool        `json:"ok"`
	Data          any         `json:"data"`
	Error         *core.Error `json:"error"`
	Warnings      []string    `json:"warnings"`
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	os.Exit(run(ctx, os.Args[1:]))
}

func run(ctx context.Context, args []string) int {
	if len(args) == 0 {
		printUsage()
		return core.ExitInvalidArgument
	}
	cmd := args[0]
	rest := args[1:]

	switch cmd {
	case "version":
		return handleVersion(rest)
	case "library":
		return handleLibrary(ctx, rest)
	case "open":
		return handleOpen(ctx, rest)
	case "index":
		return handleIndex(ctx, rest)
	case "search":
		return handleSearch(ctx, rest)
	case "info":
		return handleInfo(ctx, rest)
	case "status":
		return handleStatus(ctx, rest)
	case "receipt":
		return handleReceipt(ctx, rest)
	case "-h", "--help", "help":
		printUsage()
		return core.ExitOK
	default:
		return emitErr(cmd, true, core.NewError(
			core.ErrCodeInvalidArgument, core.ExitInvalidArgument, false, "check_command",
			"未知命令: "+cmd, nil,
		))
	}
}

func printUsage() {
	fmt.Fprintln(os.Stderr, `用法: media <command> [flags]
命令:
  version [--json]
  library add <root> [--json]
  library list [--json]
  library forget <libraryId> [--json]
  open <root> [--select <rel>] [--json]
  index <rootOrLibraryId> [--scope <rel>] [--rebuild] [--json]
  search <keyword> --library <idOrPath> [--type image|gif|video] [--author <id>] [--scope <rel>] [--from <time>] [--to <time>] [--sort time|name|size] [--order asc|desc] [--limit 80] [--cursor <tok>] [--json]
  info <relFile> --library <idOrPath> [--sha256] [--json]
  status --library <idOrPath> [--json]
  receipt list [--library <id>] [--rel <rel>] [--target <target>] [--limit 100] [--json]`)
}

func handleVersion(args []string) int {
	fs := flag.NewFlagSet("version", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	asJSON := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(args); err != nil {
		return core.ExitInvalidArgument
	}
	info := core.GetVersionInfo()
	return emitOK("version", *asJSON, info, nil)
}

func handleLibrary(ctx context.Context, args []string) int {
	if len(args) == 0 {
		return emitErr("library", true, core.NewError(core.ErrCodeInvalidArgument, core.ExitInvalidArgument, false, "check_subcommand", "需要子命令: add | list | forget", nil))
	}
	sub := args[0]
	rest := args[1:]

	svc, err := core.OpenService()
	if err != nil {
		return emitErr("library "+sub, true, err)
	}
	defer svc.Close()

	switch sub {
	case "add":
		fs := flag.NewFlagSet("library add", flag.ContinueOnError)
		fs.SetOutput(os.Stderr)
		asJSON := fs.Bool("json", false, "output JSON")
		pos, err := parseInterspersed(fs, rest)
		if err != nil || len(pos) < 1 {
			return emitErr("library add", *asJSON, core.NewError(core.ErrCodeInvalidArgument, core.ExitInvalidArgument, false, "provide_root", "需要提供本地目录路径", err))
		}
		lib, err := svc.State.RegisterLibrary(ctx, pos[0])
		if err != nil {
			return emitErr("library add", *asJSON, err)
		}
		return emitOK("library add", *asJSON, lib, lib.Warnings)

	case "list":
		fs := flag.NewFlagSet("library list", flag.ContinueOnError)
		fs.SetOutput(os.Stderr)
		asJSON := fs.Bool("json", false, "output JSON")
		if err := fs.Parse(rest); err != nil {
			return core.ExitInvalidArgument
		}
		libs, err := svc.State.ListLibraries(ctx)
		if err != nil {
			return emitErr("library list", *asJSON, err)
		}
		if libs == nil {
			libs = []core.Library{}
		}
		return emitOK("library list", *asJSON, map[string]any{"libraries": libs}, nil)

	case "forget":
		fs := flag.NewFlagSet("library forget", flag.ContinueOnError)
		fs.SetOutput(os.Stderr)
		asJSON := fs.Bool("json", false, "output JSON")
		pos, err := parseInterspersed(fs, rest)
		if err != nil || len(pos) < 1 {
			return emitErr("library forget", *asJSON, core.NewError(core.ErrCodeInvalidArgument, core.ExitInvalidArgument, false, "provide_id", "需要提供库 ID", err))
		}
		if err := svc.State.ForgetLibrary(ctx, pos[0]); err != nil {
			return emitErr("library forget", *asJSON, err)
		}
		return emitOK("library forget", *asJSON, map[string]any{"id": pos[0], "removed": true}, nil)

	default:
		return emitErr("library", true, core.NewError(core.ErrCodeInvalidArgument, core.ExitInvalidArgument, false, "check_subcommand", "未知子命令: "+sub, nil))
	}
}

func handleOpen(ctx context.Context, args []string) int {
	fs := flag.NewFlagSet("open", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	sel := fs.String("select", "", "relative file or folder inside root")
	asJSON := fs.Bool("json", false, "output JSON")
	pos, err := parseInterspersed(fs, args)
	if err != nil {
		return core.ExitInvalidArgument
	}
	root := ""
	if len(pos) > 0 {
		abs, nerr := core.NormalizeRoot(pos[0])
		if nerr != nil {
			return emitErr("open", *asJSON, nerr)
		}
		root = abs
	}
	if err := core.LaunchDesktop(root, *sel); err != nil {
		return emitErr("open", *asJSON, err)
	}
	_ = ctx
	return emitOK("open", *asJSON, map[string]any{"state": "launched", "root": root, "select": *sel}, nil)
}

func handleIndex(ctx context.Context, args []string) int {
	fs := flag.NewFlagSet("index", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	scope := fs.String("scope", "", "relative directory subtree")
	rebuild := fs.Bool("rebuild", false, "full index rebuild")
	asJSON := fs.Bool("json", false, "output JSON")
	pos, err := parseInterspersed(fs, args)
	if err != nil || len(pos) < 1 {
		return emitErr("index", *asJSON, core.NewError(core.ErrCodeInvalidArgument, core.ExitInvalidArgument, false, "provide_root", "需要提供已登记的库 ID 或根目录", err))
	}

	svc, err := core.OpenService()
	if err != nil {
		return emitErr("index", *asJSON, err)
	}
	defer svc.Close()

	lib, idx, err := svc.OpenIndex(ctx, pos[0], true)
	if err != nil {
		return emitErr("index", *asJSON, err)
	}
	defer idx.Close()

	report, err := idx.ScanLibrary(ctx, lib, core.IndexOptions{
		ScopeRel: *scope,
		Rebuild:  *rebuild,
	}, func(p core.IndexProgress) {
		if !*asJSON {
			fmt.Fprintf(os.Stderr, "\r已扫 %d 目录 | +%d ~%d -%d", p.FoldersVisited, p.FilesAdded, p.FilesUpdated, p.FilesRemoved)
			if p.Done {
				fmt.Fprintln(os.Stderr)
			}
		}
	})
	if err != nil {
		return emitErr("index", *asJSON, err)
	}
	code := emitOK("index", *asJSON, report, report.Errors)
	if report.Partial {
		return core.ExitPartial
	}
	return code
}

func handleSearch(ctx context.Context, args []string) int {
	fs := flag.NewFlagSet("search", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	library := fs.String("library", "", "library id or root path")
	author := fs.String("author", "", "filter by post authorId")
	kind := fs.String("type", "", "image | gif | video")
	scope := fs.String("scope", "", "relative directory subtree")
	from := fs.String("from", "", "start time")
	to := fs.String("to", "", "end time")
	sortBy := fs.String("sort", "time", "time | name | size")
	order := fs.String("order", "desc", "desc | asc")
	limit := fs.Int("limit", 80, "page size (max 160)")
	cursor := fs.String("cursor", "", "pagination cursor")
	asJSON := fs.Bool("json", false, "output JSON")
	pos, err := parseInterspersed(fs, args)
	if err != nil {
		return core.ExitInvalidArgument
	}
	if *library == "" {
		return emitErr("search", *asJSON, core.NewError(core.ErrCodeInvalidArgument, core.ExitInvalidArgument, false, "provide_library", "必须通过 --library 指定库", nil))
	}
	kw := ""
	if len(pos) > 0 {
		kw = pos[0]
	}

	svc, err := core.OpenService()
	if err != nil {
		return emitErr("search", *asJSON, err)
	}
	defer svc.Close()

	_, idx, err := svc.OpenIndex(ctx, *library, false)
	if err != nil {
		return emitErr("search", *asJSON, err)
	}
	defer idx.Close()

	res, err := idx.QueryCards(ctx, core.QueryParams{
		ScopeRel: *scope,
		AuthorID: *author,
		Keyword:  kw,
		Kind:     *kind,
		FromTime: *from,
		ToTime:   *to,
		SortBy:   *sortBy,
		Order:    *order,
		Limit:    *limit,
		Cursor:   *cursor,
	})
	if err != nil {
		return emitErr("search", *asJSON, err)
	}
	return emitOK("search", *asJSON, res, nil)
}

func handleInfo(ctx context.Context, args []string) int {
	fs := flag.NewFlagSet("info", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	library := fs.String("library", "", "library id or root path")
	wantSHA := fs.Bool("sha256", false, "compute streaming SHA-256 of the file")
	asJSON := fs.Bool("json", false, "output JSON")
	pos, err := parseInterspersed(fs, args)
	if err != nil || len(pos) < 1 || *library == "" {
		return emitErr("info", *asJSON, core.NewError(core.ErrCodeInvalidArgument, core.ExitInvalidArgument, false, "check_params", "需要提供相对文件路径与 --library", err))
	}

	svc, err := core.OpenService()
	if err != nil {
		return emitErr("info", *asJSON, err)
	}
	defer svc.Close()

	lib, idx, err := svc.OpenIndex(ctx, *library, false)
	if err != nil {
		return emitErr("info", *asJSON, err)
	}
	defer idx.Close()

	detail, err := idx.GetCardByRelPath(ctx, pos[0])
	if err != nil {
		return emitErr("info", *asJSON, err)
	}
	if *wantSHA && lib.State == "online" {
		if abs, _, rerr := core.ResolveWithinRoot(lib.RootPath, detail.Card.PrimaryFile.RelPath); rerr == nil {
			if sum, herr := core.ComputeFileSHA256(abs); herr == nil {
				detail.Card.PrimaryFile.SHA256 = sum
			}
		}
	}
	receipts, _ := svc.State.ListReceipts(ctx, lib.ID, detail.Card.PrimaryFile.RelPath, "", 50)
	detail.Receipts = receipts
	return emitOK("info", *asJSON, detail, nil)
}

func handleStatus(ctx context.Context, args []string) int {
	fs := flag.NewFlagSet("status", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	library := fs.String("library", "", "library id or root path")
	asJSON := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(args); err != nil || *library == "" {
		return emitErr("status", *asJSON, core.NewError(core.ErrCodeInvalidArgument, core.ExitInvalidArgument, false, "provide_library", "必须通过 --library 指定库", err))
	}

	svc, err := core.OpenService()
	if err != nil {
		return emitErr("status", *asJSON, err)
	}
	defer svc.Close()

	lib, idx, err := svc.OpenIndex(ctx, *library, false)
	if err != nil {
		return emitErr("status", *asJSON, err)
	}
	defer idx.Close()

	st, err := idx.Status(ctx, lib)
	if err != nil {
		return emitErr("status", *asJSON, err)
	}
	return emitOK("status", *asJSON, st, nil)
}

func handleReceipt(ctx context.Context, args []string) int {
	if len(args) == 0 || args[0] != "list" {
		return emitErr("receipt", true, core.NewError(core.ErrCodeInvalidArgument, core.ExitInvalidArgument, false, "check_subcommand", "目前仅支持: receipt list", nil))
	}
	fs := flag.NewFlagSet("receipt list", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	library := fs.String("library", "", "library id filter")
	rel := fs.String("rel", "", "relative path filter")
	target := fs.String("target", "", "external target filter")
	limit := fs.Int("limit", 100, "max rows")
	asJSON := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(args[1:]); err != nil {
		return core.ExitInvalidArgument
	}

	svc, err := core.OpenService()
	if err != nil {
		return emitErr("receipt list", *asJSON, err)
	}
	defer svc.Close()

	list, err := svc.State.ListReceipts(ctx, *library, *rel, *target, *limit)
	if err != nil {
		return emitErr("receipt list", *asJSON, err)
	}
	if list == nil {
		list = []core.ExportReceipt{}
	}
	return emitOK("receipt list", *asJSON, map[string]any{"receipts": list}, nil)
}

// parseInterspersed parses flags even when positional args precede flags.
func parseInterspersed(fs *flag.FlagSet, args []string) ([]string, error) {
	var flags, pos []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			pos = append(pos, args[i+1:]...)
			break
		}
		if len(a) > 1 && a[0] == '-' {
			flags = append(flags, a)
			// Consume value if flag does not carry '=' and is not a known bool flag.
			if !containsEq(a) {
				name := trimDashes(a)
				if f := fs.Lookup(name); f != nil {
					if bf, ok := f.Value.(interface{ IsBoolFlag() bool }); ok && bf.IsBoolFlag() {
						continue
					}
					if i+1 < len(args) {
						i++
						flags = append(flags, args[i])
					}
				}
			}
			continue
		}
		pos = append(pos, a)
	}
	if err := fs.Parse(flags); err != nil {
		return nil, err
	}
	return append(pos, fs.Args()...), nil
}

func containsEq(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] == '=' {
			return true
		}
	}
	return false
}

func trimDashes(s string) string {
	for len(s) > 0 && s[0] == '-' {
		s = s[1:]
	}
	return s
}

func emitOK(cmd string, asJSON bool, data any, warnings []string) int {
	if warnings == nil {
		warnings = []string{}
	}
	if asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetEscapeHTML(false)
		_ = enc.Encode(cliEnvelope{
			SchemaVersion: core.ProtocolVersion,
			Command:       cmd,
			OK:            true,
			Data:          data,
			Error:         nil,
			Warnings:      warnings,
		})
		return core.ExitOK
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	_ = enc.Encode(data)
	for _, w := range warnings {
		fmt.Fprintln(os.Stderr, "警告:", w)
	}
	return core.ExitOK
}

func emitErr(cmd string, asJSON bool, err error) int {
	ce := core.AsError(err)
	if asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetEscapeHTML(false)
		_ = enc.Encode(cliEnvelope{
			SchemaVersion: core.ProtocolVersion,
			Command:       cmd,
			OK:            false,
			Data:          nil,
			Error:         ce,
			Warnings:      []string{},
		})
	} else {
		fmt.Fprintf(os.Stderr, "错误 [%s]: %s\n", ce.Code, ce.Message)
	}
	return core.ExitCodeFor(err)
}
