package main

import (
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

// 设置弹窗分三组各自保存（2026-12-13 用户反馈）：
// POST /api/config 改成部分更新——请求里没出现的字段保持原值，
// 只有带了 qbit 连接字段才跑连通性测试，校验失败时文件一个字节都不动。

// seedLive 把一份完整配置写进测试配置文件并装进运行态，
// 模拟「服务已经跑了一段时间、界面上有一份现存配置」。
func seedLive(t *testing.T, cfgPath string, doc configDoc) {
	t.Helper()
	if err := writeConfigFile(cfgPath, doc); err != nil {
		t.Fatalf("写初始配置失败：%v", err)
	}
	fresh, prob := configFromDoc(doc)
	if prob != "" {
		t.Fatalf("初始配置不该有问题：%s", prob)
	}
	connMu.Lock()
	cfg.addr = fresh.addr
	cfg.qbit, cfg.user, cfg.pass = fresh.qbit, fresh.user, fresh.pass
	cfg.pathMap = fresh.pathMap
	cfg.sessionTTL = fresh.sessionTTL
	cfg.rotateGrace = fresh.rotateGrace
	cfg.timeout = fresh.timeout
	cfg.configFile = cfgPath
	cfg.source = "file"
	connMu.Unlock()
}

// baseDoc 是一份「三组字段都齐全」的现存配置：任何一组单独保存后，
// 另外两组必须原样留在文件里。
func baseDoc() configDoc {
	return configDoc{
		Listen:         "0.0.0.0:18080",
		QbitURL:        "http://127.0.0.1:10001",
		QbitUser:       "admin",
		QbitPass:       "secret",
		PathMap:        pathMapJSON{"/vol2/1000/qbit": "/data/qbit"},
		SessionTTL:     "24h",
		RotateGrace:    "5m",
		TimeoutSeconds: 20,
	}
}

func postConfig(t *testing.T, token, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/config", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Token", token)
	return doReq(newMux(), req)
}

type saveResp struct {
	OK              int             `json:"ok"`
	Saved           bool            `json:"saved"`
	RestartRequired bool            `json:"restartRequired"`
	Listen          string          `json:"listen"`
	Test            json.RawMessage `json:"test"`
}

func decodeSave(t *testing.T, w *httptest.ResponseRecorder) saveResp {
	t.Helper()
	var r saveResp
	if err := json.Unmarshal(w.Body.Bytes(), &r); err != nil {
		t.Fatalf("响应不是合法 JSON：%v（%s）", err, w.Body.String())
	}
	return r
}

// sameDuration 比对配置里的时长字段：写盘会归一化成 Go 的 Duration 字符串
// （24h → 24h0m0s），只关心语义值是否被保留。
func sameDuration(got, want string) bool {
	g, err := time.ParseDuration(strings.TrimSpace(got))
	if err != nil {
		return false
	}
	w, err := time.ParseDuration(want)
	if err != nil {
		return false
	}
	return g == w
}

func fileMD5(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读文件失败：%v", err)
	}
	sum := md5.Sum(b)
	return hex.EncodeToString(sum[:])
}

