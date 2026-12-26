package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// setPathMap 在持锁状态下设置全局 pathMap，测试结束还原。
func setPathMap(t *testing.T, pm map[string]string) {
	t.Helper()
	connMu.Lock()
	saved := cfg.pathMap
	cfg.pathMap = pm
	connMu.Unlock()
	t.Cleanup(func() {
		connMu.Lock()
		cfg.pathMap = saved
		connMu.Unlock()
	})
}

// savePathMissing：本地存在的不算；本地不存在/映射后不存在的算；
// savePath 为空的条目不计入；不改变 severity。
func TestSavePathMissingStats(t *testing.T) {
	testEnv(t, "tok-spm")
	root := t.TempDir()
	// 映射：本地 root ←→ qbit 里的 /downloads
	withFakeQbit(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v2/torrents/info":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"hash": "aaaa1111", "name": "A", "state": "stalledUP", "progress": 1.0, "size": 1, "save_path": "/downloads/a"},
				{"hash": "bbbb2222", "name": "B", "state": "stalledUP", "progress": 1.0, "size": 1, "save_path": "/nowhere/bb"},
				{"hash": "cccc3333", "name": "C", "state": "stalledUP", "progress": 1.0, "size": 1, "save_path": ""},
				{"hash": "dddd4444", "name": "D", "state": "stalledUP", "progress": 1.0, "size": 1, "save_path": "/downloads/d"},
			})
		case "/api/v2/torrents/files":
			_ = json.NewEncoder(w).Encode([]map[string]any{{"name": "x.bin", "size": 1, "progress": 1.0, "priority": 1}})
		default:
			http.NotFound(w, r)
		}
	})
	// 让 /downloads/a 与 /downloads/d 的映射指向 root 下真实存在的目录；/downloads/d 故意不存在
	if err := os.MkdirAll(filepath.Join(root, "a"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "a", "x.bin"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	setPathMap(t, map[string]string{root: "/downloads"})

	rep := buildReport(context.Background())
	if rep.Error != "" {
		t.Fatalf("巡检失败：%s", rep.Error)
	}
	// B（/nowhere/bb 不存在）与 D（映射后 root/d 不存在）算缺失；A 存在；C savePath 为空不计入
	if rep.SavePathMissing != 2 {
		t.Fatalf("savePathMissing 应为 2，得到 %d（items=%+v）", rep.SavePathMissing, rep.Items)
	}
	// 去重后的缺失 savePath 列表：B 的 /nowhere/bb 与 D 的 /downloads/d（A 存在、C 为空不计）
	gotPaths := map[string]bool{}
	for _, p := range rep.MissingSavePaths {
		gotPaths[p] = true
	}
	if len(rep.MissingSavePaths) != 2 || !gotPaths["/nowhere/bb"] || !gotPaths["/downloads/d"] {
		t.Fatalf("missingSavePaths 应为 /nowhere/bb 与 /downloads/d，得到 %v", rep.MissingSavePaths)
	}
	// severity 不受影响：4 个种子里 A/D 存在文件（ok），B 文件缺失（zombie），C 空 savePath 仍按文件 stat
	byHash := map[string]item{}
	for _, it := range rep.Items {
		byHash[it.Hash] = it
	}
	if byHash["aaaa1111"].Severity != "ok" {
		t.Fatalf("A 应为 ok：%+v", byHash["aaaa1111"])
	}
}

// countSavePathMissing 的纯函数口径：空 savePath 不计入。
func TestCountSavePathMissingSkipsEmpty(t *testing.T) {
	testEnv(t, "tok-spm2")
	setPathMap(t, map[string]string{})
	if n := countSavePathMissing([]item{{SavePath: ""}, {SavePath: "   "}}); n != 0 {
		t.Fatalf("空 savePath 不应计入，得到 %d", n)
	}
	if n := countSavePathMissing([]item{{SavePath: "/definitely/not/here/qbitfm"}}); n != 1 {
		t.Fatalf("不存在的 savePath 应计入，得到 %d", n)
	}
}

// filterTopDirs：排除系统目录、排序、最多 12 个、保留 data。
func TestFilterTopDirs(t *testing.T) {
	got := filterTopDirs([]string{"usr", "vol1", "lost+found", "data", "etc", "vol2", "app", "config"})
	want := []string{"/data", "/vol1", "/vol2"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("过滤结果应为 %v，得到 %v", want, got)
	}
	many := make([]string, 0, 20)
	for _, n := range []string{"z9", "z8", "z7", "z6", "z5", "z4", "z3", "z2", "z1", "z0", "y9", "y8", "y7", "y6"} {
		many = append(many, n)
	}
	if got := filterTopDirs(many); len(got) != maxLocalTopDirs {
		t.Fatalf("应截断到 %d 个，得到 %d", maxLocalTopDirs, len(got))
	}
}

// localTopDirs：宽松断言——返回的每项都是存在的目录且不含系统目录，不依赖本机具体目录。
func TestLocalTopDirsLoose(t *testing.T) {
	for _, d := range localTopDirs() {
		fi, err := os.Stat(d)
		if err != nil {
			t.Fatalf("%s 应是可 stat 的路径：%v", d, err)
		}
		if !fi.IsDir() {
			t.Fatalf("%s 应是目录", d)
		}
		name := strings.TrimPrefix(d, "/")
		if _, bad := localTopDirExclude[name]; bad {
			t.Fatalf("不应包含系统目录 %s", d)
		}
	}
}

func postPathMapTest(t *testing.T, mux http.Handler, body string, token string, cookie *http.Cookie, csrf bool) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/pathmap/test", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("X-Token", token)
	}
	if cookie != nil {
		req.AddCookie(cookie)
	}
	if csrf {
		req.Header.Set(csrfHeader, csrfHeaderValue)
	}
	return doReq(mux, req)
}

