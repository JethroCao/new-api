# Nexora 视频任务归档

归档随网关运行，默认关闭。原来的成片位置、下载路由和签名刷新方式保持不变。历史导出是只读操作，可独立使用，无需先开启网关归档，也无需补写历史清单。

## OSS 目录

沿用现有私有 Bucket 和 `prod/videos` 前缀。即梦按桥接机受理时间的 UTC 日期定位目录，即使网关登记或视频完成时已经跨日，也使用原目录。其他渠道使用任务提交时间的 UTC 日期。每个任务的目录示例如下。

```text
prod/videos/2026/12/20/task_example/
├── outputs/
│   ├── 001.mp4
│   └── 002.mp4
├── inputs/
│   ├── 001.png
│   ├── 002.mp3
│   ├── index.json
│   └── verified.json
└── manifest.json
```

- `outputs/` 沿用原来的成片编号。即梦已经上传至同桶的成片只读复用。其他渠道通过任务制品接口或已有结果地址读取成片并写入新对象。写入禁止覆盖，重试时校验长度和 SHA-256。
- `inputs/` 按提交顺序保存可识别的参考图、音频和视频。`index.json` 是输入清单。`verified.json` 是即梦本地素材提前清理的可选回执。
- `manifest.json` 记录任务、提示词、参数、素材和成片索引。缺件会明确标记。清单不会替代下载所需的桥接记录。
- **不要对整个 `prod/videos/` 设置统一过期或清理规则。** 旧任务和新归档共用成片目录，删除成片会影响原下载。输入素材与成片分别管理保留期，成片至少覆盖需要支持的下载和导出期限。

## 只读导出

在仓库根目录运行。导出端配置下文的 OSS 区域、Bucket、前缀及只读凭据，仅授予必要对象的读取权限。用 `-user` 指定数字用户 ID，同一批任务必须属于同一用户。操作人员应另行确认导出权限。`-user` 是归属校验参数，分组开关只控制新任务采集。

**包含历史任务或跨日期批量导出**时，单独给导出进程注入环境变量 `NEXORA_ARCHIVE_HISTORY_DSN`，使用对网关主库 `tasks` 表仅有 SELECT 权限的账号。支持 MySQL DSN、PostgreSQL 连接 URL 或 SQLite 本地文件 `file:/绝对路径/库名.db`。工具不自动使用网关数据库配置，不做迁移。不要把凭据写入仓库或命令行。

```bash
go run ./cmd/nexora-archive -user 123 -tasks task_example,task_another -out ./videos.zip
```

- 导出工具先核实任务 ID 唯一、归属正确、已成功且允许取回，随后定位目录。有清单的任务按清单导出。有数据库时可额外用 `-date` 限制 UTC 日期。
- 历史即梦任务只有在 OSS 明确返回 `manifest.json` 和 `inputs/index.json` 都不存在时，才允许按原桥接记录导出已有成片。校验 Bucket、日期、任务 ID、文件顺序、数量和完整性。早期 UUID 目录还需与数据库的上游 ID 匹配。旧链接签名可以过期，工具使用只读凭据直接读取对象，不访问过期链接。
- 历史包包含 `成片.mp4`、可能存在的 `成片2.mp4` 等文件及标记 `archive_mode=video_only` 的 `信息.json`。不会回写 OSS，也不会推测未保存的参考素材或提示词。

**只用 OSS 导出完整归档**时，不配置 `NEXORA_ARCHIVE_HISTORY_DSN`，通过 `-date` 指定目录对应的 UTC 日期。

```bash
go run ./cmd/nexora-archive -user 123 -date 2026-12-20 -tasks task_example -out ./complete.zip
```

完整归档按「记录编号_模型」分目录，包含提示词、信息 JSON、按类型编号的参考素材及成片。导出会逐项验证字节数和 SHA-256。权限不足、清单损坏、输入清单仍在等待成片、原记录无法核验、文件缺失或校验失败时，整批停止，不发布部分 ZIP。已有目标文件不会被覆盖。

## 网关配置

主节点按现有迁移流程创建 `nexora_archives` 状态表。启用前确认分组有权留存素材和提示词，各节点使用同一分组范围、Bucket、区域和前缀。示例中的密钥和 Bucket 名由运行环境注入。

```dotenv
NEXORA_ARCHIVE_ENABLED=false
NEXORA_ARCHIVE_GROUPS=公司内自用
NEXORA_ARCHIVE_DIR=/var/lib/nexora/archive
NEXORA_ARCHIVE_SPOOL_KEY=
NEXORA_ARCHIVE_REGION=cn-hangzhou
NEXORA_ARCHIVE_BUCKET=
NEXORA_ARCHIVE_PREFIX=prod/videos
NEXORA_ARCHIVE_ACCESS_KEY_ID=
NEXORA_ARCHIVE_ACCESS_KEY_SECRET=
NEXORA_ARCHIVE_INTERNAL=false
```

