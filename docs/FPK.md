# 飞牛（fnOS）FPK 打包与安装说明

> 本文只描述**打包骨架**：把 qbitFM 打成飞牛应用中心可安装的 `.fpk` 包，并保证升级不丢配置与访问令牌。
> 目录布局来自生产飞牛（fnOS）实机观测，脚本按该布局编写。

## 1. 一句话原则

安装目录 `/var/apps/qbitfm/` 在**升级时被整体替换**，所以：

- 会被替换的：`manifest`、`cmd/`、`bin/`、`ui/`、`wizard/`、`shares/`（即包内所有文件）
- 升级不动的：`etc/` `var/` `home/` `tmp/` —— 它们是指向 `/vol1/@app*` 的**符号链接**

因此**任何需要保命的东西都必须放进 `etc/` 或 `var/`**。本项目里就是连接配置和访问令牌：

| 文件 | 实际路径 | 内容 | 权限 |
| --- | --- | --- | --- |
| 连接配置 | `/var/apps/qbitfm/etc/qbitfm.json` → `/vol1/@appconf/qbitfm/qbitfm.json` | `qbitUrl` / `qbitUser` / `qbitPass` | `0600` |
| 访问令牌 | `/var/apps/qbitfm/etc/token` → `/vol1/@appconf/qbitfm/token` | 32 位 hex 令牌 | `0600` |
| 日志 / PID | `var/logs/qbitfm.log`、`var/qbitfm.pid` → `/vol1/@appdata/qbitfm/` | — | — |

## 2. 目录结构（源码侧）

```
packaging/fnnas/
├── manifest            # 应用元信息（version 里是构建标识，见下）
├── build.sh            # 本机打包：交叉编译 amd64+arm64 → 组装 → zip 成 .fpk
├── cmd/                # 生命周期脚本（POSIX sh，全部通过 sh -n）
│   ├── common.sh       #   路径解析 / 持久目录 / PID / 探活
│   ├── install         #   建持久目录、种默认配置、应用向导答案
│   ├── upgrade         #   升级后自检（配置/令牌还在吗）+ 重启
│   ├── start           #   后台启动，等 /healthz
│   ├── stop            #   TERM → 10s → KILL
│   ├── uninstall       #   默认保留数据，--purge 才删
│   └── status          #   0=正常 1=探活失败 3=未运行
├── bin/                # 构建时生成 qbitfm-amd64 / qbitfm-arm64（不入库）
├── ui/                 # 桌面入口描述 + 图标（图标来自 docs/brand，构建时拷入）
├── wizard/             # 安装向导字段描述 + apply.sh（把答案写进配置）
└── shares/             # 只读挂载声明（qBittorrent 保存目录）
```

## 3. 构建

```bash
# 构建标识默认 = git commit 短哈希
packaging/fnnas/build.sh
# => dist/qbitfm-<commit>.fpk

# 需要 arm 平台的包时覆盖 manifest 的平台字段（两个架构的二进制都会打进去）
FPK_PLATFORM=aarch64 FPK_ARCH=arm64 packaging/fnnas/build.sh
```

构建脚本做的事（无需 docker、无需网络）：

1. 对 `build.sh` / `cmd/*` / `wizard/apply.sh` 逐个 `sh -n`，语法错直接失败；
2. `CGO_ENABLED=0 GOOS=linux GOARCH=amd64|arm64 go build -trimpath`，并注入
   `-ldflags "-s -w -X main.version=<commit> -X main.commit=<commit>"`；
3. 组装安装目录（manifest + cmd + bin + ui + wizard + shares）；
4. 把 `manifest` 里的版本占位符替换成构建标识，残留占位符则构建失败；
5. 对载荷（manifest 之外的所有文件）算 sha256 写进 `checksum=`；
6. `zip` 成 `dist/qbitfm-<commit>.fpk`，最后打印 `unzip -l`。

