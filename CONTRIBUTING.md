# 贡献指南（Contributing）

欢迎 issue 与 PR。这个项目刻意保持**单文件 Go + 内嵌前端**的形态，请优先在这套约束内解决问题。

## 开发环境

- Go **1.22+**（CI 用 1.24）
- Python 3（仅用于本地 mock，不是运行时依赖）
- 可选：Docker（构建镜像 / 验证部署）

```bash
git clone <repo> qbitfm && cd qbitfm
go build ./...          # 首次构建即完成，无外部依赖
```

## 本地跑起来（不需要真的 qBittorrent）

```bash
# 1) 假 qBittorrent：监听 127.0.0.1:18999
python3 mock/qbit_mock.py &

# 2) 假文件（mock 的 save_path 是 /vol2/1000/qbit，用 pathMap 指到临时目录）
mkdir -p /tmp/qbit-mock/vol2/1000/qbit/电影/电影A.2024.1080p
mkdir -p /tmp/qbit-mock/vol2/1000/qbit/电视剧/缺一集.2025.S01
mkdir -p /tmp/qbit-mock/vol2/1000/qbit/电视剧/正常剧.E01
touch /tmp/qbit-mock/vol2/1000/qbit/电影/电影A.2024.1080p/a.mp4
touch /tmp/qbit-mock/vol2/1000/qbit/电视剧/缺一集.2025.S01/e1.mkv
touch /tmp/qbit-mock/vol2/1000/qbit/电视剧/正常剧.E01/x.mp4

# 3) 服务（配置全在临时配置文件里：不读环境变量）
cat > /tmp/qbitfm-dev.json <<'JSON'
{
  "listen": "127.0.0.1:28080",
  "qbitUrl": "http://127.0.0.1:18999",
  "pathMap": {"/vol2/1000/qbit": "/tmp/qbit-mock/vol2/1000/qbit"}
}
JSON
go run . -config /tmp/qbitfm-dev.json
# 令牌自动生成在 /tmp/token；打开 http://127.0.0.1:28080/?token=<令牌>
```

mock 自带的辅助接口：

- `GET /__calls`：看收到了哪些写接口调用（验证删除/暂停/重新校验是否真的发出、参数对不对）
- `GET /__reset`：清空登录会话（验证配置文件里 `qbitUser`/`qbitPass` 的自动重登）
- `MOCK_AUTH=1 python3 mock/qbit_mock.py`：开启「必须登录」模式（账号 `admin` / 密码 `secret`）

## 提交前必须跑的检查

与 CI 完全一致（`.github/workflows/ci.yml`）：

```bash
gofmt -l .                 # 必须无输出（有输出就 gofmt -w）
go vet ./...
CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=dev" -o qbitfm .
./qbitfm -version      # 能打印版本
```

再做一次冒烟（起 mock，打 `/api/audit`，确认 200 且分类正确）：

```bash
python3 mock/qbit_mock.py &
./qbitfm -addr 127.0.0.1:28080 -qbit http://127.0.0.1:18999 -token dev \
  -pathmap /vol2/1000/qbit=/tmp/qbit-mock/vol2/1000/qbit &
curl -s "http://127.0.0.1:28080/api/audit?token=dev" | jq '{total,ok,partial,zombie}'
```

## Commit 规范

使用 [Conventional Commits](https://www.conventionalcommits.org/)，说明可以用中文：

```
feat: 支持 qbitUser/qbitPass 登录
fix(ui): 修复缺失明细折叠后高度不回收
docs: 补充 pathMap 的排查步骤
chore(ci): 缓存 go module
refactor: 抽出 path 解析
```

- 类型：`feat` / `fix` / `docs` / `refactor` / `test` / `chore` / `perf` / `build` / `ci`
- 一次提交只做一件事；格式化改动请单独提交
- 破坏性变更用 `feat!`/`fix!` 并在正文写 `BREAKING CHANGE:`

## PR 要求

- 描述**问题**与**方案**，附复现步骤或截图（UI 改动必须有前后对比）
- 关联 issue（如有）
- CI 必须全绿：`gofmt` / `go vet` / `go build` / 冒烟
- 新增写操作接口必须是 **form 编码**（qBittorrent 写接口不接受 JSON body），并默认「不造成不可逆后果」
- 不改动与 PR 无关的文件（尤其 `ui.html` 的大范围重排、`README` 的无关润色）
- 涉及行为变更时同步更新 `README.md` + `README.en.md` + `docs/API.md`（视情况）

## 版本号铁律

日常提交**不改版本号**：`main.version` 默认 `dev`，由构建注入；构建与镜像的版本标识统一用 **commit 短哈希或随机串**（例如 `-X main.version=929530e`、镜像 tag `qbitfm:929530e`）。

- 日常改动只写进**本地** `CHANGELOG.md` 的 `## Unreleased` 段（该文件为维护者自用，已在 `.gitignore` 中，不入库），不新增 `0.x.y` 标题
- 需要 tag 时用 commit 哈希或随机串，不用递增的小版本号
- **只有正式发布小版本**才把 `Unreleased` 提成带日期的版本号并打正式 tag

## 发布流程（维护者）

```bash
# 0) 日常部署不需要 tag：直接按 commit 构建，标识就是短哈希
go build -trimpath -ldflags "-s -w -X main.version=$(git rev-parse --short HEAD)" -o qbitfm .

# 1) 正式发小版本时：先把本地 CHANGELOG 的 Unreleased 提成 "x.y.z — YYYY-MM-DD"（CHANGELOG 不入库）
git tag -a vx.y.z -m "vx.y.z" && git push origin vx.y.z
# 2) GitHub Actions 自动：
#    - release.yml：多平台二进制（linux/darwin/windows）+ tar.gz/zip + checksums.txt + Release
#    - docker.yml：ghcr.io/<owner>/qbitfm 多架构镜像（1.2.3 / 1.2 / latest）
```

本地预演发布产物：`make release`（输出到 `dist/`，含 `checksums.txt`）。

### 发布记录（Release notes）必须写

界面页脚的「发布记录」指向 `https://github.com/<owner>/qbitfm/tags`——**那里只显示 tag + Release 标题**。所以每个正式 tag 都要配一条 Release，否则用户点进去只看到版本号和源码包，以为什么都没变。

写法：把当版 CHANGELOG 段「对外化」改写（去掉 commit 证据、测试数量、内部实现细节），固定五段：

1. 一句话定位（这版为什么值得升级）
2. 主要变化（用户视角，5–7 条）
3. 破坏性变更 / 迁移步骤（有才写）
4. 安装（Docker / 二进制 / FPK）
5. 附件与 SHA256

### 页脚链接（分叉/内网部署）

页脚链接由 `main.go` 的五个变量决定，构建期可覆盖，留空即隐藏该项：

```bash
go build -ldflags "-X main.repoURL=https://gitee.com/you/qbitfm -X main.blogURL=https://example.com" .
```

`docsURL` / `releasesURL` / `issuesURL` 留空时会自动取 `repoURL` + `#readme` / `/tags` / `/issues`。

## License

贡献即表示同意以 [MIT](LICENSE) 授权。
