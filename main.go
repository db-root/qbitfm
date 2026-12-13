package main

import (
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

// printVersion 打印版本与构建信息后退出（-version）。
func printVersion() {
	fmt.Printf("qbitfm %s\n", version)
	fmt.Printf("  commit:   %s\n", commit)
	fmt.Printf("  go:       %s\n", runtime.Version())
	fmt.Printf("  platform: %s/%s\n", runtime.GOOS, runtime.GOARCH)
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
	// configFile 是连接信息配置文件（-config / CONFIG_FILE）的路径；
	// source 是当前生效的连接信息来源：file（配置文件）或 env（环境变量/启动参数）。
	// 注意：TOKEN 只能来自环境变量，不进配置文件、也不允许在界面上改，避免把自己锁在门外。
	configFile string
	source     string
	// tokenSource 是访问令牌的来源说明（env / file:<path> / generated:<path> /
	// generated-temp / none），tokenPath 是令牌文件的绝对路径（env 来源为空）。
	// 二者由 tokenMu 保护：界面上的令牌轮换会在运行中改写它们。
	tokenSource string
	tokenPath   string
	// sessionTTL 是浏览器会话 Cookie 的有效期（默认 7 天）。
	// rotateGrace 是旧令牌在轮换后的宽限期（默认 10 分钟），便于其它浏览器/书签过渡。
	sessionTTL  time.Duration
	rotateGrace time.Duration
}

var cfg config

// tokenMu 保护 cfg.token / cfg.tokenSource / cfg.tokenPath：
// 轮换接口在运行中改写令牌，而每个请求都会并发读取做鉴权。
var tokenMu sync.RWMutex

type torrent struct {
	Hash        string  `json:"hash"`
	Name        string  `json:"name"`
	State       string  `json:"state"`
	Progress    float64 `json:"progress"`
	Size        int64   `json:"size"`
	SavePath    string  `json:"save_path"`
	Category    string  `json:"category"`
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

type item struct {
	Hash      string  `json:"hash"`
	Name      string  `json:"name"`
	State     string  `json:"state"`
	Category  string  `json:"category"`
	Progress  float64 `json:"progress"`
	Size      int64   `json:"size"`
	SavePath  string  `json:"savePath"`
	FileCount int     `json:"fileCount"`
	// DisabledCount 是 priority == 0（qBittorrent 里被设为「不下载」）的文件数。
	// 这类文件即使重新校验也不会下载，补齐前必须先把优先级恢复成 1（B-002）。
	DisabledCount int           `json:"disabledCount"`
	MissingCount  int           `json:"missingCount"`
	MissingBytes  int64         `json:"missingBytes"`
	MissingFiles  []missingFile `json:"missingFiles,omitempty"`
	Severity      string        `json:"severity"` // ok | partial | zombie | incomplete | unknown
	ContentPath   string        `json:"contentPath"`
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
	Items       []item    `json:"items"`
	Error       string    `json:"error,omitempty"`
}

// maxMissingDetail 每个种子最多回传多少条缺失文件明细，避免整季包撑爆响应
const maxMissingDetail = 200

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

var (
	cacheMu  sync.Mutex
	cacheRep *report
	cacheAt  time.Time
)

// newQbitClient 带 Cookie Jar：qBittorrent 用账号密码登录后，SID 存在 Cookie 里。
func newQbitClient() *http.Client {
	jar, _ := cookiejar.New(nil)
	return &http.Client{Jar: jar}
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

// connMu 保护「可热更新」的连接信息（qbit 地址 / 用户名 / 密码 / 来源）。
// TOKEN 与 pathMap 只在启动时设定，不参与热更新。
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
		return fmt.Errorf("连接 qBittorrent 失败：%w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 256))
	// qBittorrent 5.x 登录成功返回 204 No Content（空 body），4.x 返回 200 + "Ok."。
	// 两种都算成功；只有 200 才需要再校验 body 文案。
	if resp.StatusCode == http.StatusNoContent {
		return nil
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("qBittorrent 登录失败：HTTP %d（可能是地址或 WebUI 端口不对，或 WebUI 未开启）", resp.StatusCode)
	}
	// 成功返回 "Ok."；账号密码错返回 "Fails."；触发了 IP 封禁会返回 "Your IP has been banned"
	text := strings.TrimSpace(string(body))
	switch {
	case strings.HasPrefix(text, "Ok"):
		return nil
	case strings.Contains(text, "banned"):
		return fmt.Errorf("qBittorrent 登录失败：来源 IP 已被封禁（多次失败触发），换 IP 或在 qbit 里解除")
	default:
		return fmt.Errorf("qBittorrent 登录失败：用户名或密码不正确")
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
			return nil, err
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
		return fmt.Errorf("qbit %s -> HTTP %d", path, resp.StatusCode)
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
		return fmt.Errorf("qbit %s -> HTTP %d", path, resp.StatusCode)
	}
	return nil
}

// resolvePath 把 NAS 上的路径映射成本机路径（本地开发用），未配置则原样返回。
func resolvePath(p string) string {
	for from, to := range cfg.pathMap {
		if strings.HasPrefix(p, from) {
			return to + strings.TrimPrefix(p, from)
		}
	}
	return p
}

func buildReport(ctx context.Context) *report {
	start := time.Now()
	var ts []torrent
	if err := qbitGet(ctx, "/api/v2/torrents/info", &ts); err != nil {
		return &report{GeneratedAt: time.Now(), Error: "读取 qbit 失败: " + err.Error()}
	}

	items := make([]item, len(ts))
	sem := make(chan struct{}, 8)
	var wg sync.WaitGroup
	for i, t := range ts {
		wg.Add(1)
		go func(i int, t torrent) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			it := item{Hash: t.Hash, Name: t.Name, State: t.State, Category: t.Category,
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
				if _, err := os.Stat(p); err != nil {
					it.MissingCount++
					it.MissingBytes += f.Size
					if len(it.MissingFiles) < maxMissingDetail {
						it.MissingFiles = append(it.MissingFiles, missingFile{Path: p, Size: f.Size})
					}
				}
			}
			// 未下完的种子本来就缺文件（还没下到），单独归类避免误报
			switch {
			case it.MissingCount == 0:
				it.Severity = "ok"
			case t.Progress < 0.999 && !strings.HasPrefix(t.State, "paused") && !strings.HasPrefix(t.State, "stopped"):
				it.Severity = "incomplete"
			case it.MissingCount == it.FileCount:
				it.Severity = "zombie"
			default:
				it.Severity = "partial"
			}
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
// 显式来源（环境变量/启动参数）不落盘，tokenPath 为空。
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

// tokenSourceKind 把来源说明归一成四类：env / file / temp / none。
// 只有 file（令牌文件可写）才允许在界面上轮换。
func tokenSourceKind(src string) string {
	switch {
	case src == "env":
		return "env"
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
	if cfg.sessionTTL > 0 {
		return cfg.sessionTTL
	}
	return defaultSessionTTL
}

func rotateGraceOf() time.Duration {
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
	if err := qbitPost(ctx, endpoint, form); err != nil {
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
	cacheMu.Lock()
	cacheRep = nil // 优先级 / 状态都变了，让下一次巡检重新扫描
	cacheMu.Unlock()
	writeJSON(w, 200, map[string]any{"ok": "1", "results": results})
}

// env 读取环境变量，为空则用默认值（便于 Docker/Compose 配置）
func env(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}

// envDuration 读取时长类环境变量（如 SESSION_TTL=2m、TOKEN_ROTATE_GRACE=15s）。
// 解析失败时打印警告并退回默认值，绝不让一个笔误把服务卡在启动阶段。
func envDuration(key string, def time.Duration) time.Duration {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return def
	}
	d, err := time.ParseDuration(v)
	if err != nil || d <= 0 {
		log.Printf("警告：%s=%q 不是合法时长（例如 168h / 10m / 30s），改用默认 %s", key, v, def)
		return def
	}
	return d
}

// ---------------- 连接信息：配置文件 / 界面查看与修改（B-003） ----------------

// defaultConfigFile 返回连接信息配置文件的默认路径，按运行环境自适应：
//   - 容器内（存在 /.dockerenv）：/config/qbitfm.json —— 根文件系统通常是只读的，/config 是唯一可写卷
//   - 普通用户 / 二进制安装：$XDG_CONFIG_HOME 或 ~/.config 下的 qbitfm/config.json
//   - 兜底：/etc/qbitfm/config.json
//
// 显式传入 -config 或 CONFIG_FILE 时以它为准；FPK / systemd 等系统级安装建议显式指定到应用数据目录。
func defaultConfigFile() string {
	if _, err := os.Stat("/.dockerenv"); err == nil {
		return "/config/qbitfm.json"
	}
	if d, err := os.UserConfigDir(); err == nil && d != "" {
		return filepath.Join(d, "qbitfm", "config.json")
	}
	return "/etc/qbitfm/config.json"
}

// connFile 是配置文件的结构（也是 /api/config/test 与 POST /api/config 的请求体）。
// 密码只在这里和内存里出现，任何响应/日志都不得回显。
type connFile struct {
	QbitURL  string `json:"qbitUrl"`
	QbitUser string `json:"qbitUser"`
	QbitPass string `json:"qbitPass"`
}

// connReq 是写接口的请求体：比配置文件多一个 clearPass（显式清空密码）。
type connReq struct {
	QbitURL   string `json:"qbitUrl"`
	QbitUser  string `json:"qbitUser"`
	QbitPass  string `json:"qbitPass"`
	ClearPass bool   `json:"clearPass"`
}

func readConnFile(path string) (connFile, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return connFile{}, err
	}
	var c connFile
	if err := json.Unmarshal(b, &c); err != nil {
		return connFile{}, fmt.Errorf("配置文件不是合法 JSON：%v", err)
	}
	return c, nil
}

// writeConnFile 原子写入：先写 <path>.tmp 再 rename，权限固定 0600。
func writeConnFile(path string, c connFile) error {
	b, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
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
	// OpenFile 的权限只对「新建」生效；已有 tmp 时要再 chmod 一次，确保 0600。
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

// ---------------- 访问令牌：留空自动生成（飞牛应用中心上架前置） ----------------
//
// 以前 TOKEN 为空等于「完全不鉴权」。这种默认状态直接打包上架，普通用户会在毫无
// 提示的情况下裸奔（谁扫到端口谁能删种子）。现在留空时自动生成一个随机令牌：
//   - 优先复用 <连接配置目录>/token（0600）：重启、升级后地址不变，书签不会失效
//   - 目录不可写（只读容器且没挂 /config）则只在本次运行生效，日志里明确警告
//   - 显式配置的 TOKEN（环境变量 / -token）始终优先，且不会被写进任何文件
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
// env（显式配置）/ file:<path>（复用已保存的）/ generated:<path>（新生成并保存）/
// generated-temp（新生成但存不下，重启会变）/ none（生成失败，不鉴权）。
// 说明里带路径方便启动日志直接展示；令牌值本身只在调用方决定打印时才输出。
func resolveToken(explicit, configFile string) (string, string) {
	if t := strings.TrimSpace(explicit); t != "" {
		return t, "env"
	}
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
		log.Printf("严重警告：无法生成访问令牌（%v）：本次运行不鉴权，请立刻设置 TOKEN", err)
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

// validateNewToken 只做「结构合法性」检查；空字符串表示「自动生成」，由调用方处理。
// 长度与强度**不做硬性限制**（用户要求：想用短令牌也行），弱令牌只在响应里提示、不拦截。
func validateNewToken(tok, current string) error {
	if tok == "" {
		return nil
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
func rotateTokenCLI(explicit, configFile string) int {
	if strings.TrimSpace(explicit) != "" {
		fmt.Fprintln(os.Stderr, "错误：当前令牌由 TOKEN 环境变量 / -token 提供，无法用 -rotate-token 修改。")
		fmt.Fprintln(os.Stderr, "请修改环境变量后重启服务；或取消 TOKEN，让程序改用令牌文件。")
		return 1
	}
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

// printTokenCLI 实现 -print-token：打印令牌来源，仅文件来源才打印令牌值。
// printTokenCLI 是「忘了令牌怎么办」的官方答案：本机执行即可打印当前生效的令牌。
// 环境变量来源也打印值——能在服务器上执行这条命令的人，本来就能读到 .env / 容器配置，
// 让他自助取回远比把令牌塞进 URL 或翻聊天记录安全。
func printTokenCLI(explicit, configFile string) int {
	if t := strings.TrimSpace(explicit); t != "" {
		fmt.Println("令牌来源：TOKEN 环境变量 / -token")
		fmt.Printf("令牌：%s\n", t)
		printTokenUsage(t)
		return 0
	}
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
func tokenPrintCommand() string {
	cfgPath := cfg.configFile
	if strings.HasPrefix(cfgPath, "/var/apps/") {
		// FPK：/var/apps/qbitfm/etc/qbitfm.json → 包内自带的 cmd/token 包装脚本
		return filepath.Dir(filepath.Dir(cfgPath)) + "/cmd/token"
	}
	if _, err := os.Stat("/.dockerenv"); err == nil {
		// 容器内二进制固定在 /qbitfm；容器名默认 qbitfm，按实际替换
		return "docker exec qbitfm /qbitfm -print-token"
	}
	return "qbitfm -print-token"
}

// tokenSourceHuman 给启动日志/接口用的一句话来源说明（绝不包含令牌值）。
func tokenSourceHuman() string {
	kind := tokenSourceKind(currentTokenSource())
	switch kind {
	case "env":
		return "环境变量 TOKEN / -token（界面只读）"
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
			return fmt.Errorf("qBittorrent 拒绝访问（HTTP %d）：账号或密码不对，或该 IP 不在 WebUI 白名单、被临时封禁", code)
		}
		return fmt.Errorf("qBittorrent 要求登录（HTTP %d）：请填写用户名密码，或把来源 IP 加入 WebUI 的 IP 白名单", code)
	default:
		return fmt.Errorf("qBittorrent 返回 HTTP %d", code)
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
type connView struct {
	Source         string `json:"source"`
	ConfigPath     string `json:"configPath"`
	CanWrite       bool   `json:"canWrite"`
	QbitURL        string `json:"qbitUrl"`
	QbitUser       string `json:"qbitUser"`
	HasPass        bool   `json:"hasPass"`
	AuthMode       string `json:"authMode"`
	TokenEnabled   bool   `json:"tokenEnabled"`
	ReadonlyReason string `json:"readonlyReason"`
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
	qbitURL, user, pass, source := connNow()
	canWrite, reason := configWritable(cfg.configFile)
	writeJSON(w, 200, connView{
		Source:         source,
		ConfigPath:     cfg.configFile,
		CanWrite:       canWrite,
		QbitURL:        qbitURL,
		QbitUser:       user,
		HasPass:        pass != "",
		AuthMode:       authModeOf(user),
		TokenEnabled:   cfg.token != "",
		ReadonlyReason: reason,
	})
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
	rawURL, err := normalizeQbitURL(req.QbitURL)
	if err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	user := strings.TrimSpace(req.QbitUser)
	// 留空 = 沿用当前密码（界面上「已设置，留空表示不修改」）；勾了 clearPass 才是真的空密码。
	pass := req.QbitPass
	if req.ClearPass {
		// 「清空密码」= 切回 IP 白名单模式：用户名也一并清掉，
		// 否则会留下「有用户名、空密码」这种登录必然失败的组合。
		user, pass = "", ""
	} else if pass == "" {
		if _, _, curPass, _ := connNow(); curPass != "" {
			pass = curPass
		}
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
	rawURL, err := normalizeQbitURL(req.QbitURL)
	if err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	if canWrite, reason := configWritable(cfg.configFile); !canWrite {
		writeJSON(w, 409, map[string]string{"error": "配置目录不可写：" + reason})
		return
	}
	user := strings.TrimSpace(req.QbitUser)
	_, _, curPass, _ := connNow()
	pass := curPass
	switch {
	case req.ClearPass:
		// 同 /api/config/test：清空密码即切回 IP 白名单，用户名一并清空。
		user, pass = "", ""
	case req.QbitPass != "":
		pass = req.QbitPass
	}
	if err := writeConnFile(cfg.configFile, connFile{QbitURL: rawURL, QbitUser: user, QbitPass: pass}); err != nil {
		writeJSON(w, 500, map[string]string{"error": "写入配置文件失败：" + err.Error()})
		return
	}
	// 写盘成功即视为已保存：即使后面测试失败也不回滚（否则用户改错一个字就丢掉整份配置）。
	setConn(rawURL, user, pass, "file")
	resetQbitSession() // 强制下次重新登录，避免继续用旧账号的 SID
	cacheMu.Lock()
	cacheRep = nil // 让 /api/audit 缓存失效，立刻按新配置重扫
	cacheMu.Unlock()

	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	pr, perr := probeQbit(ctx, rawURL, user, pass)
	test := connTestResp{OK: perr == nil, Message: "连接成功", AuthMode: authModeOf(user)}
	if perr != nil {
		test.Message = perr.Error()
	} else {
		test.Version = pr.Version
		n := pr.Torrents
		test.Torrents = &n
	}
	writeJSON(w, 200, map[string]any{"ok": 1, "saved": true, "applied": true, "test": test})
}

// applyConnFile 启动时加载连接信息：配置文件存在就以文件为准，否则沿用环境变量/启动参数。
// TOKEN 不在这里，也不接受文件覆盖。
func applyConnFile(path string) {
	cfg.configFile = path
	cfg.source = "env"
	if strings.TrimSpace(path) == "" {
		return
	}
	if st, err := os.Stat(path); err != nil || st.IsDir() {
		if err != nil && !os.IsNotExist(err) {
			log.Printf("警告：无法访问配置文件 %s（%v），改用环境变量", path, err)
		}
		return
	}
	c, err := readConnFile(path)
	if err != nil {
		log.Printf("警告：配置文件 %s 读取失败（%v），改用环境变量", path, err)
		return
	}
	urlStr := strings.TrimSpace(c.QbitURL)
	if urlStr != "" {
		if n, err := normalizeQbitURL(urlStr); err == nil {
			urlStr = n
		} else {
			log.Printf("警告：配置文件里的 qbit 地址不合法（%v），仍按原样使用", err)
		}
		cfg.qbit = urlStr
	}
	cfg.user = strings.TrimSpace(c.QbitUser)
	cfg.pass = c.QbitPass
	cfg.source = "file"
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
	case "env":
		reason = "令牌由 TOKEN 环境变量提供，界面不可修改"
	case "temp":
		reason = "令牌未能落盘（配置目录不可写），无法在界面轮换"
	case "none":
		reason = "当前未启用鉴权（令牌生成失败）"
	}
	writeJSON(w, 200, map[string]any{
		"authed":              ar.ok,
		"via":                 via,
		"tokenEnabled":        currentToken() != "",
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
		case "env":
			msg = "令牌由 TOKEN 环境变量提供，界面不可修改"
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
	// 护栏：把别处的密钥（qBittorrent 密码）粘成访问令牌是很常见的失误，
	// 一旦写盘，qbit 密码就会变成 token 文件内容、甚至出现在 URL 里。
	if _, _, qPass, _ := connNow(); qPass != "" && constantTimeEqual(nextTok, qPass) {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"error": "新令牌不能与 qBittorrent 密码相同（很可能是粘贴错了）",
			"code":  "same_as_qbit_pass",
		})
		return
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
		// 强度只是提示：短令牌/纯数字/常见弱值都能用，不会被拦。
		"warning": tokenStrength(nextTok),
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
	var addr, qbitURL, token, pathMap, qbitUser, qbitPass, configFile string
	flag.StringVar(&addr, "addr", env("LISTEN_ADDR", "127.0.0.1:18080"), "监听地址")
	flag.StringVar(&qbitURL, "qbit", env("QBIT_URL", "http://127.0.0.1:10001"), "qBittorrent WebUI 地址")
	flag.StringVar(&token, "token", env("TOKEN", ""), "访问令牌（留空=自动生成并持久化到配置目录，打印在日志里）")
	flag.StringVar(&pathMap, "pathmap", env("PATH_MAP", ""), "路径映射，逗号分隔 from=to，例如 /vol2/1000/qbit=/data/qbit")
	flag.StringVar(&qbitUser, "qbit-user", env("QBIT_USER", ""), "qBittorrent WebUI 用户名（留空=按 IP 白名单免登录）")
	flag.StringVar(&qbitPass, "qbit-pass", env("QBIT_PASS", ""), "qBittorrent WebUI 密码（配合 -qbit-user 使用）")
	flag.StringVar(&configFile, "config", env("CONFIG_FILE", defaultConfigFile()), "连接信息配置文件路径；文件存在时优先于 qbit 相关环境变量")
	sessionTTL := flag.Duration("session-ttl", envDuration("SESSION_TTL", defaultSessionTTL), "浏览器会话 Cookie 有效期（默认 168h = 7 天）")
	rotateGrace := flag.Duration("rotate-grace", envDuration("TOKEN_ROTATE_GRACE", defaultRotateGrace), "令牌轮换后旧令牌的宽限期（默认 10m）")
	doRotateToken := flag.Bool("rotate-token", false, "本机生成新的访问令牌并写入令牌文件后退出（仅文件来源可用）")
	doPrintToken := flag.Bool("print-token", false, "打印当前令牌来源与值后退出（仅文件来源打印值）")
	showVersion := flag.Bool("version", false, "打印版本信息后退出")
	flag.Parse()

	if *showVersion {
		printVersion()
		return
	}
	// 两个一次性 CLI：不启动 HTTP 服务。
	if *doRotateToken {
		os.Exit(rotateTokenCLI(token, configFile))
	}
	if *doPrintToken {
		os.Exit(printTokenCLI(token, configFile))
	}

	cfg = config{addr: addr, qbit: qbitURL, token: token, pathMap: map[string]string{}, timeout: 30 * time.Second,
		user: strings.TrimSpace(qbitUser), pass: qbitPass, sessionTTL: *sessionTTL, rotateGrace: *rotateGrace}
	for _, pair := range strings.Split(pathMap, ",") {
		if pair == "" {
			continue
		}
		kv := strings.SplitN(pair, "=", 2)
		if len(kv) == 2 {
			cfg.pathMap[kv[0]] = kv[1]
		}
	}
	// 配置文件存在则以文件为准（覆盖 QBIT_URL / QBIT_USER / QBIT_PASS）；TOKEN 只认环境变量。
	applyConnFile(configFile)

	// TOKEN 留空时自动生成并尽量持久化：上架后默认必须是「有鉴权」状态，
	// 不能靠用户自己去读文档补一个 TOKEN。
	cfg.token, cfg.tokenSource = resolveToken(token, configFile)
	if tokenSourceKind(cfg.tokenSource) == "file" {
		cfg.tokenPath = tokenFilePath(configFile)
	}

	qURL, qUser, qPass, qSource := connNow()
	if qUser != "" && qPass == "" {
		log.Printf("警告：配置了 QBIT_USER 但 QBIT_PASS 为空，登录会失败")
	}
	// 只打印来源，不打印密码
	cfgDesc := "env"
	if qSource == "file" {
		cfgDesc = "file:" + configFile
	}
	log.Printf("qbitfm %s（commit %s）启动：listen=%s qbit=%s token=%s qbit-auth=%s pathmap=%v config=%s",
		version, commit, addr, qURL, cfg.tokenSource, map[bool]string{true: "账号密码", false: "IP 白名单"}[qUser != ""], cfg.pathMap, cfgDesc)
	// 自动生成的令牌要打得显眼：这正是「上架后用户怎么进来」的唯一入口。
	// 显式配置的 TOKEN 只报来源，绝不回显值。
	switch {
	case strings.HasPrefix(cfg.tokenSource, "generated:"):
		log.Printf("访问令牌（自动生成，已保存至 %s，重启/升级不变）：%s", tokenFilePath(configFile), cfg.token)
		log.Printf("首次访问：http://<本机IP>:<端口>/?token=<上面的令牌>（只用于一次性引导，会立刻跳转到不含令牌的地址）")
		log.Printf("也可以在页面登录框直接粘贴令牌；CLI 请用 -H 'X-Token: <令牌>'")
	case cfg.tokenSource == "generated-temp":
		log.Printf("访问令牌（自动生成，未能落盘，重启后会变）：%s", cfg.token)
		log.Printf("建议挂载一个可写目录并把 CONFIG_FILE 指过去，或显式设置 TOKEN 以固定令牌")
	case strings.HasPrefix(cfg.tokenSource, "file:"):
		log.Printf("访问令牌（读取自 %s）：%s", tokenFilePath(configFile), cfg.token)
	case cfg.tokenSource == "none":
		log.Printf("访问令牌：未启用鉴权（生成失败）—— 请立刻显式设置 TOKEN")
	}
	log.Printf("会话 Cookie：HttpOnly + SameSite=Strict，有效期 %s；HTTPS/反代 X-Forwarded-Proto: https 时自动加 Secure", sessionTTLOf())
	if err := http.ListenAndServe(addr, newMux()); err != nil {
		log.Fatal(err)
	}
}
