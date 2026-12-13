# 架构与设计细节

## 1. 目标与非目标

**目标**

- 回答一个问题：qBittorrent 里每个种子的数据，磁盘上还在不在
- 给出可操作的处置入口（删种子 / 暂停 / 继续）
- 零依赖部署：单二进制、无数据库、无外部服务

**非目标**

- 不做内容完整性校验（那是 `recheck` 的活，要读全量数据）
- 不做自动处置（不由程序自行删种子）
- 不替代 qBittorrent 的界面：它只补上「文件是否还在」这一个盲区

---

## 2. 数据来源

只依赖两个只读接口：

### `GET /api/v2/torrents/info`

一次拿全量种子。用到字段：

| 字段 | 用途 |
|---|---|
| `hash` | 唯一标识，后续查文件、删除/暂停都用它 |
| `name` | 列表展示（**种子名**，不是文件名） |
| `save_path` | 拼接绝对路径的根 |
| `state` | 展示 + 决定按钮显示「暂停」还是「继续」 |
| `progress` / `size` | 展示与体积统计 |
| `content_path` | 保留字段，当前仅用于搜索 |
| `category` | 展示与搜索 |

### `GET /api/v2/torrents/files?hash=<hash>`

返回该种子的文件数组：`name`（相对 `save_path` 的路径，含种子文件夹名）、`size`、`progress`。

---

## 2.1 qBittorrent 鉴权与重登（账号密码模式，v0.3.0+）

默认情况下工具按「**IP 白名单免登录**」访问 WebUI：不登录、不带 Cookie，请求能否被接受完全取决于 qbit 的 `WebUI\AuthSubnetWhitelist` 配置。

一旦配置文件里填了 `qbitUser` / `qbitPass`，就切换成**账号密码模式**：先登录拿 SID，之后每个请求都带 SID；SID 失效时自动重登并重放。
（配置只有一个来源：配置文件 `-config`；程序不读取任何环境变量。）

### 登录请求

```http
POST {qbitUrl}/api/v2/auth/login
Content-Type: application/x-www-form-urlencoded
Referer: {qbitUrl}

username=<qbitUser>&password=<qbitPass>
```

细节：

- **`Referer` 必须带**：qBittorrent 用它做 CSRF 防护，缺省会被拒（其它 `/api/v2/*` 请求同样会带）
- **form 编码**：与写接口一样，不接受 JSON body
- **成功**返回纯文本 `Ok.`，SID 通过 `Set-Cookie: SID=…` 下发
- SID 存在进程内共享的 `net/http/cookiejar` 里（所有请求复用同一个 `http.Client`），所以一次巡检只需要一次登录
- **失败**返回 `Fails.`（账号密码错）；连续失败会返回 `Your IP has been banned`
- 登录过程用互斥锁串行化：并发拉文件清单时不会同时发多个登录请求（qbit 对密集登录会封 IP）

### 重登策略

| 场景 | 行为 |
|---|---|
| 任意请求前 | `ensureLogin`：尚未登录成功过就先登录；白名单模式下是空操作 |
| 收到 **401 / 403** | 清空登录态 → 立即重登 → **重放原请求一次** |
| 重登后仍 401 / 403 | 直接返回错误，不再重试（避免死循环打爆 qbit） |
| 未配置 `qbitUser` | 完全跳过登录逻辑，401/403 原样上抛——这时该去查白名单 |

重放对 GET 和 POST 都覆盖：请求体在代码里以字节切片保存、每次尝试都重新构造 reader，所以不会出现「body 已被读空」。qbit 的写接口（`delete` / `stop` / `start` / `recheck`）语义上是幂等的「设置目标状态」，重放一次不会产生额外副作用。

### 失败文案分级

排查时先看日志/响应里的文案，基本能定位到哪一层：

| 情况 | 返回的文案 | 通常原因 |
|---|---|---|
| 连不上 | `连接 qBittorrent 失败：…` | 地址/端口错、qbit 没起、容器网络不通 |
| HTTP 状态非 200 | `qBittorrent 登录失败：HTTP N（可能是地址或 WebUI 端口不对）` | 打到了别的服务，或端口写错 |
| 响应体 `Fails.` | `qBittorrent 登录失败：用户名或密码不正确` | 密码错；也常见于只配了 user 没配 pass |
| 响应体含 `banned` | `…来源 IP 已被封禁（多次失败触发）…` | 连续登录失败触发 qbit 的 IP 封禁，需换 IP 或在 qbit 里解除 |
| 未配账号时的 401/403 | `qbit /api/v2/… -> HTTP 401` / `403` | 白名单没放行来源 IP |

凭据只存在于进程内存：不写盘、不进日志。启动日志只打印 `qbit-auth=账号密码` 或 `qbit-auth=IP 白名单`。

---

## 3. 巡检流水线

