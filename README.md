# qbit-audit · qBittorrent 文件一致性巡检

> 找出「磁盘文件已被删除、但种子还挂着」的僵尸任务，一键清理，避免数据被莫名其妙重下回来。

qBittorrent 不会主动扫描磁盘，飞牛影视/相册等应用删文件时也不会通知它。于是经常出现：文件已经删了，种子列表里却还显示 **100% 做种**——直到某天触发校验或放开下载，它又把几个 G 甚至几十 G 拖回来。

**qbit-audit** 用 qBittorrent WebUI API 拿到每个种子的文件清单，逐条 `stat` 真实文件，把结果分成「完好 / 部分缺失 / 整包缺失（僵尸）」三类，并在网页上一键删除僵尸种子。

![概览](docs/images/overview.png)

---

## 功能特性

- **一致性巡检**：种子清单 × 磁盘实际文件，逐文件比对，秒级完成（只 stat，不读内容）
- **三态分类**
  - `完好`：文件齐
  - `部分缺失`：如整季包少一集（注意：这种种子在 qbit 里会整体报错停种）
  - `整包缺失（僵尸）`：文件全没了，只剩空壳
- **缺失明细分层可见**：点「查看 N 个缺失文件」展开完整路径 + 体积，可一键复制全部路径（手风琴，同时只展开一个）
- **搜索**：按种子名 / 保存路径 / 内容路径 / 分类 / 缺失文件路径过滤，空格分隔多关键词（AND），关键词高亮
- **删除种子**：点击即弹确认框，**默认不删文件**；勾选「同时删除磁盘文件」才连文件一起删（勾选后选项块变红警示）
- **暂停 / 继续**：对「缺几个文件、以后想补」的种子做止血处理
- **重新校验并补齐（v0.2.0）**：在「部分缺失」行展开的缺失明细区里，二级入口一键触发 qBittorrent 重新校验，缺失文件会自动回到下载队列；「整包缺失」行给文案更重的「整包重下」。确认框写明总体积 / 缺失体积 / 占带宽与磁盘 IO / PT 计入下载量，**默认不自动开始下载**，一次最多 3 个（服务端强制）
- **只读挂载即可运行**：删文件行为由 qBittorrent 自己执行，本工具不需要写权限
- **单二进制 + 内嵌前端**：无 Node/Python 依赖，镜像 10MB 以内

| 预览 |
|---|
| ![缺失明细](docs/images/detail.png) |
| ![删除确认](docs/images/delete-modal.png) |
| ![重新校验（展开明细里的二级入口）](docs/images/recheck-detail.png) |
| ![重新校验确认框（写明代价）](docs/images/recheck-confirm.png) |

---

## 工作原理

```
       qBittorrent WebUI API                本地文件系统
                │                                │
   ① /api/v2/torrents/info                      │
      → hash / name / save_path / size / state  │
                │                                │
   ② /api/v2/torrents/files?hash=…              │
      → 文件相对路径 + 大小                      │
                │                                │
                └────────────┬───────────────────┘
                             ▼
        ③ 绝对路径 = 映射(save_path) + "/" + 相对路径
                             ▼
                      os.Stat(绝对路径)
                   ┌─────────┴─────────┐
              不存在 │                   │ 存在
                   ▼                   ▼
           记入缺失明细(路径+大小)      计入完好
                             ▼
              按缺失比例 → 完好 / 部分缺失 / 僵尸
```

关键点是 **路径拼接规则**：qbit 的 `save_path` 是分类目录（如 `/vol2/1000/qbit/电影`），文件清单里的 `name` 带种子自身文件夹（如 `僵尸大包.2023/b.mp4`），两者拼接才是真实路径。

更细的设计（并发、缓存、判定口径、失败模式、安全模型）见 [`docs/ARCHITECTURE.md`](docs/ARCHITECTURE.md)。

---

## 快速开始

### 方式一：Docker Compose（推荐）

```yaml
services:
  qbit-audit:
    image: qbit-audit:latest
    container_name: qbit-audit
    restart: unless-stopped
    network_mode: host          # 直接访问宿主机上的 qBittorrent WebUI
    environment:
      - LISTEN_ADDR=0.0.0.0:18099
      - QBIT_URL=http://127.0.0.1:10001
      - TOKEN=换成你自己的随机串
    volumes:
      - /vol2/1000/qbit:/vol2/1000/qbit:ro   # 必须与 qBittorrent 的保存路径一致
```

```bash
docker compose up -d
# 浏览器打开（token 用你配置的那个）
# http://<NAS-IP>:18099/?token=<TOKEN>
```

> **挂载路径必须和 qBittorrent 里的保存路径一致**。qbit 里是 `/vol2/1000/qbit/...`，容器里就必须能看到同一个绝对路径，否则所有种子都会误判成「整包缺失」。

如果容器内路径与 qbit 报告的不一致（例如想挂到 `/data`），用 `PATH_MAP` 转换：

```yaml
      - PATH_MAP=/vol2/1000/qbit=/data/qbit
```

