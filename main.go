package main

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

//go:embed ui.html
var uiFS embed.FS

// version / commit 在构建时注入，例如：
//
//	go build -ldflags "-X main.version=v0.3.0 -X main.commit=abc1234"
//
// 源码直跑（go run .）时保持默认值，便于区分开发构建。
var (
	version = "dev"
	commit  = "none"
)

// 页脚链接：留空表示由 repoURL 推导，界面按空值隐藏该项。
// 分叉/镜像发布可在构建期覆盖，例如：
//
//	go build -ldflags "-X main.repoURL=https://gitee.com/you/qbitfm -X main.blogURL=https://example.com"
var (
	repoURL     = "https://github.com/db-root/qbitfm"
	docsURL     = "" // 默认 repoURL + "#readme"
	releasesURL = "" // 默认 repoURL + "/releases"：发布记录，直接看每版完整说明
	issuesURL   = "" // 默认 repoURL + "/issues"
	blogURL     = "https://elisky.cn"
)

// printVersion 打印版本与构建信息后退出（-version）。
func printVersion() {
	fmt.Printf("qbitfm %s\n", version)
	fmt.Printf("  commit:   %s\n", commit)
	fmt.Printf("  go:       %s\n", runtime.Version())
	fmt.Printf("  platform: %s/%s\n", runtime.GOOS, runtime.GOARCH)
}

// footerLinks 给界面页脚用：空字符串 = 不放这一项（前端隐藏），
// 这样内网/分叉部署可以只留版本号，页脚不会出现死链。
func footerLinks() map[string]string {
	base := strings.TrimRight(repoURL, "/")
	or := func(v, suffix string) string {
		if strings.TrimSpace(v) != "" {
			return v
		}
		if base == "" {
			return ""
		}
		return base + suffix
	}
	return map[string]string{
		"repo":     base,
		"docs":     or(docsURL, "#readme"),
		"releases": or(releasesURL, "/releases"),
		"issues":   or(issuesURL, "/issues"),
		"blog":     strings.TrimSpace(blogURL),
	}
}

type config struct {
	addr    string
	qbit    string
	token   string
	pathMap map[string]string
	timeout time.Duration
	// qBittorrent WebUI 账号密码（可选）：留空则按「IP 白名单免登录」方式访问。
	// 一旦填写，所有请求都会带上登录得到的 SID Cookie；遇到 401/403 自动重新登录一次。
	user string
	pass string
	// configFile 是配置文件（-config）的路径，也是唯一配置来源：
	// 程序不读任何环境变量，所有字段都从这个文件来。
	configFile string
	// source 保留给界面回显，取值恒为 file（配置文件）——
	// 环境变量来源已彻底移除，这里不再有第二种取值。
	source string
	// configError 是配置解析时遇到的问题（空 = 一切正常），/api/session 会返回给界面。
	configError string
	// tokenSource 是访问令牌的来源说明（file:<path> / generated:<path> /
	// generated-temp / none），tokenPath 是令牌文件的绝对路径（temp/none 为空）。
	// 二者由 tokenMu 保护：界面上的令牌轮换会在运行中改写它们。
	tokenSource string
	tokenPath   string
	// sessionTTL 是浏览器会话 Cookie 的有效期（默认 7 天）。
	// rotateGrace 是旧令牌在轮换后的宽限期（默认 10 分钟），便于其它浏览器/书签过渡。
	sessionTTL  time.Duration
	rotateGrace time.Duration
	// logRotateDays 是操作日志明文保留天数（默认 7，范围 1..30）；更早的按自然月压缩、总保留 30 天。
	logRotateDays int
}

var cfg config

// tokenMu 保护 cfg.token / cfg.tokenSource / cfg.tokenPath：
// 轮换接口在运行中改写令牌，而每个请求都会并发读取做鉴权。
var tokenMu sync.RWMutex

// torrent 是 qBittorrent /torrents/info 的元素。
// Tags 是逗号分隔的标签串（无标签为空串）；qBittorrent 4.x 早期版本不返回该字段，
// 解码后同样落到空串，统一按「无标签」处理。
// 列表 + 分类/标签筛选（联动 facet）会用到它。
type torrent struct {
	Hash        string  `json:"hash"`
	Name        string  `json:"name"`
	State       string  `json:"state"`
	Progress    float64 `json:"progress"`
	Size        int64   `json:"size"`
	SavePath    string  `json:"save_path"`
	Category    string  `json:"category"`
	Tags        string  `json:"tags"`
	ContentPath string  `json:"content_path"`
}

type torrentFile struct {
	Name     string  `json:"name"`
	Size     int64   `json:"size"`
	Progress float64 `json:"progress"`
	// Priority 是 qBittorrent 的文件优先级：0 = 不下载，1 = 普通，6/7 = 高/最高。
	// 补齐（B-002）要靠它找出「历史遗留的不下载」，所以必须解析。
	Priority int `json:"priority"`
}

type missingFile struct {
	Path string `json:"path"`
	Size int64  `json:"size"`
}

// sizeMismatchFile 是「文件存在但大小与 qBittorrent 记录不一致」的明细。
// ExpectedSize 来自 /torrents/files，ActualSize 来自 os.Stat。
type sizeMismatchFile struct {
	Path         string `json:"path"`
	ExpectedSize int64  `json:"expectedSize"`
	ActualSize   int64  `json:"actualSize"`
}

type item struct {
	Hash      string   `json:"hash"`
	Name      string   `json:"name"`
	State     string   `json:"state"`
	Category  string   `json:"category"`
	Tags      []string `json:"tags"`
	Progress  float64  `json:"progress"`
	Size      int64    `json:"size"`
	SavePath  string   `json:"savePath"`
	FileCount int      `json:"fileCount"`
	// DisabledCount 是 priority == 0（qBittorrent 里被设为「不下载」）的文件数。
	// 这类文件即使重新校验也不会下载，补齐前必须先把优先级恢复成 1（B-002）。
	DisabledCount int           `json:"disabledCount"`
	MissingCount  int           `json:"missingCount"`
	MissingBytes  int64         `json:"missingBytes"`
	MissingFiles  []missingFile `json:"missingFiles,omitempty"`
	// SizeMismatchCount / SizeMismatchFiles 是附加警示：只在 progress >= 0.999 的种子上
	// 比较「已存在文件」的 os.Stat 大小与 qbit 记录；不改变 severity 判定。
	SizeMismatchCount int                `json:"sizeMismatchCount"`
	SizeMismatchFiles []sizeMismatchFile `json:"sizeMismatchFiles,omitempty"`
	Severity          string             `json:"severity"` // ok | partial | zombie | incomplete | unknown
	ContentPath       string             `json:"contentPath"`
}

type report struct {
	GeneratedAt time.Time `json:"generatedAt"`
	TookMs      int64     `json:"tookMs"`
	Total       int       `json:"total"`
	Ok          int       `json:"ok"`
	Partial     int       `json:"partial"`
	Zombie      int       `json:"zombie"`
	Incomplete  int       `json:"incomplete"`
	TotalBytes  int64     `json:"totalBytes"`
	ZombieBytes int64     `json:"zombieBytes"`
	// SavePathMissing 是 savePath 经 pathMap 翻译后在本机仍不存在的条目数：
	// 用来识别「挂载路径和 qBittorrent 上报的 save_path 对不上」这种最常见事故。
	SavePathMissing int `json:"savePathMissing"`
	// MissingSavePaths 是上述条目的 savePath（去重，最多 3 个），给界面横幅直接列出。
	MissingSavePaths []string `json:"missingSavePaths,omitempty"`
	// LocalTopDirs 是本机根目录下能看到的目录（已排除系统目录），给界面提示用。
	LocalTopDirs []string `json:"localTopDirs,omitempty"`
	Items        []item   `json:"items"`
	Error        string   `json:"error,omitempty"`
}

// maxMissingDetail 每个种子最多回传多少条缺失文件明细，避免整季包撑爆响应
const maxMissingDetail = 200

// maxSizeMismatchDetail 每个种子最多回传多少条大小异常明细（与缺失明细一致的上限）
const maxSizeMismatchDetail = 200

// sizeCheckMinProgress 只有进度达到这个阈值的种子才比较文件大小：
// 未下完/预分配/进度不足的文件大小本来就不对，比较只会制造误报。
const sizeCheckMinProgress = 0.999

// maxRecheckBatch 一次最多允许重新校验的种子数。
// 重新校验要读全量数据（大包几十 GB），会和其它任务抢磁盘 IO / 带宽，
// 因此服务端强制限流，不能只靠前端限制（B-001）。
const maxRecheckBatch = 3

// parseHashes 解析 "a|b|c" 形式的 hash 列表：去空白、去空段、去重，并做基本格式校验。
func parseHashes(raw string) ([]string, error) {
	out := make([]string, 0, 4)
	seen := make(map[string]struct{}, 4)
	for _, h := range strings.Split(raw, "|") {
		h = strings.TrimSpace(h)
		if h == "" {
			continue
		}
		if len(h) < 8 || len(h) > 64 || strings.IndexFunc(h, func(r rune) bool {
			return !(r >= '0' && r <= '9' || r >= 'a' && r <= 'f' || r >= 'A' && r <= 'F')
		}) >= 0 {
			return nil, fmt.Errorf("hash 格式不合法：%q", h)
		}
		if _, ok := seen[h]; ok {
			continue
		}
		seen[h] = struct{}{}
		out = append(out, h)
	}
	return out, nil
}

// parseTags 把 qBittorrent 的 tags 原始串（"a, b"）拆成标签列表：
// 逐项去空白、丢空串、去重，并保持 qbit 里给的顺序。
// 返回的切片永远非 nil：无标签时是 []，序列化成 "tags":[]，前端可以直接用 .length。
func parseTags(raw string) []string {
	out := make([]string, 0, 4)
	seen := make(map[string]struct{}, 4)
	for _, tag := range strings.Split(raw, ",") {
		tag = strings.TrimSpace(tag)
		if tag == "" {
			continue
		}
		if _, ok := seen[tag]; ok {
			continue
		}
		seen[tag] = struct{}{}
		out = append(out, tag)
	}
	return out
}

var (
	cacheMu  sync.Mutex
	cacheRep *report
	cacheAt  time.Time
)

// newQbitClient 带 Cookie Jar：qBittorrent 用账号密码登录后，SID 存在 Cookie 里。
// 超时取配置文件的 timeoutSeconds（改配置后保存会重建 client，新值立即生效）。
func newQbitClient() *http.Client {
	jar, _ := cookiejar.New(nil)
	return &http.Client{Jar: jar, Timeout: qbitTimeout()}
}

var (
	clientMu   sync.RWMutex
	qbitClient = newQbitClient()
)

// qbitHTTP 取当前使用的 HTTP 客户端（配置变更时会整体换掉，换掉即丢掉旧 SID）。
func qbitHTTP() *http.Client {
	clientMu.RLock()
	defer clientMu.RUnlock()
	return qbitClient
}

// resetQbitSession 丢掉 Cookie Jar 与登录态：连接信息变更后强制用新账号重新登录。
func resetQbitSession() {
	clientMu.Lock()
	qbitClient = newQbitClient()
	clientMu.Unlock()
	loginMu.Lock()
	loggedIn = false
	loginMu.Unlock()
}

// connMu 保护「可热更新」的配置：qbit 地址 / 用户名 / 密码 / 来源，
// 以及 pathMap / sessionTTL / rotateGrace / timeout / listen。
// 界面保存配置会在运行中改写它们，而每个请求都会并发读取。
// TOKEN 不在这里（由 tokenMu 保护）。
var connMu sync.RWMutex

// connNow 取当前生效的连接信息快照。
func connNow() (qbitURL, user, pass, source string) {
	connMu.RLock()
	defer connMu.RUnlock()
	return cfg.qbit, cfg.user, cfg.pass, cfg.source
}

// setConn 热更新连接信息（保存配置后调用）。
func setConn(qbitURL, user, pass, source string) {
	connMu.Lock()
	cfg.qbit, cfg.user, cfg.pass, cfg.source = qbitURL, user, pass, source
	connMu.Unlock()
}

// liveConfig 是运行中配置的一次性只读快照（界面回显用，避免逐字段加锁）。
type liveConfig struct {
	addr          string
	qbit          string
	user          string
	pass          string
	source        string
	pathMap       map[string]string
	sessionTTL    time.Duration
	rotateGrace   time.Duration
	timeout       time.Duration
	logRotateDays int
	configFile    string
	configError   string
}

// liveNow 取运行中配置的快照（pathMap 是副本，调用方随便用）。
func liveNow() liveConfig {
	connMu.RLock()
	defer connMu.RUnlock()
	pm := make(map[string]string, len(cfg.pathMap))
	for k, v := range cfg.pathMap {
		pm[k] = v
	}
	return liveConfig{
		addr:          cfg.addr,
		qbit:          cfg.qbit,
		user:          cfg.user,
		pass:          cfg.pass,
		source:        cfg.source,
		pathMap:       pm,
		sessionTTL:    cfg.sessionTTL,
		rotateGrace:   cfg.rotateGrace,
		timeout:       cfg.timeout,
		logRotateDays: normalizedLogRotateDays(cfg.logRotateDays),
		configFile:    cfg.configFile,
		configError:   cfg.configError,
	}
}

// applyLive 把配置文档里「能热更新」的字段写进运行配置（保存成功后调用）。
// listen 只有下次启动才生效——这里改的是内存里的值，正在跑的监听器不动。
func applyLive(doc configDoc) {
	connMu.Lock()
	defer connMu.Unlock()
	fresh, _ := configFromDoc(doc)
	cfg.addr = fresh.addr
	cfg.qbit, cfg.user, cfg.pass = fresh.qbit, fresh.user, fresh.pass
	cfg.source = "file"
	cfg.pathMap = fresh.pathMap
	cfg.sessionTTL = fresh.sessionTTL
	cfg.rotateGrace = fresh.rotateGrace
	cfg.timeout = fresh.timeout
	cfg.logRotateDays = fresh.logRotateDays
}

// qbitTimeout 是访问 qBittorrent 的单请求超时（来自配置文件的 timeoutSeconds）。
func qbitTimeout() time.Duration {
	connMu.RLock()
	defer connMu.RUnlock()
	if cfg.timeout > 0 {
		return cfg.timeout
	}
	return defaultTimeoutSeconds * time.Second
}

var (
	loginMu  sync.Mutex
	loggedIn bool
)

// loginQbit 用账号密码登录 qBittorrent WebUI，成功后 SID 落在传入 client 的 Cookie Jar 里。
// 注意：qbit 会校验 Referer 防 CSRF；请求体必须是 form 编码。
// 抽成独立函数是为了「测试连接」能用一次性 client 试新账号，而不打扰正在使用的会话。
func loginQbit(ctx context.Context, client *http.Client, base, user, pass string) error {
	form := url.Values{"username": {user}, "password": {pass}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/api/v2/auth/login", strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Referer", base)
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("无法连接 qBittorrent：请确认 qBittorrent 正在运行，并在「设置 → qBittorrent 连接」填写正确的 WebUI 地址")
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 256))
	// qBittorrent 5.x 登录成功返回 204 No Content（空 body），4.x 返回 200 + "Ok."。
	// 两种都算成功；只有 200 才需要再校验 body 文案。
	if resp.StatusCode == http.StatusNoContent {
		return nil
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("无法登录 qBittorrent：请确认 WebUI 地址/端口正确且 WebUI 已开启")
	}
	// 成功返回 "Ok."；账号密码错返回 "Fails."；触发了 IP 封禁会返回 "Your IP has been banned"
	text := strings.TrimSpace(string(body))
	switch {
	case strings.HasPrefix(text, "Ok"):
		return nil
	case strings.Contains(text, "banned"):
		return fmt.Errorf("qBittorrent 拒绝登录：来源 IP 已被封禁，请在 qBittorrent 中解除或更换来源 IP")
	default:
		return fmt.Errorf("qBittorrent 拒绝登录：用户名或密码不正确，请在「设置 → qBittorrent 连接」修改")
	}
}