```
list torrents ──► 每个种子并发拉 files（信号量 8）──► stat 每个文件
                                                            │
                                              有缺失 ──► 记录明细(最多 200 条)
                                                            ▼
                                      汇总分类 + 排序 ──► JSON
```

要点：

- **并发 8**：217 个种子串行约十几秒，并发后 1–2 秒（瓶颈变成 qbit 自身响应）
- **只 stat 不读**：不消耗磁盘带宽，不影响做种；代价是无法判断内容是否损坏
- **明细上限 200/种子**：整季包可能几百个文件，全部回传会让响应暴涨；超出部分只在 `missingCount` 里体现
- **单种子失败隔离**：某个种子拉不到文件清单（元数据未就绪等）标为 `unknown`，不影响其它种子
- **缓存 60 秒**：`GET /api/audit` 默认返回缓存；`?refresh=1` 强制重扫。写操作成功后主动失效缓存，前端自动重扫

---

## 4. 路径解析

```
绝对路径 = resolvePath(save_path) + "/" + file.name
```

`resolvePath` 只在配置了 `pathMap` 时改写前缀（用于「容器内路径 ≠ qbit 报告路径」的场景，或本地开发用假目录）。

**这是最容易出错的环节**：路径对不上时，所有种子都会被判成「整包缺失」。所以界面上每行都显示 `保存于 <save_path>`，方便一眼核对。

---

## 5. 分类口径

| severity | 条件 | 界面 | 处置建议 |
|---|---|---|---|
| `ok` | 缺失 0 | 完好 | 无需操作 |
| `incomplete` | `progress < 0.999` 且 `state` 不以 `paused` / `stopped` 开头 | 未下完 | 等它下完；不提供处置入口 |
| `partial` | 0 < 缺失 < 总数 | 部分缺失 | 想保留就暂停；不想留就删种子（可连文件） |
| `zombie` | 缺失 == 总数 | 整包缺失 | 直接删种子 |
| `unknown` | 拿不到文件清单，或清单为空 | 无法判断 | 稍后重试 |

判定有**严格先后顺序**（与 `main.go` 一致）：

```
拿不到清单 / 清单为空      → unknown
缺失 0                    → ok
progress < 0.999 且未暂停  → incomplete
缺失 == 总数               → zombie
其余                      → partial
```

所以「还在下载、文件又全不在磁盘」的种子会被判成 `incomplete` 而不是 `zombie`——下载中的种子本来就可能文件还没落地，报缺失是纯噪声。已 `paused*` / `stopped*` 的种子不享受这条豁免，会照常落入 `zombie`。

排序：整包缺失 → 部分缺失 → 无法判断 → 未下完 → 完好；同级别按缺失体积降序。

---

## 6. 写操作

| 动作 | 本服务接口 | 转发到 qbit |
|---|---|---|
| 删种子 | `POST /api/torrents/delete` | `POST /api/v2/torrents/delete`（`hashes`、`deleteFiles`） |
| 暂停 | `POST /api/torrents/pause` | `POST /api/v2/torrents/stop` |
| 继续 | `POST /api/torrents/resume` | `POST /api/v2/torrents/start` |

**所有写请求必须是 `application/x-www-form-urlencoded`**。用 JSON body 调 qBittorrent 的写接口会直接返回 `400 Bad Request`，且响应体为空——排查时很容易误以为是路径或参数问题。

多个 hash 用 `|` 连接，例如 `hashes=aaa|bbb|ccc`。

---

## 7. 安全模型

- **鉴权**：令牌来自令牌文件（首启自动生成），支持 `X-Token` / `Bearer` / 会话 Cookie；`?token=` 只做浏览器一次性引导。不带或错误返回 403
- **最小权限**：容器只需对数据目录有 `stat` 权限；推荐的 `:ro` 挂载保证本工具永远写不了文件
- **失败即拒绝**：写操作转发失败返回 502 并带回 qbit 的错误信息，前端弹 toast；不会「假装成功」
- **无可执行面**：前端不 eval 任何服务端数据；所有文本经 `escapeHtml` 转义后再插入 DOM

---

## 8. 已知限制

1. 只判断存在性，不判断内容一致性
2. 没有定时任务：想自动化需要在外部加 cron / systemd timer 调 `/api/audit?refresh=1`
3. 假定 qBittorrent WebUI 5.x 的 API 语义（4.x 大部分兼容，但 `torrents/stop|start` 在旧版本叫 `pause|resume`）
4. 大量种子（>2000）时首次扫描会明显变慢，可以考虑分页或加索引缓存

---

## 9. 可扩展点

- **定时巡检 + 推送**：`/api/audit` 的输出足够精简，外部脚本 `jq` 一下就能生成告警
- **批量策略**：例如「僵尸超过 N 天自动暂停」——建议做成外部策略而不是内置，避免误伤
- **多下载器**：把 `qbitGet/qbitPost` 抽象成 interface，即可接 Transmission/qBittorrent 之外的实现
