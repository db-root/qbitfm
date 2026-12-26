# qbitfm · qbitFM · 文件校验工具

<p align="center"><img src="docs/brand/logo-lockup.png" alt="qbitFM" width="520"></p>


> 找出「磁盘文件已被删除、但种子还挂着」的僵尸任务，一键清理，避免数据被莫名其妙重下回来。

qBittorrent 不会主动扫描磁盘，飞牛影视/相册等应用删文件时也不会通知它。于是经常出现：文件已经删了，种子列表里却还显示 **100% 做种**——直到某天触发校验或放开下载，它又把几个 G 甚至几十 G 拖回来。

**qbitfm** 用 qBittorrent WebUI API 拿到每个种子的文件清单，逐条 `stat` 真实文件，把结果分成「完好 / 部分缺失 / 整包缺失（僵尸）」三类（仍在下载中的种子单独标为「未下完」，不误报），并在网页上一键删除僵尸种子。

![概览](docs/screenshots/desktop/01-overview.png)

---

## 为什么做这个

我用 qBittorrent 在 NAS 上做种，影视/相册这类应用删文件时**不会通知 qBittorrent**。于是隔一阵就会踩同一个坑：

- 文件早就删了，种子列表里还理直气壮显示 **100% 做种**；
- 哪天真去校验、或者手滑点了「继续」，它又把几个 G 甚至几百 G 拖回来；
- 种子一多（我这边 200+），想手动核对根本不可能——要一个个开种子、看保存路径、再去 `ls` 目录；
- 直接全量校验一遍？读全量数据、占磁盘 IO，PT 站还算下载量。

所以这个项目的目标很窄：**用最快、最安全的方式回答一个问题——「哪些种子在磁盘上已经没有文件了？」**

- **快**：只 `stat` 元数据，不读内容，200+ 种子秒级；
- **准**：把「正在下载」单独分类，不会把没下完的种子误报成缺失；
- **安全**：默认只看不改；删除种子默认不删文件；补齐/强制校验都写明代价、要二次确认；
- **省事**：单二进制 + 内嵌前端，零外部依赖，只读挂载就能跑，不采集任何数据。

> 它不替代 qBittorrent，只补上它不做的那件事：**磁盘现状对账**。

---

## 功能特性

