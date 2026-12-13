# 鉴权与访问令牌（AUTH）

> 适用版本：本文描述的「登录表单 + HttpOnly 会话 Cookie + 界面令牌轮换」自 2026-12-13 的鉴权改造开始提供。
> 构建标识用 commit 短哈希（例如 `qbitfm:d8d7573`），不依赖软件版本号。

## 1. 设计目标

以前浏览器访问必须把令牌放在地址栏（`/?token=…`）并长期留在 localStorage 里。问题很直接：

- 地址栏、浏览器历史、书签、截图、聊天记录里都会留下令牌；
- 令牌会随 `Referer`、反代访问日志扩散；
- localStorage 里的令牌可被任意 XSS 读取；
- 令牌永不过期、也没有轮换入口，泄露后只能手改环境变量重启。

现在的目标：**浏览器 URL 里永远不出现令牌**，同时不牺牲 CLI/脚本入口。

| 通道 | 用途 | 是否长期存在 |
|---|---|---|
| `POST /api/login` → HttpOnly 会话 Cookie | 浏览器 | 会话 Cookie（默认 7 天，可配） |
| `X-Token: <令牌>` | CLI / 脚本 / 监控 | 是 |
| `Authorization: Bearer <令牌>` | CLI / 脚本 | 是 |
| `GET /?token=<令牌>` | **一次性**引导：校验后 302 到 `/` 并下发 Cookie | 否（地址栏立即清洗） |
| `#token=<令牌>` | **一次性**引导：前端读取后 `history.replaceState` 抹掉，再 POST 登录 | 否 |

`?token=` 与 `#token=` 都**不再**参与接口鉴权：带 `?token=` 调 `/api/audit` 会得到 403。旧的明文 Cookie（`token=…`）也已停用。

## 2. 威胁模型

| 威胁 | 现状与对策 |
|---|---|
| 令牌留在地址栏/历史/书签 | 登录后地址栏不含令牌；`?token=` 由服务端 302 清洗；`#token=` 由前端 `replaceState` 抹除 |
| XSS 读取令牌 | 令牌从不写入页面存储（localStorage/sessionStorage 都不存）；会话 Cookie 是 `HttpOnly`，JS 读不到 |
| 令牌随 Referer 外泄 | 地址栏无令牌；页面不引用外部资源 |
| CSRF（跨站伪造删种子） | 会话 Cookie 为 `SameSite=Strict`；所有写操作再要求自定义头 `X-Requested-With: qbitfm`（缺 → 403，文案明确） |
| 令牌被在线爆破 | 同一 IP 15 分钟内最多 10 次失败，超出 429（内存实现，重启清零）。注意：不信任 `X-Forwarded-For`，反代后所有用户共享同一 IP 粒度 |
| 时序攻击猜令牌 | 所有令牌比较走 `crypto/subtle.ConstantTimeCompare` |
| 令牌泄露后长期有效 | 界面可轮换令牌；旧令牌只保留 10 分钟宽限；轮换后旧会话签名密钥失效 |
| 会话被盗用后长期有效 | 会话有 `Max-Age`（默认 7 天）；令牌轮换/更换即让**所有**旧会话立刻失效 |
| 明文传输 | 纯内网 HTTP 不加 `Secure`（否则登录直接失效）；HTTPS 或反代 `X-Forwarded-Proto: https` 时自动加 `Secure` |
| 通过界面「关闭鉴权」 | 不存在这个开关。令牌只能轮换，不能停用（令牌文件不可写时才只读，且会说明原因） |
| 服务端存放会话 | 不落盘：Cookie 值为 `HMAC-SHA256(密钥, 过期时间)`，密钥由当前令牌派生 |

## 3. Cookie 与签名