// qbitLogin 用当前生效的连接信息登录，并把登录态记在全局。
func qbitLogin(ctx context.Context) error {
	loginMu.Lock()
	defer loginMu.Unlock()
	base, user, pass, _ := connNow()
	if err := loginQbit(ctx, qbitHTTP(), strings.TrimRight(base, "/"), user, pass); err != nil {
		return err
	}
	loggedIn = true
	return nil
}

// ensureLogin 仅在配置了账号密码时生效；白名单模式下是空操作。
func ensureLogin(ctx context.Context) error {
	if _, user, _, _ := connNow(); user == "" {
		return nil
	}
	loginMu.Lock()
	ok := loggedIn
	loginMu.Unlock()
	if ok {
		return nil
	}
	return qbitLogin(ctx)
}

// qbitDo 统一入口：自动登录、401/403 重新登录后重试一次。
func qbitDo(ctx context.Context, method, path string, body []byte, contentType string) (*http.Response, error) {
	if err := ensureLogin(ctx); err != nil {
		return nil, err
	}
	qbitBase, user, _, _ := connNow()
	base := strings.TrimRight(qbitBase, "/")
	for attempt := 0; ; attempt++ {
		var rdr io.Reader
		if body != nil {
			rdr = strings.NewReader(string(body))
		}
		req, err := http.NewRequestWithContext(ctx, method, base+path, rdr)
		if err != nil {
			return nil, err
		}
		if contentType != "" {
			req.Header.Set("Content-Type", contentType)
		}
		req.Header.Set("Referer", base)
		resp, err := qbitHTTP().Do(req)
		if err != nil {
			return nil, fmt.Errorf("无法连接 qBittorrent：请确认 qBittorrent 正在运行，并在「设置 → qBittorrent 连接」填写正确的 WebUI 地址")
		}
		// SID 过期：重新登录后重放一次请求
		if (resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden) && user != "" && attempt == 0 {
			resp.Body.Close()
			loginMu.Lock()
			loggedIn = false
			loginMu.Unlock()
			if err := qbitLogin(ctx); err != nil {
				return nil, err
			}
			continue
		}
		return resp, nil
	}
}

func qbitGet(ctx context.Context, path string, out any) error {
	resp, err := qbitDo(ctx, http.MethodGet, path, nil, "")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, user, _, _ := connNow()
		return qbitStatusErr(resp.StatusCode, user != "")
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

func qbitPost(ctx context.Context, path string, form url.Values) error {
	resp, err := qbitDo(ctx, http.MethodPost, path, []byte(form.Encode()), "application/x-www-form-urlencoded")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		_, user, _, _ := connNow()
		return qbitStatusErr(resp.StatusCode, user != "")
	}
	return nil
}

// resolvePath 把 qBittorrent 上报的路径映射成 qbitFM 本机能访问的路径；未配置则原样返回。
// pathMap 语义与 docker-compose 的卷挂载一致：{"本地路径": "容器内路径"}。
// pathMap 可以在界面上热更新，所以这里持读锁遍历。
func resolvePath(p string) string {
	connMu.RLock()
	defer connMu.RUnlock()
	return translatePath(p, cfg.pathMap)
}

// translatePath 用给定的 pathMap 翻译路径；未命中时原样返回。
// 调用方负责保证 pm 在使用期间不被改写（resolvePath 持读锁、/api/pathmap/test 用副本）。
func translatePath(p string, pm map[string]string) string {
	// 新语义：本地路径 → qBittorrent 内路径（按远端前缀最长匹配）
	if out, ok := mapPath(p, pm, false); ok {
		return out
	}
	// 兼容 0.8.6 及以前的旧方向：qBittorrent 内路径 → 本地路径
	if out, ok := mapPath(p, pm, true); ok {
		return out
	}
	return p
}

// mapPath 按前缀把 p 里的 from 段替换成 to；legacy=true 时按旧方向（从 key 到 value）解析。
func mapPath(p string, m map[string]string, legacy bool) (string, bool) {
	bestFrom, bestTo, bestLen := "", "", -1
	for k, v := range m {
		from, to := v, k // 新语义：value 是 qbit 路径，key 是本地路径
		if legacy {
			from, to = k, v
		}
		from = strings.TrimRight(from, "/")
		if from == "" {
			continue
		}
		if p == from || strings.HasPrefix(p, from+"/") {
			if len(from) > bestLen {
				bestFrom, bestTo, bestLen = from, strings.TrimRight(to, "/"), len(from)
			}
		}
	}
	if bestLen < 0 {
		return "", false
	}
	out := bestTo + strings.TrimPrefix(p, bestFrom)
	if out == "" {
		out = "/"
	}
	return out, true
}

// countSavePathMissing 统计「savePath 经 pathMap 翻译后在本机仍不存在」的条目数。
// savePath 为空（或翻译结果为空）的条目不计入；权限不足不算「不存在」，同样不计入。
// 这里只做 os.Stat，不改变任何 severity 判定。
func countSavePathMissing(items []item) int {
	n, _ := savePathMissingInfo(items)
	return n
}

// savePathMissingInfo 返回（缺失条目数, 去重后的 savePath 列表，最多 3 个）。
func savePathMissingInfo(items []item) (int, []string) {
	n := 0
	paths := make([]string, 0, 3)
	seen := map[string]struct{}{}
	for _, it := range items {
		sp := strings.TrimSpace(it.SavePath)
		if sp == "" {
			continue
		}
		local := resolvePath(sp)
		if local == "" {
			continue
		}
		if _, err := os.Stat(local); err != nil && !os.IsPermission(err) {
			n++
			if _, dup := seen[sp]; !dup {
				seen[sp] = struct{}{}
				if len(paths) < 3 {
					paths = append(paths, sp)
				}
			}
		}
	}
	return n, paths
}

// maxLocalTopDirs 是巡检响应里带回的本机根目录数量上限。
const maxLocalTopDirs = 12

// localTopDirExclude 是根目录下不该展示给用户的系统目录（data 保留：飞牛/群晖的数据卷）。
var localTopDirExclude = map[string]struct{}{
	"bin": {}, "boot": {}, "dev": {}, "etc": {}, "home": {}, "lib": {}, "lib32": {}, "lib64": {},
	"libx32": {}, "media": {}, "mnt": {}, "opt": {}, "proc": {}, "root": {}, "run": {}, "sbin": {},
	"srv": {}, "sys": {}, "tmp": {}, "usr": {}, "var": {}, "lost+found": {}, "app": {}, "config": {},
	"snap": {},
}

// filterTopDirs 把根目录名过滤成「/xxx」形式：排除系统目录、排序、截断到上限。
func filterTopDirs(names []string) []string {
	out := make([]string, 0, len(names))
	for _, n := range names {
		if n == "" {
			continue
		}
		if _, bad := localTopDirExclude[n]; bad {
			continue
		}
		out = append(out, "/"+n)
	}
	sort.Strings(out)
	if len(out) > maxLocalTopDirs {
		out = out[:maxLocalTopDirs]
	}
	return out
}

// localTopDirs 读「/」下的目录（不读目录内容），读不了就返回空，不影响巡检。
func localTopDirs() []string {
	ents, err := os.ReadDir("/")
	if err != nil {
		return nil
	}
	names := make([]string, 0, len(ents))
	for _, e := range ents {
		if e.IsDir() {
			names = append(names, e.Name())
		}
	}
	return filterTopDirs(names)
}

// pathExists 判断本机路径是否存在（用于识别旧版 pathMap 方向）。
func pathExists(p string) bool {
	if p == "" {
		return false
	}
	_, err := os.Stat(p)
	return err == nil
}

// classifySeverity 把「缺失文件」分成四态。
// 注意 missingFiles/error 是 qBittorrent 发现文件被外部删除后落的错误态
// （此时 progress 会变成 0），不能当成「还没下完」，否则用户手动删掉的种子
// 会被误判为 incomplete。未下完只认真正处于下载流程里的状态。
func classifySeverity(missingCount, fileCount int, progress float64, state string) string {
	switch {
	case missingCount == 0:
		return "ok"
	case progress < 0.999 && state != "missingFiles" && state != "error" &&
		!strings.HasPrefix(state, "paused") && !strings.HasPrefix(state, "stopped"):
		return "incomplete"
	case missingCount == fileCount:
		return "zombie"
	default:
		return "partial"
	}
}

func buildReport(ctx context.Context) *report {
	start := time.Now()
	var ts []torrent
	if err := qbitGet(ctx, "/api/v2/torrents/info", &ts); err != nil {
		return &report{GeneratedAt: time.Now(), Items: []item{}, Error: err.Error()}
	}

	items := make([]item, len(ts))
	sem := make(chan struct{}, 8)
	var wg sync.WaitGroup
	var permDenied int64
	var permMu sync.Mutex
	var permPath string
	for i, t := range ts {
		wg.Add(1)
		go func(i int, t torrent) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			it := item{Hash: t.Hash, Name: t.Name, State: t.State, Category: t.Category, Tags: parseTags(t.Tags),
				Progress: t.Progress, Size: t.Size, ContentPath: t.ContentPath, SavePath: t.SavePath}
			var files []torrentFile
			fctx, cancel := context.WithTimeout(ctx, 15*time.Second)
			err := qbitGet(fctx, "/api/v2/torrents/files?"+url.Values{"hash": {t.Hash}}.Encode(), &files)
			cancel()
			if err != nil || len(files) == 0 {
				it.Severity = "unknown"
				items[i] = it
				return
			}
			root := resolvePath(t.SavePath)
			it.FileCount = len(files)
			for _, f := range files {
				if f.Priority == 0 {
					it.DisabledCount++
				}
				p := filepath.Join(root, filepath.FromSlash(f.Name))
				fi, err := os.Stat(p)
				if err != nil {
					if os.IsPermission(err) {
						atomic.AddInt64(&permDenied, 1)
						permMu.Lock()
						if permPath == "" {
							permPath = root
						}
						permMu.Unlock()
					}
					it.MissingCount++
					it.MissingBytes += f.Size
					if len(it.MissingFiles) < maxMissingDetail {
						it.MissingFiles = append(it.MissingFiles, missingFile{Path: p, Size: f.Size})
					}
					continue
				}
				// 大小异常只比较「已存在」且进度已完成的种子：未下完/预分配的文件大小本来就对不上。
				if t.Progress >= sizeCheckMinProgress && fi.Size() != f.Size {
					it.SizeMismatchCount++
					if len(it.SizeMismatchFiles) < maxSizeMismatchDetail {
						it.SizeMismatchFiles = append(it.SizeMismatchFiles, sizeMismatchFile{
							Path: p, ExpectedSize: f.Size, ActualSize: fi.Size(),
						})
					}
				}
			}
			it.Severity = classifySeverity(it.MissingCount, it.FileCount, t.Progress, t.State)
			items[i] = it
		}(i, t)
	}
	wg.Wait()

	rep := &report{GeneratedAt: time.Now(), Total: len(items), Items: items}
	for _, it := range items {
		switch it.Severity {
		case "ok":
			rep.Ok++
		case "partial":
			rep.Partial++
		case "zombie":
			rep.Zombie++
			rep.ZombieBytes += it.Size
		case "incomplete":
			rep.Incomplete++
		}
		rep.TotalBytes += it.Size
	}
	sort.SliceStable(rep.Items, func(i, j int) bool {
		rank := func(s string) int {
			switch s {
			case "zombie":
				return 0
			case "partial":
				return 1
			case "unknown":
				return 2
			case "incomplete":
				return 3
			}
			return 4
		}
		if rank(rep.Items[i].Severity) != rank(rep.Items[j].Severity) {
			return rank(rep.Items[i].Severity) < rank(rep.Items[j].Severity)
		}
		return rep.Items[i].MissingBytes > rep.Items[j].MissingBytes
	})
	if atomic.LoadInt64(&permDenied) > 0 {
		permMu.Lock()
		dir := permPath
		permMu.Unlock()
		if dir == "" {
			dir = "下载目录"
		}
		if isFnosPackage() {
			rep.Error = fmt.Sprintf("无法读取下载目录 %s（没有访问权限）：请到飞牛「应用中心 → qbitFM → 应用设置 → 授权目录」添加该目录（只读即可）", dir)
		} else {
			rep.Error = fmt.Sprintf("无法读取下载目录 %s（没有访问权限）：请检查目录挂载/权限，或在「设置 → 路径映射」中将其映射到可访问的位置", dir)
		}
	}
	// 路径不匹配提示：只统计，不改 severity；读根目录失败也不影响巡检。
	rep.SavePathMissing, rep.MissingSavePaths = savePathMissingInfo(rep.Items)
	rep.LocalTopDirs = localTopDirs()
	rep.TookMs = time.Since(start).Milliseconds()
	return rep
}

// ---------------- 鉴权：会话 Cookie + 令牌头（CLI） ----------------
//
// 设计目标：浏览器地址栏/历史里永远不出现令牌。
//   - 登录：POST /api/login 提交令牌，服务端下发 HttpOnly 会话 Cookie（HMAC 签名，
//     密钥由当前令牌派生——令牌一变，旧会话自然失效）；
//   - CLI/脚本：继续用 X-Token / Authorization: Bearer；
//   - ?token= 只在 GET / 上做一次性引导：校验后 302 到干净的 /（地址栏不留痕）；
//   - #token= 由前端读取后 history.replaceState 抹掉，再 POST /api/login。
// 令牌比较一律走 crypto/subtle.ConstantTimeCompare，不再用 ==。

const (
	sessionCookieName = "qbitfm_session"
	csrfHeader        = "X-Requested-With"
	csrfHeaderValue   = "qbitfm"
	// sessionKeyLabel 是会话签名密钥的派生标签，改它等于让所有旧会话失效。
	sessionKeyLabel    = "qbitfm-session-key-v1"
	defaultSessionTTL  = 7 * 24 * time.Hour
	defaultRotateGrace = 10 * time.Minute
	// 登录失败限速：同一 IP 在窗口内失败 max 次后返回 429。
	defaultLoginMaxFails = 10
	defaultLoginWindow   = 15 * time.Minute
)

// currentToken / currentTokenSource / currentTokenPath 是带锁的读取入口。
// 令牌只来自令牌文件；临时令牌（未能落盘）与「生成失败」的 tokenPath 为空。
func currentToken() string {
	tokenMu.RLock()
	defer tokenMu.RUnlock()
	return cfg.token
}

func currentTokenSource() string {
	tokenMu.RLock()
	defer tokenMu.RUnlock()
	return cfg.tokenSource
}

func currentTokenPath() string {
	tokenMu.RLock()
	defer tokenMu.RUnlock()
	return cfg.tokenPath
}

// setTokenState 在轮换成功后原子更新内存里的令牌状态（调用方负责落盘）。
func setTokenState(token, source, path string) {
	tokenMu.Lock()
	defer tokenMu.Unlock()
	cfg.token = token
	cfg.tokenSource = source
	cfg.tokenPath = path
}

// tokenSourceKind 把来源说明归一成三类：file / temp / none。
// 只有 file（令牌文件可写）才允许在界面上轮换。
//
// 注意：环境变量来源已经彻底移除，历史值 "env" 不再有任何分支——
// 它会落到 none（不鉴权/未知来源），不会悄悄变成可写来源。
func tokenSourceKind(src string) string {
	switch {
	case strings.HasPrefix(src, "file:"), strings.HasPrefix(src, "generated:"):
		return "file"
	case src == "generated-temp":
		return "temp"
	default:
		return "none"
	}
}

