package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// testEnv 把全局 cfg 换成隔离的测试状态，测试结束自动还原。
// 令牌文件放在 tempdir，绝不碰本机真实配置。
func testEnv(t *testing.T, token string) string {
	t.Helper()
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "qbitfm.json")

	tokenMu.Lock()
	saved := cfg
	cfg = config{
		addr:        defaultListenAddr(),
		qbit:        defaultQbitURL,
		token:       token,
		tokenSource: "generated:" + tokenFilePath(cfgPath),
		tokenPath:   tokenFilePath(cfgPath),
		configFile:  cfgPath,
		source:      "file",
		timeout:     defaultTimeoutSeconds * time.Second,
		sessionTTL:  time.Hour,
		rotateGrace: 10 * time.Minute,
		pathMap:     map[string]string{},
	}
	tokenMu.Unlock()
	clearGraceTokens()
	loginFailures.reset("192.0.2.1")

	t.Cleanup(func() {
		tokenMu.Lock()
		cfg = saved
		tokenMu.Unlock()
		clearGraceTokens()
		loginFailures.reset("192.0.2.1")
	})
	return cfgPath
}

func doReq(h http.Handler, req *http.Request) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

func cookieValue(w *httptest.ResponseRecorder, name string) string {
	for _, c := range w.Result().Cookies() {
		if c.Name == name {
			return c.Value
		}
	}
	return ""
}

func sessionFrom(t *testing.T, w *httptest.ResponseRecorder) *http.Cookie {
	t.Helper()
	for _, c := range w.Result().Cookies() {
		if c.Name == sessionCookieName {
			return c
		}
	}
	t.Fatalf("响应里没有 %s Cookie", sessionCookieName)
	return nil
}

// 常数时间比较的基本契约：相等才真，长度不同/空值一律假。
func TestConstantTimeEqual(t *testing.T) {
	if !constantTimeEqual("abc123", "abc123") {
		t.Fatal("相同令牌应判等")
	}
	if constantTimeEqual("abc123", "abc124") {
		t.Fatal("不同令牌应判否")
	}
	if constantTimeEqual("abc", "abc123") {
		t.Fatal("长度不同应判否")
	}
	if constantTimeEqual("", "") || constantTimeEqual("abc", "") {
		t.Fatal("空令牌应判否")
	}
}

// 会话 Cookie：签名、篡改、过期、令牌轮换后失效。
func TestSessionCookieSigning(t *testing.T) {
	testEnv(t, "token-a")
	exp := time.Now().Add(time.Hour).Unix()
	v := signSession(exp)
	if !validSession(v) {
		t.Fatal("刚签发的会话应有效")
	}
	if validSession(v + "0") {
		t.Fatal("签名被篡改应失效")
	}
	if validSession(signSession(exp) + "x") {
		t.Fatal("尾部篡改应失效")
	}
	// 改过期时间（把 exp 改大以绕过过期检查）必须因签名不匹配失效
	parts := strings.SplitN(v, ".", 2)
	if validSession(parts[0] + "9." + parts[1]) {
		t.Fatal("篡改过期时间应失效")
	}
	if validSession(signSession(time.Now().Add(-time.Minute).Unix())) {
		t.Fatal("过期会话应失效")
	}
	if validSession("") || validSession("abc") || validSession(".sig") {
		t.Fatal("畸形值应失效")
	}
	// 令牌变化（等价于轮换）→ 密钥变化 → 旧会话失效
	testEnv(t, "token-b")
	if validSession(v) {
		t.Fatal("换令牌后旧会话必须失效")
	}
}

// Cookie 属性：HttpOnly / SameSite=Strict / Path=/ / Max-Age；HTTPS 才加 Secure。
func TestSessionCookieAttributes(t *testing.T) {
	testEnv(t, "token-a")

	plain := httptest.NewRequest(http.MethodPost, "http://nas.local/api/login", nil)
	w := httptest.NewRecorder()
	setSessionCookie(w, plain)
	c := sessionFrom(t, w)
	if !c.HttpOnly {
		t.Fatal("Cookie 必须是 HttpOnly（JS 不能读）")
	}
	if c.SameSite != http.SameSiteStrictMode {
		t.Fatalf("SameSite 必须是 Strict，得到 %v", c.SameSite)
	}
	if c.Path != "/" {
		t.Fatalf("Path 应为 /，得到 %q", c.Path)
	}
	if c.MaxAge != int(time.Hour.Seconds()) {
		t.Fatalf("Max-Age 应等于 session TTL，得到 %d", c.MaxAge)
	}
	if c.Secure {
		t.Fatal("纯内网 HTTP 不应加 Secure（否则浏览器不回传、登录直接失效）")
	}

	// 直连 TLS
	tlsReq := httptest.NewRequest(http.MethodPost, "https://nas.local/api/login", nil)
	wTLS := httptest.NewRecorder()
	setSessionCookie(wTLS, tlsReq)
	if !sessionFrom(t, wTLS).Secure {
		t.Fatal("HTTPS 请求应加 Secure")
	}

	// 反代声明 X-Forwarded-Proto: https
	proxyReq := httptest.NewRequest(http.MethodPost, "http://nas.local/api/login", nil)
	proxyReq.Header.Set("X-Forwarded-Proto", "https")
	wProxy := httptest.NewRecorder()
	setSessionCookie(wProxy, proxyReq)
	if !sessionFrom(t, wProxy).Secure {
		t.Fatal("X-Forwarded-Proto: https 应加 Secure")
	}
}