- **一致性巡检**：种子清单 × 磁盘实际文件，逐文件比对，秒级完成（只 stat，不读内容）
- **四态分类**
  - `完好`：文件齐
  - `部分缺失`：如整季包少一集（注意：这种种子在 qbit 里会整体报错停种）
  - `整包缺失（僵尸）`：文件全没了，只剩空壳
  - `未下完`：`progress < 0.999` 且未暂停，本来就缺文件，不参与「缺失」统计（判定口径见[工作原理](#工作原理)）
- **缺失明细分层可见**：点「查看 N 个缺失文件」展开完整路径 + 体积，可一键复制全部路径（手风琴，同时只展开一个）
- **搜索**：按种子名 / 保存路径 / 内容路径 / 分类 / 缺失文件路径过滤，空格分隔多关键词（AND），关键词高亮
- **列宽可拖拽 + 列排序（v0.6.0）**：表头右侧 6px 手柄按住左右拖即可调列宽（双击恢复默认，宽度存 `localStorage` 刷新后保持，各列有最小宽度；列总宽超出时表格横向滚动，页面不会被撑破）；「状态 / 名称 / 分类 / 体积 / 缺失」五列可点表头排序，循环 **升序 → 降序 → 默认顺序**，表头用 ▲/▼ 与 `aria-sort` 标注方向；排序作用在筛选后的结果上，展开中的明细行跟着主行走
- **删除种子**：点击即弹确认框，**默认不删文件**；勾选「同时删除磁盘文件」才连文件一起删（勾选后选项块变红警示）
- **导出种子（.torrent）**：勾选一个或多个种子，从「导出 → 导出种子」把 `.torrent` 文件下载下来（多个打包成 zip），删了文件也能保留种子存档
- **暂停 / 继续**：对「缺几个文件、以后想补」的种子做止血处理
- **完整补齐（v0.5.0）**：在「部分缺失」行展开的明细区里一键「重新校验并补齐」——先把被设为「不下载」的文件恢复成正常优先级，再让 qBittorrent 全量校验，然后**开始下载缺失的文件**（只补缺的，不重下整个包）；「整包缺失」行给文案更重的「整包重下」。确认框写明总体积 / 缺失体积 / 会占带宽与磁盘 IO / PT 计入下载量，一次最多 3 个（服务端强制）
- **强制校验（v0.5.0）**：「完好 / 未下完 / 无法判断」的行也能对单个种子跑一次真校验，**只校验、不下载**，用来发现「文件在、内容被损坏或被顶替」（巡检只 stat，抓不到这类问题）
- **已禁用文件可见（v0.5.0）**：行上黄色标签「已禁用 N 个文件」提示该种子有文件在 qBittorrent 里被设为「不下载」；点「重新校验并补齐」会自动全部恢复
- **界面里改连接信息（v0.4.0）**：顶栏「设置」里查看 / 测试 / 修改 qBittorrent 地址、用户名、密码（以及监听地址、路径映射、TTL），保存**立即生效**（改 `listen` 需重启进程）；密码只存进权限 `0600` 的配置文件，任何接口与日志都不回显
- **明暗主题与中英文界面（v0.7.0）**：默认跟随系统深浅色，一键切换并记忆；界面支持 中/EN 切换（表头、统计卡、弹窗、提示全覆盖），切换不丢筛选/展开/排序/列宽
- **只读挂载即可运行**：删文件行为由 qBittorrent 自己执行，本工具不需要写权限
- **单二进制 + 内嵌前端**：无 Node/Python 依赖，镜像 10MB 以内

| 预览 |
|---|
| ![概览（顶部统计卡 + 筛选条 + 种子列表）](docs/screenshots/desktop/01-overview.png) |
| ![缺失明细（文件路径 + 大小、大小异常明细、行内操作）](docs/screenshots/desktop/02-missing-detail.png) |
| ![按目录聚合（种子数 / 总体积 / 各状态数 / 缺失体积）](docs/screenshots/desktop/03-by-directory.png) |
| ![连接设置（qBittorrent 连接、路径映射、配置备份）](docs/screenshots/desktop/04-settings.png) |
| ![路径不匹配引导（缺失保存路径 + 本机可见目录）](docs/screenshots/desktop/05-path-guide.png) |

> 以上为桌面端（1920×1080）。平板（1600×1200）与手机（750×1624）每个场景各一张，见 [docs/screenshots](docs/screenshots) 下的 `tablet/`、`mobile/`。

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

### 一次巡检的完整时序

```
GET /api/v2/torrents/info                  # ① 一次拿全部种子
  └─ 每个种子并发 GET /api/v2/torrents/files?hash=…
       并发度 8，单种子 15s 超时            # ② 拿到文件清单（相对路径 + 大小）
       └─ 绝对路径 = resolvePath(save_path) + "/" + name
            └─ os.Stat(绝对路径)           # ③ 只做 stat，不读内容
                 └─ 归类 severity → 汇总 + 排序 → JSON
```

- **并发 8**：串行几百个种子要十几秒，并发后 1–2 秒（瓶颈转移到 qbit 自身响应）
- **单种子 15 秒超时**：某个种子拉文件清单卡住就标 `unknown`，不拖累整轮巡检
- **只 stat 不读**：不占磁盘带宽、不影响做种；代价是判断不了内容是否损坏
- **明细上限 200 条/种子**：整季包可能几百个文件，全量回传会让响应暴涨；超出部分只体现在 `missingCount`
- **整轮上限 3 分钟**：`GET /api/audit` 的请求上下文超时；种子上万时可能超时，此时请缩小挂载范围

### 结果缓存

`GET /api/audit` 默认返回 **60 秒内**的缓存结果，避免前端反复刷新就打爆 qbit；`?refresh=1` 强制重扫。删除/暂停/继续/补齐/强制校验成功后，服务端会主动让缓存失效，前端随后自动重扫。

### 判定口径（按 `main.go` 的真实判定顺序）

| severity | 界面文案 | 条件 | 说明 |
|---|---|---|---|
| `unknown` | 无法判断 | 拉文件清单失败，或清单为空 | 元数据未就绪 / 该种子没有文件；先跳过，稍后重试 |
| `ok` | 完好 | 缺失 0 个 | 无需操作 |
| `incomplete` | 未下完 | `progress < 0.999` 且 `state` **不是** `paused*` / `stopped*` | 还在下载中，本来就缺文件；**不计入缺失统计**（但展开明细仍能看到缺了哪些），否则每个正在下的种子都会被误判 |
| `zombie` | 整包缺失 | 缺失数 == 文件总数 | 空壳，建议删除种子 |
| `partial` | 部分缺失 | 其余情况（0 < 缺失 < 总数） | 想留就暂停，不想留就删（可连文件） |

注意判定**有先后**：先把「无缺失」判成 `ok`，再判「未下完」，然后才判「整包缺失」。所以一个仍在下载（`progress < 0.999`）但文件全不在的种子会显示「未下完」而不是「整包缺失」——这是刻意的，下载中的种子本来就可能文件还没落地。已经 `paused*` / `stopped*` 的种子不享受这条豁免，缺全部文件就老老实实算 `zombie`。

列表排序：整包缺失 → 部分缺失 → 无法判断 → 未下完 → 完好；同级别按缺失体积降序。

更细的设计（并发、缓存、失败模式、安全模型）见 [`docs/ARCHITECTURE.md`](docs/ARCHITECTURE.md)。

---

## qBittorrent 侧准备

qbitfm 只通过 **qBittorrent WebUI API** 与 qbit 对话，所以第一步是让工具「合法地读到」WebUI。两种方式，**推荐方式 A**。

### 方式 A：IP 白名单免登录（推荐，最省事）

打开 qBittorrent：`设置 → Web UI`（Options → Web UI），勾选「跳过认证」类选项：

- **「跳过本地主机上客户端的认证」**（Bypass authentication for clients on localhost）
- **「跳过指定 IP 子网的认证」**（Bypass authentication for clients in whitelisted IP subnets），在下方的文本框里填**工具所在容器/主机的来源 IP 段**

要填的是 **qbit 眼里请求来自哪个 IP**，不是工具自己以为的地址：

| 工具跑在哪 | 白名单该填 |
|---|---|
| 与 qbit 同一台机器、`network_mode: host` | `127.0.0.1/32`（host 网络下请求确实来自本机） |
| 独立容器（bridge 网络） | 容器的出口网段，通常是 Docker 网桥，如 `172.17.0.0/16`、`172.18.0.0/16` |
| 另一台设备 | 该设备的局域网 IP，如 `192.168.1.0/24`；走 Tailscale 时填 `100.64.0.0/10` |

> **最容易踩的坑**：配置文件里写 `"qbitUrl": "http://127.0.0.1:10001"`，但容器不是 host 网络——容器里的 `127.0.0.1` 是容器自己，请求根本到不了 qbit，白名单里的 `127.0.0.1` 也不会生效。这种组合要么改成 `network_mode: host`，要么把 `qbitUrl` 写成宿主的局域网 / Tailscale IP（如 `http://<QBIT-IP>:10001`），并把该 IP 段加进白名单。

免登录模式的好处：配置里不存密码，qbit 侧也不用加账号。代价是白名单一改就失效，且默认「同网段即可读」——**只在内网/可信网段这么用**。

### 方式 B：账号密码（v0.3.0 起）

跨网段、跨机器，或者不想开白名单时用。在配置文件的 `qbitUser` / `qbitPass` 里填上即可（配置文件是唯一来源，没有环境变量）：

```json
{
  "qbitUser": "qbitfm",
  "qbitPass": "换成你的密码"
}
```

工具会先 `POST /api/v2/auth/login` 换取 SID Cookie，之后所有请求都带着它；遇到 401/403（SID 过期、qbit 重启过）会**自动清空登录态、重新登录一次、再重放原请求**，不需要你手动干预。

建议在 qbit 里**为本工具单独建一个账号**：qBittorrent 的 WebUI 账号目前没有细粒度只读权限，但独立账号至少能做到「随时单独吊销、不影响你自己的登录」，也方便从访问日志里区分来源。

> 两个必须成对配置：只填 `qbitUser` 不填 `qbitPass` 时，启动日志会打印警告，巡检会直接失败（登录不通过）。

### WebUI 端口

qBittorrent WebUI 默认端口是 **8080**；本项目示例统一用 **10001**（qbittorrent-nox 自定义端口的常见值）。你改过 qbit 的 WebUI 端口，就要同步改配置文件里的 `qbitUrl`：

```json
{ "qbitUrl": "http://127.0.0.1:8080" }
```

在**工具所在的容器/主机里**（不是你自己电脑上）验证连通性：

```bash
curl -s -o /dev/null -w '%{http_code}\n' http://127.0.0.1:10001/api/v2/app/version
# 200 = 通（白名单生效，或该实例没开鉴权）
# 403 = 网络通但未授权：白名单没放行 / 需要账号密码
# 000 = 连不上：地址或端口写错、qbit 没起、防火墙拦截
```

---

## 快速开始

### 方式一：Docker Compose（推荐）

没有 `environment` 段：qbitfm **不读任何环境变量**，配置全在挂载进去的配置文件里。

```yaml
services:
  qbitfm:
    image: bin12121/qbitfm:latest   # Docker Hub，amd64/arm64 多架构
    container_name: qbitfm
    restart: unless-stopped
    network_mode: host          # 直接访问宿主机上的 qBittorrent WebUI
    volumes:
      # 推荐挂整个存储卷（只读）：qBittorrent 报什么绝对路径，容器里都对得上
      # 只挂单个下载目录也行，但必须与 qbit 里显示的路径一字不差
      - /vol2:/vol2:ro
      - ./config:/config                     # 配置文件 + 令牌文件都在这里（首次启动自动生成）
```

```bash
docker compose up -d
# 或不用 compose：docker run -d --name qbitfm --network host \
#   -v /vol2/1000/qbit:/vol2/1000/qbit:ro -v ./config:/config --read-only \
#   --security-opt no-new-privileges:true bin12121/qbitfm:latest
# 首次启动会自动生成 ./config/qbitfm.json（0600）与 ./config/token（0600）
# 把 qbitUrl / qbitUser / qbitPass 填进 ./config/qbitfm.json，然后重启容器
docker compose restart qbitfm
# 取令牌 + 用「一次性引导」地址打开（校验成功后 302 到不带令牌的 /）
docker exec qbitfm /qbitfm -print-token
# http://<NAS-IP>:18099/?token=<上面的令牌>
# 之后直接开 http://<NAS-IP>:18099/ 即可（会话 Cookie 已生效）
```

> 容器内默认用 `-config /config/qbitfm.json`（镜像 ENTRYPOINT 已带上），监听地址写在配置文件的 `listen` 里（首次生成的默认值是 `0.0.0.0:18099`，容器内可直接访问）。

> **挂载路径必须和 qBittorrent 里的保存路径一致**。qbit 里是 `/vol2/1000/qbit/...`，容器里就必须能看到同一个绝对路径，否则所有种子都会误判成「整包缺失」。
>
> 所以最省事的做法是**挂父目录**（`- /vol2:/vol2:ro`）：qbit 里有几个下载目录都能覆盖，不用逐个加。只挂 `/vol2/1000/qbit` 的话，qbit 里存在别处的种子（比如 `/vol2/1000/downloads`）就会被误判。

如果 qBittorrent 上报的路径和 qbitFM 本机看到的路径不一致（例如 qbit 在容器里把下载目录挂成 `/downloads`，而 qbitFM 在宿主机上看到的是 `/vol1/1000/qbittorrent/downloads`），用配置文件里的 `pathMap` 转换。写法和 docker-compose 的卷挂载一致：**本地路径:容器内（qBittorrent 上报的）路径**：

```json
{ "pathMap": {"/vol1/1000/qbittorrent/downloads": "/downloads"} }
```

> 0.8.6 及以前版本的方向是反的（qBit 路径 → 本地路径），旧配置会自动识别并兼容。

### 方式二：直接跑二进制

```bash
make build        # 需要 Go 1.22+
./qbitfm -config ~/.config/qbitfm/config.json
# 首次启动会自动生成该配置文件（0600）与 token（0600），按需改 qbitUrl / listen 后重启
```

启动参数只有四个：`-config`（配置文件路径）、`-version`、`-print-token`、`-rotate-token`。其余全部在配置文件里。

### 方式三：本地开发（无 NAS 也能跑界面）

仓库自带假 qBittorrent API 与假文件，方便调 UI：

```bash
python3 mock/qbit_mock.py &          # 假 qbit，监听 18999（GET /__calls 可看写接口调用记录）
cat > /tmp/qbitfm-dev.json <<'JSON'
{
  "listen": "127.0.0.1:28080",
  "qbitUrl": "http://127.0.0.1:18999",
  "pathMap": {"/tmp/qbit-mock/vol2/1000/qbit": "/vol2/1000/qbit"}
}
JSON
go run . -config /tmp/qbitfm-dev.json
```

---

## 配置

**配置只有一个来源：配置文件。** 程序不读取任何环境变量；启动参数只有四个 CLI 开关：

| 参数 | 说明 |
|---|---|
| `-config` | 配置文件路径。默认按环境自适应：容器内 `/config/qbitfm.json`、二进制 `~/.config/qbitfm/config.json`、兜底 `/etc/qbitfm/config.json` |
| `-print-token` | 打印当前访问令牌（读令牌文件）后退出 |
| `-rotate-token` | 生成新令牌并写入令牌文件后退出（重启服务后生效） |
| `-version` | 打印版本与构建信息后退出 |

### 配置文件（唯一来源）

```json
{ "listen": "0.0.0.0:18099", "qbitUrl": "http://127.0.0.1:10001", "qbitUser": "", "qbitPass": "", "pathMap": {"/vol1/1000/qbittorrent/downloads": "/downloads"}, "sessionTTL": "168h", "rotateGrace": "10m", "timeoutSeconds": 30, "logRotateDays": 7 }
```

| 字段 | 默认值 | 说明 |
|---|---|---|
| `listen` | 容器内 `0.0.0.0:18099`，二进制 `127.0.0.1:18080` | 监听地址（按是否容器自适应，配置文件写了就以它为准）。**改完需要重启进程才生效** |
| `qbitUrl` | `http://127.0.0.1:10001` | qBittorrent WebUI 地址 |
| `qbitUser` | 空（＝IP 白名单模式） | qBittorrent WebUI 用户名；填了就走账号密码登录 |
| `qbitPass` | 空 | qBittorrent WebUI 密码，与 `qbitUser` 成对使用 |
| `pathMap` | `{}` | 路径映射对象 `{"本地路径": "容器内路径"}`（与 docker-compose 挂载一致；旧版反向写法自动兼容）；也兼容字符串数组 `["本地路径:容器内路径"]`（旧的 `=` 写法仍接受） |
| `sessionTTL` | `168h` | 会话 Cookie 有效期 |
| `rotateGrace` | `10m` | 旧令牌轮换后的宽限期 |
| `timeoutSeconds` | `30` | 访问 qBittorrent 的单请求超时（秒） |
| `logRotateDays` | `7` | 操作日志明文保留天数（1–30）；更早的按自然月压缩进 `logs/archive/actions-YYYY-MM.zip`，总保留 30 天 |

- 全部字段可省略；省略即用内置默认值。
- 首次启动若文件不存在，**程序会自动创建一份带默认值的配置文件**（权限 `0600`），qbit 连接随后就写在里面。
- 文件解析失败时**不阻断启动**：按默认值起来，同时把原因写进启动日志与界面的「配置文件有问题」提示（`/api/session` 的 `configError`）。
- 未知字段会被忽略，但启动日志会提示一句，方便发现拼写错误。

> `qbitUser` 与 `qbitPass` **必须成对配置**：只配 user 不配 pass，登录会失败（启动日志会告警）。两者都留空时按「IP 白名单免登录」访问，详见 [qBittorrent 侧准备](#qbittorrent-侧准备)。

### 访问令牌（只来自令牌文件）

- 令牌文件固定是 **配置文件同目录下的 `token`**（权限 `0600`）：`/config/qbitfm.json` → `/config/token`。
- 文件不存在时启动会自动生成一个 32 位随机令牌并写入；重启/升级复用同一个，书签不会失效。
- 目录不可写（只读容器没挂 `/config`）时令牌只在本次运行生效，日志会明确警告。</br>需要固定令牌就把配置文件放到可写目录，别用环境变量——**没有 `TOKEN` 这个入口了**。

> **备份 = 备份 `config/` 目录**：qbit 地址、账号、密码、路径映射、令牌全在里面。

### 从 0.8.0 及更早版本迁移

老部署的配置在环境变量里（`TOKEN` / `QBIT_URL` / `QBIT_USER` / `QBIT_PASS` / `LISTEN_ADDR` / `PATH_MAP` / `CONFIG_FILE`），新版**一个都不读**。升级按下面三步做，值不会丢：

1. **把旧值一次性写进配置文件**（路径就是老部署的 `CONFIG_FILE`，没设过就是 `/config/qbitfm.json`）：

   ```bash
   # Docker 老部署：把下面这份写进宿主机的 ./config/qbitfm.json（0600）
   cat > config/qbitfm.json <<'JSON'
   {
     "listen": "0.0.0.0:18099",
     "qbitUrl": "http://<QBIT-IP>:10001",
     "qbitUser": "qbitfm",
     "qbitPass": "换成旧 QBIT_PASS 的值",
     "pathMap": {"/vol1/1000/qbittorrent/downloads": "/downloads"},
     "sessionTTL": "168h",
     "rotateGrace": "10m",
     "timeoutSeconds": 30
   }
   JSON
   chmod 600 config/qbitfm.json
   ```

   字段对应关系：`LISTEN_ADDR`→`listen`、`QBIT_URL`→`qbitUrl`、`QBIT_USER`→`qbitUser`、`QBIT_PASS`→`qbitPass`、`PATH_MAP`（逗号分隔 `from=to`）→`pathMap` 对象（配置文件里推荐用冒号 `本地路径:容器内路径`，旧的 `=` 写法也兼容）。

2. **把旧令牌写进令牌文件**（老部署若设过 `TOKEN`，直接沿用同一个值，书签和脚本都不用改）：

   ```bash
   printf '%s\n' '旧 TOKEN 的值' > config/token
   chmod 600 config/token
   ```

   没设过 `TOKEN` 的老部署什么都不用做：启动时会自动生成并写入 `token` 文件（用 `qbitfm -print-token` 查看，日志不再打印令牌明文）。

3. **删掉环境变量**（这是重点：留着它们不但没用，还会让人误以为还在生效）：
   - Docker Compose：删掉整个 `environment:` 段，只保留 `volumes`（要含 `./config:/config`）
   - `docker run -e` / systemd `Environment=` / `.env` 文件里的 `TOKEN`、`QBIT_*`、`LISTEN_ADDR`、`PATH_MAP`、`CONFIG_FILE` 全部删除
   - 之后重启进程：`docker compose up -d`（或 `systemctl restart qbitfm`）

启动日志会明确打印 `config=<路径> listen=<地址> token=<file|temp|none>`，看到这些就说明配置来自文件了。

鉴权分两种入口，浏览器地址栏里**永远不出现令牌**：

- **浏览器**：登录框提交令牌 → 服务端下发 `HttpOnly` + `SameSite=Strict` 的签名会话 Cookie（默认 7 天，`-session-ttl` / `SESSION_TTL` 可配）。带 `?token=…` 访问首页只做**一次性引导**：校验后 302 到干净的 `/`；`#token=…` 由前端读取后 `history.replaceState` 抹掉。
- **CLI / 脚本**：请求头 `X-Token: …` 或 `Authorization: Bearer …`。

`?token=` 与旧的明文 `Cookie: token=…` **不再**参与接口鉴权。会话 Cookie 的写操作还需自定义头 `X-Requested-With: qbitfm`（CSRF 防护）；登录失败按 IP 限速（15 分钟 10 次）。细节与威胁模型见 [docs/AUTH.md](docs/AUTH.md)。

### 在界面里改连接信息（v0.4.0+）

页面顶栏点 **设置**，改的就是那个配置文件本身（保存 = 写回同一个文件）：

![连接设置](docs/screenshots/desktop/04-settings.png)

- 能改：`qbitUrl` / `qbitUser` / `qbitPass`（勾「清空密码并改用 IP 白名单」可切回免登录模式）、`listen`、`pathMap`、`sessionTTL`、`rotateGrace`、`timeoutSeconds`、`logRotateDays`
- 只读展示：配置文件路径、访问令牌是否启用、令牌来源
- 「测试连接」只试不存，会回显 qBittorrent 版本与种子数；「保存」写盘后**立即生效**（`pathMap`/`TTL`/`超时`/`qbit` 都即时生效）并自动重扫一次
- 「路径映射」旁的「检查映射」只检查本机路径是否存在（不保存、不读目录内容），会列出每条映射的检查结果、用最近一次巡检的保存路径演练，并提示本机根目录下能看到的目录
- 巡检结果里大量种子的保存目录在本机找不到时，列表上方会直接出现提示横幅并引导到「设置 → 路径映射」
- **`listen` 是唯一的例外**：保存后提示「重启进程后生效」，程序不会偷偷重启自己
- 界面上写了非法值（`listen` 不是 `host:port`、时长写成 `7days`、超时越界）会**当场 400 报错**，绝不悄悄退回默认值
- 配置文件本身有毛病（坏 JSON、字段类型错）时，设置页会显示「配置文件有问题：…」，同时启动日志与 `/api/session` 的 `configError` 里也有
- 界面**没有**、也不会有「关闭鉴权」开关
- 密码只落在配置文件里（权限 `0600`，原子写入），接口只返回「是否已设置」布尔值，日志里也不会出现
- 设置底部有「**导出配置 / 导入配置**」：把当前生效设置导出为 JSON（换机器 / 重装后导入恢复）；导出文件**不含 qBittorrent 密码与访问令牌**，导入也不改原密码，遇到含密码 / 令牌的文件会直接拒绝

> 容器是 `read_only: true`，所以**必须把可写目录挂到 `/config`** 才能保存；没挂时界面照样能打开、能测试，但输入框禁用并提示原因（只读）。挂载方法见 [docs/DEPLOY.md](docs/DEPLOY.md#用界面改连接信息v040)。

也可以在 URL 后面加 `#settings` 直接打开这个弹窗（例如 `http://<NAS-IP>:18099/#settings`），方便收藏；未登录时会先弹登录框。

---

## HTTP API

| 方法 | 路径 | 说明 |
|---|---|---|
| GET | `/` | 单页界面 |
| GET | `/healthz` | 健康检查，返回 `ok` |
| GET | `/api/audit` | 巡检结果（60 秒缓存）；`?refresh=1` 强制重扫 |
| POST | `/api/login` | 提交令牌换会话 Cookie（JSON `{token}` 或 form `token=…`）；失败 403、限速 429 |
| POST | `/api/logout` | 清除会话 Cookie |
| GET | `/api/session` | 会话状态与令牌来源（`authed/tokenSource/canRotate/tokenPath`），不返回令牌值 |
| POST | `/api/token/rotate` | 轮换访问令牌（需 re-auth；仅令牌文件来源可用） |
| POST | `/api/torrents/delete` | 删种子，form 参数 `hashes=a\|b`、`deleteFiles=true\|false` |
| POST | `/api/torrents/pause` | 暂停种子，form 参数 `hashes=…` |
| POST | `/api/torrents/resume` | 继续种子，form 参数 `hashes=…` |
| POST | `/api/torrents/fill` | **完整补齐**：filePrio（恢复全部文件优先级）→ recheck → start，form 参数 `hashes=…`，一次最多 3 个，逐条回报 `error` |
| POST | `/api/torrents/recheck` | **强制校验**：只校验、不发 start，form 参数 `hashes=…`，一次最多 3 个 |
| POST | `/api/torrents/export` | **导出种子**：JSON 体 `{"hashes":[…]}`（1..200 个），单个返回 `.torrent`、多个打包 zip；只读导出，不记操作日志 |
| GET | `/api/config` | 查看配置文件内容（listen / qbit 地址 / 用户名 / 是否已设密码 / pathMap / TTL / 超时 / 能否保存 / configError），不回显密码 |
| POST | `/api/config/test` | 只测试连接，JSON 体 `{qbitUrl,qbitUser,qbitPass}`；失败也返回 200 + 可读原因 |
| POST | `/api/config` | 保存到配置文件并立即生效（可带 `listen`/`pathMap`/`sessionTTL`/`rotateGrace`/`timeoutSeconds`/`logRotateDays`/`clearPass`）；非法值 400、目录不可写 409 |
| GET | `/api/config/export` | 导出当前生效配置为 JSON 下载（不含 qbit 密码与访问令牌）；只读、不记操作日志 |
| POST | `/api/config/import` | 导入导出的配置 JSON（只接受导出文档结构；含密码/令牌/未知字段直接 400，全量校验后原子落盘，保留原 qbitPass） |
| POST | `/api/pathmap/test` | 检查路径映射在本机是否成立（只 `os.Stat`，不保存、不记操作日志）；JSON 体 `{pathMap}`，省略则用当前配置 |
| GET | `/api/logs` | 最近 `days` 天（默认 7，1..30）操作日志条目数组；需要鉴权 |
| GET | `/api/logs/download?days=1\|15\|30` | 按时间窗下载操作日志（明文 + 压缩归档合并 zip，`qbitfm-logs-YYYYMMDD.zip`）；需要鉴权 |

```bash
# CLI/脚本用 X-Token 头（地址栏的 ?token= 只用于浏览器一次性引导）
curl -s -H "X-Token: $TOKEN" "http://127.0.0.1:18099/api/audit?refresh=1" \
  | jq '{total,ok,partial,zombie,zombieBytes}'

# 取当前令牌（忘了令牌时用这个：读的就是配置文件同目录的 token 文件）
qbitfm -print-token                          # 二进制 / systemd
docker exec qbitfm /qbitfm -print-token      # Docker（容器名按实际替换）
```

> 未登录时登录框会提示令牌文件位置（二进制/Docker 形态还会给出取令牌命令；飞牛商店版令牌在安装向导中必填，长度 4–32 个字符）。
> 容器镜像基于 `FROM scratch`，**没有 shell**：只能 `docker exec <容器> /qbitfm …`，`docker exec -it … sh` 会失败。

完整响应结构见 [`docs/API.md`](docs/API.md)；鉴权/会话/轮换与威胁模型见 [`docs/AUTH.md`](docs/AUTH.md)。

---

## 安全说明

- 建议 **只监听内网**，或前置反代加 HTTPS 与身份验证
- 鉴权默认就是**开启**的：首次启动会自动生成令牌并写进令牌文件（不存在「空 = 无鉴权」的裸奔状态）；想固定令牌就往 `token` 文件里写自己的值。这个界面能删种子，虽然默认不删文件，但仍属破坏性操作
- 容器只挂载 **只读** 数据卷：工具本身不做文件删除；`deleteFiles=true` 时是 qBittorrent 在自己进程权限下删文件
- 不要把带 token 的 URL 发到公共渠道；令牌泄露后优先在界面轮换（旧令牌 10 分钟后失效），或 `qbitfm -rotate-token` 后重启
- 会话 Cookie 是 `HttpOnly`，页面脚本读不到；但内网 HTTP 下浏览器仍会明文发送 Cookie，对公网暴露时请务必在反代终止 TLS 并转发 `X-Forwarded-Proto: https`

---

## 常见问题

**Q：飞牛应用商店版打开后提示「请求失败：读取 qbit 失败: qbit /api/v2/torrents/info -> HTTP 403」？**

qBittorrent 没放行 qbitFM（403 = 网络通但未授权）。两种解法任选：

- 在 qbitFM「设置 → qBittorrent 连接」填 qBittorrent 地址 + 账号密码，再点测试连接；
- 或者在 qBittorrent 的 WebUI 选项里给 qbitFM 所在主机/来源 IP 加白名单。

**Q：飞牛应用商店版所有种子都显示缺失 / 读不到下载目录？**

飞牛商店版以专用应用用户（qbitfm）运行，默认不能读取用户目录。到「飞牛应用中心 → qbitFM → 应用设置 → 授权目录」把 qBittorrent 的下载目录加进去即可（**只读授权就够**：qbitFM 只对文件做 stat/读取，校验、补齐、删除种子等操作都是走 qBittorrent WebUI API，不会直接改文件）。同理，商店版的「监听端口」由安装向导设置、应用内不可改，因为飞牛桌面入口端口在安装时固化。

**Q：所有种子都显示「整包缺失 / 缺失」，是不是磁盘出问题了？**

九成不是磁盘问题，而是**容器挂载路径与 qBittorrent 报告的 `save_path` 不一致**：qbit 说文件在 `/vol2/1000/qbit/...`，qbitfm 容器里在同一个绝对路径却看不到文件，于是全部判成缺失。

- 最省事的做法是**挂父目录**，不要只挂单个下载目录（qbit 里有几个保存目录都能一次覆盖）：

  ```yaml
  volumes:
    - /vol2:/vol2:ro      # 推荐：qbit 报什么绝对路径，容器里都对得上
    - ./config:/config
  ```

- 如果 qBittorrent 上报的路径和 qbitFM 本机看到的路径不一致（比如 qbit 在容器里是 `/downloads`，qbitFM 在宿主机上看到的是 `/vol1/1000/qbittorrent/downloads`），用 `pathMap` 做前缀映射（写法和 docker-compose 卷挂载一致：**本地路径:容器内路径**）：

  ```json
  { "pathMap": {"/vol1/1000/qbittorrent/downloads": "/downloads"} }
  ```

  映射只改前缀：`/downloads/电影/x.mkv` → `/vol1/1000/qbittorrent/downloads/电影/x.mkv`。界面「设置 → 路径映射」也能改（每行一个 `本地路径:容器内路径`），旁边的「检查映射」可以当场验证本机有没有这个目录（只检查，不保存）。

- 验证：展开任意一行看「保存于」路径，或 `docker exec qbitfm ls "<save_path>"`；路径对得上还有缺失，再继续看下面一条排查。
- 详细说明见 [快速开始 · 方式一：Docker Compose](#方式一docker-compose推荐)、[配置 · 配置文件](#配置文件唯一来源) 与 [docs/DEPLOY.md](docs/DEPLOY.md)（「方案 A：Docker Compose」「排障清单」章节）。

**Q：为什么全部种子都显示「整包缺失」？**

路径没对上——十次有九次是这个。qbit 报的是它自己进程眼里的路径（如 `/vol2/1000/qbit/电影`），工具必须能在**同一个绝对路径**看到同一批文件。

1. 在工具容器里验证（对比 qbit 界面里显示的保存路径）：

   ```bash
   docker exec qbitfm ls "/vol2/1000/qbit/电影"
   # 有文件 = 路径对得上；No such file = 没挂载或挂错了
   ```

2. 路径确实不同（比如 qbitFM 容器里把下载目录挂到了 `/data/qbit`，而 qbit 上报的是 `/vol2/1000/qbit`），用配置文件的 `pathMap` 转换（**本地路径:容器内路径**，与 docker-compose 写法一致）：

   ```yaml
   # compose（只挂卷，没有 environment）
   volumes:
     - /vol2/1000/qbit:/data/qbit:ro
   ```

   ```json
   // config/qbitfm.json 里加一行
   { "pathMap": {"/data/qbit": "/vol2/1000/qbit"} }
   ```

   多组映射就写多个键：`{"pathMap": {"/data/qbit": "/vol2/1000/qbit", "/data/media": "/vol1/1000/media"}}`（界面里也是每行一个 `本地路径:容器内路径`）。映射只改前缀，后半段原样拼接，所以 `/vol2/1000/qbit/电影/x.mkv` 会变成 `/data/qbit/电影/x.mkv`。

3. 页面每行都显示「保存于 `<save_path>`」，展开缺失明细能看到工具实际 stat 的完整路径——把那个路径拿去 `ls` 一次，立刻就知道是挂载问题还是映射问题。

**Q：报 403 / 连不上 qbit？**

按顺序排查：

- **403**：网络通了但没被授权。白名单没放行这个来源 IP（或没勾「跳过认证」），也可能开了账号密码但配置文件里没填 `qbitUser`/`qbitPass`
- **容器里 `127.0.0.1` 不生效**：`127.0.0.1` 在容器里指容器自己。不是 `network_mode: host` 就必须写宿主的局域网 / Tailscale IP，并把该 IP 段加进白名单
- **端口写错**：qbit WebUI 默认 8080，本项目示例是 10001；改过端口就要同步配置文件里的 `qbitUrl`
- **连不上（`000`）**：qbit 没起、监听在 `127.0.0.1` 而非 `0.0.0.0`、或防火墙拦了。用 `curl -s -o /dev/null -w '%{http_code}\n' http://<qbit地址>/api/v2/app/version` 先定位是哪一层

**Q：种子一直卡在 `stalledDL`、0 个 peer，也不报错？**

这是 tracker 不可达，不是本工具的问题（本工具只看文件在不在）。真实踩坑顺序：

1. 先在 qbit 所在机器上测 tracker 连通性：

   ```bash
   curl -m6 -sI https://<tracker域名>/ | head -1
   ```

   - **HTTP 能通、HTTPS 超时** → 典型的 SNI 阻断/域名被干扰，需要给 qbit 配代理或换站点
   - 两者都超时 → 域名解析或出口网络问题，先 `dig <tracker域名>` 看解析

2. 再看 qbit 自己怎么认为：

   ```bash
   curl -s "http://127.0.0.1:10001/api/v2/torrents/trackers?hash=<hash>"
   ```

   每条的 `status`：`0`=disabled、`1`=not contacted、`2`=working、`3`=updating、`4`=**not working**。全是 4 就是 tracker 全挂。

3. 顺便看 DHT 是否也在裸奔：

   ```bash
   curl -s "http://127.0.0.1:10001/api/v2/sync/maindata" | jq '.server_state.dht_nodes'
   ```

   `dht_nodes` 长期为 0 说明 UDP 出口也被挡，公网 BT 基本没戏。

**Q：能连上 qbit，但种子就是不开始下载？**

保存目录不存在，或父目录没权限——qbit 建不出目标路径就直接躺平。检查：

```bash
docker exec <qbit容器> sh -c 'test -w "<保存路径>" && echo WRITABLE || echo "NOT WRITABLE/不存在"'
# 例：docker exec qbittorrent sh -c 'test -w "/vol2/1000/qbit/电影" && echo WRITABLE'
```

注意权限要按 **qbit 进程自己的用户**（PUID/PGID）来算，宿主机 root 能写不代表 qbit 能写。

**Q：qbit 的写接口为什么老是 400？**
qBittorrent 多数写接口只接受 `application/x-www-form-urlencoded`，传 JSON body 会直接 400。本项目已按 form 编码实现。

**Q：能发现「文件还在但内容损坏」吗？**
不能。本项目只判断文件是否存在；内容完整性要靠 qBittorrent 的重新校验（读全量数据，很慢）——界面上就是「强制校验」（只校验不下载）。

**Q：会不会自动删我的东西？**
不会。所有写操作必须由你在页面上点击并二次确认；`deleteFiles` 默认关闭。

---

## 目录结构

```
.
├── main.go                 # 服务端：qbit API 客户端 + 巡检 + 轻量 HTTP 路由
├── logstore.go             # 操作日志：JSONL 写入 / 按月压缩 / 30 天保留 / 下载打包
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
```

---

## Roadmap

- [x] **补齐 / 重新校验按钮**（v0.2.0 已实施）
- [x] **完整补齐（会真的开始下载）+ 强制校验（只校验不下载）**（v0.5.0 已实施）
- [x] **按目录聚合视图**（按 `savePath` 聚合，可按体积/数量/各状态排序；列表已有按体积/缺失排序）
- [ ] 导出 CSV / JSON 报告
- [ ] 发布到飞牛应用商店（准备清单见 `docs/DEPLOY.md`）

## License

MIT，见 [LICENSE](LICENSE)。
