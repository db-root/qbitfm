# HTTP API 契约

基础路径：`http://<host>:<port>`。除 `/` 与 `/healthz` 外都需要令牌（令牌来自令牌文件，首次启动自动生成）。
服务不读取任何环境变量：配置全部来自配置文件，见下「[连接信息](#连接信息v040)」一节。

## 鉴权

三选一：

- 查询参数：`?token=xxx`
- 请求头：`X-Token: xxx`
- Cookie：`token=xxx`

未通过校验统一返回：

```json
{ "error": "token 无效" }
```

HTTP 状态码 `403`。

---

## GET /healthz

纯文本 `ok`，用于容器健康检查。

---

## GET /api/audit

参数：

| 参数 | 说明 |
|---|---|
| `refresh=1` | 跳过 60 秒缓存，强制重新扫描 |

响应：

```json
{
  "generatedAt": "2026-12-10T02:40:38+08:00",
  "tookMs": 1423,
  "total": 217,
  "ok": 215,
  "partial": 1,
  "zombie": 1,
  "totalBytes": 6623000000000,
  "zombieBytes": 5990000000,
  "savePathMissing": 0,
  "localTopDirs": ["/vol1", "/vol2"],
  "items": [
    {
      "hash": "910070a3...",
      "name": "HND-780-UC-LTX",
      "state": "queuedDL",
      "category": "日本",
      "progress": 0,
      "size": 5990000000,
      "savePath": "/vol2/1000/qbit/9kg/日本",
      "fileCount": 1,
      "disabledCount": 0,
      "missingCount": 1,
      "missingBytes": 5990000000,
      "missingFiles": [
        { "path": "/vol2/1000/qbit/9kg/日本/HND-780-UC-LTX/x.mp4", "size": 5990000000 }
      ],
      "sizeMismatchCount": 0,
      "severity": "zombie",
      "contentPath": "/vol2/1000/qbit/9kg/日本/HND-780-UC-LTX/x.mp4"
    }
  ],
  "error": ""
}
```

字段说明：

| 字段 | 说明 |
|---|---|
| `severity` | `ok` / `partial` / `zombie` / `incomplete` / `unknown`（判定口径见 [ARCHITECTURE.md](ARCHITECTURE.md#5-分类口径)） |
| `disabledCount` | 该种子 `priority == 0`（qBittorrent 里被设为「不下载」）的文件数；这类文件重新校验也补不回来，`POST /api/torrents/fill` 会先把它们恢复成 1 |
| `missingFiles` | 最多 200 条；`missingCount` 是真实缺失数量 |
| `sizeMismatchCount` / `sizeMismatchFiles` | 附加警示：只在 `progress >= 0.999` 且文件**存在**时比较 `os.Stat` 大小与 qbit 记录，不一致计入；最多 200 条，含 `path` / `expectedSize` / `actualSize`。不改变 `severity` 判定 |
| `savePathMissing` | 条目 `savePath` 经 `pathMap` 翻译后在本机仍不存在的数量（`savePath` 为空的不计入；权限不足不算不存在）。用于提示「挂载路径和 qBittorrent 不一致」，不改变 `severity` 判定 |
| `missingSavePaths` | 上述条目的 `savePath`（去重，最多 3 个），供界面横幅直接列出；没有缺失时省略 |
| `localTopDirs` | 本机根目录下能看到的目录（已排除系统目录，排序后最多 12 个；读不到根目录时省略）。仅用于提示，不包含目录内容 |
| `error` | 非空表示整体失败（例如连不上 qbit），此时 `items` 为空 |

---

## POST /api/torrents/delete

`Content-Type: application/x-www-form-urlencoded`

| 参数 | 必填 | 说明 |
|---|---|---|
| `hashes` | 是 | 多个用 `\|` 分隔 |
| `deleteFiles` | 否 | `true` 时连磁盘文件一起删；默认 `false` |

```bash
curl -X POST 'http://127.0.0.1:18099/api/torrents/delete?token=xxx' \
  -d 'hashes=hash1|hash2&deleteFiles=false'
```

成功：`{"ok":"1"}`；失败：`502` + `{"error":"..."}`。

---

## POST /api/torrents/pause · POST /api/torrents/resume

参数：`hashes`（`|` 分隔）。分别对应 qbit 的 `torrents/stop` 与 `torrents/start`。

---

## POST /api/torrents/recheck · 强制校验（只校验，不下载）

触发 qBittorrent 重新校验（`/api/v2/torrents/recheck`，form 编码 `hashes=<h1|h2>`），**只校验、不发 start**。

两种用法：

- **强制校验**（本工具界面上的按钮）：对「完好」的种子也跑一次真校验，用来发现「文件在、内容被损坏或被顶替」——巡检只 `stat`，抓不到这类问题。校验期间该种子暂停做种，读全量数据，耗时较长
- 只想让 qBittorrent 重新核对一遍、**不要开始下载**时也用它（区别于 `/api/torrents/fill`）

`Content-Type: application/x-www-form-urlencoded`

| 参数 | 必填 | 说明 |
|---|---|---|
| `hashes` | 是 | 多个用竖线分隔；**一次最多 3 个**（服务端硬限制） |

```bash
curl -X POST 'http://127.0.0.1:18099/api/torrents/recheck?token=xxx' \
  -d 'hashes=hash1'
```

响应：

| 情况 | 状态码 | Body |
|---|---|---|
| 成功 | 200 | `{"ok":"1"}` |
| 未鉴权 | 403 | `{"error":"token 无效"}` |
| 缺 `hashes` / hash 格式非法 | 400 | `{"error":"缺少 hashes"}` / `{"error":"hash 格式不合法：\"xxx\""}` |
| 超过 3 个 | 400 | `{"error":"一次最多重新校验 3 个种子（本次 4 个），请分批操作；大包重新校验会读全量数据，同时跑多个会拖慢磁盘与带宽"}` |
| qbit 侧失败 | 502 | `{"error":"qbit /api/v2/torrents/recheck -> HTTP 4xx"}` |

注意：

- **不自动继续**：接口只调 `recheck`，不会调用 `torrents/start`；校验完种子保持暂停/排队，需要补下时由用户显式调用 `/api/torrents/resume`
- 校验中的种子在 `/api/audit` 里表现为 `state` 以 `checking` 开头（`checkingUP` / `checkingDL` / `checkingResumeData`），前端据此显示「校验中」并在结束后自动重扫
- 校验会读全量数据，大包耗时较久；PT 站会计入下载量

## POST /api/torrents/fill · 完整补齐（校验 + 开始下载）

**v0.5.0 新增**。这是「补齐」的正身：只改文件优先级 + 校验是不够的，必须真的 `start` 才会把缺失文件下回来。

对每个 hash 依次执行三步（顺序固定，不能换）：

1. `POST /api/v2/torrents/filePrio`：`hash=<h>&ids=<全部文件下标 0..n-1，用竖线分隔>&priority=1`
   —— 把历史遗留的「不下载」（`priority=0`）全部恢复成普通优先级；不先做这步，校验后缺失文件仍是「不下载」，`start` 也下不回来
2. `POST /api/v2/torrents/recheck`：`hashes=<h>` —— 校验，让 qBittorrent 重新核对磁盘
3. `POST /api/v2/torrents/start`：`hashes=<h>` —— 开始下载缺失部分

`Content-Type: application/x-www-form-urlencoded`

| 参数 | 必填 | 说明 |
|---|---|---|
| `hashes` | 是 | 多个用竖线分隔；**一次最多 3 个**（服务端硬限制，与 recheck 同一常量与同一文案） |

```bash
curl -X POST 'http://127.0.0.1:18099/api/torrents/fill?token=xxx' \
  -d 'hashes=hash1'
```

响应（**HTTP 200**）：

```json
{"ok":"1","results":[{"hash":"cccc3333","files":3,"rechecked":true,"started":true,"error":""}]}
```

| 字段 | 说明 |
|---|---|
| `files` | 该种子的文件数（`filePrio` 的 `ids` 就是 `0..files-1`） |
| `rechecked` / `started` | 该步是否成功（逐步如实回报） |
| `error` | 空表示全部成功；非空是可读原因，多步失败用「；」连接 |

关键语义：

- **单个种子某一步失败不影响其它种子**，整体 HTTP 仍是 200，由 `results[].error` 反映（前端逐条提示失败项）
- 全部失败也是 200：这是「批量操作的逐条结果」，不是整体失败；只有**参数非法 / 超过 3 个 / 未鉴权**才不是 200
- 服务端读不到该种子的文件列表（`/torrents/files` 为空）时**不做任何改动**，`error` 说明原因
- 成功后 `/api/audit` 缓存失效，下一次巡检反映新的优先级与状态（`disabledCount` 会变 0）

| 情况 | 状态码 | Body |
|---|---|---|
| 成功（含逐条失败） | 200 | 见上 |
| 未鉴权 | 403 | `{"error":"token 无效"}` |
| 非 POST | 405 | `{"error":"POST only"}` |
| 缺 `hashes` / hash 格式非法 | 400 | `{"error":"缺少 hashes"}` / `{"error":"hash 格式不合法：\"xxx\""}` |
| 超过 3 个 | 400 | `{"error":"一次最多重新校验 3 个种子（本次 4 个），请分批操作；…"}` |

## POST /api/torrents/export · 导出种子（.torrent）

把选中种子的 `.torrent` 文件从 qBittorrent 导出（对应 qbit 的 `GET /api/v2/torrents/export?hash=<hash>`）。
**只读导出，不改变 qBittorrent 状态，因此不记录操作日志。**

鉴权与其它写接口一致：需要会话 / 令牌；会话 Cookie 鉴权时必须带 `X-Requested-With: qbitfm`。

`Content-Type: application/json`

```json
{"hashes":["<40位或64位十六进制hash>"]}
```

| 参数 | 必填 | 说明 |
|---|---|---|
| `hashes` | 是 | 1..200 个 hash；每个必须是 40 位（v1）或 64 位（v2）十六进制字符，否则 400 |

响应分两种情况：

- **单个 hash**：直接返回 `.torrent` 字节
  - `Content-Type: application/x-bittorrent`
  - `Content-Disposition: attachment; filename="<hash>.torrent"; filename*=UTF-8''<urlencoded 种子名>.torrent`
  - 种子名来自最近一次巡检缓存；取不到或用 `hash` 兜底；文件名会清洗（`/ \ : * ? " < > |` 与控制字符换成 `_`，去首尾空格和点，限长 120 字符）
- **多个 hash**：打包为 zip 返回
  - `Content-Type: application/zip`
  - `Content-Disposition: attachment; filename="qbitfm-torrents-YYYYMMDD-HHmm.zip"`
  - zip 内是 `<清洗后的种子名>.torrent`，重名追加 ` (2)`、` (3)` 等
  - 某个种子导出失败不会让整体失败：失败项写进 zip 里的 `_failed.txt`（每行 `<hash>: <原因>`），整体仍返回 200
  - 全部失败时返回 502 JSON `{"error":"..."}`

| 情况 | 状态码 | Body |
|---|---|---|
| 成功（单个 / 多个） | 200 | `.torrent` 或 zip 字节 |
| 未鉴权 | 403 | `{"error":"token 无效"}` |
| 非 POST | 405 | `{"error":"POST only"}` |
| 缺 `hashes` / JSON 格式错误 / hash 格式非法 / 超过 200 个 | 400 | `{"error":"..."}` |
| qBittorrent 通信失败 / 全部导出失败 | 502 | `{"error":"友好中文提示"}`（不暴露 qbit 内部路径与状态码） |

---

## 连接信息（v0.4.0+）

界面上的「设置」按钮就是这三个接口。**配置只有一个来源：配置文件**（程序不读环境变量），
这两个接口读写的都是同一个文件。

配置文件默认路径 `/config/qbitfm.json`（`-config` 可改），格式（全部字段可省略）：

```json
{
  "listen": "0.0.0.0:18099",
  "qbitUrl": "http://127.0.0.1:10001",
  "qbitUser": "admin",
  "qbitPass": "********",
  "pathMap": {"/vol2/1000/qbit": "/data/qbit"},
  "sessionTTL": "168h",
  "rotateGrace": "10m",
  "timeoutSeconds": 30,
  "logRotateDays": 7
}
```

- 写入是**原子**的：先写 `<path>.tmp` 再 `rename`，权限固定 `0600`
- 首次启动文件不存在时，程序会**主动创建**一份带默认值的配置文件（含 qbit 字段）
- 密码只出现在磁盘文件与进程内存里：**任何响应、日志、错误信息都不回显密码**（只有 `hasPass` 布尔）
- 访问令牌不在这个文件里：它是同目录的 `token` 文件，只能通过界面轮换或 `-rotate-token`

### GET /api/config

只读查看当前生效的连接信息，**不会**返回密码。

```json
{
  "source": "file",
  "configPath": "/config/qbitfm.json",
  "canWrite": true,
  "listen": "0.0.0.0:18099",
  "qbitUrl": "http://127.0.0.1:10001",
  "qbitUser": "admin",
  "hasPass": true,
  "pathMap": {"/vol2/1000/qbit": "/data/qbit"},
  "sessionTTL": "168h0m0s",
  "rotateGrace": "10m0s",
  "timeoutSeconds": 30,
  "logRotateDays": 7,
  "authMode": "account",
  "tokenEnabled": true,
  "configError": "",
  "readonlyReason": ""
}
```

| 字段 | 说明 |
|---|---|
| `source` | 恒为 `file`（配置文件）。环境变量来源已移除，这个字段只为兼容保留 |
| `canWrite` | 配置目录是否真的可写（`read_only: true` 容器没挂 `/config` 时为 `false`） |
| `listen` / `pathMap` / `sessionTTL` / `rotateGrace` / `timeoutSeconds` / `logRotateDays` | 配置文件里对应字段的当前生效值；`logRotateDays` 默认 7，范围 1..30 |
| `hasPass` | 是否已设置密码（密码本身不返回） |
| `authMode` | `account`（账号密码登录）或 `whitelist`（IP 白名单免登录） |
| `tokenEnabled` | 是否启用了访问令牌（令牌来自令牌文件，不在这里改） |
| `configError` | 配置文件解析问题的可读说明（空 = 正常） |
| `readonlyReason` | `canWrite=false` 时的可读原因，如 `/config 目录不存在` |

### GET /api/session

会话与令牌状态（**不返回令牌值**）。去环境变量改造后新增 `configError` / `configPath`：

```json
{
  "authed": true,
  "via": "cookie",
  "tokenEnabled": true,
  "configError": "",
  "configPath": "/config/qbitfm.json",
  "tokenSource": "file",
  "tokenSourceDesc": "令牌文件 /config/token",
  "tokenPath": "/config/token",
  "canRotate": true,
  "rotateBlockedReason": "",
  "tokenPrintCmd": "docker exec qbitfm /qbitfm -print-token",
  "rotateGraceSeconds": 600,
  "sessionSeconds": 604800,
  "version": "dev",
  "commit": "none"
}
```

| 字段 | 说明 |
|---|---|
| `tokenSource` | 只有三种：`file`（令牌文件）/ `temp`（未能落盘）/ `none`（鉴权未启用）。历史值 `env` 已彻底移除，会归一成 `none` |
| `configError` | 配置文件解析/读写问题的可读说明（空 = 正常）；坏 JSON、坏时长都从这里透出 |
| `canRotate` | 只有 `file` 来源为 `true`；其余情况看 `rotateBlockedReason` |

### POST /api/config/test

**只测试，不保存**。`Content-Type: application/json`：

```json
{"qbitUrl":"http://127.0.0.1:10001","qbitUser":"admin","qbitPass":"..."}
```

- `qbitPass` 为空字符串时**沿用当前密码**（界面上「已设置，留空表示不修改」），不会被当成空密码
- `"clearPass": true` 表示切回 IP 白名单：用户名与密码一起清空

成功：

```json
{"ok": true, "message": "连接成功", "version": "v5.3.1", "torrents": 3, "authMode": "account"}
```

失败**仍是 HTTP 200**（方便前端直接展示原因）：

```json
{"ok": false, "message": "qBittorrent 登录失败：用户名或密码不正确", "authMode": "account"}
```

只有参数非法（地址不是 `http://` / `https://`、缺 Host）才返回 `400`：

```json
{"error": "地址必须以 http:// 或 https:// 开头"}
```

### POST /api/pathmap/test

检查路径映射在本机是否成立（只做 `os.Stat`，**不保存配置、不记操作日志、不读取目录内容**）。

鉴权：与写操作同一套（`X-Token` / `Bearer`，或会话 Cookie + `X-Requested-With: qbitfm`）。方法只接受 `POST`（否则 405）。

`Content-Type: application/json`：

```json
{"pathMap": {"/vol1/1000/qbittorrent/downloads": "/downloads"}}
```

`pathMap` 省略（或 `null`）= 使用当前已保存的 `pathMap`；也接受配置文件里的数组写法（`["/local:/remote"]`）。

成功（HTTP 200）：

```json
{
  "entries": [
    {"local": "/vol1/1000/qbittorrent/downloads", "remote": "/downloads", "exists": true, "isDir": true}
  ],
  "samples": [
    {"savePath": "/downloads/x", "resolved": "/vol1/1000/qbittorrent/downloads/x", "exists": false}
  ],
  "topDirs": ["/vol1", "/vol2"]
}
```

| 字段 | 说明 |
|---|---|
| `entries` | 每条映射的本地路径检查结果（按本地路径排序）：`exists` 是否存在、`isDir` 是否目录 |
| `samples` | 最近一次巡检结果里的 `savePath`（去重、最多 3 个）按本次 `pathMap` 翻译后的演练结果：`resolved` 与实际 `exists`；没有缓存巡检结果时为 `[]` |
| `topDirs` | 本机根目录下能看到的目录（排除系统目录、最多 12 个），便于对齐挂载路径 |

请求体不是合法 JSON 时返回 400：

```json
{"error": "请求体不是合法 JSON"}
```

### POST /api/config

**保存并立即生效**（写文件 → 更新内存 → 清登录态 → 让 `/api/audit` 缓存失效 → 用新配置跑一次连通性测试）。
请求体与 `/api/config/test` 相同，另支持 `"clearPass": true`。
**所有字段都是可选的（部分更新）**：没出现的字段保持当前值，不会被清空——

- 只发 `listen` / `pathMap` / `sessionTTL` / `rotateGrace` / `timeoutSeconds` / `logRotateDays`：只改服务设置，qbit 三项与令牌相关状态原样不动
- 只发 `qbitUrl` / `qbitUser` / `qbitPass` / `clearPass`：只改连接信息，服务设置原样不动；`qbitPass` 传空串 = 不修改；`clearPass:true` = 用户名密码一起清空（切回 IP 白名单）
- 一个字段都没有（`{}` 或全是 `null`）→ 400 `{"error":"没有需要保存的字段"}`

成功：

```json
{"ok":1,"saved":true,"applied":true,"restartRequired":false,"listen":"0.0.0.0:18099",
 "test":{"ok":true,"message":"连接成功","version":"v5.3.1","torrents":3,"authMode":"account"}}
```

`pathMap` 支持对象或 `["/a:/b"]` 写法（每项一个 `本地路径:容器内路径`；旧的 `=` 分隔写法也兼容，可混用）。这些字段写进同一个配置文件：

- `pathMap` / `sessionTTL` / `rotateGrace` / `timeoutSeconds` / `logRotateDays` / qbit 连接 —— **立即生效**
- `listen` —— 写进文件，但**需要重启进程**才生效；此时响应 `restartRequired=true`（程序不会自己重启）

| 情况 | 状态码 | Body |
|---|---|---|
| 保存成功 | 200 | 见上（`test.ok=false` 时也照样保存成功，只是如实报告连不上） |
| 配置目录不可写 | 409 | `{"error":"配置目录不可写：/config 目录不存在"}` |
| 参数非法（URL） | 400 | `{"error":"地址必须以 http:// 或 https:// 开头"}` |
| 参数非法（listen/时长/超时） | 400 | `{"error":"listen=\"0.0.0.0\" 不是合法的 host:port（例如 0.0.0.0:18099）"}` 等；**校验失败时配置文件一个字节都不改** |
| 没有可保存的字段 | 400 | `{"error":"没有需要保存的字段"}` |
| 请求体不是 JSON | 400 | `{"error":"请求体不是合法 JSON"}` |
| 写盘失败 | 500 | `{"error":"写入配置文件失败：..."}` |
| 未鉴权 | 403 | `{"error":"token 无效"}` |

注意：

- **保存不因连通性测试失败而回滚**：宁可留下用户填的值（可以在界面上继续改），也不要把整份配置丢掉；响应里的 `test` 会如实反映结果
- **只有请求带上了 qbit 连接字段才会跑连通性测试**：只改服务设置时响应里的 `test` 是 `null`，保存也不会被 qBittorrent 连不上拖住
- **只有连接信息真的变了才清登录态**（换掉 Cookie Jar 并置 `loggedIn=false`），下一次请求用新账号重新登录；只改服务设置不影响正在用的 qbit 会话
- 保存成功后 `/api/audit` 的 60 秒缓存立即失效，下一次巡检即按新配置执行

### GET /api/config/export

导出当前生效配置（与 `GET /api/config` 回显一致）为 JSON 文件下载，换机器 / 重装后可交给导入接口恢复。
只读接口，登录态即可（`authOnly`，不要求 CSRF 头），不记操作日志；非 GET/HEAD 返回 405。

响应头：`Content-Type: application/json; charset=utf-8`、
`Content-Disposition: attachment; filename="qbitfm-config-YYYYMMDD-HHmm.json"`。

```json
{
  "app": "qbitfm",
  "kind": "config-export",
  "version": 1,
  "exportedAt": "2026-12-26T11:00:00+08:00",
  "config": {
    "listen": "0.0.0.0:18099",
    "qbitUrl": "http://127.0.0.1:10001",
    "qbitUser": "",
    "pathMap": {"/vol1/1000/qbittorrent/downloads": "/downloads"},
    "sessionTTL": "168h",
    "rotateGrace": "10m",
    "timeoutSeconds": 30,
    "logRotateDays": 7
  }
}
```

**导出文件绝不包含 qBittorrent 密码、访问令牌或 `hasPass` 等敏感字段**（即使当前配置已设置密码）；未鉴权 403。

### POST /api/config/import

导入上面这种导出文档（**只接受导出文档结构**，扁平的配置文件对象直接 400）。写操作（`authWrite`：会话 Cookie 需带 `X-Requested-With: qbitfm`，或 `X-Token`）；非 POST 返回 405。

校验规则与 `POST /api/config` 同一套（listen 格式、qbitUrl 格式、时长、`timeoutSeconds` 1..3600、`logRotateDays` 1..30、`pathMap` 解析）；**先全量校验再写盘**，任一项非法整份不生效（配置文件一个字节都不改）。

安全边界：

- 请求体任何层级出现 `qbitPass` / `token` / `hasPass` 等密码或令牌字段 → 直接 400，文案「导出文件不应包含密码或令牌，请勿导入此类文件」；**不允许通过导入设置密码**
- 未知字段一律 400，不做静默忽略；`config` 里 8 个字段缺任何一个 → 400「配置项缺失」
- `app`/`kind`/`version` 缺失或 `version != 1` → 400「不是 qbitFM 导出的配置文件」
- 导入不改动访问令牌文件，也**不改动原有 `qbitPass`**（保留当前密码）

成功响应 = 设置界面同款结构（`connView` 全部字段：`listen` / `qbitUrl` / `qbitUser` / `hasPass` / `pathMap` / `sessionTTL` / `rotateGrace` / `timeoutSeconds` / `logRotateDays` / `canWrite` …）+ `ok` / `saved` / `applied` / `restartRequired`：

```json
{"ok":1,"saved":true,"applied":true,"restartRequired":true,"listen":"0.0.0.0:18099",
 "qbitUrl":"http://127.0.0.1:10001","qbitUser":"","hasPass":true,"pathMap":{},
 "sessionTTL":"168h","rotateGrace":"10m","timeoutSeconds":30,"logRotateDays":7,
 "source":"file","configPath":"/config/qbitfm.json","canWrite":true,"authMode":"whitelist",
 "tokenEnabled":true,"configError":"","readonlyReason":"","listenLocked":false}
```

热字段（qbitUrl/qbitUser/pathMap/sessionTTL/rotateGrace/timeoutSeconds/logRotateDays）立即生效并写盘；`listen` 写盘后需重启进程才生效（`restartRequired=true`，同 `/api/config`）。

| 情况 | 状态码 | Body |
|---|---|---|
| 导入成功 | 200 | 见上 |
| 敏感字段 / 未知字段 / 缺字段 / 参数非法 / 文档标记不对 | 400 | `{"error":"..."}`；配置文件不变 |
| 配置目录不可写 | 409 | `{"error":"配置目录不可写：..."}` |
| 写盘失败 | 500 | `{"error":"写入配置文件失败：..."}` |
| 未鉴权 / 缺 CSRF 头 | 403 | `{"error":"token 无效"}` / CSRF 提示 |
| 非 POST | 405 | `{"error":"POST only"}` |

---

## GET /api/logs

返回最近 `days` 天（默认 7，允许 1..30，非法值 400）解析后的操作日志条目数组（`time` / `action` / `hash` / `name` / `ok` / `error`），含明文日志与按月归档；坏行跳过，不 500。需要鉴权；非 GET/HEAD 返回 405。界面「日志」弹窗用它展示近 7 天日志。

## GET /api/logs/download?days=1|15|30

下载指定时间窗的操作日志（`days` 只允许 `1` / `15` / `30`，缺省 30，其它值 400）：把 `<配置目录>/logs/` 与 `logs/archive/actions-YYYY-MM.zip` 中该时间窗内的条目合并成一个 zip 返回。需要鉴权（未鉴权 403 `{"error":"token 无效"}`，同现有 API）；非 GET/HEAD 返回 405。超过 30 天的日志会自动删除，不会被打包。

- 响应：`Content-Type: application/zip`，`Content-Disposition: attachment; filename="qbitfm-logs-YYYYMMDD.zip"`
- zip 内明文在根路径（`actions-YYYY-MM-DD.jsonl`），来自归档的条目带 `archive/` 前缀，保留原文件名
- 只按严格文件名规则挑选，不读取日志目录外的任何文件（无路径穿越面）；超出所选时间窗或超过 30 天的条目不会被打包

### 操作日志

所有写操作（`delete` / `recheck` / `fill` / `pause` / `resume`）会追加一条 JSONL（一行一个种子）：

```json
{"time":"2026-12-15T18:30:00+08:00","action":"delete","hash":"910070a3...","name":"HND-780-UC-LTX","ok":true}
```

- 失败时带 `"ok":false` 与脱敏后的 `error` 摘要
- 不记录读请求（登录、查询、巡检），**不记录令牌、qbit 密码、Cookie**
- 明文按天写入 `logs/actions-YYYY-MM-DD.jsonl`；超过 `logRotateDays`（默认 7）天后按自然月合并进 `logs/archive/actions-YYYY-MM.zip` 并删除明文；总保留 30 天
- 轮换时机：启动时、每小时一次、写日志时顺手幂等检查；日志目录不可写只影响日志本身，不影响主功能
