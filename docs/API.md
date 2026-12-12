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
