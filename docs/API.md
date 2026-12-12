# HTTP API 契约

基础路径：`http://<host>:<port>`。除 `/` 与 `/healthz` 外都需要令牌（若配置了 `TOKEN`）。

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
      "missingCount": 1,
      "missingBytes": 5990000000,
      "missingFiles": [
        { "path": "/vol2/1000/qbit/9kg/日本/HND-780-UC-LTX/x.mp4", "size": 5990000000 }
      ],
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
| `missingFiles` | 最多 200 条；`missingCount` 是真实缺失数量 |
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

## POST /api/torrents/recheck

触发 qBittorrent 重新校验（`/api/v2/torrents/recheck`，form 编码 `hashes=<h1|h2>`），用于「部分缺失」的种子补齐：校验后缺失文件会回到下载队列，但**不会自动开始下载**。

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

## 连接信息（v0.4.0+）

界面上的「设置」按钮就是这三个接口。配置优先级：**配置文件 > 环境变量**（`QBIT_URL` / `QBIT_USER` / `QBIT_PASS`）。
`TOKEN`（本工具的访问令牌）**只认环境变量**，不进配置文件、也不提供修改接口——避免改错把自己锁在门外。

配置文件默认路径 `/config/qbitfm.json`（`-config` / `CONFIG_FILE` 可改），格式：

```json
{"qbitUrl":"http://127.0.0.1:10001","qbitUser":"admin","qbitPass":"********"}
```

- 写入是**原子**的：先写 `<path>.tmp` 再 `rename`，权限固定 `0600`
- 密码只出现在磁盘文件与进程内存里：**任何响应、日志、错误信息都不回显密码**（只有 `hasPass` 布尔）

### GET /api/config

只读查看当前生效的连接信息，**不会**返回密码。

```json
{
  "source": "file",
  "configPath": "/config/qbitfm.json",
  "canWrite": true,
  "qbitUrl": "http://127.0.0.1:10001",
  "qbitUser": "admin",
  "hasPass": true,
  "authMode": "account",
  "tokenEnabled": true,
  "readonlyReason": ""
}
```

| 字段 | 说明 |
|---|---|
| `source` | `file`（配置文件生效）或 `env`（环境变量生效） |
| `canWrite` | 配置目录是否真的可写（`read_only: true` 容器没挂 `/config` 时为 `false`） |
| `hasPass` | 是否已设置密码（密码本身不返回） |
| `authMode` | `account`（账号密码登录）或 `whitelist`（IP 白名单免登录） |
| `tokenEnabled` | `TOKEN` 是否启用（只读展示，只能改环境变量） |
| `readonlyReason` | `canWrite=false` 时的可读原因，如 `/config 目录不存在` |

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

### POST /api/config

**保存并立即生效**（写文件 → 更新内存 → 清登录态 → 让 `/api/audit` 缓存失效 → 用新配置跑一次连通性测试）。
请求体与 `/api/config/test` 相同，另支持 `"clearPass": true`。

成功：

```json
{"ok":1,"saved":true,"applied":true,
 "test":{"ok":true,"message":"连接成功","version":"v5.3.1","torrents":3,"authMode":"account"}}
```

| 情况 | 状态码 | Body |
|---|---|---|
| 保存成功 | 200 | 见上（`test.ok=false` 时也照样保存成功，只是如实报告连不上） |
| 配置目录不可写 | 409 | `{"error":"配置目录不可写：/config 目录不存在"}` |
| 参数非法（URL） | 400 | `{"error":"地址必须以 http:// 或 https:// 开头"}` |
| 请求体不是 JSON | 400 | `{"error":"请求体不是合法 JSON"}` |
| 写盘失败 | 500 | `{"error":"写入配置文件失败：..."}` |
| 未鉴权 | 403 | `{"error":"token 无效"}` |

注意：

- **保存不因连通性测试失败而回滚**：宁可留下用户填的值（可以在界面上继续改），也不要把整份配置丢掉；响应里的 `test` 会如实反映结果
- 保存后**登录态会被清空**（换掉 Cookie Jar 并置 `loggedIn=false`），下一次请求用新账号重新登录
- 保存成功后 `/api/audit` 的 60 秒缓存立即失效，下一次巡检即按新配置执行