// constantTimeEqual 是令牌比较的唯一入口：长度不同或任一为空都直接判否。
func constantTimeEqual(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

// ---------------- 旧令牌宽限（轮换后 10 分钟） ----------------
// 只放内存，进程重启即清空；轮换后其它浏览器/书签还能用旧令牌完成一次引导登录。
type graceEntry struct {
	token string
	until time.Time
}

var (
	graceMu   sync.Mutex
	graceList []graceEntry
)

func pushGraceToken(tok string, ttl time.Duration) {
	if tok == "" || ttl <= 0 {
		return
	}
	now := time.Now()
	graceMu.Lock()
	defer graceMu.Unlock()
	keep := graceList[:0]
	for _, g := range graceList {
		if g.until.After(now) && g.token != tok {
			keep = append(keep, g)
		}
	}
	graceList = append(keep, graceEntry{token: tok, until: now.Add(ttl)})
}

func graceTokenValid(tok string) bool {
	if tok == "" {
		return false
	}
	now := time.Now()
	graceMu.Lock()
	defer graceMu.Unlock()
	ok := false
	keep := graceList[:0]
	for _, g := range graceList {
		if !g.until.After(now) {
			continue
		}
		keep = append(keep, g)
		if constantTimeEqual(g.token, tok) {
			ok = true
		}
	}
	graceList = keep
	return ok
}

func clearGraceTokens() {
	graceMu.Lock()
	graceList = nil
	graceMu.Unlock()
}

// checkToken 判断一个令牌值是否有效：当前令牌优先，其次是宽限期内的旧令牌。
func checkToken(tok string) bool {
	cur := currentToken()
	if cur == "" {
		return true // 令牌生成失败时的兜底（保持旧行为：不鉴权）
	}
	if constantTimeEqual(tok, cur) {
		return true
	}
	return graceTokenValid(tok)
}

// ---------------- 会话 Cookie（HMAC-SHA256 签名，不落盘） ----------------

// sessionKey 由当前令牌派生：令牌变化 = 签名密钥变化 = 旧会话立即失效。
func sessionKey() []byte {
	mac := hmac.New(sha256.New, []byte(sessionKeyLabel))
	mac.Write([]byte(currentToken()))
	return mac.Sum(nil)
}

func sessionMAC(expStr string) string {
	mac := hmac.New(sha256.New, sessionKey())
	mac.Write([]byte(expStr))
	return hex.EncodeToString(mac.Sum(nil))
}

// signSession 生成 "<过期时间戳>.<HMAC>" 形式的 Cookie 值。
func signSession(exp int64) string {
	e := strconv.FormatInt(exp, 10)
	return e + "." + sessionMAC(e)
}

// validSession 校验签名与过期时间；签名比较是常数时间。
func validSession(v string) bool {
	i := strings.IndexByte(v, '.')
	if i <= 0 || i == len(v)-1 {
		return false
	}
	expStr, sig := v[:i], v[i+1:]
	if subtle.ConstantTimeCompare([]byte(sig), []byte(sessionMAC(expStr))) != 1 {
		return false
	}
	exp, err := strconv.ParseInt(expStr, 10, 64)
	if err != nil {
		return false
	}
	return time.Now().Unix() < exp
}

func sessionTTLOf() time.Duration {
	connMu.RLock()
	defer connMu.RUnlock()
	if cfg.sessionTTL > 0 {
		return cfg.sessionTTL
	}
	return defaultSessionTTL
}

func rotateGraceOf() time.Duration {
	connMu.RLock()
	defer connMu.RUnlock()
	if cfg.rotateGrace > 0 {
		return cfg.rotateGrace
	}
	return defaultRotateGrace
}

// requestIsHTTPS：直连 TLS，或反向代理声明了 X-Forwarded-Proto: https。
// 纯内网 HTTP 不加 Secure，否则浏览器不会回传 Cookie、登录直接失效。
func requestIsHTTPS(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	xf := r.Header.Get("X-Forwarded-Proto")
	if i := strings.IndexByte(xf, ','); i >= 0 {
		xf = xf[:i]
	}
	return strings.EqualFold(strings.TrimSpace(xf), "https")
}

func setSessionCookie(w http.ResponseWriter, r *http.Request) {
	ttl := sessionTTLOf()
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    signSession(time.Now().Add(ttl).Unix()),
		Path:     "/",
		MaxAge:   int(ttl.Seconds()),
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
		Secure:   requestIsHTTPS(r),
	})
}

func clearSessionCookie(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
	})
}

// ---------------- 请求鉴权 ----------------

type authResult struct {
	ok bool
	// viaCookie 表示本次是靠会话 Cookie 通过鉴权的——写操作必须再带 CSRF 头。
	viaCookie bool
}

func bearerToken(r *http.Request) string {
	h := r.Header.Get("Authorization")
	if len(h) < 7 || !strings.EqualFold(h[:7], "bearer ") {
		return ""
	}
	return strings.TrimSpace(h[7:])
}

// authInfo 只认两个非浏览器入口（X-Token / Bearer）和会话 Cookie。
// 刻意不再接受 ?token= 与旧的明文 token Cookie：前者会留在地址栏/历史/反代日志里。
func authInfo(r *http.Request) authResult {
	if currentToken() == "" {
		return authResult{ok: true}
	}
	if t := r.Header.Get("X-Token"); t != "" && checkToken(t) {
		return authResult{ok: true}
	}
	if t := bearerToken(r); t != "" && checkToken(t) {
		return authResult{ok: true}
	}
	if c, err := r.Cookie(sessionCookieName); err == nil && validSession(c.Value) {
		return authResult{ok: true, viaCookie: true}
	}
	return authResult{}
}

func authOK(r *http.Request) bool { return authInfo(r).ok }

// requireAuth 是接口的统一入口。write=true 时，会话 Cookie 鉴权的请求还必须带
// 自定义头 X-Requested-With: qbitfm（跨站表单无法伪造自定义头；SameSite=Strict 是第二道防线）。
// X-Token / Bearer 的 CLI 请求不需要这个头。
func requireAuth(w http.ResponseWriter, r *http.Request, write bool) bool {
	ar := authInfo(r)
	if !ar.ok {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "token 无效"})
		return false
	}
	if write && ar.viaCookie && r.Header.Get(csrfHeader) != csrfHeaderValue {
		writeJSON(w, http.StatusForbidden, map[string]any{
			"error": "缺少 CSRF 防护头 X-Requested-With: qbitfm（浏览器操作请刷新页面后重试；脚本/CLI 请改用 X-Token 头）",
			"code":  "csrf",
		})
		return false
	}
	return true
}

// clientIP 只取 TCP 对端地址，不信任 X-Forwarded-For（可伪造）。
// 反代后所有请求会共享同一个 IP，限速粒度变粗——这是有意的安全默认值。
func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// ---------------- 登录失败限速（内存，进程重启清零） ----------------

type failLimiter struct {
	mu     sync.Mutex
	max    int
	window time.Duration
	hits   map[string][]time.Time
}

func newFailLimiter(max int, window time.Duration) *failLimiter {
	return &failLimiter{max: max, window: window, hits: map[string][]time.Time{}}
}

// recent 返回窗口内的失败时间点，并顺手清理过期记录。
func (l *failLimiter) recent(key string, now time.Time) []time.Time {
	list := l.hits[key]
	keep := list[:0]
	for _, ts := range list {
		if now.Sub(ts) < l.window {
			keep = append(keep, ts)
		}
	}
	if len(keep) == 0 {
		delete(l.hits, key)
		return nil
	}
	l.hits[key] = keep
	return keep
}

func (l *failLimiter) allow(key string) bool {
	if l == nil || l.max <= 0 {
		return true
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.recent(key, time.Now())) < l.max
}

func (l *failLimiter) fail(key string) {
	if l == nil || l.max <= 0 {
		return
	}
	now := time.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	l.hits[key] = append(l.recent(key, now), now)
}

func (l *failLimiter) reset(key string) {
	if l == nil {
		return
	}
	l.mu.Lock()
	delete(l.hits, key)
	l.mu.Unlock()
}

var loginFailures = newFailLimiter(defaultLoginMaxFails, defaultLoginWindow)

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func handleAudit(w http.ResponseWriter, r *http.Request) {
	cacheMu.Lock()
	defer cacheMu.Unlock()
	force := r.URL.Query().Get("refresh") == "1"
	if !force && cacheRep != nil && time.Since(cacheAt) < 60*time.Second {
		writeJSON(w, 200, cacheRep)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Minute)
	defer cancel()
	rep := buildReport(ctx)
	cacheRep, cacheAt = rep, time.Now()
	writeJSON(w, 200, rep)
}

func handleTorrentAction(w http.ResponseWriter, r *http.Request, endpoint string, form url.Values) {
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	err := qbitPost(ctx, endpoint, form)
	// 写操作记操作日志（成功/失败都记）；调用时缓存还在，可顺便带上种子名。
	logTorrentAction(actionOfEndpoint(endpoint), splitHashList(form.Get("hashes")), err)
	if err != nil {
		writeJSON(w, 502, map[string]string{"error": err.Error()})
		return
	}
	cacheMu.Lock()
	cacheRep = nil // 让下一次刷新重新扫描
	cacheMu.Unlock()
	writeJSON(w, 200, map[string]string{"ok": "1"})
}

// fillResult 是单个种子的补齐结果。三步（恢复优先级 / 重新校验 / 开始下载）逐步如实回报，
// 某一步失败不影响其它种子，整体 HTTP 仍是 200，由前端逐条展示 error（B-002）。
type fillResult struct {
	Hash      string `json:"hash"`
	Files     int    `json:"files"`
	Rechecked bool   `json:"rechecked"`
	Started   bool   `json:"started"`
	Error     string `json:"error"`
}

// fillTorrent 对单个种子执行完整补齐：filePrio 全部 → 1 → recheck → start。
// 顺序不能换：不先把「不下载」（priority=0）清掉，recheck 之后缺失文件仍是「不下载」，
// start 也不会把它下回来；recheck 必须在 start 之前，否则等于拿旧状态直接开下。
func fillTorrent(ctx context.Context, hash string) fillResult {
	res := fillResult{Hash: hash}
	var files []torrentFile
	if err := qbitGet(ctx, "/api/v2/torrents/files?"+url.Values{"hash": {hash}}.Encode(), &files); err != nil {
		res.Error = "读取文件列表失败：" + err.Error()
		return res
	}
	res.Files = len(files)
	if len(files) == 0 {
		res.Error = "该种子没有文件列表，未做任何改动"
		return res
	}
	// qBittorrent 的 filePrio 用文件在列表里的下标（0..n-1）标识文件。
	ids := make([]string, len(files))
	for i := range files {
		ids[i] = strconv.Itoa(i)
	}
	var errs []string
	if err := qbitPost(ctx, "/api/v2/torrents/filePrio", url.Values{
		"hash":     {hash},
		"ids":      {strings.Join(ids, "|")},
		"priority": {"1"},
	}); err != nil {
		errs = append(errs, "恢复文件优先级失败："+err.Error())
	}
	if err := qbitPost(ctx, "/api/v2/torrents/recheck", url.Values{"hashes": {hash}}); err != nil {
		errs = append(errs, "重新校验失败："+err.Error())
	} else {
		res.Rechecked = true
	}
	if err := qbitPost(ctx, "/api/v2/torrents/start", url.Values{"hashes": {hash}}); err != nil {
		errs = append(errs, "开始下载失败："+err.Error())
	} else {
		res.Started = true
	}
	res.Error = strings.Join(errs, "；")
	return res
}

