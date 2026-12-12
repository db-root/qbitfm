# 部署与运维

## 前置条件

- 已安装并运行 qBittorrent（WebUI 可访问）
- 知道 qBittorrent 的**保存路径**（例如 `/vol2/1000/qbit`），这是唯一必须准确的配置

---

## 方案 A：Docker Compose（推荐）

目录约定（与飞牛其他项目一致）：

```
/vol1/1000/docker-compose-file/qbit-audit/
├── docker-compose.yaml
├── .env                 # 放 TOKEN，权限 600
├── main.go / ui.html    # 源码（如需在本机构建）
└── Dockerfile.runtime   # 预编译二进制打包
```

`docker-compose.yaml` 关键点：

```yaml
services:
  qbit-audit:
    image: qbit-audit:0.1.0
    container_name: qbit-audit
    restart: unless-stopped
    network_mode: host            # 直接访问 127.0.0.1:10001 的 qbit WebUI
    environment:
      LISTEN_ADDR: 0.0.0.0:18099
      QBIT_URL: http://127.0.0.1:10001
      TOKEN: ${TOKEN:?请在 .env 里设置 TOKEN}
    volumes:
      - /vol2/1000/qbit:/vol2/1000/qbit:ro
    read_only: true               # 根文件系统只读，更保险
    security_opt:
      - no-new-privileges:true
```

为什么用 `network_mode: host`：qBittorrent 在宿主机上监听 `127.0.0.1:10001`（或白名单网段），
容器用 host 网络能直接命中，不用额外开端口/填宿主机 IP。

为什么数据卷是 `:ro`：本工具只 `stat` 文件，不写。删文件是 qBittorrent 自己在宿主进程里做的。

启动：

```bash
cd /vol1/1000/docker-compose-file/qbit-audit
docker compose up -d
curl -s http://127.0.0.1:18099/healthz        # ok
```

---

## 方案 B：systemd 常驻（无 Docker）

```ini
# /etc/systemd/system/qbit-audit.service
[Unit]
Description=qbit-audit (qBittorrent file consistency audit)
After=network-online.target

[Service]
Type=simple
Environment=LISTEN_ADDR=127.0.0.1:18099
Environment=QBIT_URL=http://127.0.0.1:10001
EnvironmentFile=-/etc/qbit-audit.env
ExecStart=/usr/local/bin/qbit-audit
Restart=always
RestartSec=3
User=root

[Install]
WantedBy=multi-user.target
```

```bash
install -m 755 qbit-audit /usr/local/bin/qbit-audit
echo 'TOKEN=换成随机串' > /etc/qbit-audit.env && chmod 600 /etc/qbit-audit.env
systemctl daemon-reload && systemctl enable --now qbit-audit
```

> `User=root` 是需要的：某些下载目录的权限较严（例如 `drwx---r-x admin Users`），非 root 的 `stat` 会被拒。

---

## qBittorrent 鉴权：白名单 vs 账号密码

工具访问 qbit WebUI 有两种方式，二选一即可（都能用，但不要混着排查）：

| | IP 白名单免登录 | 账号密码（v0.3.0+） |
|---|---|---|
| 需要的 qbit 配置 | `WebUI\AuthSubnetWhitelist` 放行工具来源 IP | 开一个 WebUI 账号 |
| 需要给工具配什么 | 什么都不用配 | `QBIT_USER` + `QBIT_PASS` |
| 适用场景 | 工具与 qbit 同机/同网段 | 跨网段、跨机器、不想放松白名单 |
| 失效表现 | 403（来源 IP 不在白名单） | 401/403（SID 过期，工具会自动重登一次） |

**判断标准很简单**：工具容器能否与 qbit 在同一个可信网段（含 `network_mode: host`）？能，就用白名单；不能，就上账号密码。

### 账号密码模式的最小配置

`.env`（与 `docker-compose.yaml` 同目录，权限 `600`）：

```bash
# .env
TOKEN=换成你自己的随机串
QBIT_USER=qbit-audit
QBIT_PASS=换成 qbit 里给本工具建的密码
```

```bash
chmod 600 .env      # 别让密码对同机其他用户可读
```

`docker-compose.yaml` 里只引用变量，不写明文：

