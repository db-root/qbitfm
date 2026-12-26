package main

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"
)

func setExportCache(t *testing.T, items []item) {
	t.Helper()
	cacheMu.Lock()
	oldRep, oldAt := cacheRep, cacheAt
	cacheRep, cacheAt = &report{Items: items}, time.Now()
	cacheMu.Unlock()
	t.Cleanup(func() {
		cacheMu.Lock()
		cacheRep, cacheAt = oldRep, oldAt
		cacheMu.Unlock()
	})
}

func loginExportSession(t *testing.T, mux http.Handler, tok string) *http.Cookie {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/login", strings.NewReader("token="+tok))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return sessionFrom(t, doReq(mux, req))
}

func doExportReq(mux http.Handler, body string, c *http.Cookie, csrf bool) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/api/torrents/export", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if c != nil {
		req.AddCookie(c)
	}
	if csrf {
		req.Header.Set(csrfHeader, csrfHeaderValue)
	}
	return doReq(mux, req)
}

func fakeExportQbit(t *testing.T, files map[string][]byte) {
	t.Helper()
	withFakeQbit(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v2/torrents/export" {
			http.NotFound(w, r)
			return
		}
		h := r.URL.Query().Get("hash")
		b, ok := files[h]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/x-bittorrent")
		_, _ = w.Write(b)
	})
}

func readZip(t *testing.T, b []byte) map[string][]byte {
	t.Helper()
	zr, err := zip.NewReader(bytes.NewReader(b), int64(len(b)))
	if err != nil {
		t.Fatalf("不是合法 zip：%v", err)
	}
	out := map[string][]byte{}
	for _, f := range zr.File {
		rc, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		var buf bytes.Buffer
		if _, err := buf.ReadFrom(rc); err != nil {
			t.Fatal(err)
		}
		_ = rc.Close()
		out[f.Name] = buf.Bytes()
	}
	return out
}

// 单个 hash：直接回 .torrent 字节 + application/x-bittorrent + Content-Disposition（名从缓存取）。
func TestExportSingleTorrent(t *testing.T) {
	testEnv(t, "export-token")
	h := strings.Repeat("a", 40)
	want := []byte("d4:infod4:name4:testee")
	fakeExportQbit(t, map[string][]byte{h: want})
	setExportCache(t, []item{{Hash: h, Name: "电影/测试"}})
	mux := newMux()
	c := loginExportSession(t, mux, "export-token")

	w := doExportReq(mux, `{"hashes":["`+h+`"]}`, c, true)
	if w.Code != http.StatusOK {
		t.Fatalf("应 200，得到 %d：%s", w.Code, w.Body.String())
	}
	if ct := w.Header().Get("Content-Type"); ct != "application/x-bittorrent" {
		t.Fatalf("Content-Type 应为 application/x-bittorrent，得到 %q", ct)
	}
	if !bytes.Equal(w.Body.Bytes(), want) {
		t.Fatalf("返回字节不一致")
	}
	cd := w.Header().Get("Content-Disposition")
	if !strings.Contains(cd, `filename="`+h+`.torrent"`) {
		t.Fatalf("filename 应以 hash 兜底，得到 %q", cd)
	}
	if !strings.Contains(cd, "filename*=UTF-8''%E7%94%B5%E5%BD%B1_%E6%B5%8B%E8%AF%95.torrent") {
		t.Fatalf("filename* 应为 UTF-8 编码的清洗后名称，得到 %q", cd)
	}
}