// handleFill 是 POST /api/torrents/fill：完整补齐（校验 + 开始下载缺失文件）。
// 与 /recheck 的区别就是最后那步 start——「补齐」必须真的会下载，否则名不副实。
func handleFill(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	hashes, err := parseHashes(r.FormValue("hashes"))
	if err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	if len(hashes) == 0 {
		writeJSON(w, 400, map[string]string{"error": "缺少 hashes"})
		return
	}
	if len(hashes) > maxRecheckBatch {
		writeJSON(w, 400, map[string]string{"error": fmt.Sprintf(
			"一次最多重新校验 %d 个种子（本次 %d 个），请分批操作；大包重新校验会读全量数据，同时跑多个会拖慢磁盘与带宽",
			maxRecheckBatch, len(hashes))})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
	defer cancel()
	results := make([]fillResult, 0, len(hashes))
	for _, h := range hashes {
		results = append(results, fillTorrent(ctx, h))
	}
	logFillResults(results)
	cacheMu.Lock()
	cacheRep = nil // 优先级 / 状态都变了，让下一次巡检重新扫描
	cacheMu.Unlock()
	writeJSON(w, 200, map[string]any{"ok": "1", "results": results})
}

// ---------------- 导出种子（.torrent） ----------------

const (
	// maxExportHashes 一次最多导出多少个种子的 .torrent。
	maxExportHashes = 200
	// maxTorrentFileBytes 单个 .torrent 的大小上限，防止异常响应撑爆内存。
	maxTorrentFileBytes = 64 << 20
)

// validExportHash 校验 hash 只能是 40 位（v1）或 64 位（v2）十六进制，
// 避免把任意字符串拼进 qBittorrent 查询串。
func validExportHash(h string) bool {
	if len(h) != 40 && len(h) != 64 {
		return false
	}
	for i := 0; i < len(h); i++ {
		c := h[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

// sanitizeTorrentName 把种子名清洗成可安全用作文件名的形式：
// 把 / \\ : * ? " < > | 与控制字符换成 _，去首尾空格和点，最长 120 字符，空名回退 fallback。
func sanitizeTorrentName(name, fallback string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		name = fallback
	}
	var b strings.Builder
	for _, r := range name {
		switch {
		case r < 0x20 || r == 0x7f:
			b.WriteRune('_')
		case strings.ContainsRune(`/\\:*?"<>|`, r):
			b.WriteRune('_')
		default:
			b.WriteRune(r)
		}
	}
	s := strings.Trim(b.String(), " .")
	if rs := []rune(s); len(rs) > 120 {
		s = strings.Trim(string(rs[:120]), " .")
	}
	if s == "" {
		s = fallback
	}
	if s == "" {
		s = "unnamed"
	}
	return s
}

// friendlyQbitErr 只保留面向用户的友好中文错误，不泄露 qbit 内部路径/状态码。
func friendlyQbitErr(err error) string {
	if err == nil {
		return ""
	}
	s := err.Error()
	for _, prefix := range []string{"无法连接 qBittorrent", "无法登录 qBittorrent", "qBittorrent 拒绝", "qBittorrent 要求登录", "导出失败", "读取 .torrent", "种子文件", "qBittorrent 返回"} {
		if strings.HasPrefix(s, prefix) {
			return s
		}
	}
	return "无法连接 qBittorrent：请检查「设置 → qBittorrent 连接」"
}

// fetchTorrentBytes 从 qBittorrent 取单个种子的 .torrent 字节。
func fetchTorrentBytes(ctx context.Context, hash string) ([]byte, error) {
	resp, err := qbitDo(ctx, http.MethodGet, "/api/v2/torrents/export?"+url.Values{"hash": {hash}}.Encode(), nil, "")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("导出失败：qBittorrent 未返回该种子的 .torrent 文件")
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxTorrentFileBytes+1))
	if err != nil {
		return nil, fmt.Errorf("读取 .torrent 文件失败")
	}
	if len(b) > maxTorrentFileBytes {
		return nil, fmt.Errorf("种子文件超过大小上限")
	}
	if len(b) == 0 {
		return nil, fmt.Errorf("qBittorrent 返回了空的 .torrent 文件")
	}
	return b, nil
}

// rfc5987Escape 对 filename* 的值做百分号编码（RFC 5987 / RFC 8187）。
func rfc5987Escape(s string) string {
	return strings.ReplaceAll(url.QueryEscape(s), "+", "%20")
}

func uniqueZipName(base string, used map[string]int) string {
	name := base + ".torrent"
	if used[name] == 0 {
		used[name] = 1
		return name
	}
	for i := 2; ; i++ {
		n := fmt.Sprintf("%s (%d).torrent", base, i)
		if used[n] == 0 {
			used[n] = 1
			return n
		}
	}
}

// handleExportTorrents 是 POST /api/torrents/export：把选中种子的 .torrent 导出下载。
// 单个 hash 直接回 .torrent 字节；多个打包成 zip（失败的写进 _failed.txt）。
// 纯导出，不改变 qBittorrent 状态，因此不记录操作日志。
func handleExportTorrents(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, 405, map[string]string{"error": "POST only"})
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	var req struct {
		Hashes []string `json:"hashes"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, 400, map[string]string{"error": "请求体格式错误：需要 JSON {\"hashes\":[\"...\"]}"})
		return
	}
	if len(req.Hashes) == 0 {
		writeJSON(w, 400, map[string]string{"error": "缺少 hashes"})
		return
	}
	if len(req.Hashes) > maxExportHashes {
		writeJSON(w, 400, map[string]string{"error": fmt.Sprintf("一次最多导出 %d 个种子（本次 %d 个），请分批操作", maxExportHashes, len(req.Hashes))})
		return
	}
	hashes := make([]string, 0, len(req.Hashes))
	seen := make(map[string]struct{}, len(req.Hashes))
	for _, h := range req.Hashes {
		h = strings.TrimSpace(h)
		if !validExportHash(h) {
			writeJSON(w, 400, map[string]string{"error": fmt.Sprintf("hash 格式不合法：%q", h)})
			return
		}
		key := strings.ToLower(h)
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		hashes = append(hashes, h)
	}
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
	defer cancel()

	if len(hashes) == 1 {
		h := hashes[0]
		b, err := fetchTorrentBytes(ctx, h)
		if err != nil {
			writeJSON(w, 502, map[string]string{"error": friendlyQbitErr(err)})
			return
		}
		name := sanitizeTorrentName(cachedTorrentName(h), h)
		filename := name + ".torrent"
		w.Header().Set("Content-Type", "application/x-bittorrent")
		w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=\"%s.torrent\"; filename*=UTF-8''%s", h, rfc5987Escape(filename)))
		w.Header().Set("Content-Length", strconv.Itoa(len(b)))
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(b)
		return
	}

	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	used := map[string]int{}
	var failed []string
	okCount := 0
	for _, h := range hashes {
		b, err := fetchTorrentBytes(ctx, h)
		if err != nil {
			failed = append(failed, h+": "+friendlyQbitErr(err))
			continue
		}
		base := sanitizeTorrentName(cachedTorrentName(h), h)
		zwName := uniqueZipName(base, used)
		fw, err := zw.Create(zwName)
		if err != nil {
			failed = append(failed, h+": 写入压缩包失败")
			continue
		}
		if _, err := fw.Write(b); err != nil {
			failed = append(failed, h+": 写入压缩包失败")
			continue
		}
		okCount++
	}
	if len(failed) > 0 {
		fw, err := zw.Create("_failed.txt")
		if err == nil {
			_, _ = fw.Write([]byte(strings.Join(failed, "\n") + "\n"))
		}
	}
	if err := zw.Close(); err != nil {
		writeJSON(w, 502, map[string]string{"error": "打包种子文件失败"})
		return
	}
	if okCount == 0 {
		writeJSON(w, 502, map[string]string{"error": "导出失败：所选种子都无法从 qBittorrent 导出"})
		return
	}
	zipName := "qbitfm-torrents-" + time.Now().Format("20060102-1504") + ".zip"
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=\"%s\"", zipName))
	w.Header().Set("Content-Length", strconv.Itoa(buf.Len()))
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(buf.Bytes())
}

// ---------------- 配置：唯一来源 = 配置文件 ----------------
//
// 本程序不读取任何环境变量。监听地址、qBittorrent 连接、路径映射、会话有效期、
// 轮换宽限期、超时全部来自配置文件（-config 指定；不给时按部署形态取默认路径）。
// 访问令牌只来自与配置文件同目录的 token 文件。
//
// 配置文件是唯一真相：界面「保存」写的也是这个文件；改了 listen 需要重启进程
// 才生效（界面只提示，不会偷偷重启）。

const (
	// 容器标记文件：存在即认为是容器环境（用于推导默认监听地址 / 默认配置路径）。
	defaultContainerMarker = "/.dockerenv"
	// defaultQbitURL 是配置文件没写 qbitUrl 时的 qBittorrent WebUI 地址。
	defaultQbitURL = "http://127.0.0.1:10001"
	// defaultTimeoutSeconds 是访问 qBittorrent 的 HTTP 超时（秒）。
	defaultTimeoutSeconds = 30
	// maxTimeoutSeconds 是 timeoutSeconds 的上限，防止把超时写成天文数字。
	maxTimeoutSeconds = 3600
)

// pathMapJSON 是 pathMap 在配置文件里的形态，两种写法都接受：
//   - 对象：{"本地路径": "容器内路径"}（与 docker-compose 挂载写法一致，推荐）
//   - 字符串数组：["本地路径:容器内路径"]（兼容写法的数组形式，也接受旧的 "=" 分隔）
//
// 两种写法最终都归一成 map，程序内部只认 map。
type pathMapJSON map[string]string

// parsePathMapPairs 解析 "a:b,c:d"（docker-compose 卷挂载写法）或旧的
// "a=b,c=d" 这种逗号分隔的映射串；同一串里两种分隔符可以混用，
// 每段取最早出现的 ":" 或 "="，分隔符在行首 / 没有分隔符的段跳过。
func parsePathMapPairs(raw string, out map[string]string) {
	for _, pair := range strings.Split(raw, ",") {
		pair = strings.TrimSpace(pair)
		if pair == "" {
			continue
		}
		sep := strings.IndexAny(pair, ":=")
		if sep <= 0 {
			continue
		}
		from := strings.TrimSpace(pair[:sep])
		if from == "" {
			continue
		}
		out[from] = strings.TrimSpace(pair[sep+1:])
	}
}

// UnmarshalJSON 兼容对象与字符串数组两种 pathMap 写法。
func (m *pathMapJSON) UnmarshalJSON(b []byte) error {
	s := strings.TrimSpace(string(b))
	if s == "" || s == "null" {
		*m = nil
		return nil
	}
	out := map[string]string{}
	if s[0] == '[' {
		var arr []string
		if err := json.Unmarshal([]byte(s), &arr); err != nil {
			return fmt.Errorf("pathMap 数组里必须都是 \"本地路径:容器内路径\" 字符串：%v", err)
		}
		for _, pair := range arr {
			parsePathMapPairs(pair, out)
		}
	} else {
		var obj map[string]string
		if err := json.Unmarshal([]byte(s), &obj); err != nil {
			// 再给一次机会：整串 "a=/b,c=/d"
			var single string
			if err2 := json.Unmarshal([]byte(s), &single); err2 != nil {
				return fmt.Errorf("pathMap 只支持对象或字符串数组：%v", err)
			}
			parsePathMapPairs(single, out)
		} else {
			for k, v := range obj {
				if k = strings.TrimSpace(k); k == "" {
					continue
				}
				out[k] = strings.TrimSpace(v)
			}
		}
	}
	*m = out
	return nil
}

// configDoc 是配置文件的结构，也是 POST /api/config 能写的全部字段。
// 全部字段可省略：省略即用内置默认值。
type configDoc struct {
	Listen         string      `json:"listen"`
	QbitURL        string      `json:"qbitUrl"`
	QbitUser       string      `json:"qbitUser"`
	QbitPass       string      `json:"qbitPass"`
	PathMap        pathMapJSON `json:"pathMap"`
	SessionTTL     string      `json:"sessionTTL"`
	RotateGrace    string      `json:"rotateGrace"`
	TimeoutSeconds int         `json:"timeoutSeconds"`
	LogRotateDays  int         `json:"logRotateDays"`
}

// configDocKeys 是配置文件认识的字段名，用来提示拼写错误（未知字段忽略但会告警）。
var configDocKeys = map[string]struct{}{
	"listen":         {},
	"qbitUrl":        {},
	"qbitUser":       {},
	"qbitPass":       {},
	"pathMap":        {},
	"sessionTTL":     {},
	"rotateGrace":    {},
	"timeoutSeconds": {},
	"logRotateDays":  {},
	// allowIPv6 是 0.8.6 早期版本短暂提供过的字段；现在固定只监听 IPv4，旧配置里出现它时忽略且不告警。
	"allowIPv6": {},
}

// readConfigDoc 读配置文件：返回解析结果、未知字段列表与错误。
// 未知字段只提示不报错——一个拼写错误不该让服务起不来。
func readConfigDoc(path string) (configDoc, []string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return configDoc{}, nil, err
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(b, &raw); err != nil {
		return configDoc{}, nil, fmt.Errorf("配置文件不是合法 JSON：%v", err)
	}
	var doc configDoc
	if err := json.Unmarshal(b, &doc); err != nil {
		return configDoc{}, nil, fmt.Errorf("配置文件字段类型不对：%v", err)
	}
	unknown := make([]string, 0, 4)
	for k := range raw {
		if _, ok := configDocKeys[k]; !ok {
			unknown = append(unknown, k)
		}
	}
	sort.Strings(unknown)
	return doc, unknown, nil
}

// durationFromDoc 解析配置里的时长字段；空 = 默认值，写错 = 默认值 + 一条问题说明。
func durationFromDoc(raw string, def time.Duration, field string, problems *[]string) time.Duration {
	s := strings.TrimSpace(raw)
	if s == "" {
		return def
	}
	d, err := time.ParseDuration(s)
	if err != nil || d <= 0 {
		*problems = append(*problems, fmt.Sprintf(
			"%s=%q 不是合法正时长（例如 168h / 10m / 30s），已改用默认 %s", field, s, def))
		return def
	}
	return d
}

// configFromDoc 把配置文档转成运行时配置：缺字段用默认值，坏字段记问题但不中断启动。
func configFromDoc(doc configDoc) (config, string) {
	problems := make([]string, 0, 4)
	c := config{
		addr:          defaultListenAddr(),
		qbit:          defaultQbitURL,
		pathMap:       map[string]string{},
		timeout:       defaultTimeoutSeconds * time.Second,
		sessionTTL:    defaultSessionTTL,
		rotateGrace:   defaultRotateGrace,
		logRotateDays: defaultLogRotateDays,
		source:        "file",
	}
	if s := strings.TrimSpace(doc.Listen); s != "" {
		if _, _, err := net.SplitHostPort(s); err != nil {
			problems = append(problems, fmt.Sprintf(
				"listen=%q 不是合法的 host:port（%v），已改用默认 %s", s, err, defaultListenAddr()))
		} else {
			c.addr = s
		}
	}
	if s := strings.TrimSpace(doc.QbitURL); s != "" {
		if n, err := normalizeQbitURL(s); err != nil {
			problems = append(problems, fmt.Sprintf("qbitUrl=%q 不合法（%v），仍按原样使用", s, err))
			c.qbit = strings.TrimRight(s, "/")
		} else {
			c.qbit = n
		}
	}
	c.user = strings.TrimSpace(doc.QbitUser)
	c.pass = doc.QbitPass
	if len(doc.PathMap) > 0 {
		c.pathMap = make(map[string]string, len(doc.PathMap))
		for k, v := range doc.PathMap {
			c.pathMap[k] = v
		}
		// 旧版（≤0.8.6）方向是「qBit 路径 → 本地路径」；若 key 本机不存在而 value 存在，
		// 判定为旧写法并自动交换为「本地路径 → qBit 路径」。
		for k, v := range doc.PathMap {
			if !pathExists(k) && pathExists(v) {
				delete(c.pathMap, k)
				c.pathMap[v] = k
				log.Printf("pathMap 检测到旧方向写法 %q=%q，已自动改为 %q=%q", k, v, v, k)
			}
		}
	}
	c.sessionTTL = durationFromDoc(doc.SessionTTL, c.sessionTTL, "sessionTTL", &problems)
	c.rotateGrace = durationFromDoc(doc.RotateGrace, c.rotateGrace, "rotateGrace", &problems)
	if doc.TimeoutSeconds != 0 {
		if doc.TimeoutSeconds < 0 || doc.TimeoutSeconds > maxTimeoutSeconds {
			problems = append(problems, fmt.Sprintf(
				"timeoutSeconds=%d 超出 0..%d，已改用默认 %d",
				doc.TimeoutSeconds, maxTimeoutSeconds, defaultTimeoutSeconds))
		} else {
			c.timeout = time.Duration(doc.TimeoutSeconds) * time.Second
		}
	}
	if doc.LogRotateDays != 0 {
		if doc.LogRotateDays < 1 || doc.LogRotateDays > maxLogRotateDays {
			problems = append(problems, fmt.Sprintf(
				"logRotateDays=%d 超出 1..%d，已改用默认 %d",
				doc.LogRotateDays, maxLogRotateDays, defaultLogRotateDays))
		} else {
			c.logRotateDays = doc.LogRotateDays
		}
	}
	return c, strings.Join(problems, "；")
}

// mergedWithDoc 在保留运行时状态（令牌、配置文件路径）的前提下套用配置文档。
func (c config) mergedWithDoc(doc configDoc) (config, string) {
	fresh, problem := configFromDoc(doc)
	fresh.configFile = c.configFile
	fresh.token = c.token
	fresh.tokenSource = c.tokenSource
	fresh.tokenPath = c.tokenPath
	return fresh, problem
}

// docOf 把运行时配置还原成配置文档（写盘 / 界面回显用）。
// 写盘时字段写全，让配置文件自己就是文档。
func (c config) docOf() configDoc {
	pm := make(pathMapJSON, len(c.pathMap))
	for k, v := range c.pathMap {
		pm[k] = v
	}
	return configDoc{
		Listen:         c.addr,
		QbitURL:        c.qbit,
		QbitUser:       c.user,
		QbitPass:       c.pass,
		PathMap:        pm,
		SessionTTL:     compactDuration(c.sessionTTL),
		RotateGrace:    compactDuration(c.rotateGrace),
		TimeoutSeconds: int(c.timeout / time.Second),
		LogRotateDays:  normalizedLogRotateDays(c.logRotateDays),
	}
}

// validateConfigDoc 严格校验界面提交的配置：界面上写错要当场报错，不能悄悄退回默认值。
func validateConfigDoc(doc configDoc) error {
	listen := strings.TrimSpace(doc.Listen)
	if listen == "" {
		return fmt.Errorf("listen 不能为空（例如 0.0.0.0:18099 或 127.0.0.1:18080）")
	}
	if _, _, err := net.SplitHostPort(listen); err != nil {
		return fmt.Errorf("listen=%q 不是合法的 host:port（例如 0.0.0.0:18099）", listen)
	}
	for _, f := range []struct{ name, val string }{
		{"sessionTTL", doc.SessionTTL},
		{"rotateGrace", doc.RotateGrace},
	} {
		v := strings.TrimSpace(f.val)
		if v == "" {
			continue
		}
		d, err := time.ParseDuration(v)
		if err != nil || d <= 0 {
			return fmt.Errorf("%s=%q 不是合法正时长（例如 168h / 10m）", f.name, v)
		}
	}
	if doc.TimeoutSeconds <= 0 || doc.TimeoutSeconds > maxTimeoutSeconds {
		return fmt.Errorf("timeoutSeconds 需在 1..%d 之间", maxTimeoutSeconds)
	}
	if doc.LogRotateDays < 1 || doc.LogRotateDays > maxLogRotateDays {
		return fmt.Errorf("logRotateDays 需在 1..%d 之间（默认 %d）", maxLogRotateDays, defaultLogRotateDays)
	}
	return nil
}

// loadConfig 读取配置文件并写入全局 cfg。任何问题都不阻断启动：
// 记录到 cfg.configError（界面可见）+ 启动日志，服务仍按默认值/文件里能用的字段起来。
func loadConfig(path string) {
	var doc configDoc
	problems := make([]string, 0, 2)
	missing := false
	if strings.TrimSpace(path) == "" {
		problems = append(problems, "未指定配置文件（-config），使用内置默认值")
	} else if _, err := os.Stat(path); err != nil {
		if os.IsNotExist(err) {
			missing = true
		} else {
			problems = append(problems, fmt.Sprintf("无法访问配置文件 %s（%v），使用内置默认值", path, err))
		}
	} else if d, unknown, err := readConfigDoc(path); err != nil {
		problems = append(problems, err.Error()+"，已改用内置默认值")
	} else {
		doc = d
		if len(unknown) > 0 {
			log.Printf("警告：配置文件 %s 含未知字段 %s（拼写错误？已忽略）",
				path, strings.Join(unknown, "、"))
		}
	}
	fresh, prob := configFromDoc(doc)
	if prob != "" {
		problems = append(problems, prob)
	}
	fresh.configFile = path
	// 首次启动必须把配置真正落盘：配置文件是 qbit 连接（地址/账号/密码）的唯一住所，
	// 不能只停留在内存默认值——否则「备份 config/ 就够了」这句话是假的。
	if missing {
		if err := writeConfigFile(path, fresh.docOf()); err != nil {
			log.Printf("警告：配置文件 %s 不存在且无法创建（%v）：本次运行使用内置默认值，"+
				"界面保存也会失败；请检查该目录是否存在且可写", path, err)
			problems = append(problems, fmt.Sprintf(
				"找不到配置文件 %s，且无法创建（%v）：使用内置默认值，界面保存会失败", path, err))
		} else {
			log.Printf("配置文件 %s 不存在，已生成默认配置（含 qbitUrl / qbitUser / qbitPass / pathMap，权限 0600）", path)
		}
	}
	fresh.configError = strings.Join(problems, "；")
	cfg = fresh
}

// ---------------- 连接信息：配置文件 / 界面查看与修改（B-003） ----------------

// containerMarker 是容器标记文件路径。做成变量只是为了能在测试里指到临时文件，
// 生产运行时永远等于 /.dockerenv。
var containerMarker = defaultContainerMarker

// inContainer 判断当前是否跑在容器里（Docker 等）。
func inContainer() bool {
	_, err := os.Stat(containerMarker)
	return err == nil
}

// compactDuration 把 time.Duration 格式化成配置文件里的紧凑写法：
// 168h0m0s → 168h，10m0s → 10m，1h30m0s → 1h30m（去掉值为 0 的单位）。
func compactDuration(d time.Duration) string {
	if d == 0 {
		return "0s"
	}
	neg := d < 0
	if neg {
		d = -d
	}
	var b strings.Builder
	if neg {
		b.WriteByte('-')
	}
	units := []struct {
		name string
		size time.Duration
	}{
		{"h", time.Hour}, {"m", time.Minute}, {"s", time.Second},
		{"ms", time.Millisecond}, {"µs", time.Microsecond}, {"ns", time.Nanosecond},
	}
	for _, u := range units {
		if d >= u.size {
			v := d / u.size
			d -= v * u.size
			fmt.Fprintf(&b, "%d%s", v, u.name)
		}
	}
	return b.String()
}

// listenAddrFor 决定实际监听方式：qbitFM 只监听 IPv4（tcp4），不提供 IPv6。
// 通配地址 "" / "::" 归一为 0.0.0.0；显式 IPv6 地址直接报错并说明如何改。
// 飞牛应用商店审核要求默认关闭公网 IPv6 监听；业务只服务本机/局域网 IPv4，无需 IPv6。
func listenAddrFor(addr string) (network, bind string, err error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return "tcp4", addr, err
	}
	ip := net.ParseIP(host)
	if host == "" || (ip != nil && ip.IsUnspecified()) {
		return "tcp4", net.JoinHostPort("0.0.0.0", port), nil
	}
	if ip != nil && ip.To4() == nil {
		return "", "", fmt.Errorf("监听地址 %q 是 IPv6；qbitFM 仅监听 IPv4，请改用 IPv4 地址（如 0.0.0.0 或 127.0.0.1）", addr)
	}
	return "tcp4", addr, nil
}

// defaultListenAddr 返回配置文件没写 listen 时的监听地址：
//   - 容器内：0.0.0.0:18099 —— 否则宿主/端口映射根本访问不到（镜像里已不再有 ENV 兜底）
//   - 二进制 / systemd：127.0.0.1:18080 —— 只对本机开放，安全优先
func defaultListenAddr() string {
	if inContainer() {
		return "0.0.0.0:18099"
	}
	return "127.0.0.1:18080"
}

// defaultConfigFile 返回配置文件的默认路径，按运行环境自适应：
//   - 容器内（存在 /.dockerenv）：/config/qbitfm.json —— 根文件系统通常是只读的，/config 是唯一可写卷
//   - 普通用户 / 二进制安装：$XDG_CONFIG_HOME 或 ~/.config 下的 qbitfm/config.json
//   - 兜底：/etc/qbitfm/config.json
//
// 显式传入 -config 时以它为准；FPK / systemd 等系统级安装建议显式指定到应用数据目录。
//
// 说明：这里的 os.UserConfigDir() 只是「用户配置目录」的通用约定（标准库内部会参考
// HOME / XDG_CONFIG_HOME 定位目录），不参与任何配置值的读取——配置值只来自上面那些文件。
func defaultConfigFile() string {
	if inContainer() {
		return "/config/qbitfm.json"
	}
	if d, err := os.UserConfigDir(); err == nil && d != "" {
		return filepath.Join(d, "qbitfm", "config.json")
	}
	return "/etc/qbitfm/config.json"
}

// connReq 是 POST /api/config 与 /api/config/test 的请求体。
// 指针字段 = 「不传就沿用当前值」：旧页面只传 qbit 三项也照样工作。
// 密码只在这里和内存里出现，任何响应/日志都不得回显。
type connReq struct {
	QbitURL        *string      `json:"qbitUrl"`
	QbitUser       *string      `json:"qbitUser"`
	QbitPass       *string      `json:"qbitPass"`
	ClearPass      *bool        `json:"clearPass"`
	Listen         *string      `json:"listen"`
	PathMap        *pathMapJSON `json:"pathMap"`
	SessionTTL     *string      `json:"sessionTTL"`
	RotateGrace    *string      `json:"rotateGrace"`
	TimeoutSeconds *int         `json:"timeoutSeconds"`
	LogRotateDays  *int         `json:"logRotateDays"`
}

// qbitTouched 报告请求体里是否带上了 qBittorrent 连接相关字段。
// 只有带了才需要跑连通性测试：改监听地址/路径映射不该被 qbit 拖住。
func (r connReq) qbitTouched() bool {
	if r.QbitURL != nil || r.QbitUser != nil || r.QbitPass != nil {
		return true
	}
	return r.ClearPass != nil && *r.ClearPass
}

// empty 报告请求体里一个可保存字段都没有（空对象或全是 null）。
func (r connReq) empty() bool {
	return r.QbitURL == nil && r.QbitUser == nil && r.QbitPass == nil && r.ClearPass == nil &&
		r.Listen == nil && r.PathMap == nil && r.SessionTTL == nil && r.RotateGrace == nil &&
		r.TimeoutSeconds == nil && r.LogRotateDays == nil
}

// writeConfigFile 原子写配置文件：<path>.tmp → rename，权限固定 0600
// （里面有 qBittorrent 密码，不能让同机其它用户读）。
func writeConfigFile(path string, doc configDoc) error {
	if dir := filepath.Dir(path); dir != "" {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
	}
	b, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	return writeFile0600(path, b)
}

// ---------------- 访问令牌：留空自动生成（飞牛应用中心上架前置） ----------------
//
// 令牌只有一个来源：<配置文件同目录>/token（0600）。
//   - 文件已存在（非空）：原样复用 —— 重启、升级后地址不变，书签不会失效
//   - 文件不存在：生成一个 32 位十六进制随机令牌并写入该文件
//   - 目录不可写（只读容器且没挂 /config）则只在本次运行生效，日志里明确警告
//
// 没有环境变量、也没有 -token 参数：配置只走文件，令牌只走令牌文件。
const tokenFileName = "token"

// tokenFilePath 返回自动生成令牌的存放路径：与连接配置文件同目录，0600。
func tokenFilePath(configFile string) string {
	dir := filepath.Dir(configFile)
	if dir == "" {
		dir = "."
	}
	return filepath.Join(dir, tokenFileName)
}

// newToken 生成 16 字节随机数的十六进制形式（32 个字符）。
func newToken() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// resolveToken 决定最终生效的访问令牌，并返回可打印的来源说明：
// file:<path>（复用已保存的）/ generated:<path>（新生成并保存）/
// generated-temp（新生成但存不下，重启会变）/ none（生成失败，不鉴权）。
// 说明里带路径方便启动日志直接展示；令牌值本身只在调用方决定打印时才输出。
//
// 令牌只来自 <配置文件同目录>/token —— 没有任何环境变量 / 启动参数入口。
func resolveToken(configFile string) (string, string) {
	path := tokenFilePath(configFile)
	if b, err := os.ReadFile(path); err == nil {
		if t := strings.TrimSpace(string(b)); t != "" {
			return t, "file:" + path
		}
		log.Printf("警告：%s 内容为空，将重新生成访问令牌", path)
	} else if !os.IsNotExist(err) {
		log.Printf("警告：读取 %s 失败（%v），将重新生成访问令牌", path, err)
	}
	tok, err := newToken()
	if err != nil {
		log.Printf("严重警告：无法生成访问令牌（%v）：本次运行不鉴权；请检查 %s 是否可写", err, path)
		return "", "none"
	}
	if err := writeFile0600(path, []byte(tok+"\n")); err != nil {
		log.Printf("警告：无法把自动生成的访问令牌保存到 %s（%v）", path, err)
		return tok, "generated-temp"
	}
	return tok, "generated:" + path
}

// writeFile0600 原子写入（先写 <path>.tmp 再 rename），权限固定 0600。
// 与 writeConnFile 同一套路：已有 tmp 也要 chmod 一次，避免沿用旧权限。
func writeFile0600(path string, b []byte) error {
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(b); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Chmod(tmp, 0o600); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

// ---------------- 令牌轮换（P2：仅文件来源可改，env 来源只读） ----------------

// weakTokens 是明显不该拿来当访问令牌的常见弱值（大小写不敏感）。
var weakTokens = map[string]bool{
	"password": true, "passw0rd": true, "123456": true, "12345678": true,
	"123456789": true, "qwerty": true, "admin": true, "admin888": true,
	"changeme": true, "secret": true, "letmein": true, "token": true,
	"qbitfm": true, "qbitfm123": true, "abcdefghijklmnop": true,
}

// validateNewToken 校验新令牌的结构合法性；空字符串表示「自动生成」，由调用方处理。
// 长度硬性要求 4–32 个可见 ASCII 字符（与安装向导、前端校验一致）；弱令牌仍只提示不拦截。
func validateNewToken(tok, current string) error {
	if tok == "" {
		return nil
	}
	if len(tok) < 4 || len(tok) > 32 {
		return fmt.Errorf("新令牌长度需在 4–32 个字符之间")
	}
	if tok != strings.TrimSpace(tok) {
		return fmt.Errorf("新令牌不能以空白字符开头或结尾")
	}
	for _, r := range tok {
		if r < 0x21 || r > 0x7e {
			return fmt.Errorf("新令牌只能包含可见 ASCII 字符（不能有空格、中文或控制字符）")
		}
	}
	if tok == current {
		return fmt.Errorf("新令牌不能与当前令牌相同")
	}
	return nil
}

// tokenStrength 给出「不建议但允许」的强度提示；返回空字符串表示没意见。
// 注意：它绝不能用来说明轮换失败——轮换成功与否只由 validateNewToken 和写盘决定。
func tokenStrength(tok string) string {
	if tok == "" {
		return ""
	}
	if len(tok) < 12 {
		return fmt.Sprintf("新令牌只有 %d 个字符，较短；被人猜中的风险更高（不影响使用）", len(tok))
	}
	digits := true
	for _, r := range tok {
		if r < '0' || r > '9' {
			digits = false
			break
		}
	}
	if digits {
		return "新令牌是纯数字，容易被暴力枚举（不影响使用，建议混入字母）"
	}
	lower := strings.ToLower(tok)
	// 去掉数字后再看「字母部分」：password1234567890 这类也算常见弱值。
	letters := strings.Map(func(r rune) rune {
		if r >= '0' && r <= '9' {
			return -1
		}
		return r
	}, lower)
	if weakTokens[lower] || weakTokens[letters] {
		return "新令牌是常见弱值（不影响使用，建议换随机值）"
	}
	seen := map[rune]bool{}
	for _, r := range lower {
		seen[r] = true
	}
	if len(seen) < 4 {
		return "新令牌字符种类很少，容易被猜到（不影响使用，建议换随机值）"
	}
	return ""
}

// writeTokenFile 把令牌原子写入令牌文件（0600），失败时保留原文件不动。
func writeTokenFile(configFile, tok string) (string, error) {
	path := tokenFilePath(configFile)
	if dir := filepath.Dir(path); dir != "" {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return path, err
		}
	}
	if err := writeFile0600(path, []byte(tok+"\n")); err != nil {
		return path, err
	}
	return path, nil
}

// rotateTokenCLI 实现 -rotate-token：本机生成新令牌并写盘，用于丢令牌/救急。
func rotateTokenCLI(configFile string) int {
	tok, err := newToken()
	if err != nil {
		fmt.Fprintf(os.Stderr, "错误：无法生成新令牌（%v）\n", err)
		return 1
	}
	path, err := writeTokenFile(configFile, tok)
	if err != nil {
		fmt.Fprintf(os.Stderr, "错误：无法写入令牌文件 %s（%v）\n", path, err)
		return 1
	}
	fmt.Printf("新的访问令牌（已写入 %s，权限 0600）：\n%s\n", path, tok)
	fmt.Printf("提示：正在运行的 qbitfm 仍持有旧令牌，重启服务后新令牌才生效；\n")
	fmt.Printf("      重启后可打开 http://<地址>/?token=%s 完成一次引导登录。\n", tok)
	return 0
}

// printTokenCLI 实现 -print-token：打印令牌文件里的当前令牌。
// 这是「忘了令牌怎么办」的官方答案：本机执行即可取回，不必翻日志或聊天记录。
func printTokenCLI(configFile string) int {
	path := tokenFilePath(configFile)
	b, err := os.ReadFile(path)
	if err != nil {
		fmt.Printf("令牌来源：未生成（读取 %s 失败：%v）\n", path, err)
		fmt.Println("提示：启动服务时会自动生成；若配置目录不可写，令牌只存在于进程内存（重启会变）。")
		return 1
	}
	tok := strings.TrimSpace(string(b))
	if tok == "" {
		fmt.Printf("令牌来源：文件 %s（内容为空）\n", path)
		return 1
	}
	perm := ""
	if fi, err := os.Stat(path); err == nil {
		perm = fmt.Sprintf("，权限 %o", fi.Mode().Perm())
	}
	fmt.Printf("令牌来源：文件 %s%s\n令牌：%s\n", path, perm, tok)
	printTokenUsage(tok)
	return 0
}

// printTokenUsage 把「拿到令牌之后怎么用」一并打出来，省得再翻文档。
func printTokenUsage(tok string) {
	fmt.Println("用法：")
	fmt.Printf("  浏览器：http://<主机>:<端口>/?token=%s（一次性引导，随后地址栏自动变干净）\n", tok)
	fmt.Println("  命令行：curl -H \"X-Token: <令牌>\" http://<主机>:<端口>/api/audit")
}

// tokenPrintCommand 给界面用：告诉用户「在服务器上执行哪条命令能取回令牌」。
// 按运行形态分别给出容器 / 飞牛 FPK / 二进制三种写法。
// isFnosPackage 判断当前是否运行在飞牛应用商店安装包（FPK）布局下。
// 注意：实际配置路径常为 /vol1/@appconf/qbitfm/qbitfm.json（TRIM_PKGETC 直接传绝对路径，
// 不走 /var/apps/qbitfm/etc 软链），所以不能只看 /var/apps/ 前缀。
func isFnosPackage() bool {
	if os.Getenv("TRIM_APPNAME") != "" {
		return true
	}
	return strings.HasPrefix(cfg.configFile, "/var/apps/") || strings.Contains(cfg.configFile, "/@appconf/")
}

func tokenPrintCommand() string {
	if isFnosPackage() {
		// 飞牛 FPK：不提供可执行命令获取令牌（用户从安装向导设置，或看启动日志/界面轮换）
		return ""
	}
	if inContainer() {
		// 容器内二进制固定在 /qbitfm；容器名默认 qbitfm，按实际替换
		return "docker exec qbitfm /qbitfm -print-token"
	}
	return "qbitfm -print-token"
}

// tokenSourceHuman 给启动日志/接口用的一句话来源说明（绝不包含令牌值）。
func tokenSourceHuman() string {
	kind := tokenSourceKind(currentTokenSource())
	switch kind {
	case "file":
		return "令牌文件 " + currentTokenPath()
	case "temp":
		return "自动生成但未能落盘（重启后会变）"
	default:
		return "未启用（令牌生成失败）"
	}
}

// configWritable 判断配置目录能不能写（read_only 容器里不挂 /config 就是不能写）。
// 返回的第二项是给人看的原因，如「/config 目录不存在」。
func configWritable(path string) (bool, string) {
	dir := filepath.Dir(path)
	st, err := os.Stat(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return false, dir + " 目录不存在"
		}
		return false, fmt.Sprintf("%s 目录无法访问（%v）", dir, err)
	}
	if !st.IsDir() {
		return false, dir + " 不是目录"
	}
	f, err := os.CreateTemp(dir, ".qbitfm-write-test-*")
	if err != nil {
		return false, fmt.Sprintf("%s 目录不可写（%v）", dir, err)
	}
	name := f.Name()
	f.Close()
	os.Remove(name)
	return true, ""
}

// normalizeQbitURL 校验并规范化 qbit 地址：必须 http/https、可解析、有 Host，末尾斜杠去掉。
func normalizeQbitURL(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", fmt.Errorf("qBittorrent 地址不能为空")
	}
	low := strings.ToLower(s)
	if !strings.HasPrefix(low, "http://") && !strings.HasPrefix(low, "https://") {
		return "", fmt.Errorf("地址必须以 http:// 或 https:// 开头")
	}
	u, err := url.Parse(s)
	if err != nil {
		return "", fmt.Errorf("地址无法解析：%v", err)
	}
	if u.Host == "" {
		return "", fmt.Errorf("地址缺少主机名或端口，例如 http://127.0.0.1:10001")
	}
	return strings.TrimRight(s, "/"), nil
}

// authModeOf 账号密码模式 = account，未填用户名 = 白名单模式 whitelist。
func authModeOf(user string) string {
	if strings.TrimSpace(user) != "" {
		return "account"
	}
	return "whitelist"
}

type qbitProbe struct {
	Version  string
	Torrents int
}

// httpGetAll 发 GET 并读回（限 1MB），返回状态码与 body。
func httpGetAll(ctx context.Context, client *http.Client, rawurl string) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawurl, nil)
	if err != nil {
		return 0, nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return resp.StatusCode, b, err
}

// qbitStatusErr 把 qbit 的状态码翻译成人话（错误信息里不出现任何凭据）。
func qbitStatusErr(code int, hasUser bool) error {
	switch {
	case code == http.StatusOK:
		return nil
	case code == http.StatusUnauthorized || code == http.StatusForbidden:
		if hasUser {
			return fmt.Errorf("qBittorrent 拒绝访问：请检查「设置 → qBittorrent 连接」中的用户名和密码，或在 qBittorrent 中把本机 IP 加入 WebUI 白名单")
		}
		return fmt.Errorf("qBittorrent 要求登录：请在「设置 → qBittorrent 连接」填写用户名和密码，或在 qBittorrent 中把本机 IP 加入 WebUI 白名单")
	default:
		return fmt.Errorf("qBittorrent 返回异常：请检查 qBittorrent WebUI 是否正常运行")
	}
}

// parseVersionBody 兼容两种 /app/version 返回：真实 qbit 是纯文本 v5.3.1，mock 是 JSON。
func parseVersionBody(b []byte) string {
	s := strings.TrimSpace(string(b))
	if s == "" {
		return ""
	}
	if strings.HasPrefix(s, "{") {
		var v struct {
			Version string `json:"version"`
		}
		if json.Unmarshal(b, &v) == nil && v.Version != "" {
			return v.Version
		}
	}
	if len(s) > 64 {
		s = s[:64]
	}
	return s
}

// probeQbit 用一套独立的 Cookie Jar 试连（登录 → 版本 → 种子数），
// 不影响正在使用的会话：测试失败也不会把现有登录态弄脏。
func probeQbit(ctx context.Context, rawURL, user, pass string) (qbitProbe, error) {
	var pr qbitProbe
	base := strings.TrimRight(rawURL, "/")
	client := newQbitClient()
	if user != "" {
		if err := loginQbit(ctx, client, base, user, pass); err != nil {
			return pr, err
		}
	}
	code, body, err := httpGetAll(ctx, client, base+"/api/v2/app/version")
	if err != nil {
		return pr, fmt.Errorf("连接 qBittorrent 失败：%v", err)
	}
	if err := qbitStatusErr(code, user != ""); err != nil {
		return pr, err
	}
	pr.Version = parseVersionBody(body)

	code, body, err = httpGetAll(ctx, client, base+"/api/v2/torrents/info")
	if err != nil {
		return pr, fmt.Errorf("连接 qBittorrent 失败：%v", err)
	}
	if err := qbitStatusErr(code, user != ""); err != nil {
		return pr, err
	}
	var ts []torrent
	if err := json.Unmarshal(body, &ts); err != nil {
		return pr, fmt.Errorf("种子列表无法解析（地址可能指向了别的服务）：%v", err)
	}
	pr.Torrents = len(ts)
	return pr, nil
}

// connView 是 GET /api/config 的响应（永不含密码，只有 hasPass 布尔）。
// listen / pathMap / sessionTTL / rotateGrace / timeoutSeconds 都是配置文件字段，
// 界面上可以改，改完写回同一个文件。
type connView struct {
	Source         string            `json:"source"`
	ConfigPath     string            `json:"configPath"`
	CanWrite       bool              `json:"canWrite"`
	Listen         string            `json:"listen"`
	QbitURL        string            `json:"qbitUrl"`
	QbitUser       string            `json:"qbitUser"`
	HasPass        bool              `json:"hasPass"`
	PathMap        map[string]string `json:"pathMap"`
	SessionTTL     string            `json:"sessionTTL"`
	RotateGrace    string            `json:"rotateGrace"`
	TimeoutSeconds int               `json:"timeoutSeconds"`
	LogRotateDays  int               `json:"logRotateDays"`
	AuthMode       string            `json:"authMode"`
	TokenEnabled   bool              `json:"tokenEnabled"`
	ConfigError    string            `json:"configError"`
	ReadonlyReason string            `json:"readonlyReason"`
	ListenLocked   bool              `json:"listenLocked"`
}

// connTestResp 是 POST /api/config/test 的响应；test 失败也返回 200，方便前端直接展示原因。
type connTestResp struct {
	OK       bool   `json:"ok"`
	Message  string `json:"message"`
	Version  string `json:"version,omitempty"`
	Torrents *int   `json:"torrents,omitempty"`
	AuthMode string `json:"authMode"`
}

func handleConfigGet(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeJSON(w, 405, map[string]string{"error": "GET only"})
		return
	}
	writeJSON(w, 200, connViewOf(liveNow()))
}

// connViewOf 从运行中配置构造设置界面的回显结构（GET /api/config 与导入响应共用）。
// 永不含密码，只有 hasPass 布尔。
func connViewOf(live liveConfig) connView {
	canWrite, reason := configWritable(live.configFile)
	return connView{
		Source:         live.source,
		ConfigPath:     live.configFile,
		CanWrite:       canWrite,
		Listen:         live.addr,
		QbitURL:        live.qbit,
		QbitUser:       live.user,
		HasPass:        live.pass != "",
		PathMap:        live.pathMap,
		SessionTTL:     compactDuration(live.sessionTTL),
		RotateGrace:    compactDuration(live.rotateGrace),
		TimeoutSeconds: int(live.timeout / time.Second),
		LogRotateDays:  live.logRotateDays,
		AuthMode:       authModeOf(live.user),
		TokenEnabled:   currentToken() != "",
		ConfigError:    live.configError,
		ReadonlyReason: reason,
		ListenLocked:   isFnosPackage(),
	}
}

func decodeConnReq(r *http.Request) (connReq, error) {
	var req connReq
	dec := json.NewDecoder(io.LimitReader(r.Body, 64<<10))
	if err := dec.Decode(&req); err != nil {
		return req, fmt.Errorf("请求体不是合法 JSON")
	}
	return req, nil
}

func handleConfigTest(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, 405, map[string]string{"error": "POST only"})
		return
	}
	req, err := decodeConnReq(r)
	if err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	// 部分更新语义：没带 qbitUrl 就用当前生效地址来测，不强迫调用方重复填。
	live := liveNow()
	rawURL := live.qbit
	if req.QbitURL != nil {
		rawURL = *req.QbitURL
	}
	rawURL, err = normalizeQbitURL(rawURL)
	if err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	user := live.user
	if req.QbitUser != nil {
		user = strings.TrimSpace(*req.QbitUser)
	}
	// 留空 = 沿用当前密码（界面上「已设置，留空表示不修改」）；勾了 clearPass 才是真的空密码。
	pass := live.pass
	switch {
	case req.ClearPass != nil && *req.ClearPass:
		// 「清空密码」= 切回 IP 白名单模式：用户名也一并清掉，
		// 否则会留下「有用户名、空密码」这种登录必然失败的组合。
		user, pass = "", ""
	case req.QbitPass != nil && *req.QbitPass != "":
		pass = *req.QbitPass
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	pr, perr := probeQbit(ctx, rawURL, user, pass)
	resp := connTestResp{OK: perr == nil, Message: "连接成功", AuthMode: authModeOf(user)}
	if perr != nil {
		resp.Message = perr.Error()
	} else {
		resp.Version = pr.Version
		n := pr.Torrents
		resp.Torrents = &n
	}
	writeJSON(w, 200, resp)
}

func handleConfigSave(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, 405, map[string]string{"error": "POST only"})
		return
	}
	req, err := decodeConnReq(r)
	if err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	// 部分更新：一个可保存字段都没有就直说，别写空文件也别假装成功。
	if req.empty() {
		writeJSON(w, 400, map[string]string{"error": "没有需要保存的字段"})
		return
	}
	live := liveNow()
	if isFnosPackage() && req.Listen != nil {
		if v := strings.TrimSpace(*req.Listen); v != live.addr {
			writeJSON(w, 400, map[string]string{"error": "飞牛应用商店版端口由安装向导设置，界面不可修改；如需改端口请卸载后重新安装"})
			return
		}
	}
	if canWrite, reason := configWritable(live.configFile); !canWrite {
		writeJSON(w, 409, map[string]string{"error": "配置目录不可写：" + reason})
		return
	}
	// 以运行中的配置为底稿，只覆盖请求带过来的字段：
	// 没出现的字段 = 保持原值（不是清空），旧的整表单提交也照样工作。
	doc := config{
		addr:          live.addr,
		qbit:          live.qbit,
		user:          live.user,
		pass:          live.pass,
		pathMap:       live.pathMap,
		sessionTTL:    live.sessionTTL,
		rotateGrace:   live.rotateGrace,
		timeout:       live.timeout,
		logRotateDays: live.logRotateDays,
	}.docOf()
	if req.QbitURL != nil {
		rawURL, err := normalizeQbitURL(*req.QbitURL)
		if err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		doc.QbitURL = rawURL
	}
	doc.QbitUser, doc.QbitPass = live.user, live.pass
	switch {
	case req.ClearPass != nil && *req.ClearPass:
		// 同 /api/config/test：清空密码即切回 IP 白名单，用户名一并清空。
		doc.QbitUser, doc.QbitPass = "", ""
	default:
		if req.QbitUser != nil {
			doc.QbitUser = strings.TrimSpace(*req.QbitUser)
		}
		// 密码留空 = 不修改（界面上的「已设置，留空表示不修改」）。
		if req.QbitPass != nil && *req.QbitPass != "" {
			doc.QbitPass = *req.QbitPass
		}
	}
	if req.Listen != nil {
		doc.Listen = strings.TrimSpace(*req.Listen)
	}
	if req.PathMap != nil {
		doc.PathMap = *req.PathMap
	}
	if req.SessionTTL != nil {
		doc.SessionTTL = strings.TrimSpace(*req.SessionTTL)
	}
	if req.RotateGrace != nil {
		doc.RotateGrace = strings.TrimSpace(*req.RotateGrace)
	}
	if req.TimeoutSeconds != nil {
		doc.TimeoutSeconds = *req.TimeoutSeconds
	}
	if req.LogRotateDays != nil {
		doc.LogRotateDays = *req.LogRotateDays
	}
	// 界面提交的值要严格校验：写错就当场报错，绝不悄悄退回默认值。
	if err := validateConfigDoc(doc); err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	if err := writeConfigFile(live.configFile, doc); err != nil {
		writeJSON(w, 500, map[string]string{"error": "写入配置文件失败：" + err.Error()})
		return
	}
	// 写盘成功即视为已保存：即使后面测试失败也不回滚（否则用户改错一个字就丢掉整份配置）。
	applyLive(doc)
	// 连接信息没变就别动登录态：只保存服务设置不该把正在用的 qbit 会话踢掉。
	qbitChanged := doc.QbitURL != live.qbit || doc.QbitUser != live.user || doc.QbitPass != live.pass
	if qbitChanged {
		resetQbitSession() // 强制下次重新登录，避免继续用旧账号的 SID
	}
	cacheMu.Lock()
	cacheRep = nil // 让 /api/audit 缓存失效，立刻按新配置重扫
	cacheMu.Unlock()

	// 只有这次真的带了 qBittorrent 连接字段才测试连通性：
	// 只改服务设置时 test=null，也绝不因为连不上 qbit 而阻塞保存。
	var test *connTestResp
	if req.qbitTouched() {
		ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
		defer cancel()
		pr, perr := probeQbit(ctx, doc.QbitURL, doc.QbitUser, doc.QbitPass)
		tr := connTestResp{OK: perr == nil, Message: "连接成功", AuthMode: authModeOf(doc.QbitUser)}
		if perr != nil {
			tr.Message = perr.Error()
		} else {
			tr.Version = pr.Version
			n := pr.Torrents
			tr.Torrents = &n
		}
		test = &tr
	}
	// listen 改了要重启才生效：如实告诉界面，绝不偷偷重启进程。
	restart := doc.Listen != live.addr
	writeJSON(w, 200, map[string]any{
		"ok": 1, "saved": true, "applied": true,
		"restartRequired": restart,
		"listen":          doc.Listen,
		"test":            test,
	})
}

// ---------------- 配置导出 / 导入（JSON，不含 qbit 密码与访问令牌） ----------------
//
// 导出文件只带换机器 / 重装后需要手填的全部非敏感项：监听地址、qBit 地址与用户名、
// 路径映射、会话与日志参数。qbitPass、访问令牌、hasPass 一律不导出；
// 导入时出现这些字段（或任何未知字段）直接 400，绝不静默忽略，也绝不允许通过导入设置密码。

const (
	configExportApp     = "qbitfm"
	configExportKind    = "config-export"
	configExportVersion = 1
)

// configExportConfig 是导出文档里的 config 对象：只有非敏感字段。
// 新增敏感配置时绝不能往这里加字段。
type configExportConfig struct {
	Listen         string            `json:"listen"`
	QbitURL        string            `json:"qbitUrl"`
	QbitUser       string            `json:"qbitUser"`
	PathMap        map[string]string `json:"pathMap"`
	SessionTTL     string            `json:"sessionTTL"`
	RotateGrace    string            `json:"rotateGrace"`
	TimeoutSeconds int               `json:"timeoutSeconds"`
	LogRotateDays  int               `json:"logRotateDays"`
}

// configExportDoc 是导出文件 / 导入请求的完整文档结构。
type configExportDoc struct {
	App        string             `json:"app"`
	Kind       string             `json:"kind"`
	Version    int                `json:"version"`
	ExportedAt string             `json:"exportedAt"`
	Config     configExportConfig `json:"config"`
}

// configExportConfigKeys 是 config 对象里必须出现的全部字段（缺一即 400「配置项缺失」）。
var configExportConfigKeys = map[string]struct{}{
	"listen":         {},
	"qbitUrl":        {},
	"qbitUser":       {},
	"pathMap":        {},
	"sessionTTL":     {},
	"rotateGrace":    {},
	"timeoutSeconds": {},
	"logRotateDays":  {},
}

// configSensitiveKeys 是绝不允许出现在导出 / 导入文件里的敏感字段名（小写比较）。
var configSensitiveKeys = map[string]struct{}{
	"qbitpass":     {},
	"qbitpassword": {},
	"token":        {},
	"accesstoken":  {},
	"access_token": {},
	"haspass":      {},
	"pass":         {},
	"password":     {},
}

func isSensitiveConfigKey(k string) bool {
	_, ok := configSensitiveKeys[strings.ToLower(strings.TrimSpace(k))]
	return ok
}

func sensitiveImportError(field string) string {
	return fmt.Sprintf("导出文件不应包含密码或令牌，请勿导入此类文件（发现字段 %s）", field)
}

// handleConfigExport 导出当前生效配置（liveNow）：与设置界面看到的值一致。
// 只读接口，不记操作日志；永不含 qbitPass / 访问令牌。
func handleConfigExport(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeJSON(w, 405, map[string]string{"error": "GET only"})
		return
	}
	live := liveNow()
	pm := make(map[string]string, len(live.pathMap))
	for k, v := range live.pathMap {
		pm[k] = v
	}
	doc := configExportDoc{
		App:        configExportApp,
		Kind:       configExportKind,
		Version:    configExportVersion,
		ExportedAt: time.Now().Format(time.RFC3339),
		Config: configExportConfig{
			Listen:         live.addr,
			QbitURL:        live.qbit,
			QbitUser:       live.user,
			PathMap:        pm,
			SessionTTL:     compactDuration(live.sessionTTL),
			RotateGrace:    compactDuration(live.rotateGrace),
			TimeoutSeconds: int(live.timeout / time.Second),
			LogRotateDays:  live.logRotateDays,
		},
	}
	buf, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		writeJSON(w, 500, map[string]string{"error": "生成导出文件失败"})
		return
	}
	buf = append(buf, '\n')
	name := "qbitfm-config-" + time.Now().Format("20060102-1504") + ".json"
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=\"%s\"", name))
	w.Header().Set("Content-Length", strconv.Itoa(len(buf)))
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(buf)
}

// configImportResp 是 POST /api/config/import 的响应：connView 同款设置结构 + 导入结果。
type configImportResp struct {
	connView
	OK              int  `json:"ok"`
	Saved           bool `json:"saved"`
	Applied         bool `json:"applied"`
	RestartRequired bool `json:"restartRequired"`
}

// handleConfigImport 导入配置导出文件。只接受导出文档结构（app/kind/version/config），
// 全量校验通过后才写盘（原子性：任何一处非法整份不生效）；不动 token 文件、保留原 qbitPass。
func handleConfigImport(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, 405, map[string]string{"error": "POST only"})
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 64<<10))
	if err != nil {
		writeJSON(w, 400, map[string]string{"error": "读取请求体失败"})
		return
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(body, &top); err != nil || top == nil {
		writeJSON(w, 400, map[string]string{"error": "请求体不是合法 JSON"})
		return
	}
	// 敏感字段优先报：明确告诉用户导出文件不该带密码 / 令牌。
	for k := range top {
		if isSensitiveConfigKey(k) {
			writeJSON(w, 400, map[string]string{"error": sensitiveImportError(k)})
			return
		}
	}
	for k := range top {
		switch k {
		case "app", "kind", "version", "exportedAt", "config":
		default:
			writeJSON(w, 400, map[string]string{"error": fmt.Sprintf("未知字段 %q：不是 qbitFM 导出的配置文件", k)})
			return
		}
	}
	badExport := "不是 qbitFM 导出的配置文件"
	var app, kind string
	if raw, ok := top["app"]; !ok || json.Unmarshal(raw, &app) != nil || app != configExportApp {
		writeJSON(w, 400, map[string]string{"error": badExport})
		return
	}
	if raw, ok := top["kind"]; !ok || json.Unmarshal(raw, &kind) != nil || kind != configExportKind {
		writeJSON(w, 400, map[string]string{"error": badExport})
		return
	}
	var version int
	if raw, ok := top["version"]; !ok || json.Unmarshal(raw, &version) != nil || version != configExportVersion {
		writeJSON(w, 400, map[string]string{"error": badExport})
		return
	}
	rawCfg, ok := top["config"]
	if !ok {
		writeJSON(w, 400, map[string]string{"error": "配置项缺失：缺少 config"})
		return
	}
	var cfgMap map[string]json.RawMessage
	if err := json.Unmarshal(rawCfg, &cfgMap); err != nil || cfgMap == nil {
		writeJSON(w, 400, map[string]string{"error": "config 不是合法对象"})
		return
	}
	for k := range cfgMap {
		if isSensitiveConfigKey(k) {
			writeJSON(w, 400, map[string]string{"error": sensitiveImportError(k)})
			return
		}
	}
	for k := range cfgMap {
		if _, ok := configExportConfigKeys[k]; !ok {
			writeJSON(w, 400, map[string]string{"error": fmt.Sprintf("未知配置项 %q：不是 qbitFM 导出的配置文件", k)})
			return
		}
	}
	// 字段缺失按固定顺序报，提示稳定可测。
	for _, k := range []string{"listen", "qbitUrl", "qbitUser", "pathMap", "sessionTTL", "rotateGrace", "timeoutSeconds", "logRotateDays"} {
		if _, ok := cfgMap[k]; !ok {
			writeJSON(w, 400, map[string]string{"error": "配置项缺失：缺少 " + k})
			return
		}
	}
	var imp configExportConfig
	if err := json.Unmarshal(rawCfg, &imp); err != nil {
		writeJSON(w, 400, map[string]string{"error": "配置项类型不对：" + err.Error()})
		return
	}
	qbitURL, err := normalizeQbitURL(imp.QbitURL)
	if err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	live := liveNow()
	if canWrite, reason := configWritable(live.configFile); !canWrite {
		writeJSON(w, 409, map[string]string{"error": "配置目录不可写：" + reason})
		return
	}
	doc := configDoc{
		Listen:         strings.TrimSpace(imp.Listen),
		QbitURL:        qbitURL,
		QbitUser:       strings.TrimSpace(imp.QbitUser),
		QbitPass:       live.pass, // 导入永不改密码：保留原值
		PathMap:        imp.PathMap,
		SessionTTL:     strings.TrimSpace(imp.SessionTTL),
		RotateGrace:    strings.TrimSpace(imp.RotateGrace),
		TimeoutSeconds: imp.TimeoutSeconds,
		LogRotateDays:  imp.LogRotateDays,
	}
	if isFnosPackage() && doc.Listen != live.addr {
		writeJSON(w, 400, map[string]string{"error": "飞牛应用商店版端口由安装向导设置，界面不可修改；如需改端口请卸载后重新安装"})
		return
	}
	if err := validateConfigDoc(doc); err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	if err := writeConfigFile(live.configFile, doc); err != nil {
		writeJSON(w, 500, map[string]string{"error": "写入配置文件失败：" + err.Error()})
		return
	}
	applyLive(doc)
	qbitChanged := doc.QbitURL != live.qbit || doc.QbitUser != live.user || doc.QbitPass != live.pass
	if qbitChanged {
		resetQbitSession()
	}
	cacheMu.Lock()
	cacheRep = nil
	cacheMu.Unlock()
	restart := doc.Listen != live.addr
	writeJSON(w, 200, configImportResp{
		connView:        connViewOf(liveNow()),
		OK:              1,
		Saved:           true,
		Applied:         true,
		RestartRequired: restart,
	})
}

// pathMapTestReq 是 POST /api/pathmap/test 的请求体。
// pathMap 省略（或 null）= 用当前已保存的 pathMap。
type pathMapTestReq struct {
	PathMap *pathMapJSON `json:"pathMap"`
}

// pathMapEntry 是一条映射在本机的检查结果。
type pathMapEntry struct {
	Local  string `json:"local"`
	Remote string `json:"remote"`
	Exists bool   `json:"exists"`
	IsDir  bool   `json:"isDir"`
}

// pathMapSample 是「最近一次巡检结果里的 savePath」按给定 pathMap 演练的结果。
type pathMapSample struct {
	SavePath string `json:"savePath"`
	Resolved string `json:"resolved"`
	Exists   bool   `json:"exists"`
}

type pathMapTestResp struct {
	Entries []pathMapEntry  `json:"entries"`
	Samples []pathMapSample `json:"samples"`
	TopDirs []string        `json:"topDirs"`
}

// handlePathMapTest 只做检查（os.Stat），不写配置、不记操作日志、不读目录内容。
func handlePathMapTest(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, 405, map[string]string{"error": "POST only"})
		return
	}
	var req pathMapTestReq
	if r.Body != nil {
		dec := json.NewDecoder(io.LimitReader(r.Body, 64<<10))
		if err := dec.Decode(&req); err != nil && err != io.EOF {
			writeJSON(w, 400, map[string]string{"error": "请求体不是合法 JSON"})
			return
		}
	}
	pm := liveNow().pathMap
	if req.PathMap != nil {
		pm = map[string]string(*req.PathMap)
	}

	// entries 按本地路径排序，响应稳定便于界面逐行展示。
	locals := make([]string, 0, len(pm))
	for k := range pm {
		locals = append(locals, k)
	}
	sort.Strings(locals)
	entries := make([]pathMapEntry, 0, len(locals))
	for _, local := range locals {
		e := pathMapEntry{Local: local, Remote: pm[local]}
		if local != "" {
			if fi, err := os.Stat(local); err == nil {
				e.Exists, e.IsDir = true, fi.IsDir()
			}
		}
		entries = append(entries, e)
	}

	// samples：最近一次巡检结果里的 savePath（去重、最多 3 个），按本次 pathMap 翻译后 stat。
	samples := make([]pathMapSample, 0, 3)
	cacheMu.Lock()
	rep := cacheRep
	cacheMu.Unlock()
	if rep != nil {
		seen := map[string]struct{}{}
		for _, it := range rep.Items {
			sp := strings.TrimSpace(it.SavePath)
			if sp == "" {
				continue
			}
			if _, dup := seen[sp]; dup {
				continue
			}
			seen[sp] = struct{}{}
			resolved := translatePath(sp, pm)
			s := pathMapSample{SavePath: sp, Resolved: resolved}
			if resolved != "" {
				if _, err := os.Stat(resolved); err == nil {
					s.Exists = true
				}
			}
			samples = append(samples, s)
			if len(samples) >= 3 {
				break
			}
		}
	}

	top := localTopDirs()
	if top == nil {
		top = []string{}
	}
	writeJSON(w, 200, pathMapTestResp{Entries: entries, Samples: samples, TopDirs: top})
}

// authOnly 包装只读接口：只校验身份，不要求 CSRF 头。
func authOnly(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !requireAuth(w, r, false) {
			return
		}
		h(w, r)
	}
}

// authWrite 包装写接口：会话 Cookie 鉴权的请求必须带 X-Requested-With: qbitfm。
func authWrite(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !requireAuth(w, r, true) {
			return
		}
		h(w, r)
	}
}

// handleRoot 提供静态页面，并处理 ?token= 一次性引导：
// 校验通过就下发会话 Cookie，然后 302 到干净的 /（地址栏/历史里不留令牌）。
// 令牌无效也照样 302，只是不下发 Cookie——绝不把令牌值回显到 URL 或页面里。
func handleRoot(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	if _, ok := r.URL.Query()["token"]; ok {
		if tok := r.URL.Query().Get("token"); tok != "" && checkToken(tok) {
			setSessionCookie(w, r)
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Location", "/")
		w.WriteHeader(http.StatusFound)
		return
	}
	b, _ := uiFS.ReadFile("ui.html")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write(b)
}

// decodeLoginToken 支持两种提交方式：JSON（前端）与 form（curl/脚本）。
func decodeLoginToken(r *http.Request) string {
	if strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		var body struct {
			Token string `json:"token"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&body); err != nil {
			return ""
		}
		return strings.TrimSpace(body.Token)
	}
	_ = r.ParseForm()
	return strings.TrimSpace(r.FormValue("token"))
}

