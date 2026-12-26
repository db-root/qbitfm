package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// 配置导出 / 导入（第五批）：导出绝不含密码与令牌；导入只接受导出文档结构，
// 敏感 / 未知 / 缺失 / 非法字段一律 400，且整份不生效（文件字节不变）。

func exportDocRaw(t *testing.T, modify func(m map[string]any)) string {
	t.Helper()
	m := map[string]any{
		"app":        "qbitfm",
		"kind":       "config-export",
		"version":    1,
		"exportedAt": "2026-12-26T11:00:00+08:00",
		"config": map[string]any{
			"listen":         "0.0.0.0:18099",
			"qbitUrl":        "http://127.0.0.1:2",
			"qbitUser":       "bob",
			"pathMap":        map[string]string{"/vol1/1000/downloads": "/downloads"},
			"sessionTTL":     "48h",
			"rotateGrace":    "2m",
			"timeoutSeconds": 15,
			"logRotateDays":  10,
		},
	}
	if modify != nil {
		modify(m)
	}
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func cfgMap(m map[string]any) map[string]any {
	return m["config"].(map[string]any)
}

func doExport(t *testing.T, token string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/api/config/export", nil)
	if token != "" {
		req.Header.Set("X-Token", token)
	}
	return doReq(newMux(), req)
}

func doImport(t *testing.T, token, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/config/import", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("X-Token", token)
	}
	return doReq(newMux(), req)
}

func TestConfigExportHasNoSecrets(t *testing.T) {
	cfgPath := testEnv(t, "tok-exp")
	doc := baseDoc()
	doc.QbitPass = "SuperSecretPass-123"
	doc.QbitUser = "admin"
	doc.LogRotateDays = 9
	seedLive(t, cfgPath, doc)
	// seedLive 不覆盖 logRotateDays，这里单独设成非默认值以验证导出带上了它。
	connMu.Lock()
	cfg.logRotateDays = 9
	connMu.Unlock()

	w := doExport(t, "tok-exp")
	if w.Code != http.StatusOK {
		t.Fatalf("导出应 200，得到 %d：%s", w.Code, w.Body.String())
	}
	if ct := w.Header().Get("Content-Type"); ct != "application/json; charset=utf-8" {
		t.Fatalf("Content-Type 不对：%q", ct)
	}
	cd := w.Header().Get("Content-Disposition")
	if !strings.HasPrefix(cd, "attachment;") || !strings.Contains(cd, "qbitfm-config-") || !strings.Contains(cd, ".json") {
		t.Fatalf("Content-Disposition 不对：%q", cd)
	}
	body := w.Body.String()
	// 绝不能出现密码值 / 密码字段 / 令牌相关字段
	for _, bad := range []string{"SuperSecretPass-123", "qbitPass", "hasPass", "token"} {
		if strings.Contains(body, bad) {
			t.Fatalf("导出内容不该包含 %q：%s", bad, body)
		}
	}
	var ed configExportDoc
	if err := json.Unmarshal(w.Body.Bytes(), &ed); err != nil {
		t.Fatalf("导出内容不是合法 JSON：%v", err)
	}
	if ed.App != "qbitfm" || ed.Kind != "config-export" || ed.Version != 1 || ed.ExportedAt == "" {
		t.Fatalf("导出文档标记字段不对：%+v", ed)
	}
	if ed.Config.Listen != "0.0.0.0:18080" || ed.Config.QbitURL != "http://127.0.0.1:10001" ||
		ed.Config.QbitUser != "admin" || ed.Config.SessionTTL != "24h" ||
		ed.Config.RotateGrace != "5m" || ed.Config.TimeoutSeconds != 20 || ed.Config.LogRotateDays != 9 {
		t.Fatalf("导出字段不对：%+v", ed.Config)
	}
	if ed.Config.PathMap["/vol2/1000/qbit"] != "/data/qbit" {
		t.Fatalf("导出 pathMap 不对：%+v", ed.Config.PathMap)
	}
}

func TestConfigExportRequiresAuthAndGet(t *testing.T) {
	testEnv(t, "tok-exp2")
	if w := doExport(t, ""); w.Code != http.StatusForbidden {
		t.Fatalf("未登录导出应 403，得到 %d", w.Code)
	}
	post := httptest.NewRequest(http.MethodPost, "/api/config/export", nil)
	post.Header.Set("X-Token", "tok-exp2")
	if w := doReq(newMux(), post); w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST 导出应 405，得到 %d", w.Code)
	}
}