- 名称：`qbitfm_session`
- 属性：`HttpOnly`、`SameSite=Strict`、`Path=/`、`Max-Age`（默认 604800 秒，配置文件的 `sessionTTL` 可配）
- `Secure`：请求是 HTTPS（`r.TLS != nil`）或 `X-Forwarded-Proto: https` 时加
- 值格式：`<过期时间戳>.<HMAC-SHA256 十六进制>`；密钥 = `HMAC-SHA256("qbitfm-session-key-v1", 当前令牌)`
- 校验：签名常数时间比较 + 过期时间检查。**令牌一旦变化，所有旧会话立即失效**（这正是轮换能「踢掉别人」的原因），当前浏览器会在轮换响应里立刻换发新 Cookie。

会话不落盘，因此进程重启后只要令牌文件不变，已登录的浏览器**不需要重新登录**。

## 4. HTTP 接口

| 方法 | 路径 | 鉴权 | 说明 |
|---|---|---|---|
| GET | `/` | 无 | 单页界面；带 `?token=` 时做一次性引导 → 302 到 `/` |
| GET | `/healthz` | 无 | 健康检查 |
| POST | `/api/login` | 无 | body `{"token":"…"}` 或 form `token=…`；成功 200 + `Set-Cookie`；令牌错 403；限速 429 |
| POST | `/api/logout` | 无 | 清除会话 Cookie（`Max-Age=0`） |
| GET | `/api/session` | 无（只读状态） | 返回 `{authed, via, tokenEnabled, tokenSource, tokenSourceDesc, tokenPath, canRotate, rotateBlockedReason, rotateGraceSeconds, sessionSeconds, version, commit}`，**绝不返回令牌值** |
| POST | `/api/token/rotate` | 需要（写操作） | body `{"currentToken":"…","newToken":"…"}`（`newToken` 留空 = 自动生成 32 位）；成功 200 |
| GET/POST | `/api/*`（audit/config…） | 需要 | `X-Token` / `Authorization: Bearer` / 会话 Cookie |

`tokenSource` 取值只有三种：`file`（令牌文件，可轮换）、`temp`（自动生成但未能落盘，不可轮换）、`none`（令牌生成失败，鉴权未启用）。

> 令牌只有一个来源：`<配置文件同目录>/token`。程序不读取任何环境变量，历史值 `env` 已被彻底删除
> ——即使旧状态残留，也会被归一成 `none`，不会变成可写来源。接口同时返回 `configError`（配置文件解析问题）。

### 登录限速

- 同一 IP、15 分钟窗口、最多 10 次**失败**；第 11 次起返回 429，窗口内即使令牌正确也拒绝。
- 成功登录会清零该 IP 的失败计数。
- 轮换接口的 re-auth 失败也计入同一限速器。

### CSRF

会话 Cookie 生效的写操作（delete / recheck / fill / pause / resume / config 保存 / config 测试 / 令牌轮换）必须带：

```
X-Requested-With: qbitfm
```

缺失时返回 403 且错误码 `code=csrf`。用 `X-Token` / `Bearer` 的 CLI 请求不需要这个头。

## 5. 令牌轮换（界面）

入口：顶栏「设置」→「轮换访问令牌」。仅当令牌来源是**文件**时出现。

流程与约束：

1. **re-auth**：必须输入当前令牌；错误 403（`code=reauth_failed`），并计入限速；
2. **新令牌**：留空则自动生成 32 位十六进制；手填**不限长度与字符集**（可见 ASCII 即可，不能与当前相同）。短令牌/纯数字/常见弱值**可以正常使用**，轮换响应会带 `warning` 字段给出强度提示，界面把它显示为黄色提醒——只提示、不拦截；
3. **原子写**：写到与配置文件同目录的 `token`（`0600`，`.tmp` + rename）；
4. **宽限期**：旧令牌保留 10 分钟（配置文件的 `rotateGrace` 可调；内存实现，重启即失效），方便其它浏览器/书签过渡；
5. **不踢自己**：响应里立即为当前浏览器换发新会话 Cookie；
6. **只显示一次**：新令牌仅在本次响应体中返回，前端弹窗展示 + 复制按钮 + 显式警告；之后只能靠令牌文件或 `-print-token` 取回；
7. **失败如实报**：磁盘只读/权限不足返回 500 且文案写明「令牌未变更」，绝不假装成功。