// 只保存「服务设置」：qbit 三项、pathMap、TTL、超时都留在文件里，
// 且不该跑 qbit 连通性测试（test 为 null，保存不被连不上拖住）。
func TestConfigSaveServiceOnlyKeepsOtherGroups(t *testing.T) {
	cfgPath := testEnv(t, "tok-p1")
	seedLive(t, cfgPath, baseDoc())

	w := postConfig(t, "tok-p1", `{"listen":"0.0.0.0:18099","sessionTTL":"2h","timeoutSeconds":12}`)
	if w.Code != http.StatusOK {
		t.Fatalf("只保存服务设置应 200，得到 %d：%s", w.Code, w.Body.String())
	}
	r := decodeSave(t, w)
	if !r.Saved || r.Listen != "0.0.0.0:18099" {
		t.Fatalf("响应不对：%+v", r)
	}
	if !r.RestartRequired {
		t.Fatalf("listen 变了应返回 restartRequired=true：%+v", r)
	}
	if string(r.Test) != "null" {
		t.Fatalf("没带 qbit 字段就不该跑连通性测试，test 应为 null，得到 %s", string(r.Test))
	}

	doc, _, err := readConfigDoc(cfgPath)
	if err != nil {
		t.Fatalf("配置文件应可读：%v", err)
	}
	if doc.Listen != "0.0.0.0:18099" || doc.SessionTTL != "2h" || doc.TimeoutSeconds != 12 {
		t.Fatalf("提供的服务字段应写进文件：%+v", doc)
	}
	// 没提供的字段必须原样保留（不是清空）
	if doc.QbitURL != "http://127.0.0.1:10001" || doc.QbitUser != "admin" || doc.QbitPass != "secret" {
		t.Fatalf("qbit 三项被改动了：%+v", doc)
	}
	if doc.PathMap["/vol2/1000/qbit"] != "/data/qbit" {
		t.Fatalf("pathMap 被清空了：%+v", doc.PathMap)
	}
	// 时长字段写盘时会归一化成 Go 的 Duration 字符串（5m → 5m0s），只比对语义值
	if !sameDuration(doc.RotateGrace, "5m") {
		t.Fatalf("rotateGrace 被清空了：%q", doc.RotateGrace)
	}
	// 令牌只住令牌文件：保存配置不得创建/改写它
	if _, err := os.Stat(tokenFilePath(cfgPath)); !os.IsNotExist(err) {
		t.Fatalf("保存配置不该生成令牌文件，err=%v", err)
	}
	live := liveNow()
	if live.addr != "0.0.0.0:18099" || live.sessionTTL.String() != "2h0m0s" {
		t.Fatalf("保存后应立刻热生效：%+v", live)
	}
	if live.qbit != "http://127.0.0.1:10001" || live.pass != "secret" {
		t.Fatalf("保存服务设置不该动 qbit 连接：%+v", live)
	}
}

