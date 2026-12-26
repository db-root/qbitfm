# 部署与运维

> **配置模型（必读）**：从本版起，qbitfm **不读取任何环境变量**。listen、qBittorrent 连接（地址/账号/密码）、
> pathMap、会话有效期、轮换宽限期、超时全部来自配置文件（`-config`，默认按部署形态自适应）；
> 访问令牌只来自**配置文件同目录的 `token`**。容器镜像 / compose / FPK 启动脚本里都**不再有**环境变量配置项。
> 老部署迁移见文末「[从 0.8.0 及更早迁移](#从-080-及更早迁移)」。

## 前置条件

- 已安装并运行 qBittorrent（WebUI 可访问）
- 知道 qBittorrent 的**保存路径**（例如 `/vol2/1000/qbit`），这是唯一必须准确的配置

---

## 方案 A：Docker Compose（推荐）

目录约定（与飞牛其他项目一致）：

```
/vol1/1000/docker-compose-file/qbitfm/
├── docker-compose.yaml
├── config/              # 配置 + 令牌（首次启动自动生成，权限 600/700）
│   ├── qbitfm.json      # 唯一配置来源：listen / qbit 连接 / pathMap / TTL
│   └── token            # 访问令牌
├── main.go / ui.html    # 源码（如需在本机构建）
└── Dockerfile.runtime   # 预编译二进制打包
```

`docker-compose.yaml` 关键点（**没有 environment 段**）：

```yaml
services:
  qbitfm:
    image: qbitfm:0.8.7
    container_name: qbitfm
    restart: unless-stopped
    network_mode: host            # 直接访问 127.0.0.1:10001 的 qbit WebUI
    volumes:
      - /vol2/1000/qbit:/vol2/1000/qbit:ro
      - ./config:/config                  # 配置 + 令牌都在这；不挂则界面只读、令牌只在内存
    read_only: true               # 根文件系统只读，更保险
    security_opt:
      - no-new-privileges:true
```

容器内的配置文件路径固定是 `/config/qbitfm.json`（镜像 `ENTRYPOINT` 已带 `-config`）。
首次启动会把默认配置写到 `./config/qbitfm.json`（`0600`，含 `listen` 与 qbit 字段），把 qbit 地址/账号填进去
后 `docker compose restart qbitfm` 即可；也可以直接在界面里改（保存的就是这个文件）。

为什么用 `network_mode: host`：qBittorrent 在宿主机上监听 `127.0.0.1:10001`（或白名单网段），
容器用 host 网络能直接命中，不用额外开端口/填宿主机 IP。

为什么数据卷是 `:ro`：本工具只 `stat` 文件，不写。删文件是 qBittorrent 自己在宿主进程里做的。

启动：

```bash
cd /vol1/1000/docker-compose-file/qbitfm
docker compose up -d
curl -s http://127.0.0.1:18099/healthz        # ok
```

---

## 方案 A-2：目标机没有 Go 工具链（交叉编译）

NAS / 飞牛这类机器通常不装 Go，而多阶段 Dockerfile 需要联网拉 golang 镜像。两种选择：

**做法一（推荐，最快）**：在开发机交叉编译，只把二进制传过去

~~~bash
# 开发机（需要 Go 1.22+）
cd ~/.openclaw/workspace/dev/qbit-audit
VERSION=0.4.0
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags "-s -w -X main.version=$VERSION" -o /tmp/qbitfm-deploy/qbitfm .

# 传到目标机（先建目录，再传二进制与 runtime Dockerfile）
ssh root@<NAS-IP> 'mkdir -p /vol1/1000/docker-compose-file/qbitfm'
scp /tmp/qbitfm-deploy/qbitfm /tmp/qbitfm-deploy/Dockerfile.runtime root@<NAS-IP>:/vol1/1000/docker-compose-file/qbitfm/
~~~

目标机上（scratch 底包，5～6MB，不需要拉 golang 镜像）：

~~~bash
cd /vol1/1000/docker-compose-file/qbitfm
chmod 755 qbitfm && chmod 644 Dockerfile.runtime   # 见下方「飞牛特有坑」
docker build -f Dockerfile.runtime -t qbitfm:0.8.7 .
docker compose up -d
docker logs --tail 3 qbitfm
# qbitfm 0.8.0（commit none）启动：config=/config/qbitfm.json listen=0.0.0.0:18099 qbit=http://127.0.0.1:10001 token=file qbit-auth=账号密码 ...（时间戳/字段以实际为准）
~~~

arm64 机器（部分飞牛 ARM 机型）把 GOARCH 换成 arm64 即可。

**做法二**：目标机能联网时直接 docker build -t qbitfm:0.8.7 .（多阶段，自动拉 golang 镜像）。

### 版本号从哪来

- make build / make release 会自动用 git describe --tags --always --dirty 注入
- 手工 go build 时用 -ldflags "-X main.version=x.y.z"；不注入则显示 dev
- 启动日志和 -version 输出都能核对版本，部署完先看一眼

---

## 方案 B：systemd 常驻（无 Docker）

```ini
# /etc/systemd/system/qbitfm.service
[Unit]
Description=qbitfm (qBittorrent file consistency audit)
After=network-online.target

[Service]
Type=simple
# 没有任何 Environment=：配置只在 /etc/qbitfm/config.json 里
ExecStart=/usr/local/bin/qbitfm -config /etc/qbitfm/config.json
Restart=always
RestartSec=3
User=root

[Install]
WantedBy=multi-user.target
```

```bash
install -m 755 qbitfm /usr/local/bin/qbitfm
mkdir -p /etc/qbitfm
# 跑一次 -version 之外的空启动即可生成默认配置，或手写一份（0600）：
cat > /etc/qbitfm/config.json <<'JSON'
{
  "listen": "127.0.0.1:18099",
  "qbitUrl": "http://127.0.0.1:10001",
  "qbitUser": "",
  "qbitPass": "",
  "pathMap": {},
  "sessionTTL": "168h",
  "rotateGrace": "10m",
  "timeoutSeconds": 30
}
JSON
chmod 600 /etc/qbitfm/config.json
systemctl daemon-reload && systemctl enable --now qbitfm
# 令牌会生成到 /etc/qbitfm/token；取令牌：qbitfm -config /etc/qbitfm/config.json -print-token
```

> 迁移老 systemd 部署：把 `Environment=` 行里的 `LISTEN_ADDR` / `QBIT_URL` / `QBIT_USER` / `QBIT_PASS`
> 抄进 `/etc/qbitfm/config.json`，旧 `TOKEN` 写进 `/etc/qbitfm/token`，然后**删掉这些 Environment 行与 `EnvironmentFile=`**。

> `User=root` 是需要的：某些下载目录的权限较严（例如 `drwx---r-x admin Users`），非 root 的 `stat` 会被拒。

---

## 连接配置文件放在哪（按安装方式）

界面里保存的 qBittorrent 连接信息写在一个 JSON 文件里，路径默认**按运行环境自适应**（v0.4.1 起）：

| 运行方式 | 默认路径 | 说明 |
|---|---|---|
| 容器（Docker / compose） | `/config/qbitfm.json` | 检测到 `/.dockerenv` 时使用；compose 里挂 `./config:/config`（根文件系统只读，这是唯一可写卷）|
| 二进制 / 普通用户 | `~/.config/qbitfm/config.json` | 遵循 `XDG_CONFIG_HOME`；拿不到用户配置目录时回落 `/etc/qbitfm/config.json` |
| systemd / 系统级 | 建议显式指定 | 启动参数 `-config /etc/qbitfm/config.json` |
| 飞牛 FPK 包（官方 1.x） | `/vol1/@appconf/qbitfm/qbitfm.json`（`/var/apps/qbitfm/etc` → `@appconf`） | 包内启动脚本显式传 `-config`，升级/卸载重装保留 |

唯一的覆盖方式是启动参数 `-config`（**没有** `CONFIG_FILE` 环境变量了）。
文件不存在时程序会**自动创建默认配置**（0600）；配置目录不可写时创建失败，界面自动变成只读（只能测试连接），
启动日志与 `/api/session` 的 `configError` 会写明原因。

---

## qBittorrent 鉴权：白名单 vs 账号密码

工具访问 qbit WebUI 有两种方式，二选一即可（都能用，但不要混着排查）：

| | IP 白名单免登录 | 账号密码（v0.3.0+） |
|---|---|---|
| 需要的 qbit 配置 | `WebUI\AuthSubnetWhitelist` 放行工具来源 IP | 开一个 WebUI 账号 |
| 需要给工具配什么 | 什么都不用配 | 配置文件里的 `qbitUser` + `qbitPass` |
| 适用场景 | 工具与 qbit 同机/同网段 | 跨网段、跨机器、不想放松白名单 |
| 失效表现 | 403（来源 IP 不在白名单） | 401/403（SID 过期，工具会自动重登一次） |

**判断标准很简单**：工具容器能否与 qbit 在同一个可信网段（含 `network_mode: host`）？能，就用白名单；不能，就上账号密码。

### 账号密码模式的最小配置

只需要在配置文件的 `qbitUser` / `qbitPass` 里填值（`config/qbitfm.json`，权限 `600`）：

```json
{
  "listen": "0.0.0.0:18099",
  "qbitUrl": "http://127.0.0.1:10001",
  "qbitUser": "qbitfm",
  "qbitPass": "换成 qbit 里给本工具建的密码",
  "pathMap": {},
  "sessionTTL": "168h",
  "rotateGrace": "10m",
  "timeoutSeconds": 30
}
```

```bash
chmod 600 config/qbitfm.json      # 文件里有明文密码，别让同机其他用户可读
docker compose restart qbitfm     # 改文件后重启容器生效；在界面里改则是即时生效
```

`docker-compose.yaml` 里没有任何变量引用，也没有 `environment` 段——它只管镜像、网络、卷。

要点：

- **密码只在这一个文件里**：`config/` 目录不要进 Git（示例 `.gitignore` 已忽略 `config/`），备份时一起备份
- **改文件后要重启进程**：`docker compose restart qbitfm`；在界面里改则是热的（保存即生效）
- **两个字段必须成对**：只填 `qbitUser` 不填 `qbitPass`，启动日志会告警，巡检直接失败
- **qbit 与工具不在同一网络**（跨网段/跨机/跨 Tailscale）时，白名单与账号密码**二选一**：要么把工具出口 IP 段加进白名单，要么配账号密码；两个都不配就是 403
- 密码不会被任何接口或日志回显，接口只回 `hasPass` 布尔值

---

## 用界面改连接信息（v0.4.0+）

页面顶栏「设置」里可以直接看 / 测 / 改 qBittorrent 地址、用户名、密码，以及 `listen` / `pathMap` / `sessionTTL` / `rotateGrace` / `timeoutSeconds` / `logRotateDays`。**保存就是写回配置文件本身**：除 `listen` 外全部立即生效。

前提只有一个：**给容器挂一个可写的 `/config` 目录**（根文件系统是 `read_only: true`，不挂就没有可写的地方）：

```yaml
    volumes:
      - ./config:/config                 # 关键：没有这行 → 界面只读，只能测试
```

```bash
mkdir -p ./config          # fnOS 上传/新建目录后确认属主可写
docker compose up -d
docker logs --tail 3 qbitfm | tail -1
# ... 启动：config=/config/qbitfm.json listen=0.0.0.0:18099 qbit=http://127.0.0.1:10001 token=file ...
```

要点：

- **配置只有一个来源**：`/config/qbitfm.json`。没有环境变量可回落——文件不存在就按内置默认值跑，并**自动创建**这个文件
- **访问令牌**：首次启动自动生成 32 位随机串并写入 `<配置目录>/token`（`0600`），重启、升级后不变；同时**打印一次**在启动日志里（`docker logs qbitfm` 可见），这是用户首次进入的入口
  - 目录不可写（只读容器没挂 `/config`）时退化成「临时令牌」，日志明确警告「重启后会变」
  - 想固定令牌就把自己的值写进 `token` 文件（没有 `TOKEN` 环境变量、也没有 `-token` 参数）
- **令牌轮换**：界面「设置 → 轮换访问令牌」可用（re-auth + 只显示一次 + 旧令牌按 `rotateGrace` 宽限 + 当前浏览器换发会话）；来源只有令牌文件，不存在「环境变量只读」这种状态了
- **浏览器地址栏不再出现令牌**：登录框提交令牌 → HttpOnly + SameSite=Strict 会话 Cookie；`/?token=` 只做一次性引导（302 清地址栏）；CLI 用 `X-Token` / `Bearer`。详见 [AUTH.md](AUTH.md)
- 配置文件权限固定 `0600`、原子写入（`.tmp` + rename）；密码只存在里面与进程内存，接口只回 `hasPass` 布尔值，日志里不会出现
- 备份/迁移时别把 `config/` 目录一起提交到 Git（示例 `.gitignore` 已忽略 `config/`）
- 想切回「IP 白名单免登录」：勾选「清空密码并改用 IP 白名单」保存即可（用户名会一并清空）
- 目录不可写时界面不会假装成功：输入框禁用、只留「测试连接」，并显示具体原因（如 `/config 目录不存在`）

> **升级注意（老部署必看）**：0.3.x 的 compose 既没有 `/config` 挂载、又用环境变量配连接信息。本版两者都不认：
> 先补 `./config:/config`，再把旧环境变量的值写进 `config/qbitfm.json` 与 `config/token`（见文末迁移小节），最后删掉 `environment:` 段。

## 令牌放在哪儿（三种部署形态）

令牌文件永远在**配置文件同目录**（`tokenFilePath` = `filepath.Dir(配置文件)/token`），没有任何硬编码目录：

| 形态 | 配置文件 | 令牌文件 | 首次取令牌 | 轮换 |
|---|---|---|---|---|
| 二进制 / systemd | `$XDG_CONFIG_HOME/qbitfm/config.json` 或 `~/.config/qbitfm/config.json` | 同目录 `token` | 启动日志；`qbitfm -config <路径> -print-token` | 界面；或 `-rotate-token` + 重启 |
| Docker | `/config/qbitfm.json`（`/config` 是可写卷） | `/config/token` | `docker logs qbitfm`；`docker exec qbitfm /qbitfm -print-token`（镜像无 shell，别 `docker exec sh`） | 界面（推荐）；或 `-rotate-token` + 重启容器 |
| 飞牛 FPK（官方 1.x） | `/vol1/@appconf/qbitfm/qbitfm.json` | 同目录 `token`（`@appconf`，升级/卸载重装保留） | 安装向导设置；或应用日志 `@appdata/qbitfm/logs/qbitfm.log`（自动生成的令牌首次启动打印） | 界面轮换 |

> FPK 的启动参数固定为 `-config $TRIM_PKGETC/qbitfm.json`（即 `@appconf/qbitfm/qbitfm.json`；监听地址由安装向导端口写入 `listen` 并在应用内锁定）。

## 反代为 HTTPS / 域名访问

```nginx
location /qbitfm/ {
    proxy_pass http://127.0.0.1:18099/;
    proxy_set_header Host $host;
    proxy_set_header X-Real-IP $remote_addr;
}
```

若通过反代访问：

- 必须转发 `X-Forwarded-Proto: https`，否则会话 Cookie 不会带 `Secure`（内网 HTTP 场景这是有意的：带了 Secure 浏览器就不回传 Cookie，登录直接失效）
- 不要把带 token 的链接公开；会话 Cookie 生效后地址栏本来就不带令牌

```nginx
proxy_set_header X-Forwarded-Proto $scheme;
```

---

## 升级

```bash
# 1) 拉新代码 / 新二进制
# 2) 重新构建镜像
docker build -f Dockerfile.runtime -t qbitfm:0.8.7 .
# 3) 改 compose 里的 tag 后滚动更新
docker compose up -d
```

数据全在 qBittorrent 那边，本服务无状态，升级/回滚都不影响种子与文件。

> **0.3.x → 0.4.0 注意**：老 compose 没有 `/config` 挂载时，新版的「设置」是只读的（能看能测、存不了）
> ——补上 `./config:/config` 即可，详见[用界面改连接信息](#用界面改连接信息v040)。
>
> **升级到「去环境变量」版本（0.8.0 → 本版）**：环境变量一律失效，必须先把旧值写进配置文件与令牌文件，
> 再删掉 `environment:` 段，详见文末[从 0.8.0 及更早迁移](#从-080-及更早迁移)。

---

## 飞牛（fnOS）特有的坑

| 坑 | 现象 | 处理 |
|---|---|---|
| **ZFS 上传文件权限变 000** | scp 传上去的文件是 ----------，docker build 读不到 | 传完立刻 `chmod 755 qbitfm`、`chmod 644 Dockerfile.runtime docker-compose.yaml`，`config/qbitfm.json` 与 `config/token` 用 `chmod 600` |
| **共享目录权限不是纯 POSIX** | ls -l 看着可读，容器里却读写失败 | fnOS 权限走 system.trim_acl xattr，getfacl 看不到；用容器内实测代替猜：`docker exec <容器> sh -c 'test -w <目录>'` |
| **保存路径的分类目录不存在** | qbit 任务一直 stalledDL，工具侧看着正常 | qbit 只按 save_path 写，目录要预先建：`mkdir -p <save_path>/<分类>`，并 chown 成 qbit 的 PUID:PGID（linuxserver 默认 1000:1000） |
| **父目录权限 000** | 连子目录都进不去 | `chmod 775 <父目录>`，否则建了子目录也没用 |
| **/vol1 与 /vol2 混用** | 工具挂 /vol2，qbit 实际存 /vol1 | 挂载路径必须与 qbit 报告的 save_path 逐字符一致；不一致就配 `pathMap` |

> 以上几条都是 2026-12-12 在真实飞牛测试机（Debian 12 + Docker 28.5 + qBittorrent 5.3.1）上踩出来的。

---

## 部署后验收清单（逐项打勾）

~~~bash
TOKEN=$(docker exec qbitfm /qbitfm -print-token | sed -n 's/^令牌：//p')

curl -s http://127.0.0.1:18099/healthz                                     # 期望 ok
curl -s -o /dev/null -w '%{http_code}' http://127.0.0.1:18099/api/audit      # 期望 403（鉴权生效）
curl -s http://127.0.0.1:18099/ | grep -o '<title>[^<]*'                     # 期望 qbitFM · 文件校验工具
curl -s -o /dev/null -w '%{http_code}' "http://127.0.0.1:18099/api/audit?token=$TOKEN"   # 期望 403：?token= 只做引导
curl -s -H "X-Token: $TOKEN" "http://127.0.0.1:18099/api/audit?refresh=1" \
  | python3 -c 'import sys,json;d=json.load(sys.stdin);print({k:d.get(k) for k in ("total","ok","partial","zombie","incomplete")}, d.get("error"))'
curl -s -D - -o /dev/null "http://127.0.0.1:18099/?token=$TOKEN" | grep -iE '^(location|set-cookie)'   # 302 到 / + HttpOnly Cookie
curl -s -o /dev/null -w '%{http_code}\n' http://127.0.0.1:18099/api/session  # 期望 200（authed:false 也算正常）
docker inspect qbitfm --format 'net={{.HostConfig.NetworkMode}} ro={{.HostConfig.ReadonlyRootfs}}'
~~~

判读标准：

- /api/audit 的 error 为空，且 total 等于 qbit 里实际种子数
- 若 partial/zombie 覆盖了全部种子 → **路径没对上**，别急着信结果，先查配置文件的 `pathMap`
- 若 error 提示登录失败 → 看「qBittorrent 鉴权」小节；注意 **qBittorrent 5.x 登录成功返回 204**（本工具 0.3.1 起已适配）
- 页面能打开但接口 403 → 没带 ?token=，或反代吞了参数

### 操作日志

写操作（删除 / 校验 / 补齐 / 暂停 / 继续）会按天写入 `<配置目录>/logs/actions-YYYY-MM-DD.jsonl`（如 Docker 下为 `/config/logs/`）。明文超过 `logRotateDays`（默认 7）天会按自然月压缩进 `logs/archive/actions-YYYY-MM.zip` 并删除明文，总保留 30 天。页面不展示日志条目；「设置 → 操作日志 → 下载近 30 天操作日志」可下载合并 zip。日志不含令牌、qbit 密码与 Cookie；`/config` 不可写时只是不记录日志，不影响主功能。

## 日常运维

~~~bash
docker logs --tail 50 qbitfm      # 启动日志含版本、config 路径、listen、qbit 地址、鉴权方式、pathMap
docker compose restart qbitfm     # 改过配置文件后重启容器
~~~

**改端口**：改 `config/qbitfm.json` 的 `listen`（如 `0.0.0.0:18098`）→ `docker compose restart qbitfm`
（界面里也能改，但同样要重启进程才生效）。

**换 qbit 地址 / 改密码**：界面里改（即时生效），或改 `config/qbitfm.json` 的 `qbitUrl`/`qbitUser`/`qbitPass` → 重启容器。

**找回 / 轮换令牌**：

```bash
docker exec qbitfm /qbitfm -print-token     # 打印令牌文件里的值 + 用法
docker exec qbitfm /qbitfm -rotate-token    # 生成新令牌写盘（需重启容器生效）
docker compose restart qbitfm
```

界面轮换是热的（立即生效、旧令牌按 `rotateGrace` 宽限），优先用界面。

## 回滚 / 卸载

~~~bash
cd /vol1/1000/docker-compose-file/qbitfm
docker compose down            # 停并删容器
docker rmi qbitfm:0.8.7        # 需要时再删镜像（旧 tag 保留即可秒回滚）
~~~

本服务**无状态**：不写数据库，配置只有 `config/` 目录里的 `qbitfm.json` + `token` 两个文件。删容器不影响 qbit 的种子与文件；`config/` 留着就能原样重装（**备份就是备份这个目录**）。

---

## 排障清单

| 现象 | 检查 |
|---|---|
| 全部种子「整包缺失」 | 容器内 `ls <save_path>` 是否有内容；配置文件 `pathMap` 是否需要 |
| 页面 403 | 会话是否过期（重新登录）；CLI 是否带了 `X-Token` 头；反代是否吞掉了 `X-Token` 头或 `Set-Cookie` |
| `/api/audit` 返回 `error` | 容器到 qbit WebUI 的网络；qbit 的 IP 白名单（`WebUI\AuthSubnetWhitelist`）；配了账号密码则看日志里的登录失败文案 |
| 日志 `qBittorrent 登录失败：HTTP 403` | 账号权限不足，或配置文件的 `qbitUrl` 打到了反代/别的服务 |
| 日志 `来源 IP 已被封禁` | 连续登录失败触发 qbit 封禁：换 IP，或在 qbit 里清掉 ban 后重试 |
| 删除报 502 | qbit 返回了什么；常见是 hash 不存在或 qbit 版本接口名不同 |
| 扫描很慢 | 种子数很多或磁盘休眠；可先只挂载需要的分类目录 |
| 日志 登录失败：HTTP 204 | 0.3.0 及更早只认 200；升级到 0.3.1+（qBittorrent 5.x 登录成功返回 204） |
| URL 带了 token 仍报 token 无效 | 令牌已被轮换或令牌文件被改；`?token=` 只做一次性引导，不会让接口放行——重新登录或 `-print-token` 核对 |
| 登录一直 429 | 同 IP 15 分钟内失败超过 10 次；等窗口过去或重启进程 |
| 界面提示「令牌未能落盘…无法在界面轮换」 | 配置目录不可写（只读容器没挂 `/config`）；挂一个可写目录即可 |

---

## 发布到飞牛应用商店（准备清单）

待办（按飞牛应用中心的常见要求整理，提交前以其最新文档为准）：

1. **镜像**：推到公开镜像仓库（Docker Hub / ghcr.io），提供 `amd64` 与 `arm64` 多架构
2. **应用元数据**：名称、简介、图标（正方形 PNG）、分类、版本号、更新日志
3. **端口与挂载声明**：默认端口 `18099`；需要用户填写「qBittorrent 保存路径」并声明只读挂载
4. ~~首次启动引导：自动生成令牌并打印到日志~~ **已实现**：首次启动即生成 32 位令牌，保存到 `<配置目录>/token`（0600，重启/升级不变）并打印在启动日志；首次启动还会自动生成配置文件（0600）
5. **健康检查**：`GET /healthz`
6. **截图**：`docs/screenshots/` 里已有的界面截图（desktop/tablet/mobile 三套，01–05 共 15 张）
7. **许可证与隐私**：MIT；不采集任何数据，仅访问本机 qBittorrent WebUI

> 第 4 项已在源码中实现（`resolveToken` / `writeFile0600` / `loadConfig`，单测见 `main_test.go`）。上架时注意：**必须给容器挂一个可写目录**（`/config`），否则自动令牌只能临时生效、重启后变化。

---

## 从 0.8.0 及更早迁移

本版**不再读取任何环境变量**。老部署里的 `TOKEN` / `QBIT_URL` / `QBIT_USER` / `QBIT_PASS` / `LISTEN_ADDR` / `PATH_MAP` / `CONFIG_FILE` 全部失效，按下面三步搬到文件里：

1. **写配置文件**（就是老 `CONFIG_FILE` 指向的位置，默认 `/config/qbitfm.json`）：

   ```bash
   cat > config/qbitfm.json <<'JSON'
   {
     "listen": "0.0.0.0:18099",
     "qbitUrl": "http://127.0.0.1:10001",
     "qbitUser": "",
     "qbitPass": "",
     "pathMap": {},
     "sessionTTL": "168h",
     "rotateGrace": "10m",
     "timeoutSeconds": 30
   }
   JSON
   chmod 600 config/qbitfm.json
   ```

   对应关系：`LISTEN_ADDR`→`listen`、`QBIT_URL`→`qbitUrl`、`QBIT_USER`→`qbitUser`、`QBIT_PASS`→`qbitPass`、
   `PATH_MAP`（逗号分隔 `from=to`）→`pathMap` 对象（配置文件里推荐用冒号 `本地路径:容器内路径`，旧的 `=` 写法也兼容）。

2. **写令牌文件**（想保留原令牌，书签/脚本就都不用改）：

   ```bash
   printf '%s\n' '旧 TOKEN 的值' > config/token
   chmod 600 config/token
   ```

   从没设过 `TOKEN` 的老部署跳过这步——启动时会自动生成并打印。

3. **删环境变量**：compose 删整个 `environment:` 段；`docker run -e`、systemd `Environment=` 与 `EnvironmentFile=`、`.env` 文件里的旧变量全删。然后重启进程。

验收：启动日志出现 `config=/config/qbitfm.json listen=… token=file`，且 `docker exec qbitfm /qbitfm -print-token` 打印的令牌与老部署一致（第 2 步做过的话）。