令牌未能落盘（配置目录不可写）或鉴权未启用时，设置页没有轮换按钮，并显示具体原因（`rotateBlockedReason`）。

## 6. CLI

```bash
# 打印当前令牌（读的就是配置文件同目录的 token 文件）
qbitfm -print-token

# 本机救急：生成新令牌并写入令牌文件（需重启进程生效）
qbitfm -rotate-token
```

两者都需要与主进程相同的 `-config`（令牌文件与配置文件同目录）。

> `-rotate-token` 只改磁盘上的令牌文件；**正在运行的进程仍持有旧令牌**，需要重启服务后新令牌才生效。界面轮换则是热的（立即生效 + 旧令牌 10 分钟宽限）。

## 7. 三种部署形态：令牌在哪儿、怎么找、怎么换

令牌文件路径 = **配置文件同目录**下的 `token`，不硬编码任何目录。

| 形态 | 配置文件 | 令牌文件 | 首次怎么拿到 | 怎么轮换 |
|---|---|---|---|---|
| 二进制 / systemd | `$XDG_CONFIG_HOME/qbitfm/config.json` 或 `~/.config/qbitfm/config.json`（可用 `-config` 改） | 同目录 `token`（如 `~/.config/qbitfm/token`） | 启动日志里自动生成的令牌；或 `qbitfm -print-token` | 界面「设置 → 轮换访问令牌」；或 `qbitfm -rotate-token` + 重启 |
| Docker（`read_only` + `/config` 卷） | `/config/qbitfm.json` | `/config/token` | `docker logs qbitfm`；或 `docker exec qbitfm /qbitfm -print-token` | 界面轮换（推荐）；或 `docker exec qbitfm /qbitfm -rotate-token` 后重启容器 |
| 飞牛 FPK | `/var/apps/qbitfm/etc/qbitfm.json`（`etc` → `/vol1/@appconf/qbitfm`） | `/var/apps/qbitfm/etc/token`（落在 `@appconf`，升级保留） | 应用日志 `@appdata/logs/qbitfm.log`（首启自动生成的令牌会打印一次）；或 `-print-token` | 界面轮换；或 `-rotate-token` + 重启应用 |

> 首次安装必须**打印一次**令牌到启动日志：FPK 用户不会 ssh，只会在应用日志/界面里看。登录框也会按来源提示路径（文件来源直接显示实际 `tokenPath`）。

### 找回令牌（丢了令牌的救急顺序）

1. 试 `-print-token`（打印令牌文件里的值；容器里用 `docker exec qbitfm /qbitfm -print-token`，FPK 用 `/var/apps/qbitfm/cmd/token`）——能在服务器上执行它的人本来就能读到令牌文件，自助取回比把令牌塞进 URL 安全；
2. 看启动日志：`docker logs qbitfm` / `journalctl -u qbitfm` / FPK 的 `@appdata/logs/qbitfm.log`；
3. 都不行就用 `-rotate-token` 生成新令牌并重启（旧会话/旧令牌全部作废）。

## 8. 已知限制

- 会话 Cookie 的有效期是固定的 `Max-Age`，没有「服务端吊销单个会话」的能力（轮换令牌会吊销全部）。
- 限速与宽限期都是内存状态：重启清零；多副本部署时各自独立（当前设计是单实例）。
- 反代后 `RemoteAddr` 相同 → 登录限速按反代 IP 粒度生效；如果前置反代能清洗 `X-Forwarded-For`，后续可考虑只在受信代理下启用。
- 纯 HTTP 内网不加 `Secure`：这是可用性取舍。对公网暴露时务必在反代终止 TLS 并转发 `X-Forwarded-Proto: https`。