// 只保存「qBittorrent 连接」：listen/pathMap/TTL/超时都不许被清空；
// 密码留空 = 不修改；clearPass = 用户名密码一起清空。
func TestConfigSaveQbitOnlyKeepsServiceFields(t *testing.T) {
	cfgPath := testEnv(t, "tok-p2")
	seedLive(t, cfgPath, baseDoc())

	w := postConfig(t, "tok-p2", `{"qbitUrl":"http://127.0.0.1:1","qbitUser":"bob","qbitPass":""}`)
	if w.Code != http.StatusOK {
		t.Fatalf("只保存连接信息应 200，得到 %d：%s", w.Code, w.Body.String())
	}
	r := decodeSave(t, w)
	if r.RestartRequired {
		t.Fatalf("listen 没变就不该提示重启：%+v", r)
	}
	if string(r.Test) == "null" || len(r.Test) == 0 {
		t.Fatalf("带了 qbit 字段就该跑连通性测试，得到 test=%s", string(r.Test))
	}

	doc, _, err := readConfigDoc(cfgPath)
	if err != nil {
		t.Fatalf("配置文件应可读：%v", err)
	}
	if doc.QbitURL != "http://127.0.0.1:1" || doc.QbitUser != "bob" {
		t.Fatalf("提供的 qbit 字段应写进文件：%+v", doc)
	}
	if doc.QbitPass != "secret" {
		t.Fatalf("密码留空表示不修改，得到 %q", doc.QbitPass)
	}
	if doc.Listen != "0.0.0.0:18080" {
		t.Fatalf("listen 被清空了：%q", doc.Listen)
	}
	if doc.PathMap["/vol2/1000/qbit"] != "/data/qbit" {
		t.Fatalf("pathMap 被清空了：%+v", doc.PathMap)
	}
	if !sameDuration(doc.SessionTTL, "24h") || !sameDuration(doc.RotateGrace, "5m") || doc.TimeoutSeconds != 20 {
		t.Fatalf("TTL/宽限期/超时被清空了：%+v", doc)
	}

	// clearPass：切回 IP 白名单，用户名一并清空；其它字段仍保持
	w = postConfig(t, "tok-p2", `{"clearPass":true}`)
	if w.Code != http.StatusOK {
		t.Fatalf("清空密码应 200，得到 %d：%s", w.Code, w.Body.String())
	}
	doc, _, err = readConfigDoc(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if doc.QbitUser != "" || doc.QbitPass != "" {
		t.Fatalf("clearPass 应清空用户名与密码：%+v", doc)
	}
	if doc.QbitURL != "http://127.0.0.1:1" || doc.Listen != "0.0.0.0:18080" {
		t.Fatalf("clearPass 不该动地址或 listen：%+v", doc)
	}
	if live := liveNow(); live.user != "" || live.pass != "" {
		t.Fatalf("清空后运行态也要同步：%+v", live)
	}
}

// 空对象与非法值：一律 400，且文件一个字节都不改、运行态也不动。
func TestConfigSavePartialRejectsBadValuesWithoutTouchingFile(t *testing.T) {
	cases := []struct{ name, body, want string }{
		{"空对象", `{}`, "没有需要保存的字段"},
		{"全是 null", `{"listen":null,"qbitUrl":null}`, "没有需要保存的字段"},
		{"坏 listen", `{"listen":"0.0.0.0"}`, "host:port"},
		{"空 listen", `{"listen":"   "}`, "listen 不能为空"},
		{"坏 sessionTTL", `{"sessionTTL":"7days"}`, "sessionTTL"},
		{"坏 rotateGrace", `{"rotateGrace":"-3m"}`, "rotateGrace"},
		{"越界 timeout", `{"timeoutSeconds":0}`, "timeoutSeconds"},
		{"缺协议的 qbitUrl", `{"qbitUrl":"127.0.0.1:10001"}`, "http://"},
	}
	for _, c := range cases {
		cfgPath := testEnv(t, "tok-p3")
		seedLive(t, cfgPath, baseDoc())
		before := fileMD5(t, cfgPath)

		w := postConfig(t, "tok-p3", c.body)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("%s：应 400，得到 %d：%s", c.name, w.Code, w.Body.String())
		}
		if !strings.Contains(w.Body.String(), c.want) {
			t.Fatalf("%s：错误文案应提到 %q，得到 %s", c.name, c.want, w.Body.String())
		}
		if after := fileMD5(t, cfgPath); after != before {
			t.Fatalf("%s：校验失败不得改文件（md5 %s → %s）", c.name, before, after)
		}
		live := liveNow()
		if live.addr != "0.0.0.0:18080" || live.qbit != "http://127.0.0.1:10001" || live.pass != "secret" {
			t.Fatalf("%s：校验失败不得改运行态，得到 %+v", c.name, live)
		}
	}
}

// 旧的全量提交（一次发全部字段）仍然照旧工作，属于兼容性回归。
func TestConfigSaveFullBodyStillWorks(t *testing.T) {
	cfgPath := testEnv(t, "tok-p4")
	seedLive(t, cfgPath, baseDoc())

	body := `{"qbitUrl":"http://127.0.0.1:1","qbitUser":"carol","qbitPass":"pw4",
		"listen":"0.0.0.0:18111","pathMap":{"/a":"/b"},"sessionTTL":"3h",
		"rotateGrace":"2m","timeoutSeconds":9,"clearPass":false}`
	w := postConfig(t, "tok-p4", body)
	if w.Code != http.StatusOK {
		t.Fatalf("全量提交应 200，得到 %d：%s", w.Code, w.Body.String())
	}
	r := decodeSave(t, w)
	if !r.RestartRequired || string(r.Test) == "null" {
		t.Fatalf("全量提交应提示重启并带连接测试：%+v", r)
	}
	doc, _, err := readConfigDoc(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if doc.QbitUser != "carol" || doc.QbitPass != "pw4" || doc.Listen != "0.0.0.0:18111" {
		t.Fatalf("全量提交字段不对：%+v", doc)
	}
	if doc.PathMap["/a"] != "/b" || doc.SessionTTL != "3h" || doc.RotateGrace != "2m" || doc.TimeoutSeconds != 9 {
		t.Fatalf("全量提交覆盖不全：%+v", doc)
	}
}