// 登录限速：同一 IP 窗口内失败 10 次后返回 429，成功登录会清零。
func TestLoginRateLimit(t *testing.T) {
	testEnv(t, "good-token")
	mux := newMux()

	postLogin := func(tok string) *httptest.ResponseRecorder {
		body, _ := json.Marshal(map[string]string{"token": tok})
		req := httptest.NewRequest(http.MethodPost, "/api/login", strings.NewReader(string(body)))
		req.Header.Set("Content-Type", "application/json")
		return doReq(mux, req)
	}

	for i := 0; i < defaultLoginMaxFails; i++ {
		if code := postLogin("bad").Code; code != http.StatusForbidden {
			t.Fatalf("第 %d 次错误令牌应 403，得到 %d", i+1, code)
		}
	}
	if code := postLogin("bad").Code; code != http.StatusTooManyRequests {
		t.Fatalf("超过失败上限后应 429，得到 %d", code)
	}
	// 限速期间即使密码正确也拒绝（防止在线爆破）
	if code := postLogin("good-token").Code; code != http.StatusTooManyRequests {
		t.Fatalf("限速窗口内正确令牌也应 429，得到 %d", code)
	}
	loginFailures.reset("192.0.2.1")
	if code := postLogin("good-token").Code; code != http.StatusOK {
		t.Fatalf("限速清零后正确令牌应 200，得到 %d", code)
	}

	// 独立的限速器单元行为（窗口过期后自动放行）
	l := newFailLimiter(2, 50*time.Millisecond)
	key := "10.0.0.9"
	l.fail(key)
	l.fail(key)
	if l.allow(key) {
		t.Fatal("达到上限应拒绝")
	}
	time.Sleep(70 * time.Millisecond)
	if !l.allow(key) {
		t.Fatal("窗口过期后应恢复")
	}
}

// 登录 → 会话 Cookie → 受保护接口；登出后回到 403。
func TestLoginSessionAndLogout(t *testing.T) {
	testEnv(t, "good-token")
	mux := newMux()

	if code := doReq(mux, httptest.NewRequest(http.MethodGet, "/api/config", nil)).Code; code != http.StatusForbidden {
		t.Fatalf("无凭证访问 /api/config 应 403，得到 %d", code)
	}

	body := strings.NewReader(`{"token":"good-token"}`)
	req := httptest.NewRequest(http.MethodPost, "/api/login", body)
	req.Header.Set("Content-Type", "application/json")
	w := doReq(mux, req)
	if w.Code != http.StatusOK {
		t.Fatalf("正确令牌登录应 200，得到 %d：%s", w.Code, w.Body.String())
	}
	sc := sessionFrom(t, w)

	get := httptest.NewRequest(http.MethodGet, "/api/config", nil)
	get.AddCookie(&http.Cookie{Name: sessionCookieName, Value: sc.Value})
	if code := doReq(mux, get).Code; code != http.StatusOK {
		t.Fatalf("带会话 Cookie 应 200，得到 %d", code)
	}

	sess := doReq(mux, func() *http.Request {
		r := httptest.NewRequest(http.MethodGet, "/api/session", nil)
		r.AddCookie(&http.Cookie{Name: sessionCookieName, Value: sc.Value})
		return r
	}())
	var sr map[string]any
	if err := json.Unmarshal(sess.Body.Bytes(), &sr); err != nil {
		t.Fatalf("/api/session 返回不是 JSON：%v", err)
	}
	if sr["authed"] != true || sr["via"] != "cookie" {
		t.Fatalf("/api/session 应报告 cookie 已鉴权，得到 %v", sr)
	}
	if _, leaked := sr["token"]; leaked {
		t.Fatal("/api/session 绝不能返回令牌值")
	}

	// 登出清 Cookie
	lo := httptest.NewRequest(http.MethodPost, "/api/logout", nil)
	lo.AddCookie(&http.Cookie{Name: sessionCookieName, Value: sc.Value})
	lw := doReq(mux, lo)
	if got := cookieValue(lw, sessionCookieName); got != "" {
		t.Fatalf("登出应把 Cookie 置空，得到 %q", got)
	}
	for _, c := range lw.Result().Cookies() {
		if c.Name == sessionCookieName && c.MaxAge >= 0 {
			t.Fatalf("登出 Cookie 的 Max-Age 应为负数，得到 %d", c.MaxAge)
		}
	}
}