// handleLoginAPI 校验令牌并下发会话 Cookie。失败计入限速（同一 IP 15 分钟 10 次）。
func handleLoginAPI(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "POST only"})
		return
	}
	ip := clientIP(r)
	if !loginFailures.allow(ip) {
		writeJSON(w, http.StatusTooManyRequests, map[string]any{
			"error": "登录失败次数过多，请 15 分钟后再试",
			"code":  "rate_limited",
		})
		return
	}
	cur := currentToken()
	if cur == "" { // 令牌生成失败的兜底：本来就不鉴权
		writeJSON(w, 200, map[string]any{"ok": true, "authed": true, "tokenSource": "none"})
		return
	}
	if !checkToken(decodeLoginToken(r)) {
		loginFailures.fail(ip)
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "令牌无效", "code": "bad_token"})
		return
	}
	loginFailures.reset(ip)
	setSessionCookie(w, r)
	writeJSON(w, 200, map[string]any{
		"ok":             true,
		"authed":         true,
		"tokenSource":    tokenSourceKind(currentTokenSource()),
		"sessionSeconds": int(sessionTTLOf().Seconds()),
	})
}

// handleLogoutAPI 只清自己的 Cookie，不需要 CSRF 头（跨站登出危害仅是让用户重登）。
func handleLogoutAPI(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "POST only"})
		return
	}
	clearSessionCookie(w)
	writeJSON(w, 200, map[string]any{"ok": true, "authed": false})
}