// /api/pathmap/test：entries 的 exists/isDir 正确；无缓存巡检时 samples=[]；topDirs 是目录。
func TestPathMapTestEntriesAndEmptySamples(t *testing.T) {
	testEnv(t, "tok-pmt")
	dir := t.TempDir()
	file := filepath.Join(dir, "a.txt")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(dir, "no-such-dir")

	cacheMu.Lock()
	oldRep := cacheRep
	cacheRep = nil
	cacheMu.Unlock()
	t.Cleanup(func() {
		cacheMu.Lock()
		cacheRep = oldRep
		cacheMu.Unlock()
	})

	mux := newMux()
	body := `{"pathMap":{"` + dir + `":"/downloads","` + file + `":"/x","` + missing + `":"/y"}}`
	w := postPathMapTest(t, mux, body, "tok-pmt", nil, false)
	if w.Code != http.StatusOK {
		t.Fatalf("应 200，得到 %d：%s", w.Code, w.Body.String())
	}
	var resp pathMapTestResp
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("响应不是合法 JSON：%v", err)
	}
	if len(resp.Entries) != 3 {
		t.Fatalf("应有 3 条 entries，得到 %d", len(resp.Entries))
	}
	byLocal := map[string]pathMapEntry{}
	for _, e := range resp.Entries {
		byLocal[e.Local] = e
	}
	if e := byLocal[dir]; !e.Exists || !e.IsDir || e.Remote != "/downloads" {
		t.Fatalf("目录条目不对：%+v", e)
	}
	if e := byLocal[file]; !e.Exists || e.IsDir {
		t.Fatalf("文件条目应存在且 IsDir=false：%+v", e)
	}
	if e := byLocal[missing]; e.Exists || e.IsDir {
		t.Fatalf("不存在条目：%+v", e)
	}
	if resp.Samples == nil || len(resp.Samples) != 0 {
		t.Fatalf("无缓存巡检时 samples 应为空数组，得到 %+v", resp.Samples)
	}
	if resp.TopDirs == nil {
		t.Fatal("topDirs 应为数组（可为空），不应是 null")
	}
	// 响应里不能泄露目录内容（只有 entries/samples/topDirs 三个键）
	var raw map[string]json.RawMessage
	_ = json.Unmarshal(w.Body.Bytes(), &raw)
	for k := range raw {
		if k != "entries" && k != "samples" && k != "topDirs" {
			t.Fatalf("响应不应包含额外字段 %q", k)
		}
	}
}