// ?token= 一次性引导：302 到干净的 /，带 Cookie；错误令牌也清地址但不发 Cookie。
func TestBootstrapQueryToken(t *testing.T) {
	testEnv(t, "boot-token")
	mux := newMux()

	w := doReq(mux, httptest.NewRequest(http.MethodGet, "/?token=boot-token", nil))
	if w.Code != http.StatusFound {
		t.Fatalf("引导应 302，得到 %d", w.Code)
	}
	if loc := w.Header().Get("Location"); loc != "/" {
		t.Fatalf("Location 应为 /，得到 %q", loc)
	}
	sc := sessionFrom(t, w)
	if c := sessionFrom(t, w); c.Value != sc.Value || c.Value == "" {
		t.Fatal("引导应下发会话 Cookie")
	}
	if w.Body.Len() != 0 {
		t.Fatal("引导跳转不应输出页面内容")
	}

	bad := doReq(mux, httptest.NewRequest(http.MethodGet, "/?token=wrong", nil))
	if bad.Code != http.StatusFound || bad.Header().Get("Location") != "/" {
		t.Fatalf("错误令牌也应 302 到 /，得到 %d %q", bad.Code, bad.Header().Get("Location"))
	}
	if cookieValue(bad, sessionCookieName) != "" {
		t.Fatal("错误令牌不应下发会话 Cookie")
	}

	// 首页本身仍然无鉴权
	page := doReq(mux, httptest.NewRequest(http.MethodGet, "/", nil))
	if page.Code != http.StatusOK || !strings.Contains(page.Body.String(), "qbitFM") {
		t.Fatalf("首页应正常返回，得到 %d", page.Code)
	}
}

