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

`resolvePath` 只在配置了 `PATH_MAP` 时改写前缀（用于「容器内路径 ≠ qbit 报告路径」的场景，或本地开发用假目录）。

**这是最容易出错的环节**：路径对不上时，所有种子都会被判成「整包缺失」。所以界面上每行都显示 `保存于 <save_path>`，方便一眼核对。

---

## 5. 分类口径

| severity | 条件 | 界面 | 处置建议 |
|---|---|---|---|
| `ok` | 缺失 0 | 完好 | 无需操作 |
| `partial` | 0 < 缺失 < 总数 | 部分缺失 | 想保留就暂停；不想留就删种子（可连文件） |
| `zombie` | 缺失 == 总数 | 整包缺失 | 直接删种子 |
| `unknown` | 拿不到文件清单 | 无法判断 | 稍后重试 |

排序：僵尸 → 部分缺失 → 无法判断 → 完好；同级别按缺失体积降序。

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

- **鉴权**：`TOKEN` 为空则完全不校验（仅适合本机调试）。设置后支持 `?token=`、`X-Token`、Cookie 三种携带方式；不带或错误返回 403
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