// 多个 hash：打 zip；重名追加 (2)，内容按 hash 区分。
func TestExportMultipleZip(t *testing.T) {
	testEnv(t, "export-token")
	h1, h2 := strings.Repeat("a", 40), strings.Repeat("b", 40)
	fakeExportQbit(t, map[string][]byte{h1: []byte("one"), h2: []byte("two")})
	setExportCache(t, []item{{Hash: h1, Name: "同名"}, {Hash: h2, Name: "同名"}})
	mux := newMux()
	c := loginExportSession(t, mux, "export-token")

	w := doExportReq(mux, `{"hashes":["`+h1+`","`+h2+`"]}`, c, true)
	if w.Code != http.StatusOK {
		t.Fatalf("应 200，得到 %d：%s", w.Code, w.Body.String())
	}
	if ct := w.Header().Get("Content-Type"); ct != "application/zip" {
		t.Fatalf("Content-Type 应为 application/zip，得到 %q", ct)
	}
	cd := w.Header().Get("Content-Disposition")
	if !regexp.MustCompile(`attachment; filename="qbitfm-torrents-\d{8}-\d{4}\.zip"`).MatchString(cd) {
		t.Fatalf("zip 文件名不符合约定，得到 %q", cd)
	}
	files := readZip(t, w.Body.Bytes())
	if len(files) != 2 {
		t.Fatalf("zip 应有 2 个文件，得到 %v", files)
	}
	if string(files["同名.torrent"]) != "one" || string(files["同名 (2).torrent"]) != "two" {
		t.Fatalf("zip 内容/重名处理不对：%v", files)
	}
}

// 部分失败：成功的照常进 zip，失败的写进 _failed.txt，整体仍 200。
func TestExportPartialFailure(t *testing.T) {
	testEnv(t, "export-token")
	h1, h2 := strings.Repeat("a", 40), strings.Repeat("b", 40)
	fakeExportQbit(t, map[string][]byte{h1: []byte("good")})
	setExportCache(t, []item{{Hash: h1, Name: "正常"}, {Hash: h2, Name: "缺失"}})
	mux := newMux()
	c := loginExportSession(t, mux, "export-token")

	w := doExportReq(mux, `{"hashes":["`+h1+`","`+h2+`"]}`, c, true)
	if w.Code != http.StatusOK {
		t.Fatalf("应 200，得到 %d：%s", w.Code, w.Body.String())
	}
	files := readZip(t, w.Body.Bytes())
	if string(files["正常.torrent"]) != "good" {
		t.Fatalf("成功项应进 zip：%v", files)
	}
	fail, ok := files["_failed.txt"]
	if !ok {
		t.Fatalf("应有 _failed.txt：%v", files)
	}
	if !strings.Contains(string(fail), h2) {
		t.Fatalf("_failed.txt 应包含失败 hash，得到 %q", string(fail))
	}
	if strings.Contains(string(fail), "/api/v2") || strings.Contains(string(fail), "404") {
		t.Fatalf("失败原因不应泄露 qbit 内部路径/状态码，得到 %q", string(fail))
	}
}

// 全部失败：502 + 友好中文 error，不回显内部路径/状态码。
func TestExportAllFailed(t *testing.T) {
	testEnv(t, "export-token")
	h1, h2 := strings.Repeat("a", 40), strings.Repeat("b", 40)
	fakeExportQbit(t, map[string][]byte{})
	mux := newMux()
	c := loginExportSession(t, mux, "export-token")

	w := doExportReq(mux, `{"hashes":["`+h1+`","`+h2+`"]}`, c, true)
	if w.Code != http.StatusBadGateway {
		t.Fatalf("全部失败应 502，得到 %d：%s", w.Code, w.Body.String())
	}
	var j map[string]string
	if err := json.Unmarshal(w.Body.Bytes(), &j); err != nil {
		t.Fatalf("应返回 JSON：%s", w.Body.String())
	}
	if j["error"] == "" || strings.Contains(j["error"], "/api/v2") || strings.Contains(j["error"], "404") {
		t.Fatalf("错误文案不友好或泄露内部信息：%q", j["error"])
	}
}

// 单个失败也 502，且不泄露状态码。
func TestExportSingleFailed(t *testing.T) {
	testEnv(t, "export-token")
	h := strings.Repeat("a", 40)
	fakeExportQbit(t, map[string][]byte{})
	mux := newMux()
	c := loginExportSession(t, mux, "export-token")
	w := doExportReq(mux, `{"hashes":["`+h+`"]}`, c, true)
	if w.Code != http.StatusBadGateway {
		t.Fatalf("单个失败应 502，得到 %d", w.Code)
	}
	if strings.Contains(w.Body.String(), "/api/v2") || strings.Contains(w.Body.String(), "404") {
		t.Fatalf("不应泄露内部路径/状态码：%s", w.Body.String())
	}
}

