# 独立媒体库 (media-library)

纯 Go、零 CGO 的 Windows 原生本地媒体库应用：一个核心库，CLI 与 MyGo Native UI 两个入口。

- 原始目录默认只读，不搬移、不改名、不写隐藏文件。
- 派生索引（`index.sqlite`）与缩略图缓存（`thumbs/`）位于 `%LOCALAPPDATA%\MediaLibrary\cache\<libraryId>\`，可随时重建。
- 持久状态（`state.sqlite`）保存已登记库与通用单向外部回执表 `export_receipts`，支持未来对接 Eagle、`evework:<instanceId>` 等单向目标，本阶段暂缓云端上传实现。

## 目录结构

- `internal/core`：路径边界、库登记、`post.json` v1 解析、增量扫描（零变更不递增 revision）、SQLite 索引、游标查询（作者/类型/关键词/排序）、缩略图缓存（含 Windows `IShellItemImageFactory` 视频封面与 `.failed` 负缓存）、按需目录监听（`fsnotify`）、通用回执、`media-desktop.exe` 启动器与资源管理器定位
- `cmd/media`：CLI 入口（`--json`、统一信封与退出码）
- `cmd/media-desktop`：MyGo Native UI 桌面端（免安装便携单二进制、Kubai Icons 原生图标、异步查询、独立图片/视频缩略图队列、图片/GIF/视频硬件播放、大图模式、方向键切项、实况配对切换、记忆上次打开状态）

## 构建

```powershell
go build -o bin/media.exe ./cmd/media
go build -ldflags "-H=windowsgui" -o bin/media-desktop.exe ./cmd/media-desktop
```

## CLI 契约

- `media version [--json]`
- `media library add <root> [--json]`
- `media library list [--json]`
- `media library forget <libraryId> [--json]`
- `media open <root> [--select <rel>] [--json]`
- `media index <rootOrLibraryId> [--scope <rel>] [--rebuild] [--json]`
- `media search <keyword> --library <idOrPath> [--type image|gif|video] [--author <id>] [--scope <rel>] [--sort time|name|size] [--order asc|desc] [--limit 80] [--cursor <tok>] [--json]`
- `media info <relFile> --library <idOrPath> [--sha256] [--json]`
- `media status --library <idOrPath> [--json]`
- `media receipt list [--library <id>] [--rel <rel>] [--target <target>] [--limit 100] [--json]`