- 主节点完成迁移后，按需在每台网关设置 `NEXORA_ARCHIVE_ENABLED=true`。分组用英文逗号分隔，精确匹配，忽略通配符。
- `NEXORA_ARCHIVE_DIR` 为每个进程独占的本地绝对路径，放在发布目录之外，权限 0700。用 `openssl rand -base64 32` 生成节点的暂存密钥，重启后保留，更换前先排空队列。
- 网关只需读取、创建私有对象及设置私有 ACL 的权限，无需授予任何 OSS 删除权限。临时凭据另传 `NEXORA_ARCHIVE_SECURITY_TOKEN`，凭据更新后需重启进程。只在能访问 OSS 内网端点时开启 `NEXORA_ARCHIVE_INTERNAL`。
- 使用网关统一异步任务入口的渠道，按视频协议、标准视频路径或实际提交动作自动归档。原生接口声明图生视频、文生视频等视频动作时，任务受理后即开始保存素材。新增渠道无需登记渠道号或模型名。原有 `NEXORA_ARCHIVE_MODELS` 仍可指定只生成视频的模型，多个 ID 用英文逗号分隔。
- 使用自动选组时，以任务提交成功后的实际分组为准。已知图片、音频和文本请求不归档。
- 无法提前判断类型的原生插件任务会加密暂存，约每 30 秒检查任务状态。任务成功且插件明确返回视频制品或带视频 MIME 类型的文件后才读取远程素材并写入 OSS。失败、丢弃结果或成功但没有视频制品时清除暂存。等待期间链接可能失效。这类任务最多占用每台网关队列容量的一半，暂存上限仍为 4 小时。
- 独立于统一任务入口的服务不会触发该流程。完整归档需要可解析的请求素材和可下载的成片，新增私有字段或不提供视频制品的插件需适配。
- 关闭开关后停止采集和后台处理。再次开启时继续处理未过期的本地队列。关闭开关不会删除 OSS 上的对象。

## 即梦桥接机

原成片上传及下载无需启用提前清理。如需提前清理本地参考素材，在桥接进程设置 `NEXORA_ARCHIVE_DREAMINA_INPUTS=true`。桥接机需要读取对应任务的 `inputs/verified.json`，并对该目录下的编号素材执行 HEAD。无需列举目录或删除 OSS 对象。桥接机使用该任务保存的成片前缀定位回执，无需设置额外归档前缀。

网关在发布完整清单前从 OSS 流式读回每份参考素材，核对实际长度和 SHA-256。缺件或内容改变时记录 `verify_reference` 并重试。校验通过后，网关先写清单，再为即梦写入包含文件名、大小、SHA-256 和 ETag 的回执。

桥接机提前删除本地输入前，先核实成片已就绪、本地素材的数量、顺序和哈希与回执一致，再逐个对照 OSS 当前对象的大小、SHA-256 元数据和 ETag。遇到旧版回执、权限不足、文件缺失或校验不符时，保留本地副本至原定的 4 小时到期时间。回执不触发成片清理。

## 状态与限制

各节点将输入加密暂存，后台上传。主节点通过系统任务 `nexora_archive` 处理成片。可在网关主库按任务 ID 查询。

```sql
SELECT task_id, status, attempts, last_error, next_attempt
FROM nexora_archives
WHERE task_id = 'task_example';
```

`pending` 等待生成或重试，`complete` 已归档，`failed` 归档失败或缺件，`skipped` 任务不可用，`cleanup_pending` 保留对象待人工核查。归档状态独立于生成状态。未入队、过期或尚未上传输入清单的任务可能没有对应行，需同时检查网关归档日志。

**归档程序不会自动删除 OSS 对象。** 已登记的任务生成失败（`not_generated`）或结果被丢弃（`result_discarded`）时，主节点保留参考素材和输入清单，标记为 `cleanup_pending`，停止调度。上传中断后回放时若任务已失败或结果被丢弃，则沿用原 UTC 目录登记 `upload_interrupted`。此时可能只有部分素材，甚至没有任何对象。`input_key` 只记录预期的清单路径，不能凭路径判定现存文件的归属。

```sql
SELECT task_id, input_key, last_error, updated_at
FROM nexora_archives
WHERE status = 'cleanup_pending'
ORDER BY updated_at DESC;
```

- 仅解析已支持的 JSON 和 multipart 字段。远程链接由网关另行下载，源文件若被更换，内容可能不同。私有素材 ID、受限地址或失效链接可能造成缺件。渠道未暴露的额外成片无法恢复。
- 单个请求体上限 96 MiB，单个远程参考文件 128 MiB，单个网关转存成片 512 MiB，每个任务最多识别 128 份输入和 64 份输出。队列上限 2 GiB，另需预留传输临时文件空间。AES-GCM 加密暂存最多重试 4 小时。超限、队列拥堵或故障时优先保证正常生成，可能跳过归档。
- 主节点每轮最多检查 100 条待处理记录，成片传输最多尝试 10 次。
- 本地暂存队列的 4 小时重试期限不变。队列已过期或丢失、缺少可验证的归属、任务长期未终结时，仍需单独核查未登记对象。不要对共用成片目录设置统一过期规则。
- 清单只写入允许的字段，导出不含请求头、原始请求或源素材链接。提示词会遮盖常见密钥和链接，仍应按用户私有内容管理。
