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
| `severity` | `ok` / `partial` / `zombie` / `unknown` |
| `missingFiles` | 最多 200 条；`missingCount` 是真实缺失数量 |
| `error` | 非空表示整体失败（例如连不上 qbit），此时 `items` 为空 |

---

## POST /api/torrents/delete

`Content-Type: application/x-www-form-urlencoded`

| 参数 | 必填 | 说明 |
|---|---|---|
| `hashes` | 是 | 多个用 `|` 分隔 |
| `deleteFiles` | 否 | `true` 时连磁盘文件一起删；默认 `false` |

```bash
curl -X POST 'http://127.0.0.1:18099/api/torrents/delete?token=xxx' \
  -d 'hashes=hash1|hash2&deleteFiles=false'
```

成功：`{"ok":"1"}`；失败：`502` + `{"error":"..."}`。

---

## POST /api/torrents/pause · POST /api/torrents/resume

参数：`hashes`（`|` 分隔）。分别对应 qbit 的 `torrents/stop` 与 `torrents/start`。