### 方式二：直接跑二进制

```bash
make build        # 需要 Go 1.22+
./qbit-audit \
  -addr 0.0.0.0:18099 \
  -qbit http://127.0.0.1:10001 \
  -token "$(openssl rand -hex 16)"
```

### 方式三：本地开发（无 NAS 也能跑界面）

仓库自带假 qBittorrent API 与假文件，方便调 UI：

```bash
python3 mock/qbit_mock.py &          # 假 qbit，监听 18999（GET /__calls 可看写接口调用记录）
go run . -addr 127.0.0.1:28080 -qbit http://127.0.0.1:18999 \
         -token dev -pathmap /vol2/1000/qbit=/tmp/qbit-mock/vol2/1000/qbit
```

---

## 配置

启动参数或环境变量（参数优先）：

| 参数 | 环境变量 | 默认值 | 说明 |
|---|---|---|---|
| `-addr` | `LISTEN_ADDR` | `127.0.0.1:18080` | 监听地址，容器里通常设 `0.0.0.0:18099` |
| `-qbit` | `QBIT_URL` | `http://127.0.0.1:10001` | qBittorrent WebUI 地址 |
| `-token` | `TOKEN` | 空（不鉴权） | 访问令牌，强烈建议设置 |
| `-pathmap` | `PATH_MAP` | 空 | 路径映射，逗号分隔 `from=to`，可多组 |

鉴权支持三种携带方式：`?token=…`、请求头 `X-Token: …`、Cookie `token=…`。

---

## HTTP API

| 方法 | 路径 | 说明 |
|---|---|---|
| GET | `/` | 单页界面 |
| GET | `/healthz` | 健康检查，返回 `ok` |
| GET | `/api/audit` | 巡检结果（60 秒缓存）；`?refresh=1` 强制重扫 |
| POST | `/api/torrents/delete` | 删种子，form 参数 `hashes=a|b`、`deleteFiles=true|false` |
| POST | `/api/torrents/pause` | 暂停种子，form 参数 `hashes=…` |
| POST | `/api/torrents/resume` | 继续种子，form 参数 `hashes=…` |
| POST | `/api/torrents/recheck` | 重新校验（补齐），form 参数 `hashes=…`，一次最多 3 个，不自动继续 |

```bash
curl -s "http://127.0.0.1:18099/api/audit?refresh=1&token=$TOKEN" | jq '{total,ok,partial,zombie,zombieBytes}'
```

完整响应结构见 [`docs/API.md`](docs/API.md)。

---

## 安全说明

- 建议 **只监听内网**，或前置反代加 HTTPS 与身份验证
- 一定要设 `TOKEN`：这个界面能删种子，虽然默认不删文件，但仍属破坏性操作
- 容器只挂载 **只读** 数据卷：工具本身不做文件删除；`deleteFiles=true` 时是 qBittorrent 在自己进程权限下删文件
- 不要把带 token 的 URL 发到公共渠道

---

## 常见问题

**Q：为什么全部种子都显示「整包缺失」？**
路径没对上。检查容器里 `ls /vol2/1000/qbit` 是否有内容，以及是否与 qbit 保存路径完全一致；不一致就用 `PATH_MAP`。

**Q：qbit 的写接口为什么老是 400？**
qBittorrent 多数写接口只接受 `application/x-www-form-urlencoded`，传 JSON body 会直接 400。本项目已按 form 编码实现。

**Q：能发现「文件还在但内容损坏」吗？**
不能。本项目只判断文件是否存在；内容完整性要靠 qBittorrent 的重新校验（读全量数据，很慢）。

**Q：会不会自动删我的东西？**
不会。所有写操作必须由你在页面上点击并二次确认；`deleteFiles` 默认关闭。

---

## 目录结构

```
.
├── main.go                 # 服务端：qbit API 客户端 + 巡检 + 轻量 HTTP 路由
├── ui.html                 # 单页前端（内嵌进二进制）
├── mock/qbit_mock.py       # 本地开发用的假 qBittorrent API
├── Dockerfile              # 多阶段构建（从源码编译）
├── Dockerfile.runtime      # 以预编译静态二进制打包（离线/内网用）
├── docker-compose.yaml     # 示例编排
├── Makefile
├── docs/
│   ├── ARCHITECTURE.md     # 设计细节
│   ├── API.md              # 接口契约
│   ├── DEPLOY.md           # 部署与运维（Docker / systemd / 反代）
│   └── images/             # 截图
└── CHANGELOG.md
```

---

## Roadmap

- [x] **补齐 / 重新校验按钮**（v0.2.0 已实施，见 [docs/BACKLOG.md](docs/BACKLOG.md) B-001）
- [ ] 每日自动巡检 + 异常推送（Webhook / Telegram）
- [ ] 按目录聚合视图、按体积排序
- [ ] 导出 CSV / JSON 报告
- [ ] 发布到飞牛应用商店（准备清单见 `docs/DEPLOY.md`）

## License

MIT，见 [LICENSE](LICENSE)。