func TestConfigImportAppliesAndPreservesPass(t *testing.T) {
	cfgPath := testEnv(t, "tok-imp")
	seedLive(t, cfgPath, baseDoc())

	w := doImport(t, "tok-imp", exportDocRaw(t, nil))
	if w.Code != http.StatusOK {
		t.Fatalf("合法导入应 200，得到 %d：%s", w.Code, w.Body.String())
	}
	var resp configImportResp
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("响应不是合法 JSON：%v（%s）", err, w.Body.String())
	}
	if resp.OK != 1 || !resp.Saved || !resp.Applied {
		t.Fatalf("响应标记不对：%s", w.Body.String())
	}
	if !resp.RestartRequired || resp.Listen != "0.0.0.0:18099" {
		t.Fatalf("listen 变更应提示重启：%+v", resp)
	}
	if resp.QbitURL != "http://127.0.0.1:2" || resp.QbitUser != "bob" || !resp.HasPass {
		t.Fatalf("设置结构响应不对：%+v", resp.connView)
	}
	if resp.PathMap["/vol1/1000/downloads"] != "/downloads" || !sameDuration(resp.SessionTTL, "48h") ||
		!sameDuration(resp.RotateGrace, "2m") || resp.TimeoutSeconds != 15 || resp.LogRotateDays != 10 {
		t.Fatalf("导入后设置字段不对：%+v", resp.connView)
	}

	// 热字段立即生效
	live := liveNow()
	if live.qbit != "http://127.0.0.1:2" || live.user != "bob" || live.pass != "secret" {
		t.Fatalf("热字段应立即生效且保留原密码：%+v", live)
	}
	if live.timeout.Seconds() != 15 || live.logRotateDays != 10 || live.pathMap["/vol1/1000/downloads"] != "/downloads" {
		t.Fatalf("热字段应立即生效：%+v", live)
	}

	// 写盘：字段更新、原 qbitPass 保留
	doc, unknown, err := readConfigDoc(cfgPath)
	if err != nil {
		t.Fatalf("读配置失败：%v", err)
	}
	if len(unknown) != 0 {
		t.Fatalf("写出的文件不该有未知字段：%v", unknown)
	}
	if doc.Listen != "0.0.0.0:18099" || doc.QbitURL != "http://127.0.0.1:2" || doc.QbitUser != "bob" {
		t.Fatalf("文件字段不对：%+v", doc)
	}
	if doc.QbitPass != "secret" {
		t.Fatalf("导入不应改动原 qbitPass，得到 %q", doc.QbitPass)
	}
	if doc.LogRotateDays != 10 || doc.TimeoutSeconds != 15 || doc.SessionTTL != "48h" || doc.RotateGrace != "2m" {
		t.Fatalf("参数没写进文件：%+v", doc)
	}

	// listen 未变时不提示重启；且令牌不受影响
	same := exportDocRaw(t, func(m map[string]any) { cfgMap(m)["listen"] = "0.0.0.0:18099" })
	w2 := doImport(t, "tok-imp", same)
	if w2.Code != http.StatusOK {
		t.Fatalf("再次导入应 200，得到 %d：%s", w2.Code, w2.Body.String())
	}
	if strings.Contains(w2.Body.String(), "\"restartRequired\":true") {
		t.Fatalf("listen 未变不应提示重启：%s", w2.Body.String())
	}
	if cfg.token != "tok-imp" {
		t.Fatalf("导入不应改动访问令牌：%q", cfg.token)
	}
}

