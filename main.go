package main

import (
	"context"
	"embed"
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
}

type missingFile struct {
	Path string `json:"path"`
	Size int64  `json:"size"`
}

type item struct {
	Hash         string        `json:"hash"`
	Name         string        `json:"name"`
	State        string        `json:"state"`
	Category     string        `json:"category"`
	Progress     float64       `json:"progress"`
	Size         int64         `json:"size"`
	SavePath     string        `json:"savePath"`
	FileCount    int           `json:"fileCount"`
	MissingCount int           `json:"missingCount"`
	MissingBytes int64         `json:"missingBytes"`
	MissingFiles []missingFile `json:"missingFiles,omitempty"`
	Severity     string        `json:"severity"` // ok | partial | zombie | incomplete | unknown
	ContentPath  string        `json:"contentPath"`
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

// qbitClient 带 Cookie Jar：qBittorrent 用账号密码登录后，SID 存在 Cookie 里。
var qbitClient = func() *http.Client {
	jar, _ := cookiejar.New(nil)
	return &http.Client{Jar: jar}
}()

var (
	loginMu  sync.Mutex
	loggedIn bool
)

// qbitLogin 用账号密码登录 qBittorrent WebUI，成功后 SID 落在 Cookie Jar 里。
// 注意：qbit 会校验 Referer 防 CSRF；请求体必须是 form 编码。
func qbitLogin(ctx context.Context) error {
	loginMu.Lock()
	defer loginMu.Unlock()
	base := strings.TrimRight(cfg.qbit, "/")
	form := url.Values{"username": {cfg.user}, "password": {cfg.pass}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/api/v2/auth/login", strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Referer", base)
	resp, err := qbitClient.Do(req)
	if err != nil {
		return fmt.Errorf("连接 qBittorrent 失败：%w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 256))
	// qBittorrent 5.x 登录成功返回 204 No Content（空 body），4.x 返回 200 + "Ok."。
	// 两种都算成功；只有 200 才需要再校验 body 文案。
	if resp.StatusCode == http.StatusNoContent {
		loggedIn = true
		return nil
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("qBittorrent 登录失败：HTTP %d（可能是地址或 WebUI 端口不对，或 WebUI 未开启）", resp.StatusCode)
	}
	// 成功返回 "Ok."；账号密码错返回 "Fails."；触发了 IP 封禁会返回 "Your IP has been banned"
	text := strings.TrimSpace(string(body))
	switch {
	case strings.HasPrefix(text, "Ok"):
		loggedIn = true
		return nil
	case strings.Contains(text, "banned"):
		return fmt.Errorf("qBittorrent 登录失败：来源 IP 已被封禁（多次失败触发），换 IP 或在 qbit 里解除")
	default:
		return fmt.Errorf("qBittorrent 登录失败：用户名或密码不正确")
	}
}

// ensureLogin 仅在配置了账号密码时生效；白名单模式下是空操作。
func ensureLogin(ctx context.Context) error {
	if cfg.user == "" {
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
	base := strings.TrimRight(cfg.qbit, "/")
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
		resp, err := qbitClient.Do(req)
		if err != nil {
			return nil, err
		}
		// SID 过期：重新登录后重放一次请求
		if (resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden) && cfg.user != "" && attempt == 0 {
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

// env 读取环境变量，为空则用默认值（便于 Docker/Compose 配置）
func env(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}

func main() {
	var addr, qbitURL, token, pathMap, qbitUser, qbitPass string
	flag.StringVar(&addr, "addr", env("LISTEN_ADDR", "127.0.0.1:18080"), "监听地址")
	flag.StringVar(&qbitURL, "qbit", env("QBIT_URL", "http://127.0.0.1:10001"), "qBittorrent WebUI 地址")
	flag.StringVar(&token, "token", env("TOKEN", ""), "访问令牌（留空=不鉴权，建议只在局域网用）")
	flag.StringVar(&pathMap, "pathmap", env("PATH_MAP", ""), "路径映射，逗号分隔 from=to，例如 /vol2/1000/qbit=/data/qbit")
	flag.StringVar(&qbitUser, "qbit-user", env("QBIT_USER", ""), "qBittorrent WebUI 用户名（留空=按 IP 白名单免登录）")
	flag.StringVar(&qbitPass, "qbit-pass", env("QBIT_PASS", ""), "qBittorrent WebUI 密码（配合 -qbit-user 使用）")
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

	if cfg.user != "" && cfg.pass == "" {
		log.Printf("警告：配置了 QBIT_USER 但 QBIT_PASS 为空，登录会失败")
	}
	log.Printf("qbitfm %s（commit %s）启动：listen=%s qbit=%s token=%v qbit-auth=%s pathmap=%v",
		version, commit, addr, qbitURL, token != "", map[bool]string{true: "账号密码", false: "IP 白名单"}[cfg.user != ""], cfg.pathMap)
	if err := http.ListenAndServe(addr, nil); err != nil {
		log.Fatal(err)
	}
}