**版本号铁律**：`version` 字段是**构建标识**（commit 短哈希），不是递增版本号；
源码里 `main.version` 默认仍是 `dev`，只有构建时注入。日常改动不产生 `0.7.x` 之类的新版本号。

## 4. 运行方式（原生进程，不起容器）

`cmd/start` 只传一个参数：

```sh
qbitfm -config /var/apps/qbitfm/etc/qbitfm.json
```

故意**不传**的东西（本版起 qbitfm 不读任何环境变量，脚本也不设）：

- `-token` / `TOKEN`：令牌只有一个来源 —— `etc/token`（配置文件同目录）。界面里的「轮换访问令牌」
  因此始终可用（`file` 来源），用户随时能自救。
- `-addr`：监听地址写在配置文件的 `listen` 里（安装时种入 `0.0.0.0:18099`）。
  脚本探活端口也从这个文件读（`read_listen`），不靠环境变量。
- `-qbit` / `-qbit-user` / `-qbit-pass`（早已移除）：连接信息一律以 `etc/qbitfm.json` 为准，
  这样界面改完立即生效、升级保留，也不会把密码摆进进程命令行（`ps` 可见）。

端口固定 `18099`（`manifest` 的 `service_port` / `checkport` 同值），`/healthz` 无鉴权，供探活。
`QBITFM_APP_ROOT` / `QBITFM_PERSIST_BASE` 只在「本机演练」时改脚本的目录布局，**不会传给服务进程**。

**只读数据**：qbitFM 只读 qBittorrent 的保存目录来判定种子健康度，`shares/shares.json` 声明 `mode: ro`。
原生进程按安装用户运行；如需最小权限，可用 `QBITFM_RUNAS=<用户>`（要求系统有 `setpriv`）降权。

## 5. 升级行为

飞牛升级会整体替换 `/var/apps/qbitfm/`（包内所有文件），`cmd/upgrade` 在之后执行：

1. `ensure_persistent_dirs`：先建 `@appconf/@appdata/@apphome/@apptemp` 实体目录，再补齐 `etc/var/home/tmp` 符号链接
   （**注意**：升级后可能出现「符号链接在、目标目录不在」的悬空状态，脚本会先建目标）；
2. 打印自检：连接配置还在吗、令牌文件还在吗；
3. `stop` → `start`，`start` 会等 `/healthz` 通过才返回 0。

已实测（见第 8 节演练）：整体替换安装目录后，**令牌值不变、配置不变、旧书签仍然 200**。

## 6. 卸载与数据保留

```sh
cmd/uninstall          # 默认：保留 @appconf / @appdata / @apphome / @apptemp
cmd/uninstall --purge  # 用户明确选择「删除数据」时才清理
```

默认保留是为了避免误点卸载把 qBittorrent 连接信息和访问令牌一起干掉，重装后可直接恢复。
（也支持 `QBITFM_PURGE=1` 环境变量表达同样的选择，方便安装器传参。）

## 7. 安装向导

`wizard/install.json` 描述四个字段，安装器把表单值以环境变量传给 `wizard/apply.sh`：

| 字段 | 安装器传入的变量 | 说明 |
| --- | --- | --- |
| qBittorrent WebUI 地址 | `QBITFM_QBIT_URL` | 写进配置文件的 `qbitUrl`，默认 `http://127.0.0.1:10001` |
| 用户名（可选） | `QBITFM_QBIT_USER` | 写进 `qbitUser`；留空 = 按 IP 白名单免登录 |
| 密码（可选） | `QBITFM_QBIT_PASS` | 写进 `qbitPass`（文件 0600），界面不回显 |
| 访问令牌 | `QBITFM_TOKEN` | 留空 = 首启自动生成；填写则写进 `etc/token`（≥16 位，短于 16 位忽略） |