// 有缓存巡检结果时 samples 取 savePath（去重、最多 3 个）并按请求 pathMap 翻译。
func TestPathMapTestSamplesFromCache(t *testing.T) {
	testEnv(t, "tok-pmt2")
	dir := t.TempDir()
	sub := filepath.Join(dir, "exists")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}

	cacheMu.Lock()
	oldRep := cacheRep
	cacheRep = &report{Items: []item{
		{SavePath: "/downloads/exists"},
		{SavePath: "/downloads/exists"}, // 重复，应去重
		{SavePath: "/downloads/missing"},
		{SavePath: "/downloads/third"},
		{SavePath: "/downloads/fourth"}, // 超过 3 个，不应出现
	}}
	cacheMu.Unlock()
	t.Cleanup(func() {
		cacheMu.Lock()
		cacheRep = oldRep
		cacheMu.Unlock()
	})

	mux := newMux()
	body := `{"pathMap":{"` + dir + `":"/downloads"}}`
	w := postPathMapTest(t, mux, body, "tok-pmt2", nil, false)
	if w.Code != http.StatusOK {
		t.Fatalf("应 200，得到 %d：%s", w.Code, w.Body.String())
	}
	var resp pathMapTestResp
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.Samples) != 3 {
		t.Fatalf("samples 应为 3 条，得到 %d：%+v", len(resp.Samples), resp.Samples)
	}
	if resp.Samples[0].SavePath != "/downloads/exists" || resp.Samples[0].Resolved != sub || !resp.Samples[0].Exists {
		t.Fatalf("第一条演练结果不对：%+v", resp.Samples[0])
	}
	if resp.Samples[1].SavePath != "/downloads/missing" || resp.Samples[1].Exists {
		t.Fatalf("第二条演练结果应为不存在：%+v", resp.Samples[1])
	}
	for _, s := range resp.Samples {
		if s.SavePath == "/downloads/fourth" {
			t.Fatalf("最多只返回 3 条：%+v", resp.Samples)
		}
	}
}

// 不传 pathMap 时（空 body）用当前已保存的 pathMap。
func TestPathMapTestUsesCurrentMap(t *testing.T) {
	testEnv(t, "tok-pmt3")
	dir := t.TempDir()
	setPathMap(t, map[string]string{dir: "/downloads"})
	mux := newMux()
	req := httptest.NewRequest(http.MethodPost, "/api/pathmap/test", nil)
	req.Header.Set("X-Token", "tok-pmt3")
	w := doReq(mux, req)
	if w.Code != http.StatusOK {
		t.Fatalf("空 body 应 200，得到 %d：%s", w.Code, w.Body.String())
	}
	var resp pathMapTestResp
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.Entries) != 1 || resp.Entries[0].Local != dir || !resp.Entries[0].Exists || resp.Entries[0].Remote != "/downloads" {
		t.Fatalf("应使用已保存的 pathMap：%+v", resp.Entries)
	}
}

// 鉴权：未登录 403；会话 Cookie 缺 CSRF 头 403；带 CSRF 头放行；GET 405。
func TestPathMapTestAuth(t *testing.T) {
	testEnv(t, "tok-pmt4")
	mux := newMux()

	if w := postPathMapTest(t, mux, `{}`, "", nil, false); w.Code != http.StatusForbidden {
		t.Fatalf("未登录应 403，得到 %d", w.Code)
	}

	// 登录拿会话 Cookie
	req := httptest.NewRequest(http.MethodPost, "/api/login", strings.NewReader("token=tok-pmt4"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	sc := sessionFrom(t, doReq(mux, req))
	cookie := &http.Cookie{Name: sessionCookieName, Value: sc.Value}

	if w := postPathMapTest(t, mux, `{}`, "", cookie, false); w.Code != http.StatusForbidden {
		t.Fatalf("缺 CSRF 头应 403，得到 %d", w.Code)
	}
	if w := postPathMapTest(t, mux, `{}`, "", cookie, true); w.Code != http.StatusOK {
		t.Fatalf("带 CSRF 头的 Cookie 请求应 200，得到 %d：%s", w.Code, w.Body.String())
	}

	get := httptest.NewRequest(http.MethodGet, "/api/pathmap/test", nil)
	get.Header.Set("X-Token", "tok-pmt4")
	if w := doReq(mux, get); w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET 应 405，得到 %d", w.Code)
	}
}
