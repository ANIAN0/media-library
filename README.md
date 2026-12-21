# 独立媒体库 (media-library)

纯 Go、零 CGO 的 Windows 原生本地媒体库应用：一个核心库，CLI 与 MyGo Native UI 两个入口。

- 原始目录默认只读，不搬移、不改名、不写隐藏文件。
- 派生索引（初始 `index.sqlite`，重建后由 `current` 指向当前代次）与缩略图缓存（`thumbs/`）位于 `%LOCALAPPDATA%\MediaLibrary\cache\<libraryId>\`，可随时重建。
- 持久状态（`state.sqlite`）保存已登记库、素材身份、标签、智能集合、整理历史和通用单向外部回执表 `export_receipts`，支持未来对接 Eagle、`evework:<instanceId>` 等单向目标，本阶段暂缓云端上传实现。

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
- `media search <keyword> --library <idOrPath> [--type image|gif|video] [--platform <code>] [--author <id>] [--scope <rel>] [--sort time|name|size] [--order asc|desc] [--limit 80] [--cursor <tok>] [--json]`
- `media info <relFile> --library <idOrPath> [--sha256] [--json]`
- `media status --library <idOrPath> [--json]`。已登记但尚无索引时返回实际 `rootState` 和 `indexReady=false`。目录身份变化或读取出错时返回错误。
- `media receipt list [--library <id>] [--rel <rel>] [--target <target>] [--limit 100] [--json]`

## 运行和恢复

- GUI 打开已登记的库后先显示缓存，再校准磁盘。指定 `--select` 时优先扫描目标所在目录。监听只在打开期间运行，监听覆盖不完整时定期补扫。CLI 查询不启动窗口。
- 文件夹树中，箭头展开或收起分支，点击名称切换范围。右键子文件夹可将整个目录移入回收站，确认时显示递归文件数，包含隐藏文件和未入库文件。移除媒体库仅解除登记，保留磁盘文件。
- 右键卡片或点击预览栏垃圾桶删除单个原件，实况静图和视频可以分别操作。按 Ctrl+Shift+T 进入整理模式，支持框选、Ctrl 多选、Shift 连选及 Ctrl+A 跨页全选，选中后右键或点击「删除选中项」。批量删除包含所选实况照片的配对视频。
- Delete 可删除预览中的文件、整理模式中的选中项或获得焦点的子文件夹。所有删除均需确认并调用系统回收站。批量中止不会回滚已完成的文件，恢复请使用系统回收站。
- 浏览和建索引不修改原件。点击导入或拖入文件是明确的复制操作。目标目录需要支持硬链接（例如本机 NTFS）。先向独占临时文件复制，再以新名称发布，导入成功后只保留副本。名称冲突自动另取文件名。无法安全发布时返回失败。
- Windows 登记时保存卷和目录身份。旧库首次在线打开时补登记。盘符复用或根目录替换后先检查实际路径，确认是另一目录后才解除旧登记并重新添加。请使用实际本地目录，避免网络盘和目录联接。
- 同库写扫描串行，普通查询可以并发。重建前关闭使用该库的其他窗口，使用同一版本 CLI 和 GUI。`index --rebuild` 不接受子目录范围，完整扫描和 SQLite 快速检查成功后切换代次。中止、失败或部分完成时旧代次继续使用。硬中断可能留下未激活的派生文件。
- `--json` 下普通扫描部分完成返回退出码 6、`ok=false` 及已处理计数。忙返回 5，可稍后重试。改变库、排序、筛选或重建后，从第一页重新取得游标。
- `info` 的 `matchedFile` 对应请求的实际附件，`--sha256` 只对它计算摘要。配对卡片的 `primaryFile` 仍为静图。清单声明的摘要保存在 `assets`，请勿当作本次计算结果。跨平台作者筛选建议同时传 `--platform` 和 `--author`。
- 动图超出解码预算时尝试显示首帧。缩略图按库定期检查，超过 4 GiB 时按生成时间清理到约 80%。此值为清理阈值，并非实时硬上限。

## Social 和影像工作台接入

CLI 和桌面端需来自同一次构建，放在同一目录。先用 `media version --json` 检查 `data.capabilities`，按能力启用入口。沿用 v1 JSON 信封和退出码。无需常驻进程。库 ID 来自 `media library list --json`，列表的 `state=unknown` 表示尚未探测磁盘。归档后执行 `media index <libraryId> --scope <作品目录> --json`。移动文件后更新新旧目录或它们的公共父目录。

### 作品和附件

```text
media search --library <libraryId> --platform weibo --post-id <postId> --json
media search --library <libraryId> --asset-id <assetId> --json
media open --library <libraryId> --platform weibo --post-id <postId> --json
media open --library <libraryId> --platform weibo --post-id <postId> --asset-id <assetId> --json
```

- 使用 `post.json` 中的原始平台代码、作品 ID 和附件 ID。作品 ID 需配合平台，附件 ID 可独立使用。搜索仍按卡片分页，实况附件分别查看 `primaryFile.assetId` 和 `motionFile.assetId`。
- 打开作品进入所在目录，打开附件直接预览对应文件。多目标冲突返回 `request_conflict`，缺失返回 `not_found`。原有 `open <root> --select <rel>` 仍可用。普通窗口通过 MyGo 单实例转发并聚焦，`launched` 表示已发起请求，桌面呈现异步完成。

### 批量读取

`media resolve --stdin --json`、`media thumbnail --stdin --json` 和 `media locate --stdin --json` 从标准输入读取一个 UTF-8 JSON 对象。每批 1–256 项，最多 4 MiB。以下是缩略图请求，解析原件时去掉 `maxEdge`。

```json
{
  "maxEdge": 320,
  "items": [
    {"libraryId":"lib_001","relPath":"照片/001.jpg"},
    {"libraryId":"lib_001","platform":"weibo","postId":"123","assetId":"456"},
    {"libraryId":"lib_002","fileRef":"<此前返回的完整引用>"}
  ]
}
```

- `resolve` 成功项含 `libraryId, fileRef, relPath, sha256, path, mime, kind, size, version` 和可读取的图片宽高。`info <rel> --library <id> --sha256 --json` 的 `matchedFile` 也带引用。搜索不计算摘要，首次选定时再解析。保存原样的 `fileRef`、库 ID、当前相对路径及摘要。业务主键由调用方维护。
- `thumbnail` 返回缓存文件的 `path` 和 `mime`，最长边默认 320，最大 4096。支持图片、GIF 和视频封面。列表优先传相对路径和可选 `version`，复用桌面缓存。带引用或摘要时额外校验内容。路径仅供本机后端读取，浏览器通过工作台自己的接口取文件。缓存清理后可重新请求。
- `locate` 的每项传 `libraryId` 和 `fileRef` 或 64 位十六进制 `sha256`。仅有摘要时会读取库内已索引文件，同库多个摘要合并查找。支持 `locateSize` 时，按摘要查找可附带非负整数字节数 `size`，只校验同等大小的文件。引用可按文件大小缩小范围。索引范围以最近扫描为准。
- `data.items` 与输入顺序一致。仅 `available` 和 `moved` 可直接使用。Windows 上原路径消失后，唯一候选的文件系统身份与内容均吻合才自动认定移动。其他平台使用保守的路径身份。遇到 `modified`、`ambiguous`（附相对路径 `candidates`）、`missing`、`offline` 或 `error`（附 `error.code`）时保留原关联。确认新文件后用其路径重新解析。批量命令退出 0 表示请求已处理，调用方必须检查每项状态。请求级错误仍走顶层错误信封。

### 原生选择器

```text
media pick --library <libraryId> --scope 照片 --multiple --max 8 --type image --json
```

所有选择参数可省略。默认单选，优先打开最近使用的在线库。可限制 `image|gif|video`，多选最多 256 项。库和目录默认仅指定起点。支持 `pickFilters` 时，`--only-library` 将选择限制在 `--library` 所指定的库。使用 `--type image` 时可加 `--formats=jpeg,png,webp`，支持 jpeg、png、webp、bmp 的任意组合。独立选择窗口支持搜索、预览、按顺序添加和移除。命令等待确认，返回 `data.cancelled=false` 和按选择顺序解析的 `data.items`。取消或关闭返回 `cancelled=true, items=[]`，退出 0。

### 受控导入

`media import --stdin --json` 只复制到已登记库内现有目录，省略 `scope` 时写入库根目录。输入示例

```json
{
  "libraryId":"lib_001",
  "scope":"创作/成片",
  "requestId":"task-42-output-1",
  "dedup":"folder",
  "items":[{"source":"D:/output/001.png"}]
}
```

默认按目标目录内文件内容去重，`dedup=name` 只在同名及自动编号的文件中复用相同内容。不同内容自动编号，原件不变。发布后只扫描目标目录这一层，逐项返回解析结果。失败可能发生在复制后，按原请求重试即可。可选 `requestId` 在库内唯一，回执写入持久状态库。相同请求重放已完成项，重试失败项，换参数返回 `request_conflict`。新一批输出使用新 ID。

## 素材整理与智能集合

桌面工具栏的「标签与筛选」包含筛选、整理和管理。Ctrl+Shift+F 打开筛选，Ctrl+Shift+T 整理当前素材。管理页可批量新建标签、设置别名与颜色、分组、置顶、合并或删除。标签可属于多个组，未指定颜色时沿用第一组的颜色。列表可搜索名称和别名，显示使用量，按置顶、位置、最近使用及名称排列。

整理页支持网格点选、Ctrl 增减、Shift 连选和框选。「全选查询结果」或整理页的 Ctrl+A 覆盖当前库中未加载的页，Ctrl 点击可排除。预览后 ✓ 表示全部已有，− 表示部分已有。部分已有的标签依次点击可切换到全部添加、全部移除、保持原样。可以复制共有标签、粘贴替换、清空标签或同时改评分、收藏、备注。预览显示共有的评分、收藏状态和备注。备注不一致时需勾选「统一覆盖备注」才会写入，勾选后留空会清空全部选中素材的备注。点击应用后可在整理页撤销最近一次操作，快捷键 Ctrl+Z。

筛选页支持标签全部包含、任一和排除，可叠加分组及其他条件。可将当前条件、目录和排序存为智能集合，管理页支持复制、改名、分组、编辑规则和选择覆盖的库。点击「全部满足」或「满足任一」切换组内逻辑，单项和整组都可以排除或移除。通过「编辑条件并预览」进入筛选页，点击「使用当前条件」返回管理页，保存后更新原集合。内置集合 ID 为 `untagged`、`recent`、`favorites`。桌面和选择器在当前库内浏览，跨库归并由公共 query 提供。集合每次查询动态计算，不移动文件。所有整理信息仅保存在本机 state.sqlite，请连同库登记信息一起备份。

### 应用公共调用契约 v1

普通跨库查询可同时返回可用项、offline 离线库和 failed 中未能打开索引的库。批量整理遇到缺失索引会停止。预览返回 byLibrary、offline 和实际 excluded 数量。search --summary 和 query 的 summary=true 省略作品正文及备注，完整信息用 info 或 metadata get 获取。标签与集合 list 可用 limit（1–256）分页，每次将 next 作为 offset 回传。

其他应用通过 Moon 的 `resolveApplication("media-library")` 获取可执行文件，检查 `version --json` 的 capabilities 中是否包含 `mediaId`、`tags`、`tagGroups`、`metadata`、`query`、`smartCollections`、`undo`。直接启动 CLI，参数使用数组，按 UTF-8 向 stdin 传一个 JSON 对象，最大 4 MiB。使用原有 v1 信封，读取 data 或 error。Moon Agent 可用 media_help 按需查看帮助，media_read 查询整理信息，media_query 跨库查询，media_tags、media_collections、media_organize 处理常规写入，media_manage 处理删除、合并及重新关联，request 是同一请求对象的 JSON 字符串，管理工具还需 action 和对应的 kind，media_organize 省略 kind。

`search` 和 `info` 的卡片增加 libraryId、mediaId、tagIds、favorite、rating、note、addedAtMs。实况照片的静图和视频共用 mediaId。整理操作使用 mediaId，社交附件键仍为 assetId，精确文件引用使用 fileRef。resolve 和 thumbnail 可用 libraryId + mediaId 定位主文件。search、pick、open 支持 `--collection <id>`，打开指定集合时请同时传 `--library <id>`。

| 命令（后接 --stdin --json） | 请求 |
| --- | --- |
| tag、tag-group、collection、collection-group 的 list / get | list 可省略 --stdin，支持 keyword、limit 和 offset。标签还支持 unused。按 next 翻页需传上一页的 metadataRevision。get 传 id。返回 items 和 metadataRevision |
| 同上四类的 create / update | entries 数组，1–256 条。create 分配 ID，update 传含 id 的完整条目，更新、合并和删除必须传读取时的 metadataRevision 防止覆盖其他编辑 |
| 同上四类的 delete | 传 id，移除标签时同步解除关联。集合仍引用该标签或标签组时拒绝。删除组会解除成员关系 |
| tag usage / merge | usage 传 id，读取 count、各库影响数量 byLibrary 和引用集合 referencedBy，未使用时返回 0。merge 将 id 并入 targetId，迁移关联、别名、分组及集合规则，原 ID 退出使用 |
| query、collection preview / query | 同一查询结构。collection query 必须传 collectionId。preview 可传未保存的 filter |
| metadata get / preview | 传 mediaIds 或 query，按查询选择可附 exclude 数组。get 最多 256 项。preview 返回 count、tagCounts、snapshot、metadataRevision。非空选择还返回 shared，仅包含所有选中项相同的 rating、favorite、note。0、false 和空字符串是有效共有值 |
| metadata tags / update | 选择范围、requestId、source 和 change。按查询、多项、替换、备注及 Moon 写入必须回传 preview 的 snapshot 和 metadataRevision。tags 仅支持标签增删和替换 |
| metadata status / undo | 传原 requestId。status 读取提交回执，undo 在没有后续冲突时恢复整批原值 |
| metadata missing / relink | missing 传 {} 或 after，按 next 翻页。relink 传失联的 fromMediaId、未整理的 toMediaId 和 metadataRevision。确认对应关系后才调用，保留原 ID，目标临时 ID 失效 |

标签和集合共用 name、color、position、pinned、groupIds。标签还支持 aliases。集合还支持 icon、libraryIds、scopeRel、sortBy、order 和 filter。先用 `media tag create --stdin --json` 创建标签，从返回的 items 获取 ID。

```json
{"entries":[{"name":"人像","aliases":["肖像"],"color":"#5375DE"},{"name":"待修"}]}
```

`media query --stdin --json` 示例。下面的 ID 均需换成实际值。

```json
{
  "libraryIds":["lib_001"],
  "filter":{"all":[
    {"field":"tags","op":"all","value":["tag_portrait"]},
    {"field":"tags","op":"none","value":["tag_pending"]},
    {"any":[{"field":"rating","op":"gte","value":4},{"field":"favorite","op":"eq","value":true}]}
  ]},
  "sortBy":"time","order":"desc","limit":40
}
```

省略 libraryIds 时使用集合范围或全部已登记库。每库需有索引，离线库以缓存参与，offline 标明覆盖情况。可叠加 collectionId、scopeRel、keyword、kind、platform、authorId、postId、assetId、fromTime、toTime。按 time、name、size 排序，每页最多 160 项。使用原请求加 cursor 传回 nextCursor。查询条件、索引或整理版本变化后重新翻页。单库 search 的游标与 query 分开使用。

规则树支持 all、any 数组和 not 单节点，最多 10 层、128 个节点。叶子为 field、op、value。

- tags 和 group 使用 all、any、none，value 为 ID 数组。tags 的 empty 不带 value。
- name、path、note、keyword、kind、author、authorName、platform、postId、mediaId、orientation 支持 eq 和 contains。方向值为 portrait、landscape、square。format 使用 eq 和扩展名。
- favorite、live、online 使用 eq 和布尔值。online 表示库根目录在线状态。
- size（字节）、width、height、ratio、duration（秒）、rating 使用 eq、gt、gte、lt、lte。首次按尺寸或时长筛选会读取缺少缓存的文件头。视频时长和尺寸解析覆盖 MP4、MOV、M4V 容器，未知值不参与直接数值匹配。
- added、modified、published 同样支持数值比较，时间使用 Unix 毫秒、RFC3339 或 YYYY-MM-DD。lastDays 传正数天数。

`media collection create --stdin --json` 示例

```json
{"entries":[{"name":"近期人像","filter":{"all":[{"field":"tags","op":"any","value":["tag_portrait"]},{"field":"added","op":"lastDays","value":7}]}}]}
```

先向 `media metadata preview --stdin --json` 传入下例的 query 与 exclude，再用 `media metadata update --stdin --json` 提交，替换预览返回值。选中具体文件时可用 mediaIds 替换 query，移除 exclude，同样先预览。

```json
{
  "query":{"libraryIds":["lib_001"],"collectionId":"untagged"},
  "exclude":["med_skip"],
  "snapshot":"selection_example","metadataRevision":12,
  "requestId":"example-batch-001","source":"example-app",
  "change":{"add":["tag_portrait"],"favorite":true,"rating":4,"note":"候选"}
}
```

change 的 add、remove 只改指定标签，replace 完整替换，空数组清空，不能与增减混用。评分 0–5，0 清除评分。未指定的字段保持不变。按查询选择时，写入事务内再次核对每个库的索引版本和整理版本，变化时需重新预览。每次素材批改以一个事务提交，取消、失效项或冲突均整批回滚。相同 requestId 和相同请求可安全重放，参数变化返回 request_conflict。撤销保护后续编辑，标签合并和删除等目录操作不支持撤销。invalid_argument 检查字段或游标，not_found 刷新引用，request_conflict 重新预览，busy 稍后重试。

素材身份按库及文件系统身份和版本匹配，同库内唯一且版本未变的移动可恢复。重建索引保留整理记录，复制文件分开管理。版本使用文件大小及修改时间，精确内容校验请使用 fileRef。旧索引首次关联时以当时作为首次收录时间，重新扫描后补齐文件身份。无法确定归属时保留历史记录，跨库移动可在扫描原库与目标库后用 missing 和 relink 手工关联。
