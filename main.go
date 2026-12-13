package main

import (
	"context"
	"crypto/rand"
	"embed"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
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
}

var cfg config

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

func authOK(r *http.Request) bool {
	if cfg.token == "" {
		return true
	}
	if r.URL.Query().Get("token") == cfg.token {
		return true
	}
	if r.Header.Get("X-Token") == cfg.token {
		return true
	}
	if c, err := r.Cookie("token"); err == nil && c.Value == cfg.token {
		return true
	}
	return false
}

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

func main() {
	var addr, qbitURL, token, pathMap, qbitUser, qbitPass, configFile string
	flag.StringVar(&addr, "addr", env("LISTEN_ADDR", "127.0.0.1:18080"), "监听地址")
	flag.StringVar(&qbitURL, "qbit", env("QBIT_URL", "http://127.0.0.1:10001"), "qBittorrent WebUI 地址")
	flag.StringVar(&token, "token", env("TOKEN", ""), "访问令牌（留空=自动生成并持久化到配置目录，打印在日志里）")
	flag.StringVar(&pathMap, "pathmap", env("PATH_MAP", ""), "路径映射，逗号分隔 from=to，例如 /vol2/1000/qbit=/data/qbit")
	flag.StringVar(&qbitUser, "qbit-user", env("QBIT_USER", ""), "qBittorrent WebUI 用户名（留空=按 IP 白名单免登录）")
	flag.StringVar(&qbitPass, "qbit-pass", env("QBIT_PASS", ""), "qBittorrent WebUI 密码（配合 -qbit-user 使用）")
	flag.StringVar(&configFile, "config", env("CONFIG_FILE", defaultConfigFile()), "连接信息配置文件路径；文件存在时优先于 qbit 相关环境变量")
	showVersion := flag.Bool("version", false, "打印版本信息后退出")
	flag.Parse()

	if *showVersion {
		printVersion()
		return
	}

	cfg = config{addr: addr, qbit: qbitURL, token: token, pathMap: map[string]string{}, timeout: 30 * time.Second,
		user: strings.TrimSpace(qbitUser), pass: qbitPass}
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
	var tokenSource string
	cfg.token, tokenSource = resolveToken(token, configFile)

	http.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		b, _ := uiFS.ReadFile("ui.html")
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(b)
	})

	http.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = w.Write([]byte("ok"))
	})

	http.HandleFunc("/api/audit", func(w http.ResponseWriter, r *http.Request) {
		if !authOK(r) {
			writeJSON(w, 403, map[string]string{"error": "token 无效"})
			return
		}
		handleAudit(w, r)
	})

	// 连接信息：查看（GET）/ 保存并立即生效（POST）
	http.HandleFunc("/api/config", func(w http.ResponseWriter, r *http.Request) {
		if !authOK(r) {
			writeJSON(w, 403, map[string]string{"error": "token 无效"})
			return
		}
		switch r.Method {
		case http.MethodGet, http.MethodHead:
			handleConfigGet(w, r)
		case http.MethodPost:
			handleConfigSave(w, r)
		default:
			writeJSON(w, 405, map[string]string{"error": "GET/POST only"})
		}
	})

	// 连接信息：只测试不保存
	http.HandleFunc("/api/config/test", func(w http.ResponseWriter, r *http.Request) {
		if !authOK(r) {
			writeJSON(w, 403, map[string]string{"error": "token 无效"})
			return
		}
		handleConfigTest(w, r)
	})

	http.HandleFunc("/api/torrents/delete", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSON(w, 405, map[string]string{"error": "POST only"})
			return
		}
		if !authOK(r) {
			writeJSON(w, 403, map[string]string{"error": "token 无效"})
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

	http.HandleFunc("/api/torrents/recheck", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSON(w, 405, map[string]string{"error": "POST only"})
			return
		}
		if !authOK(r) {
			writeJSON(w, 403, map[string]string{"error": "token 无效"})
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
	http.HandleFunc("/api/torrents/fill", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSON(w, 405, map[string]string{"error": "POST only"})
			return
		}
		if !authOK(r) {
			writeJSON(w, 403, map[string]string{"error": "token 无效"})
			return
		}
		handleFill(w, r)
	})

	for name, endpoint := range map[string]string{"pause": "/api/v2/torrents/stop", "resume": "/api/v2/torrents/start"} {
		name, endpoint := name, endpoint
		http.HandleFunc("/api/torrents/"+name, func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost || !authOK(r) {
				writeJSON(w, 403, map[string]string{"error": "拒绝访问"})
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
		version, commit, addr, qURL, tokenSource, map[bool]string{true: "账号密码", false: "IP 白名单"}[qUser != ""], cfg.pathMap, cfgDesc)
	// 自动生成的令牌要打得显眼：这正是「上架后用户怎么进来」的唯一入口。
	// 显式配置的 TOKEN 只报来源，绝不回显值。
	switch {
	case strings.HasPrefix(tokenSource, "generated:"):
		log.Printf("访问令牌（自动生成，已保存至 %s，重启/升级不变）：%s", tokenFilePath(configFile), cfg.token)
		log.Printf("访问地址：http://<本机IP>:<端口>/?token=%s（浏览器会记住令牌，之后直接开首页即可）", cfg.token)
	case tokenSource == "generated-temp":
		log.Printf("访问令牌（自动生成，未能落盘，重启后会变）：%s", cfg.token)
		log.Printf("建议挂载一个可写目录并把 CONFIG_FILE 指过去，或显式设置 TOKEN 以固定令牌")
	case strings.HasPrefix(tokenSource, "file:"):
		log.Printf("访问令牌（读取自 %s）：%s", tokenFilePath(configFile), cfg.token)
	case tokenSource == "none":
		log.Printf("访问令牌：未启用鉴权（生成失败）—— 请立刻显式设置 TOKEN")
	}
	if err := http.ListenAndServe(addr, nil); err != nil {
		log.Fatal(err)
	}
}