// handleSessionAPI 给前端判断「是否已登录 / 能不能轮换令牌」，绝不返回令牌值。
func handleSessionAPI(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "GET only"})
		return
	}
	ar := authInfo(r)
	kind := tokenSourceKind(currentTokenSource())
	via := "none"
	switch {
	case ar.viaCookie:
		via = "cookie"
	case ar.ok:
		via = "token"
	}
	reason := ""
	switch kind {
	case "temp":
		reason = "令牌未能落盘（配置目录不可写），无法在界面轮换"
	case "none":
		reason = "当前未启用鉴权（令牌生成失败）"
	}
	writeJSON(w, 200, map[string]any{
		"authed":       ar.ok,
		"via":          via,
		"tokenEnabled": currentToken() != "",
		// configError：配置文件解析/读取问题，空字符串表示正常。
		// 界面据此提示「你自己的配置文件有笔误」，不用去翻日志。
		"configError":         cfg.configError,
		"configPath":          cfg.configFile,
		"tokenSource":         kind,
		"tokenSourceDesc":     tokenSourceHuman(),
		"tokenPath":           currentTokenPath(),
		"canRotate":           kind == "file",
		"rotateBlockedReason": reason,
		"tokenPrintCmd":       tokenPrintCommand(),
		"rotateGraceSeconds":  int(rotateGraceOf().Seconds()),
		"sessionSeconds":      int(sessionTTLOf().Seconds()),
		"version":             version,
		"commit":              commit,
		"links":               footerLinks(),
	})
}