// CSRF：会话 Cookie 的写操作缺 X-Requested-With 必须 403；X-Token 的 CLI 不受影响。
func TestCSRFHeaderRequired(t *testing.T) {
	testEnv(t, "csrf-token")
	mux := newMux()

	// 先登录拿 Cookie
	req := httptest.NewRequest(http.MethodPost, "/api/login", strings.NewReader("token=csrf-token"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	loginW := doReq(mux, req)
	sc := sessionFrom(t, loginW)

	noHeader := httptest.NewRequest(http.MethodPost, "/api/config", strings.NewReader(`{"qbitUrl":"http://127.0.0.1:1"}`))
	noHeader.Header.Set("Content-Type", "application/json")
	noHeader.AddCookie(&http.Cookie{Name: sessionCookieName, Value: sc.Value})
	w := doReq(mux, noHeader)
	if w.Code != http.StatusForbidden {
		t.Fatalf("缺 CSRF 头应 403，得到 %d", w.Code)
	}
	if !strings.Contains(w.Body.String(), "X-Requested-With") {
		t.Fatalf("403 文案应明确提到 CSRF 头，得到 %s", w.Body.String())
	}

	withHeader := httptest.NewRequest(http.MethodPost, "/api/config", strings.NewReader(`{"qbitUrl":"http://127.0.0.1:1"}`))
	withHeader.Header.Set("Content-Type", "application/json")
	withHeader.Header.Set(csrfHeader, csrfHeaderValue)
	withHeader.AddCookie(&http.Cookie{Name: sessionCookieName, Value: sc.Value})
	if code := doReq(mux, withHeader).Code; code == http.StatusForbidden {
		t.Fatal("带上 CSRF 头不应再 403")
	}

	// 读接口不需要 CSRF 头
	get := httptest.NewRequest(http.MethodGet, "/api/config", nil)
	get.AddCookie(&http.Cookie{Name: sessionCookieName, Value: sc.Value})
	if code := doReq(mux, get).Code; code != http.StatusOK {
		t.Fatalf("读接口带 Cookie 应 200，得到 %d", code)
	}

	// CLI（X-Token）写操作不需要 CSRF 头
	cli := httptest.NewRequest(http.MethodPost, "/api/config", strings.NewReader(`{"qbitUrl":"http://127.0.0.1:1"}`))
	cli.Header.Set("Content-Type", "application/json")
	cli.Header.Set("X-Token", "csrf-token")
	if code := doReq(mux, cli).Code; code == http.StatusForbidden {
		t.Fatal("X-Token 的 CLI 请求不应被 CSRF 拦截")
	}
}

// 轮换：新令牌落盘 0600、旧令牌有宽限期、当前浏览器换发新 Cookie、新令牌只返回一次。
func TestTokenRotateGraceAndSession(t *testing.T) {
	cfgPath := testEnv(t, "old-token")
	mux := newMux()

	// 用旧令牌登录，模拟当前浏览器
	lg := httptest.NewRequest(http.MethodPost, "/api/login", strings.NewReader("token=old-token"))
	lg.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	oldCookie := sessionFrom(t, doReq(mux, lg))

	body := strings.NewReader(`{"currentToken":"old-token","newToken":""}`)
	rot := httptest.NewRequest(http.MethodPost, "/api/token/rotate", body)
	rot.Header.Set("Content-Type", "application/json")
	rot.Header.Set(csrfHeader, csrfHeaderValue)
	rot.AddCookie(&http.Cookie{Name: sessionCookieName, Value: oldCookie.Value})
	w := doReq(mux, rot)
	if w.Code != http.StatusOK {
		t.Fatalf("轮换应 200，得到 %d：%s", w.Code, w.Body.String())
	}
	var resp struct {
		Token          string `json:"token"`
		TokenShownOnce bool   `json:"tokenShownOnce"`
		GraceSeconds   int    `json:"graceSeconds"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if !tokenHexRe.MatchString(resp.Token) {
		t.Fatalf("自动生成的新令牌应为 32 位十六进制，得到 %q", resp.Token)
	}
	if !resp.TokenShownOnce || resp.GraceSeconds != 600 {
		t.Fatalf("响应应标注只显示一次、宽限 600 秒，得到 %+v", resp)
	}
	if currentToken() != resp.Token {
		t.Fatal("内存里的当前令牌应立即更新")
	}

	// 落盘 + 0600
	fi, err := os.Stat(tokenFilePath(cfgPath))
	if err != nil {
		t.Fatalf("令牌文件应已写入：%v", err)
	}
	if perm := fi.Mode().Perm(); perm != 0o600 {
		t.Fatalf("令牌文件权限应为 0600，得到 %o", perm)
	}
	b, _ := os.ReadFile(tokenFilePath(cfgPath))
	if strings.TrimSpace(string(b)) != resp.Token {
		t.Fatalf("令牌文件内容应为新令牌，得到 %q", string(b))
	}

	// 当前浏览器拿到新会话，仍然能访问
	newCookie := sessionFrom(t, w)
	cfgGet := httptest.NewRequest(http.MethodGet, "/api/config", nil)
	cfgGet.AddCookie(&http.Cookie{Name: sessionCookieName, Value: newCookie.Value})
	if code := doReq(mux, cfgGet).Code; code != http.StatusOK {
		t.Fatalf("轮换后当前浏览器应仍是 200（不能把自己踢出去），得到 %d", code)
	}

	// 旧令牌在宽限期内仍然可用（书签/其它浏览器过渡）
	if !checkToken("old-token") {
		t.Fatal("宽限期内旧令牌应可用")
	}
	oldGet := httptest.NewRequest(http.MethodGet, "/api/config", nil)
	oldGet.Header.Set("X-Token", "old-token")
	if code := doReq(mux, oldGet).Code; code != http.StatusOK {
		t.Fatalf("宽限期内旧令牌应能访问，得到 %d", code)
	}

	// 手动把宽限期改成过期，模拟 10 分钟后再试
	graceMu.Lock()
	for i := range graceList {
		graceList[i].until = time.Now().Add(-time.Second)
	}
	graceMu.Unlock()
	if checkToken("old-token") {
		t.Fatal("宽限期结束后旧令牌必须失效")
	}
	expired := httptest.NewRequest(http.MethodGet, "/api/config", nil)
	expired.Header.Set("X-Token", "old-token")
	if code := doReq(mux, expired).Code; code != http.StatusForbidden {
		t.Fatalf("宽限期结束后旧令牌应 403，得到 %d", code)
	}
	fresh := httptest.NewRequest(http.MethodGet, "/api/config", nil)
	fresh.Header.Set("X-Token", resp.Token)
	if code := doReq(mux, fresh).Code; code != http.StatusOK {
		t.Fatalf("新令牌应可用，得到 %d", code)
	}
}

// 轮换的 re-auth：当前令牌错误 → 403，且不写盘。
func TestTokenRotateRequiresReauth(t *testing.T) {
	cfgPath := testEnv(t, "old-token")
	mux := newMux()

	// 先确保令牌文件存在（内容为旧令牌）
	if _, err := writeTokenFile(cfgPath, "old-token"); err != nil {
		t.Fatal(err)
	}
	body := strings.NewReader(`{"currentToken":"wrong","newToken":""}`)
	req := httptest.NewRequest(http.MethodPost, "/api/token/rotate", body)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(csrfHeader, csrfHeaderValue)
	req.Header.Set("X-Token", "old-token")
	w := doReq(mux, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("当前令牌错误应 403，得到 %d", w.Code)
	}
	b, _ := os.ReadFile(tokenFilePath(cfgPath))
	if strings.TrimSpace(string(b)) != "old-token" {
		t.Fatalf("re-auth 失败不得写盘，文件为 %q", string(b))
	}
}

// 环境变量来源已彻底移除：历史值 "env" 不再有分支，界面/接口也不会再提「环境变量」。
func TestTokenSourceEnvRemoved(t *testing.T) {
	cfgPath := testEnv(t, "legacy-token")
	tokenMu.Lock()
	cfg.tokenSource = "env" // 模拟旧版残留状态
	cfg.tokenPath = ""
	tokenMu.Unlock()

	mux := newMux()
	body := strings.NewReader(`{"currentToken":"legacy-token","newToken":""}`)
	req := httptest.NewRequest(http.MethodPost, "/api/token/rotate", body)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(csrfHeader, csrfHeaderValue)
	req.Header.Set("X-Token", "legacy-token")
	w := doReq(mux, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("未知来源轮换应 403，得到 %d", w.Code)
	}
	if strings.Contains(w.Body.String(), "环境变量") {
		t.Fatalf("文案不应再提环境变量，得到 %s", w.Body.String())
	}
	if _, err := os.Stat(tokenFilePath(cfgPath)); !os.IsNotExist(err) {
		t.Fatalf("不可写来源不得写令牌文件，err=%v", err)
	}

	// /api/session：来源归一成 none（不是 env），且不再出现环境变量文案
	sess := doReq(mux, func() *http.Request {
		r := httptest.NewRequest(http.MethodGet, "/api/session", nil)
		r.Header.Set("X-Token", "legacy-token")
		return r
	}())
	var sr struct {
		CanRotate bool   `json:"canRotate"`
		Source    string `json:"tokenSource"`
		Reason    string `json:"rotateBlockedReason"`
		Desc      string `json:"tokenSourceDesc"`
	}
	if err := json.Unmarshal(sess.Body.Bytes(), &sr); err != nil {
		t.Fatal(err)
	}
	if sr.CanRotate || sr.Source != "none" {
		t.Fatalf("/api/session 应把未知来源报告为 none，得到 %+v", sr)
	}
	if strings.Contains(sr.Reason+sr.Desc, "环境变量") {
		t.Fatalf("会话接口不应再提环境变量，得到 %+v", sr)
	}
}

// 手填新令牌的校验规则。
func TestValidateNewToken(t *testing.T) {
	cases := []struct {
		name string
		tok  string
		ok   bool
	}{
		{"空=自动生成", "", true},
		{"16 位随机", "a1b2c3d4e5f60718", true},
		{"4 位下限", "a1b2", true},
		{"32 位上限", strings.Repeat("a1", 16), true},
		// 长度硬性 4–32；弱令牌仍只提示不拦截
		{"9 位短令牌", "abc123xyz", true},
		{"3 位过短", "a1b", false},
		{"纯数字", "1234567890123456", true},
		{"弱令牌", "password1234567890", true},
		{"33 位过长", strings.Repeat("a1", 16) + "b", false},
		{"超长 200 位", strings.Repeat("a1", 100), false},
		{"与当前相同", "current-token-123456", false},
		{"带空格", "a1b2c3d4e5f60718 9", false},
		{"中文", "a1b2c3d4e5f60718中文", false},
	}
	for _, c := range cases {
		err := validateNewToken(c.tok, "current-token-123456")
		if c.ok && err != nil {
			t.Errorf("%s：应通过，却报 %v", c.name, err)
		}
		if !c.ok && err == nil {
			t.Errorf("%s：应拒绝，却通过", c.name)
		}
	}
}

// 强度提示只给建议，不拦人：短/纯数字/常见弱值都要能通过校验。
func TestTokenStrength(t *testing.T) {
	if s := tokenStrength("a1b2c3d4e5f60718"); s != "" {
		t.Errorf("正常 16 位随机值不应有提示，得到 %q", s)
	}
	for _, tok := range []string{"abc123xyz", "1", "12345678901234567890", "password1234567890", "aaaaaaaaaaaa"} {
		if tokenStrength(tok) == "" {
			t.Errorf("%q 应该给出强度提示", tok)
		}
	}
}

// 磁盘只读/不可写时轮换必须如实失败，且内存令牌保持不变。
func TestTokenRotateWriteFailure(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root 会绕过目录权限，跳过只读目录用例")
	}
	cfgPath := testEnv(t, "old-token")
	dir := filepath.Dir(tokenFilePath(cfgPath))
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })

	mux := newMux()
	body := strings.NewReader(`{"currentToken":"old-token","newToken":""}`)
	req := httptest.NewRequest(http.MethodPost, "/api/token/rotate", body)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(csrfHeader, csrfHeaderValue)
	req.Header.Set("X-Token", "old-token")
	w := doReq(mux, req)
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("写盘失败应 500，得到 %d：%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "令牌未变更") {
		t.Fatalf("错误文案应说明令牌未变更，得到 %s", w.Body.String())
	}
	if currentToken() != "old-token" {
		t.Fatal("写盘失败时内存令牌必须保持旧值")
	}
}

// 三种部署形态的令牌路径解析：都必须与配置文件同目录，绝不硬编码 /config。
func TestTokenFilePathDeployments(t *testing.T) {
	cases := []struct{ configFile, want string }{
		// 1) 二进制直跑（systemd）：$XDG_CONFIG_HOME/qbitfm/config.json
		{"/home/pi/.config/qbitfm/config.json", "/home/pi/.config/qbitfm/token"},
		// 2) Docker：CONFIG_FILE=/config/qbitfm.json（可写卷）
		{"/config/qbitfm.json", "/config/token"},
		// 3) 飞牛 FPK：/var/apps/qbitfm/etc/ -> /vol1/@appconf/qbitfm
		{"/var/apps/qbitfm/etc/qbitfm.json", "/var/apps/qbitfm/etc/token"},
	}
	for _, c := range cases {
		if got := tokenFilePath(c.configFile); got != c.want {
			t.Fatalf("tokenFilePath(%q) = %q，应为 %q", c.configFile, got, c.want)
		}
	}
}

// -print-token / -rotate-token 的 CLI 行为（env 来源只读）。
func TestTokenCLI(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "qbitfm.json")

	// 没有令牌文件时 -print-token 返回 1
	if code := printTokenCLI(cfgPath); code != 1 {
		t.Fatalf("无令牌文件时 -print-token 应返回 1，得到 %d", code)
	}
	// -rotate-token 写盘成功（令牌只有文件来源）
	if code := rotateTokenCLI(cfgPath); code != 0 {
		t.Fatalf("-rotate-token 应成功，得到 %d", code)
	}
	b, err := os.ReadFile(tokenFilePath(cfgPath))
	if err != nil {
		t.Fatal(err)
	}
	if !tokenHexRe.MatchString(strings.TrimSpace(string(b))) {
		t.Fatalf("CLI 生成的令牌应为 32 位十六进制，得到 %q", string(b))
	}
	if code := printTokenCLI(cfgPath); code != 0 {
		t.Fatalf("-print-token 应成功，得到 %d", code)
	}
}

// 环境变量里的令牌不会被 -print-token 采用（令牌只认文件）。
func TestPrintTokenCLIIgnoresEnv(t *testing.T) {
	t.Setenv("TOKEN", "env-value-123")
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "qbitfm.json")
	if code := printTokenCLI(cfgPath); code != 1 {
		t.Fatalf("没有令牌文件时 -print-token 应返回 1（不读环境变量），得到 %d", code)
	}
	if _, err := os.Stat(tokenFilePath(cfgPath)); !os.IsNotExist(err) {
		t.Fatal("打印令牌不得顺手创建令牌文件")
	}
}

// 界面拿到的「取令牌命令」要按部署形态区分。
func TestTokenPrintCommand(t *testing.T) {
	saved := cfg
	defer func() { cfg = saved }()

	cfg.configFile = "/tmp/somewhere/qbitfm.json"
	if got := tokenPrintCommand(); got != "qbitfm -print-token" {
		t.Fatalf("二进制形态应给 qbitfm -print-token，得到 %q", got)
	}
	cfg.configFile = "/var/apps/qbitfm/etc/qbitfm.json"
	if got := tokenPrintCommand(); got != "" {
		t.Fatalf("FPK 形态不下发取令牌命令，得到 %q", got)
	}
	cfg.configFile = "/vol1/@appconf/qbitfm/qbitfm.json"
	if got := tokenPrintCommand(); got != "" {
		t.Fatalf("FPK 实际路径（@appconf）不下发取令牌命令，得到 %q", got)
	}
}

// 令牌与 qBittorrent 密码相同：允许使用（用户可能就是想要同一个），但要给提示。
func TestTokenRotateWarnsQbitPassword(t *testing.T) {
	cfgPath := testEnv(t, "old-token")
	setConn("http://127.0.0.1:10001", "admin", "qb-secret-pass", "file")
	defer setConn(defaultQbitURL, "", "", "file")

	if _, err := writeTokenFile(cfgPath, "old-token"); err != nil {
		t.Fatal(err)
	}
	mux := newMux()
	body := strings.NewReader(`{"currentToken":"old-token","newToken":"qb-secret-pass"}`)
	req := httptest.NewRequest(http.MethodPost, "/api/token/rotate", body)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Token", "old-token")
	w := doReq(mux, req)
	if w.Code != http.StatusOK {
		t.Fatalf("同密码令牌应允许，得到 %d：%s", w.Code, w.Body.String())
	}
	var resp struct {
		OK      bool   `json:"ok"`
		Warning string `json:"warning"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if !resp.OK || !strings.Contains(resp.Warning, "qBittorrent 密码") {
		t.Fatalf("应成功并给出「与 qbit 密码相同」的提示，得到 %+v", resp)
	}
	b, _ := os.ReadFile(tokenFilePath(cfgPath))
	if strings.TrimSpace(string(b)) != "qb-secret-pass" {
		t.Fatalf("令牌应已写入，文件为 %q", string(b))
	}
}

// ---------------- 配置文件是唯一来源：界面读写都必须落到同一个文件 ----------------

// GET /api/config 要把配置文件里的 listen / pathMap / TTL / 超时都带回来。
func TestConfigGetExposesFileFields(t *testing.T) {
	testEnv(t, "tok-1")
	connMu.Lock()
	cfg.addr = "0.0.0.0:18099"
	cfg.qbit = "http://127.0.0.1:10001"
	cfg.user = "admin"
	cfg.pass = "pw"
	cfg.pathMap = map[string]string{"/vol2/1000/qbit": "/data/qbit"}
	cfg.sessionTTL = time.Hour
	cfg.rotateGrace = 5 * time.Minute
	cfg.timeout = 15 * time.Second
	connMu.Unlock()

	req := httptest.NewRequest(http.MethodGet, "/api/config", nil)
	req.Header.Set("X-Token", "tok-1")
	w := doReq(newMux(), req)
	if w.Code != http.StatusOK {
		t.Fatalf("GET /api/config 应 200，得到 %d", w.Code)
	}
	var v struct {
		Listen         string            `json:"listen"`
		QbitURL        string            `json:"qbitUrl"`
		QbitUser       string            `json:"qbitUser"`
		HasPass        bool              `json:"hasPass"`
		PathMap        map[string]string `json:"pathMap"`
		SessionTTL     string            `json:"sessionTTL"`
		RotateGrace    string            `json:"rotateGrace"`
		TimeoutSeconds int               `json:"timeoutSeconds"`
		ConfigPath     string            `json:"configPath"`
		ConfigError    string            `json:"configError"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
		t.Fatal(err)
	}
	if v.Listen != "0.0.0.0:18099" || v.QbitURL != "http://127.0.0.1:10001" || v.QbitUser != "admin" {
		t.Fatalf("回显字段不对：%+v", v)
	}
	if !v.HasPass {
		t.Fatal("hasPass 应为 true（但绝不回显密码本身）")
	}
	if strings.Contains(w.Body.String(), "pw\"") || strings.Contains(w.Body.String(), "qbitPass") {
		t.Fatalf("响应里绝不能出现密码，得到 %s", w.Body.String())
	}
	if v.PathMap["/vol2/1000/qbit"] != "/data/qbit" {
		t.Fatalf("pathMap 回显不对：%v", v.PathMap)
	}
	if v.SessionTTL != "1h0m0s" || v.RotateGrace != "5m0s" || v.TimeoutSeconds != 15 {
		t.Fatalf("TTL/超时回显不对：%+v", v)
	}
	if v.ConfigPath == "" || v.ConfigError != "" {
		t.Fatalf("configPath/configError 不对：%+v", v)
	}
}

// POST /api/config：写进同一个文件、立即生效；listen 变更提示重启；重启后值来自文件。
func TestConfigSaveWritesFileAndApplies(t *testing.T) {
	cfgPath := testEnv(t, "tok-2")
	mux := newMux()
	body := strings.NewReader(`{
		"qbitUrl": "http://127.0.0.1:1",
		"qbitUser": "bob",
		"qbitPass": "pw2",
		"listen": "0.0.0.0:18099",
		"pathMap": {"/vol2/1000/qbit": "/data/qbit"},
		"sessionTTL": "2h",
		"rotateGrace": "1m",
		"timeoutSeconds": 12
	}`)
	req := httptest.NewRequest(http.MethodPost, "/api/config", body)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Token", "tok-2")
	w := doReq(mux, req)
	if w.Code != http.StatusOK {
		t.Fatalf("保存应 200，得到 %d：%s", w.Code, w.Body.String())
	}
	var resp struct {
		Saved           bool   `json:"saved"`
		RestartRequired bool   `json:"restartRequired"`
		Listen          string `json:"listen"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if !resp.Saved {
		t.Fatalf("应返回 saved=true：%s", w.Body.String())
	}
	if !resp.RestartRequired || resp.Listen != "0.0.0.0:18099" {
		t.Fatalf("listen 变更应提示重启，得到 %+v", resp)
	}

	// 1) 文件内容确实更新（qbit + listen + pathMap + TTL 全在里面）
	doc, unknown, err := readConfigDoc(cfgPath)
	if err != nil {
		t.Fatalf("配置文件应已写入：%v", err)
	}
	if len(unknown) != 0 {
		t.Fatalf("界面写出的文件不该有未知字段：%v", unknown)
	}
	if doc.QbitUser != "bob" || doc.QbitPass != "pw2" || doc.Listen != "0.0.0.0:18099" {
		t.Fatalf("文件内容不对：%+v", doc)
	}
	if doc.PathMap["/vol2/1000/qbit"] != "/data/qbit" || doc.SessionTTL != "2h" || doc.TimeoutSeconds != 12 {
		t.Fatalf("pathMap/TTL/超时没写进文件：%+v", doc)
	}
	fi, err := os.Stat(cfgPath)
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("配置文件权限应为 0600，err=%v", err)
	}

	// 2) 立即生效（不用重启就能用的字段）
	live := liveNow()
	if live.user != "bob" || live.pass != "pw2" || live.sessionTTL != 2*time.Hour {
		t.Fatalf("保存后应立刻生效，得到 %+v", live)
	}
	if live.timeout != 12*time.Second || live.pathMap["/vol2/1000/qbit"] != "/data/qbit" {
		t.Fatalf("pathMap/timeout 应立刻生效，得到 %+v", live)
	}

	// 3) 「重启」= 重新加载配置文件：所有值都必须来自文件
	loadConfig(cfgPath)
	if cfg.user != "bob" || cfg.pass != "pw2" || cfg.addr != "0.0.0.0:18099" {
		t.Fatalf("重启后应完全从文件读回，得到 %+v", cfg)
	}
	if cfg.sessionTTL != 2*time.Hour || cfg.timeout != 12*time.Second {
		t.Fatalf("重启后 TTL/超时应来自文件，得到 %s/%s", cfg.sessionTTL, cfg.timeout)
	}
	if cfg.configError != "" {
		t.Fatalf("合法配置不该有 configError，得到 %q", cfg.configError)
	}
}

// POST /api/config：界面写了非法值要当场 400，绝不能悄悄退回默认值。
func TestConfigSaveRejectsBadValues(t *testing.T) {
	cases := []struct{ name, body, want string }{
		{"坏 listen", `{"qbitUrl":"http://127.0.0.1:1","listen":"0.0.0.0"}`, "host:port"},
		{"空 listen", `{"qbitUrl":"http://127.0.0.1:1","listen":"  "}`, "listen 不能为空"},
		{"坏 sessionTTL", `{"qbitUrl":"http://127.0.0.1:1","sessionTTL":"7days"}`, "sessionTTL"},
		{"坏 rotateGrace", `{"qbitUrl":"http://127.0.0.1:1","rotateGrace":"-3m"}`, "rotateGrace"},
		{"越界 timeout", `{"qbitUrl":"http://127.0.0.1:1","timeoutSeconds":99999}`, "timeoutSeconds"},
	}
	for _, c := range cases {
		cfgPath := testEnv(t, "tok-3")
		req := httptest.NewRequest(http.MethodPost, "/api/config", strings.NewReader(c.body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Token", "tok-3")
		w := doReq(newMux(), req)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("%s：应 400，得到 %d：%s", c.name, w.Code, w.Body.String())
		}
		if !strings.Contains(w.Body.String(), c.want) {
			t.Fatalf("%s：错误文案应提到 %q，得到 %s", c.name, c.want, w.Body.String())
		}
		if _, err := os.Stat(cfgPath); !os.IsNotExist(err) {
			t.Fatalf("%s：校验失败不得写文件，err=%v", c.name, err)
		}
	}
}

// /api/session 要报告 configError（配置文件有毛病时界面能看见），且不再有 env 文案。
func TestSessionAPIConfigError(t *testing.T) {
	testEnv(t, "tok-4")
	cfg.configError = "配置文件不是合法 JSON：unexpected end of JSON input"

	req := httptest.NewRequest(http.MethodGet, "/api/session", nil)
	req.Header.Set("X-Token", "tok-4")
	w := doReq(newMux(), req)
	if w.Code != http.StatusOK {
		t.Fatalf("应 200，得到 %d", w.Code)
	}
	var sr struct {
		ConfigError string `json:"configError"`
		ConfigPath  string `json:"configPath"`
		TokenSource string `json:"tokenSource"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &sr); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(sr.ConfigError, "不是合法 JSON") {
		t.Fatalf("configError 应透出，得到 %+v", sr)
	}
	if sr.ConfigPath == "" {
		t.Fatal("configPath 应回显当前配置文件路径")
	}
	if sr.TokenSource != "file" {
		t.Fatalf("令牌来源应为 file，得到 %q", sr.TokenSource)
	}
}