// 参数校验：空、非法 hash、超 200 → 400；64 位 hex（v2）允许。
func TestExportValidation(t *testing.T) {
	testEnv(t, "export-token")
	h40 := strings.Repeat("a", 40)
	h64 := strings.Repeat("b", 64)
	fakeExportQbit(t, map[string][]byte{h64: []byte("v2")})
	mux := newMux()
	c := loginExportSession(t, mux, "export-token")

	bad := []string{
		`{}`,
		`{"hashes":[]}`,
		`{"hashes":["abc"]}`,
		`{"hashes":["` + strings.Repeat("a", 39) + `"]}`,
		`{"hashes":["` + strings.Repeat("g", 40) + `"]}`,
		`{"hashes":["` + h40 + `;drop"]}`,
		`not json`,
	}
	for _, body := range bad {
		w := doExportReq(mux, body, c, true)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("body=%s 应 400，得到 %d：%s", body, w.Code, w.Body.String())
		}
	}
	huge, _ := json.Marshal(map[string]any{"hashes": func() []string {
		out := make([]string, maxExportHashes+1)
		for i := range out {
			out[i] = h40
		}
		return out
	}()})
	if w := doExportReq(mux, string(huge), c, true); w.Code != http.StatusBadRequest {
		t.Fatalf("超过 %d 个应 400，得到 %d", maxExportHashes, w.Code)
	}
	// 64 位 v2 hash 允许
	w := doExportReq(mux, `{"hashes":["`+h64+`"]}`, c, true)
	if w.Code != http.StatusOK || string(w.Body.Bytes()) != "v2" {
		t.Fatalf("64 位 hash 应可导出，得到 %d %q", w.Code, w.Body.String())
	}
}

// 鉴权：无登录 403；有 Cookie 缺 CSRF 头 403；带 CSRF 200。
func TestExportAuth(t *testing.T) {
	testEnv(t, "export-token")
	h := strings.Repeat("a", 40)
	fakeExportQbit(t, map[string][]byte{h: []byte("ok")})
	mux := newMux()

	if w := doExportReq(mux, `{"hashes":["`+h+`"]}`, nil, true); w.Code != http.StatusForbidden {
		t.Fatalf("无登录应 403，得到 %d", w.Code)
	}
	c := loginExportSession(t, mux, "export-token")
	if w := doExportReq(mux, `{"hashes":["`+h+`"]}`, c, false); w.Code != http.StatusForbidden {
		t.Fatalf("缺 CSRF 头应 403，得到 %d", w.Code)
	}
	if w := doExportReq(mux, `{"hashes":["`+h+`"]}`, c, true); w.Code != http.StatusOK {
		t.Fatalf("带 CSRF 头应 200，得到 %d：%s", w.Code, w.Body.String())
	}
}

// 文件名清洗：非法字符换 _、去首尾空格和点、限长 120、空名回退。
func TestSanitizeTorrentName(t *testing.T) {
	got := sanitizeTorrentName("  a/b\\c:d*e?f\"g<h>i|j\x01k.  ", "fallback")
	want := "a_b_c_d_e_f_g_h_i_j_k"
	if got != want {
		t.Fatalf("清洗结果应为 %q，得到 %q", want, got)
	}
	if got := sanitizeTorrentName("...   ", "fallback"); got != "fallback" {
		t.Fatalf("空名应回退 fallback，得到 %q", got)
	}
	long := strings.Repeat("字", 130)
	if got := sanitizeTorrentName(long, "f"); len([]rune(got)) != 120 {
		t.Fatalf("应限长 120 字符，得到 %d", len([]rune(got)))
	}
}
