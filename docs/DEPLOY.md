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
| `/api/audit` 返回 `error` | 容器到 qbit WebUI 的网络；qbit 的 IP 白名单（`WebUI\AuthSubnetWhitelist`） |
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