// decodeRotateBody 读取轮换请求：JSON 优先，其次 form。
func decodeRotateBody(r *http.Request) (cur, next string) {
	if strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		var body struct {
			CurrentToken string `json:"currentToken"`
			NewToken     string `json:"newToken"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&body); err != nil {
			return "", ""
		}
		return strings.TrimSpace(body.CurrentToken), strings.TrimSpace(body.NewToken)
	}
	_ = r.ParseForm()
	return strings.TrimSpace(r.FormValue("currentToken")), strings.TrimSpace(r.FormValue("newToken"))
}

// handleTokenRotateAPI 轮换访问令牌（P2）：
//  1. 必须 re-auth（当前令牌二次确认）；2. 新令牌可留空自动生成；
//  3. 原子写 0600 到令牌文件；4. 旧令牌保留宽限期；5. 当前浏览器立即换发新会话；
//  6. 新令牌只在本次响应里返回一次；7. 任何失败如实返回错误、不改内存状态。
//
// 注意：这里永不提供「关闭鉴权」——没有 disable 分支。
func handleTokenRotateAPI(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "POST only"})
		return
	}
	kind := tokenSourceKind(currentTokenSource())
	if kind != "file" {
		msg := "令牌来源不可写，界面无法轮换"
		switch kind {
		case "temp":
			msg = "令牌未能落盘（配置目录不可写），无法在界面轮换"
		case "none":
			msg = "当前未启用鉴权，没有令牌可轮换"
		}
		writeJSON(w, http.StatusForbidden, map[string]any{"error": msg, "code": "token_readonly"})
		return
	}
	ip := clientIP(r)
	if !loginFailures.allow(ip) {
		writeJSON(w, http.StatusTooManyRequests, map[string]any{
			"error": "尝试次数过多，请 15 分钟后再试",
			"code":  "rate_limited",
		})
		return
	}
	curTok, nextTok := decodeRotateBody(r)
	oldTok := currentToken()
	if !constantTimeEqual(curTok, oldTok) {
		loginFailures.fail(ip)
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "当前令牌不正确", "code": "reauth_failed"})
		return
	}
	if err := validateNewToken(nextTok, oldTok); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error(), "code": "weak_token"})
		return
	}
	if nextTok == "" {
		t, err := newToken()
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "无法生成新令牌：" + err.Error()})
			return
		}
		nextTok = t
	}
	// 提醒（不拦）：令牌和 qBittorrent 密码相同是有意的也允许，但要知道风险——
	// 令牌会进 URL/日志/书签，等于把 qbit 密码也带出去了。
	warn := tokenStrength(nextTok)
	if _, _, qPass, _ := connNow(); qPass != "" && constantTimeEqual(nextTok, qPass) {
		if warn != "" {
			warn += "；"
		}
		warn += "新令牌与 qBittorrent 密码相同：令牌会出现在 URL/书签里，等于把 qbit 密码也一起带出去"
	}
	path, err := writeTokenFile(cfg.configFile, nextTok)
	if err != nil {
		// 磁盘只读/权限不足：如实报错，内存里继续用旧令牌（不能让用户以为换成功了）
		writeJSON(w, http.StatusInternalServerError, map[string]any{
			"error": fmt.Sprintf("无法写入令牌文件 %s：%v（令牌未变更）", path, err),
			"code":  "write_failed",
		})
		return
	}
	setTokenState(nextTok, "file:"+path, path)
	pushGraceToken(oldTok, rotateGraceOf())
	loginFailures.reset(ip)
	// 关键：立即给当前浏览器换发新会话 Cookie，不能把自己踢出去
	setSessionCookie(w, r)
	log.Printf("访问令牌已通过界面轮换（%s）；旧令牌保留 %s 宽限", path, rotateGraceOf())
	writeJSON(w, 200, map[string]any{
		"ok":             true,
		"token":          nextTok, // 只返回这一次，前端展示后不再可取回
		"tokenShownOnce": true,
		"tokenSource":    "file",
		"tokenPath":      path,
		"graceSeconds":   int(rotateGraceOf().Seconds()),
		// 强度/同密码只是提示：任何合法令牌都能用，不会被拦。
		"warning": warn,
	})
}

// newMux 注册全部路由。抽成函数（而不是直接在 main 里 http.HandleFunc），
// 让集成测试能用 httptest 跑同一套路由：登录、Cookie、CSRF、轮换、限速。
func newMux() *http.ServeMux {
	mux := http.NewServeMux()

	// 首页不鉴权（页面自己弹登录框）；?token= 在这里被一次性消费并 302 清洗。
	mux.HandleFunc("/", handleRoot)

	// 健康检查必须无鉴权（容器 HEALTHCHECK / 反代探活）。
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = w.Write([]byte("ok"))
	})

	// 登录 / 登出 / 会话状态：本身不需要预先鉴权。
	mux.HandleFunc("/api/login", handleLoginAPI)
	mux.HandleFunc("/api/logout", handleLogoutAPI)
	mux.HandleFunc("/api/session", handleSessionAPI)
	mux.HandleFunc("/api/token/rotate", authWrite(handleTokenRotateAPI))

	mux.HandleFunc("/api/audit", authOnly(handleAudit))

	// 操作日志：只读接口（GET），鉴权语义与其它 API 相同；
	// /api/logs 返回解析后的条目（默认最近 7 天），/api/logs/download 按 1/15/30 天窗口打包。
	mux.HandleFunc("/api/logs", authOnly(handleLogsList))
	mux.HandleFunc("/api/logs/download", authOnly(handleLogsDownload))

	// 连接信息：查看（GET）/ 保存并立即生效（POST，写操作要 CSRF 头）
	mux.HandleFunc("/api/config", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet, http.MethodHead:
			if !requireAuth(w, r, false) {
				return
			}
			handleConfigGet(w, r)
		case http.MethodPost:
			if !requireAuth(w, r, true) {
				return
			}
			handleConfigSave(w, r)
		default:
			if !requireAuth(w, r, false) {
				return
			}
			writeJSON(w, 405, map[string]string{"error": "GET/POST only"})
		}
	})

	// 连接信息：只测试不保存
	mux.HandleFunc("/api/config/test", authWrite(handleConfigTest))

	// 配置导出 / 导入：导出只读（GET，不记操作日志，不含密码与令牌）；
	// 导入是写操作（POST，需 CSRF 头），原子校验后才落盘。
	mux.HandleFunc("/api/config/export", authOnly(handleConfigExport))
	mux.HandleFunc("/api/config/import", authWrite(handleConfigImport))

	// 路径映射检查：只读检查（不写配置、不记操作日志），但接口是 POST，
	// 沿用写操作同一套鉴权（会话 Cookie 需带 X-Requested-With）。
	mux.HandleFunc("/api/pathmap/test", authWrite(handlePathMapTest))

	// 导出种子（.torrent）：纯导出、不改 qbit 状态，不记操作日志；接口是 POST，
	// 沿用写操作同一套鉴权（会话 Cookie 需带 X-Requested-With）。
	mux.HandleFunc("/api/torrents/export", authWrite(handleExportTorrents))

	mux.HandleFunc("/api/torrents/delete", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSON(w, 405, map[string]string{"error": "POST only"})
			return
		}
		if !requireAuth(w, r, true) {
			return
		}
		_ = r.ParseForm()
		hashes := strings.TrimSpace(r.FormValue("hashes"))
		if hashes == "" {
			writeJSON(w, 400, map[string]string{"error": "缺少 hashes"})
			return
		}
		del := "false"
		if r.FormValue("deleteFiles") == "true" {
			del = "true"
		}
		handleTorrentAction(w, r, "/api/v2/torrents/delete", url.Values{"hashes": {hashes}, "deleteFiles": {del}})
	})

	mux.HandleFunc("/api/torrents/recheck", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSON(w, 405, map[string]string{"error": "POST only"})
			return
		}
		if !requireAuth(w, r, true) {
			return
		}
		_ = r.ParseForm()
		hashes, err := parseHashes(r.FormValue("hashes"))
		if err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		if len(hashes) == 0 {
			writeJSON(w, 400, map[string]string{"error": "缺少 hashes"})
			return
		}
		if len(hashes) > maxRecheckBatch {
			writeJSON(w, 400, map[string]string{"error": fmt.Sprintf(
				"一次最多重新校验 %d 个种子（本次 %d 个），请分批操作；大包重新校验会读全量数据，同时跑多个会拖慢磁盘与带宽",
				maxRecheckBatch, len(hashes))})
			return
		}
		// 只触发重新校验，刻意不调用 /torrents/start：校验完种子保持暂停/排队，
		// 是否补下由用户在界面上再点「继续」（安全优先，见 B-001 设计）。
		handleTorrentAction(w, r, "/api/v2/torrents/recheck", url.Values{"hashes": {strings.Join(hashes, "|")}})
	})

	// 完整补齐（B-002）：filePrio 全部 → 1 → recheck → start，三步如实回报
	mux.HandleFunc("/api/torrents/fill", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSON(w, 405, map[string]string{"error": "POST only"})
			return
		}
		if !requireAuth(w, r, true) {
			return
		}
		handleFill(w, r)
	})

	for name, endpoint := range map[string]string{"pause": "/api/v2/torrents/stop", "resume": "/api/v2/torrents/start"} {
		name, endpoint := name, endpoint
		mux.HandleFunc("/api/torrents/"+name, func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost {
				writeJSON(w, 405, map[string]string{"error": "POST only"})
				return
			}
			if !requireAuth(w, r, true) {
				return
			}
			_ = r.ParseForm()
			hashes := strings.TrimSpace(r.FormValue("hashes"))
			if hashes == "" {
				writeJSON(w, 400, map[string]string{"error": "缺少 hashes"})
				return
			}
			handleTorrentAction(w, r, endpoint, url.Values{"hashes": {hashes}})
		})
	}
	return mux
}

func main() {
	// 启动参数只有四个：-config / -version / -print-token / -rotate-token。
	// 其余一切（listen、qbit 连接、pathMap、TTL、超时）都在配置文件里——
	// 本程序不读取任何环境变量。
	var configFile string
	flag.StringVar(&configFile, "config", defaultConfigFile(), "配置文件路径（所有配置的唯一来源；默认按部署形态自适应）")
	doRotateToken := flag.Bool("rotate-token", false, "本机生成新的访问令牌并写入 <配置文件同目录>/token 后退出")
	doPrintToken := flag.Bool("print-token", false, "打印当前令牌来源与值后退出")
	showVersion := flag.Bool("version", false, "打印版本信息后退出")
	flag.Parse()

	if *showVersion {
		printVersion()
		return
	}
	// 两个一次性 CLI：不启动 HTTP 服务。
	if *doRotateToken {
		os.Exit(rotateTokenCLI(configFile))
	}
	if *doPrintToken {
		os.Exit(printTokenCLI(configFile))
	}

	// 配置的唯一来源：这个文件。读不到/写错都不阻断启动，问题会进 configError。
	loadConfig(configFile)

	// 操作日志：启动时做一次轮换（目录不可写只警告），之后每小时一次；写日志时也会顺手幂等检查。
	initActionLogs()
	startActionLogRotator()

	// 令牌只有一个来源：<配置文件同目录>/token（不存在则生成并落盘）。
	cfg.token, cfg.tokenSource = resolveToken(configFile)
	if tokenSourceKind(cfg.tokenSource) == "file" {
		cfg.tokenPath = tokenFilePath(configFile)
	}

	if cfg.configError != "" {
		log.Printf("配置警告（config=%s）：%s", configFile, cfg.configError)
	}
	if cfg.user != "" && cfg.pass == "" {
		log.Printf("警告：配置文件里填了 qbitUser 但 qbitPass 为空，登录会失败")
	}
	// 只打印来源与关键参数，不打印密码
	log.Printf("qbitfm %s（commit %s）启动：config=%s listen=%s qbit=%s token=%s qbit-auth=%s pathmap=%v session-ttl=%s rotate-grace=%s timeout=%s log-rotate=%dd",
		version, commit, configFile, cfg.addr, cfg.qbit, tokenSourceKind(cfg.tokenSource),
		map[bool]string{true: "账号密码", false: "IP 白名单"}[cfg.user != ""],
		cfg.pathMap, sessionTTLOf(), rotateGraceOf(), qbitTimeout(), logRotateDaysNow())
	// 自动生成的令牌要打得显眼：这正是「上架后用户怎么进来」的唯一入口。
	switch {
	case strings.HasPrefix(cfg.tokenSource, "generated:"):
		log.Printf("访问令牌（自动生成，已保存至 %s，重启/升级不变；请用 -print-token 查看，不在日志中显示）", tokenFilePath(configFile))
		log.Printf("首次访问：http://<本机IP>:<端口>/?token=<令牌>（只用于一次性引导，会立刻跳转到不含令牌的地址）")
		log.Printf("也可以在页面登录框直接粘贴令牌；CLI 请用 -H 'X-Token: <令牌>'")
	case cfg.tokenSource == "generated-temp":
		log.Printf("访问令牌（自动生成，未能落盘，重启后会变）：未在日志中显示；建议把配置文件放到可写目录（-config 指过去）")
	case strings.HasPrefix(cfg.tokenSource, "file:"):
		log.Printf("访问令牌（读取自 %s，不在日志中显示）", tokenFilePath(configFile))
	case cfg.tokenSource == "none":
		log.Printf("访问令牌：未启用鉴权（生成失败）—— 请检查 %s 是否可写", tokenFilePath(configFile))
	}
	log.Printf("会话 Cookie：HttpOnly + SameSite=Strict，有效期 %s；HTTPS/反代 X-Forwarded-Proto: https 时自动加 Secure", sessionTTLOf())
	network, bind, err := listenAddrFor(cfg.addr)
	if err != nil {
		log.Fatal(err)
	}
	ln, err := net.Listen(network, bind)
	if err != nil {
		log.Fatal(err)
	}
	log.Printf("实际监听 %s（仅 IPv4）", ln.Addr())
	if err := http.Serve(ln, newMux()); err != nil {
		log.Fatal(err)
	}
}