> 这些 `QBITFM_*` 变量只在 `wizard/apply.sh` 里被读取，用来**写配置文件**；
> 它们不会出现在 qbitfm 进程的环境里（进程只吃 `-config`）。
> apply.sh 用 `sed` 就地替换 `qbitUrl` / `qbitUser` / `qbitPass` 三个字段，不会冲掉 `listen` / `pathMap` / TTL；
> 字段缺失时只告警不猜写（避免把文件写坏）。

## 8. 本机验证（不碰真机）

```bash
# 1) 语法
for f in packaging/fnnas/build.sh packaging/fnnas/cmd/* packaging/fnnas/wizard/apply.sh; do sh -n "$f"; done

# 2) 打包（末尾自带 unzip -l）
packaging/fnnas/build.sh

# 3) 模拟飞牛布局演练（全部在 /tmp，不碰 /var/apps 与 /vol1）
T=/tmp/drill; STAGE=dist/stage-<commit>
mkdir -p $T/vol1/@appconf $T/vol1/@appdata $T/apps && cp -a $STAGE $T/apps/qbitfm
ln -s $T/vol1/@appconf/qbitfm $T/apps/qbitfm/etc
ln -s $T/vol1/@appdata/qbitfm $T/apps/qbitfm/var
export QBITFM_APP_ROOT=$T/apps/qbitfm QBITFM_PERSIST_BASE=$T/vol1 QBITFM_PORT=18199
sh $T/apps/qbitfm/cmd/install
sh $T/apps/qbitfm/cmd/start      # 首启自动生成 etc/token（0600）
curl -s localhost:18199/healthz  # ok
sh $T/apps/qbitfm/cmd/upgrade    # 替换目录后再升级，令牌/配置应保持
sh $T/apps/qbitfm/cmd/uninstall  # 默认保留数据
```

## 9. 可选：不装 FPK 时的容器写法（最小权限）

FPK 走原生进程；如果更习惯 docker，等价的加固写法是：

```yaml
services:
  qbitfm:
    image: qbitfm:<commit>          # tag 用 commit 短哈希，不是递增版本号
    user: "1000:1000"               # 非 root
    read_only: true                 # 根文件系统只读
    ports: ["18099:18099"]
    # 没有 environment：配置只在挂载进去的 /config/qbitfm.json 里（listen 写 0.0.0.0:18099）
    volumes:
      - /vol1/@appconf/qbitfm:/config          # 配置 + 令牌（持久）
      - /vol2/1000/qbit:/vol2/1000/qbit:ro     # qbit 数据只读
    tmpfs:
      - /tmp                                   # read_only 下需要可写 tmp
    restart: unless-stopped
```

## 10. 未经真机验证的点（诚实清单）

**目录布局**来自实机观测，但以下字段/文件格式**没有在生产飞牛上验证过**，首次上架前需要按实际安装结果校正：

- `manifest` 的 `os_min_version`（暂填 `0.9.0`）、`desktop_applaunchname`（暂填 `qbitfm`）、
  `ctl_stop`（暂填 `true`）、`checksum`（算法未知，暂放载荷 sha256 汇总）的具体语义与取值；
- `manifest` 是否允许注释行（本包**不写注释**，宁可把说明放文档）；
- `wizard/install.json` 与 `shares/shares.json` 的字段命名（两者都是自描述的 JSON；
  安装器若要求其它 schema，只需改这两个文件 + `wizard/apply.sh` 读取的变量名）；
- `ui/config` 的桌面入口描述字段（暂用 name/desc/icon/url）；
- 安装器是否会传 `TRIM_APPDEST` / `TRIM_PKGUSER`：脚本对这两个变量**可选依赖**，
  没传就按 `/var/apps/qbitfm` 与脚本自身位置推导，所以不传也能跑；
- 安装器是否会在换包后重建 `etc/var` 符号链接：`cmd/upgrade` 会自己兜底重建，
  如果飞牛要求由安装器创建，这里也不冲突（已存在则不动）。