```yaml
services:
  qbit-audit:
    image: qbit-audit:0.3.0
    container_name: qbit-audit
    restart: unless-stopped
    network_mode: host
    environment:
      LISTEN_ADDR: 0.0.0.0:18099
      QBIT_URL: http://127.0.0.1:10001
      TOKEN: ${TOKEN:?请在 .env 里设置 TOKEN}
      QBIT_USER: ${QBIT_USER:?请在 .env 里设置 QBIT_USER}
      QBIT_PASS: ${QBIT_PASS:?请在 .env 里设置 QBIT_PASS}
    volumes:
      - /vol2/1000/qbit:/vol2/1000/qbit:ro
    read_only: true
    security_opt:
      - no-new-privileges:true
```

`${VAR:?提示}` 是 compose 的「变量缺失就报错」语法：`.env` 里漏了某个值，`docker compose up` 会直接失败并打印提示，而不是带着空密码启动、跑起来才发现巡检全红。

要点：

- **密码不要写进 compose 明文再提交**：compose 文件通常跟着项目走 Git，`.env` 应该进 `.gitignore`
- **改名/换密后要重建容器**：`docker compose up -d`（环境变量改动不会热生效）
- **两个变量必须成对**：只填 `QBIT_USER` 不填 `QBIT_PASS`，启动日志会告警，巡检直接失败
- **qbit 与工具不在同一网络**（跨网段/跨机/跨 Tailscale）时，白名单与账号密码**二选一**：要么把工具出口 IP 段加进白名单，要么配账号密码；两个都不配就是 403
- 密码只存在进程内存里，不落盘；但 `.env` 本身是磁盘上的明文，注意权限与备份策略

---

## 反代为 HTTPS / 域名访问

```nginx
location /qbit-audit/ {
    proxy_pass http://127.0.0.1:18099/;
    proxy_set_header Host $host;
    proxy_set_header X-Real-IP $remote_addr;
}
```

若通过反代访问，注意：`TOKEN` 仍然必需；不要把带 token 的链接公开。

---

## 升级

```bash
# 1) 拉新代码 / 新二进制
# 2) 重新构建镜像
docker build -f Dockerfile.runtime -t qbit-audit:0.1.1 .
# 3) 改 compose 里的 tag 后滚动更新
docker compose up -d
```

数据全在 qBittorrent 那边，本服务无状态，升级/回滚都不影响种子与文件。

---

## 排障清单

| 现象 | 检查 |
|---|---|
| 全部种子「整包缺失」 | 容器内 `ls <save_path>` 是否有内容；`PATH_MAP` 是否需要 |
| 页面 403 | `TOKEN` 是否带上；反代是否吞了查询参数或 `X-Token` 头 |
| `/api/audit` 返回 `error` | 容器到 qbit WebUI 的网络；qbit 的 IP 白名单（`WebUI\AuthSubnetWhitelist`）；配了账号密码则看日志里的登录失败文案 |
| 日志 `qBittorrent 登录失败：HTTP 403` | 账号权限不足，或 `QBIT_URL` 打到了反代/别的服务 |
| 日志 `来源 IP 已被封禁` | 连续登录失败触发 qbit 封禁：换 IP，或在 qbit 里清掉 ban 后重试 |
| 删除报 502 | qbit 返回了什么；常见是 hash 不存在或 qbit 版本接口名不同 |
| 扫描很慢 | 种子数很多或磁盘休眠；可先只挂载需要的分类目录 |

---

## 发布到飞牛应用商店（准备清单）

待办（按飞牛应用中心的常见要求整理，提交前以其最新文档为准）：

1. **镜像**：推到公开镜像仓库（Docker Hub / ghcr.io），提供 `amd64` 与 `arm64` 多架构
2. **应用元数据**：名称、简介、图标（正方形 PNG）、分类、版本号、更新日志
3. **端口与挂载声明**：默认端口 `18099`；需要用户填写「qBittorrent 保存路径」并声明只读挂载
4. **首次启动引导**：无 `TOKEN` 时自动生成并打印到日志，避免用户裸奔
5. **健康检查**：`GET /healthz`
6. **截图**：`docs/images/` 里已有的界面截图
7. **许可证与隐私**：MIT；不采集任何数据，仅访问本机 qBittorrent WebUI

> 第 4 项需要小改代码（当前 `TOKEN` 为空即不鉴权）。上架前建议改为「空则随机生成并写入日志」。