func TestConfigImportRejectsSensitiveAndUnknown(t *testing.T) {
	cfgPath := testEnv(t, "tok-imp2")
	seedLive(t, cfgPath, baseDoc())
	before := fileMD5(t, cfgPath)

	cases := []struct{ name, body, want string }{
		{"config 带密码", exportDocRaw(t, func(m map[string]any) {
			cfgMap(m)["qbitPass"] = "hacked"
		}), "导出文件不应包含密码或令牌"},
		{"config 带令牌", exportDocRaw(t, func(m map[string]any) {
			cfgMap(m)["token"] = "abc"
		}), "导出文件不应包含密码或令牌"},
		{"config 带 hasPass", exportDocRaw(t, func(m map[string]any) {
			cfgMap(m)["hasPass"] = true
		}), "导出文件不应包含密码或令牌"},
		{"顶层带 qbitPass", exportDocRaw(t, func(m map[string]any) {
			m["qbitPass"] = "x"
		}), "导出文件不应包含密码或令牌"},
		{"版本不对", exportDocRaw(t, func(m map[string]any) { m["version"] = 2 }), "不是 qbitFM 导出的配置文件"},
		{"kind 不对", exportDocRaw(t, func(m map[string]any) { m["kind"] = "other" }), "不是 qbitFM 导出的配置文件"},
		{"app 不对", exportDocRaw(t, func(m map[string]any) { m["app"] = "other" }), "不是 qbitFM 导出的配置文件"},
		{"缺 version", exportDocRaw(t, func(m map[string]any) { delete(m, "version") }), "不是 qbitFM 导出的配置文件"},
		{"未知顶层字段", exportDocRaw(t, func(m map[string]any) { m["extra"] = 1 }), "未知字段"},
		{"未知配置项", exportDocRaw(t, func(m map[string]any) { cfgMap(m)["bogus"] = 1 }), "未知配置项"},
		{"缺少配置项", exportDocRaw(t, func(m map[string]any) { delete(cfgMap(m), "listen") }), "配置项缺失"},
		{"缺 pathMap", exportDocRaw(t, func(m map[string]any) { delete(cfgMap(m), "pathMap") }), "配置项缺失"},
		{"缺 config", exportDocRaw(t, func(m map[string]any) { delete(m, "config") }), "配置项缺失"},
		{"坏 listen", exportDocRaw(t, func(m map[string]any) { cfgMap(m)["listen"] = "0.0.0.0" }), "host:port"},
		{"坏 qbitUrl", exportDocRaw(t, func(m map[string]any) { cfgMap(m)["qbitUrl"] = "ftp://x" }), "http:// 或 https://"},
		{"坏 sessionTTL", exportDocRaw(t, func(m map[string]any) { cfgMap(m)["sessionTTL"] = "7days" }), "sessionTTL"},
		{"坏 rotateGrace", exportDocRaw(t, func(m map[string]any) { cfgMap(m)["rotateGrace"] = "-3m" }), "rotateGrace"},
		{"越界 timeout", exportDocRaw(t, func(m map[string]any) { cfgMap(m)["timeoutSeconds"] = 99999 }), "timeoutSeconds"},
		{"零 timeout", exportDocRaw(t, func(m map[string]any) { cfgMap(m)["timeoutSeconds"] = 0 }), "timeoutSeconds"},
		{"越界日志天数", exportDocRaw(t, func(m map[string]any) { cfgMap(m)["logRotateDays"] = 31 }), "logRotateDays"},
		{"类型不对", exportDocRaw(t, func(m map[string]any) { cfgMap(m)["timeoutSeconds"] = "30" }), "类型不对"},
		{"不是 JSON", "not json", "不是合法 JSON"},
		{"扁平配置对象", `{"listen":"0.0.0.0:18099","qbitUrl":"http://127.0.0.1:2","qbitUser":"bob","pathMap":{},"sessionTTL":"48h","rotateGrace":"2m","timeoutSeconds":15,"logRotateDays":10}`, "不是 qbitFM 导出的配置文件"},
	}
	for _, c := range cases {
		w := doImport(t, "tok-imp2", c.body)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("%s：应 400，得到 %d：%s", c.name, w.Code, w.Body.String())
		}
		if !strings.Contains(w.Body.String(), c.want) {
			t.Fatalf("%s：错误文案应包含 %q，得到 %s", c.name, c.want, w.Body.String())
		}
		if after := fileMD5(t, cfgPath); after != before {
			t.Fatalf("%s：被拒绝的导入不该改动配置文件", c.name)
		}
	}
	// live 也不能被改
	live := liveNow()
	if live.qbit != "http://127.0.0.1:10001" || live.addr != "0.0.0.0:18080" || live.user != "admin" || live.pass != "secret" {
		t.Fatalf("被拒绝的导入不该改动运行态：%+v", live)
	}
}

func TestConfigImportAuthCSRFAndMethods(t *testing.T) {
	testEnv(t, "tok-imp3")
	mux := newMux()
	body := exportDocRaw(t, nil)

	// 未登录 403
	req := httptest.NewRequest(http.MethodPost, "/api/config/import", strings.NewReader(body))
	if w := doReq(mux, req); w.Code != http.StatusForbidden {
		t.Fatalf("未登录导入应 403，得到 %d", w.Code)
	}
	// 会话 Cookie 缺 CSRF 头 403
	login := httptest.NewRequest(http.MethodPost, "/api/login", strings.NewReader("token=tok-imp3"))
	login.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	sc := sessionFrom(t, doReq(mux, login))
	noCSRF := httptest.NewRequest(http.MethodPost, "/api/config/import", strings.NewReader(body))
	noCSRF.Header.Set("Content-Type", "application/json")
	noCSRF.AddCookie(&http.Cookie{Name: sessionCookieName, Value: sc.Value})
	if w := doReq(mux, noCSRF); w.Code != http.StatusForbidden {
		t.Fatalf("缺 CSRF 头导入应 403，得到 %d", w.Code)
	}
	// GET 405（已登录）
	get := httptest.NewRequest(http.MethodGet, "/api/config/import", nil)
	get.Header.Set("X-Token", "tok-imp3")
	if w := doReq(mux, get); w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET 导入应 405，得到 %d", w.Code)
	}
}
