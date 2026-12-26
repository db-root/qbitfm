package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

var tokenHexRe = regexp.MustCompile("^[0-9a-f]{32}$")

// 令牌只来自令牌文件：环境变量里放什么都不会被程序采用（去环境变量改造的核心保证）。
func TestResolveTokenIgnoresEnv(t *testing.T) {
	// 把历史用过的环境变量全部塞上"应该被忽略"的值
	for _, k := range []string{"TOKEN", "QBIT_URL", "QBIT_USER", "QBIT_PASS", "LISTEN_ADDR",
		"PATH_MAP", "CONFIG_FILE", "SESSION_TTL", "TOKEN_ROTATE_GRACE"} {
		t.Setenv(k, "env-should-be-ignored")
	}
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "qbitfm.json")
	if _, err := os.Stat(filepath.Join(dir, tokenFileName)); !os.IsNotExist(err) {
		t.Fatalf("前置条件：令牌文件本不该存在，err=%v", err)
	}
	tok, src := resolveToken(cfgPath)
	if tok == "env-should-be-ignored" {
		t.Fatal("令牌绝不能来自环境变量（TOKEN）")
	}
	if !tokenHexRe.MatchString(tok) {
		t.Fatalf("应生成 32 位十六进制令牌，得到 %q", tok)
	}
	if !strings.HasPrefix(src, "generated:") {
		t.Fatalf("来源应为 generated:，得到 %q", src)
	}
	// 配置文件不参与令牌生成，也不该被顺手创建
	if _, err := os.Stat(cfgPath); !os.IsNotExist(err) {
		t.Fatalf("解析令牌不应创建配置文件，err=%v", err)
	}
}

// env 这个来源枚举值已被彻底删除：历史值一律归为 none，不会再出现 env 分支。
func TestTokenSourceKindHasNoEnv(t *testing.T) {
	if got := tokenSourceKind("env"); got != "none" {
		t.Fatalf("tokenSourceKind(\"env\") 应为 none，得到 %q", got)
	}
	cases := map[string]string{
		"file:/config/token":      "file",
		"generated:/config/token": "file",
		"generated-temp":          "temp",
		"none":                    "none",
		"":                        "none",
	}
	for src, want := range cases {
		if got := tokenSourceKind(src); got != want {
			t.Fatalf("tokenSourceKind(%q) = %q，应为 %q", src, got, want)
		}
	}
}

// 留空时生成 32 位十六进制、0600 落盘，并在下次启动复用同一个（书签不失效）。
func TestResolveTokenGeneratesAndPersists(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "qbitfm.json")
	tok, src := resolveToken(cfgPath)
	if !tokenHexRe.MatchString(tok) {
		t.Fatalf("自动令牌应为 32 位十六进制，得到 %q", tok)
	}
	path := filepath.Join(dir, tokenFileName)
	if src != "generated:"+path {
		t.Fatalf("来源应为 generated:%s，得到 %q", path, src)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatalf("令牌文件应已创建：%v", err)
	}
	if perm := fi.Mode().Perm(); perm != 0o600 {
		t.Fatalf("令牌文件权限应为 0600，得到 %o", perm)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != tok+"\n" {
		t.Fatalf("文件内容应为令牌+换行，得到 %q", string(b))
	}
	again, src2 := resolveToken(cfgPath)
	if again != tok {
		t.Fatalf("重启后应复用同一令牌：%q != %q", again, tok)
	}
	if src2 != "file:"+path {
		t.Fatalf("复用来源应为 file:%s，得到 %q", path, src2)
	}
}

// 目录不可写（只读容器没挂 /config）时退化成临时令牌，并明确标注重启会变。
func TestResolveTokenUnwritableFallsBack(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "missing-subdir", "qbitfm.json")
	tok, src := resolveToken(cfgPath)
	if src != "generated-temp" {
		t.Fatalf("来源应为 generated-temp，得到 %q", src)
	}
	if !tokenHexRe.MatchString(tok) {
		t.Fatalf("临时令牌也应是 32 位十六进制，得到 %q", tok)
	}
}

// 令牌文件被清空/写坏时重新生成，不能因为空内容就退回「不鉴权」。
func TestResolveTokenEmptyFileRegenerates(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "qbitfm.json")
	path := filepath.Join(dir, tokenFileName)
	if err := os.WriteFile(path, []byte("   \n"), 0o600); err != nil {
		t.Fatal(err)
	}
	tok, src := resolveToken(cfgPath)
	if !tokenHexRe.MatchString(tok) {
		t.Fatalf("应重新生成 32 位令牌，得到 %q", tok)
	}
	if !strings.HasPrefix(src, "generated:") {
		t.Fatalf("来源应为 generated:，得到 %q", src)
	}
	b, _ := os.ReadFile(path)
	if strings.TrimSpace(string(b)) != tok {
		t.Fatalf("新令牌应覆盖空文件，文件为 %q", string(b))
	}
}

// authOK：非浏览器入口只认 X-Token / Bearer；?token= 已改为一次性引导，不再参与接口鉴权。
func TestAuthOK(t *testing.T) {
	saved := cfg
	defer func() { cfg = saved }()

	cfg.token = "abc123"
	if authOK(httptest.NewRequest(http.MethodGet, "/api/audit", nil)) {
		t.Fatal("不带凭证应拒绝")
	}
	req := httptest.NewRequest(http.MethodGet, "/api/audit", nil)
	req.Header.Set("X-Token", "abc123")
	if !authOK(req) {
		t.Fatal("X-Token 头应放行")
	}
	req = httptest.NewRequest(http.MethodGet, "/api/audit", nil)
	req.Header.Set("Authorization", "Bearer abc123")
	if !authOK(req) {
		t.Fatal("Authorization: Bearer 应放行")
	}
	req = httptest.NewRequest(http.MethodGet, "/api/audit", nil)
	req.Header.Set("Authorization", "Bearer wrong")
	if authOK(req) {
		t.Fatal("错误的 Bearer 应拒绝")
	}
	// 地址栏里的 ?token= 不再被接口接受（只用于 GET / 的一次性引导）。
	if authOK(httptest.NewRequest(http.MethodGet, "/api/audit?token=abc123", nil)) {
		t.Fatal("query 令牌不应再放行接口")
	}
	// 旧的明文 token Cookie 也已停用：只有签名会话 Cookie 才算数。
	req = httptest.NewRequest(http.MethodGet, "/api/audit", nil)
	req.AddCookie(&http.Cookie{Name: "token", Value: "abc123"})
	if authOK(req) {
		t.Fatal("明文 token Cookie 不应再放行")
	}

	cfg.token = ""
	if !authOK(httptest.NewRequest(http.MethodGet, "/api/audit", nil)) {
		t.Fatal("令牌为空时按设计不鉴权（仅生成失败兜底）")
	}
}

// ---------------- 配置文件：唯一配置来源 ----------------

// 首次启动（文件不存在）：程序要主动生成一份带默认值的配置文件，含 qbit 字段、权限 0600。
func TestLoadConfigCreatesDefaultFile(t *testing.T) {
	saved := cfg
	defer func() { cfg = saved }()

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "qbitfm.json")
	loadConfig(cfgPath)

	fi, err := os.Stat(cfgPath)
	if err != nil {
		t.Fatalf("首次启动应生成配置文件：%v", err)
	}
	if perm := fi.Mode().Perm(); perm != 0o600 {
		t.Fatalf("配置文件权限应为 0600，得到 %o", perm)
	}
	var raw map[string]any
	b, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &raw); err != nil {
		t.Fatalf("生成的配置文件应是合法 JSON：%v", err)
	}
	for _, k := range []string{"listen", "qbitUrl", "qbitUser", "qbitPass", "pathMap",
		"sessionTTL", "rotateGrace", "timeoutSeconds"} {
		if _, ok := raw[k]; !ok {
			t.Fatalf("生成的配置文件应含字段 %q，实际 %v", k, raw)
		}
	}
	if cfg.configError != "" {
		t.Fatalf("首次生成不该产生 configError，得到 %q", cfg.configError)
	}
	if cfg.addr != defaultListenAddr() || cfg.qbit != defaultQbitURL {
		t.Fatalf("默认值不对：addr=%q qbit=%q", cfg.addr, cfg.qbit)
	}
	if cfg.timeout != defaultTimeoutSeconds*time.Second {
		t.Fatalf("默认超时应为 %ds，得到 %s", defaultTimeoutSeconds, cfg.timeout)
	}
}

// 配置文件不存在且目录不可写：启动照常，但要在 configError / 日志里说清后果。
func TestLoadConfigCreateFailureReported(t *testing.T) {
	saved := cfg
	defer func() { cfg = saved }()

	dir := t.TempDir()
	// 只读目录（0500）：文件不存在、也写不进去 → 走「无法创建」分支
	ro := filepath.Join(dir, "ro")
	if err := os.Mkdir(ro, 0o500); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chmod(ro, 0o700) }()
	loadConfig(filepath.Join(ro, "qbitfm.json"))
	if cfg.configError == "" {
		t.Fatal("创建失败必须写进 configError（界面可见），不能悄悄只用内存默认值")
	}
	if !strings.Contains(cfg.configError, "无法创建") {
		t.Fatalf("configError 应说明无法创建，得到 %q", cfg.configError)
	}
	if cfg.qbit != defaultQbitURL {
		t.Fatalf("创建失败时仍应能用默认值起服务，qbit=%q", cfg.qbit)
	}
}

// 配置文件读回：所有字段都从文件来（listen / qbit / pathMap / TTL / 超时）。
func TestLoadConfigReadsAllFields(t *testing.T) {
	saved := cfg
	defer func() { cfg = saved }()

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "qbitfm.json")
	body := `{
  "listen": "0.0.0.0:19099",
  "qbitUrl": "http://10.0.0.2:10001/",
  "qbitUser": "admin",
  "qbitPass": "s3cret",
  "pathMap": {"/vol2/1000/qbit": "/data/qbit"},
  "sessionTTL": "1h",
  "rotateGrace": "2m",
  "timeoutSeconds": 7
}`
	if err := os.WriteFile(cfgPath, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	loadConfig(cfgPath)

	if cfg.addr != "0.0.0.0:19099" {
		t.Fatalf("listen 应来自配置文件，得到 %q", cfg.addr)
	}
	if cfg.qbit != "http://10.0.0.2:10001" {
		t.Fatalf("qbitUrl 应来自配置文件且去掉尾部斜杠，得到 %q", cfg.qbit)
	}
	if cfg.user != "admin" || cfg.pass != "s3cret" {
		t.Fatalf("qbit 账号密码应来自配置文件，得到 %q/%q", cfg.user, cfg.pass)
	}
	if got := cfg.pathMap["/vol2/1000/qbit"]; got != "/data/qbit" {
		t.Fatalf("pathMap 应来自配置文件，得到 %v", cfg.pathMap)
	}
	if cfg.sessionTTL != time.Hour || cfg.rotateGrace != 2*time.Minute {
		t.Fatalf("TTL/宽限期应来自配置文件，得到 %s/%s", cfg.sessionTTL, cfg.rotateGrace)
	}
	if cfg.timeout != 7*time.Second {
		t.Fatalf("timeoutSeconds 应来自配置文件，得到 %s", cfg.timeout)
	}
	if cfg.configError != "" {
		t.Fatalf("正常配置不该有 configError，得到 %q", cfg.configError)
	}
}

// 坏 JSON：启动照常（用默认值），但 configError 必须如实说明。
func TestLoadConfigBadJSON(t *testing.T) {
	saved := cfg
	defer func() { cfg = saved }()

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "qbitfm.json")
	if err := os.WriteFile(cfgPath, []byte("{ this is not json "), 0o600); err != nil {
		t.Fatal(err)
	}
	loadConfig(cfgPath)

	if cfg.configError == "" || !strings.Contains(cfg.configError, "不是合法 JSON") {
		t.Fatalf("坏 JSON 应写进 configError，得到 %q", cfg.configError)
	}
	if cfg.addr != defaultListenAddr() || cfg.qbit != defaultQbitURL {
		t.Fatalf("坏 JSON 时应退回默认值，得到 addr=%q qbit=%q", cfg.addr, cfg.qbit)
	}
	// 坏文件绝不能被程序覆盖（用户还要照着修），这里只做断言不做写入
	b, err := os.ReadFile(cfgPath)
	if err != nil || string(b) != "{ this is not json " {
		t.Fatalf("坏配置文件不应被改写，file=%q err=%v", string(b), err)
	}
}

// 未知字段：忽略但要在读到的未知字段列表里（启动日志用它提示拼写错误）。
func TestReadConfigDocUnknownFields(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "qbitfm.json")
	body := `{"qbitUrl":"http://127.0.0.1:10001","lissten":"0.0.0.0:1","token":"nope"}`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	doc, unknown, err := readConfigDoc(path)
	if err != nil {
		t.Fatalf("未知字段不该报错：%v", err)
	}
	if doc.QbitURL != "http://127.0.0.1:10001" {
		t.Fatalf("已知字段应照常解析，得到 %+v", doc)
	}
	if len(unknown) != 2 || unknown[0] != "lissten" || unknown[1] != "token" {
		t.Fatalf("未知字段应为 [lissten token]，得到 %v", unknown)
	}
}

// pathMap 两种写法：对象（推荐）与字符串数组（兼容 0.8.0 及更早）。
func TestPathMapForms(t *testing.T) {
	cases := []struct {
		name string
		body string
		want map[string]string
	}{
		{"对象", `{"pathMap":{"/a":"/b","/c/":"/d/"}}`, map[string]string{"/a": "/b", "/c/": "/d/"}},
		{"字符串数组", `{"pathMap":["/a=/b","/c/=/d/"]}`, map[string]string{"/a": "/b", "/c/": "/d/"}},
		{"逗号串", `{"pathMap":"/a=/b,/c/=/d/"}`, map[string]string{"/a": "/b", "/c/": "/d/"}},
		{"冒号数组", `{"pathMap":["/a:/b","/c/:/d/"]}`, map[string]string{"/a": "/b", "/c/": "/d/"}},
		{"冒号逗号串", `{"pathMap":"/a:/b,/c/:/d/"}`, map[string]string{"/a": "/b", "/c/": "/d/"}},
		{"冒号等号混用", `{"pathMap":"/a:/b,/c/=/d/"}`, map[string]string{"/a": "/b", "/c/": "/d/"}},
		{"空对象", `{"pathMap":{}}`, map[string]string{}},
		{"null", `{"pathMap":null}`, map[string]string{}},
	}
	for _, c := range cases {
		var doc configDoc
		if err := json.Unmarshal([]byte(c.body), &doc); err != nil {
			t.Fatalf("%s：解析失败 %v", c.name, err)
		}
		if len(doc.PathMap) != len(c.want) {
			t.Fatalf("%s：得到 %v，应为 %v", c.name, doc.PathMap, c.want)
		}
		for k, v := range c.want {
			if doc.PathMap[k] != v {
				t.Fatalf("%s：得到 %v，应为 %v", c.name, doc.PathMap, c.want)
			}
		}
	}
}

// 缺字段 / 坏字段：缺的用默认值，坏的记问题（不阻断启动）。
func TestConfigFromDocDefaultsAndProblems(t *testing.T) {
	// 全空 = 全默认
	c, prob := configFromDoc(configDoc{})
	if prob != "" {
		t.Fatalf("空配置不该有问题，得到 %q", prob)
	}
	if c.addr != defaultListenAddr() || c.qbit != defaultQbitURL ||
		c.sessionTTL != defaultSessionTTL || c.rotateGrace != defaultRotateGrace ||
		c.timeout != defaultTimeoutSeconds*time.Second {
		t.Fatalf("空配置应等于内置默认值，得到 %+v", c)
	}

	// 坏 listen / 坏时长 / 越界超时：各自保留默认值并报问题
	c, prob = configFromDoc(configDoc{
		Listen:         "not-a-host-port",
		SessionTTL:     "7days",
		RotateGrace:    "-1m",
		TimeoutSeconds: maxTimeoutSeconds + 1,
	})
	if c.addr != defaultListenAddr() {
		t.Fatalf("坏 listen 应退回默认，得到 %q", c.addr)
	}
	if c.sessionTTL != defaultSessionTTL || c.rotateGrace != defaultRotateGrace {
		t.Fatalf("坏时长应退回默认，得到 %s/%s", c.sessionTTL, c.rotateGrace)
	}
	if c.timeout != defaultTimeoutSeconds*time.Second {
		t.Fatalf("越界超时应退回默认，得到 %s", c.timeout)
	}
	if strings.Count(prob, "；") < 3 {
		t.Fatalf("四个坏字段应各自报问题，得到 %q", prob)
	}
}

// 写盘 → 读回：文件是唯一真相，重启后值仍来自文件。
func TestWriteConfigFileRoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sub", "qbitfm.json")
	doc := configDoc{
		Listen:         "0.0.0.0:18099",
		QbitURL:        "http://127.0.0.1:10001",
		QbitUser:       "admin",
		QbitPass:       "pw",
		PathMap:        pathMapJSON{"/vol2/1000/qbit": "/data/qbit"},
		SessionTTL:     "168h",
		RotateGrace:    "10m",
		TimeoutSeconds: 30,
	}
	if err := writeConfigFile(path, doc); err != nil {
		t.Fatalf("写配置文件失败：%v", err)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if perm := fi.Mode().Perm(); perm != 0o600 {
		t.Fatalf("配置文件权限应为 0600，得到 %o", perm)
	}
	got, unknown, err := readConfigDoc(path)
	if err != nil {
		t.Fatalf("读回失败：%v", err)
	}
	if len(unknown) != 0 {
		t.Fatalf("自己写的文件不该有未知字段：%v", unknown)
	}
	if got.QbitURL != doc.QbitURL || got.QbitUser != doc.QbitUser || got.QbitPass != doc.QbitPass {
		t.Fatalf("qbit 配置应以文件形式回读，得到 %+v", got)
	}
	if got.Listen != doc.Listen || got.SessionTTL != "168h" || got.TimeoutSeconds != 30 {
		t.Fatalf("listen/TTL/超时应以文件形式回读，得到 %+v", got)
	}
	if got.PathMap["/vol2/1000/qbit"] != "/data/qbit" {
		t.Fatalf("pathMap 应以文件形式回读，得到 %v", got.PathMap)
	}
}

// 令牌与连接配置文件同目录：/config/qbitfm.json → /config/token。
func TestTokenFilePath(t *testing.T) {
	if got := tokenFilePath("/config/qbitfm.json"); got != "/config/token" {
		t.Fatalf("容器内路径应为 /config/token，得到 %q", got)
	}
	if got := tokenFilePath("qbitfm.json"); got != "token" {
		t.Fatalf("无目录时应在当前目录，得到 %q", got)
	}
}

// 容器内默认监听必须是 0.0.0.0:18099（镜像已经没有 ENV 兜底，写 127.0.0.1 会从外面完全连不上）。
func TestDefaultListenAddrContainerAware(t *testing.T) {
	saved := containerMarker
	t.Cleanup(func() { containerMarker = saved })

	marker := filepath.Join(t.TempDir(), "dockerenv")
	if err := os.WriteFile(marker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	containerMarker = marker
	if got := defaultListenAddr(); got != "0.0.0.0:18099" {
		t.Fatalf("容器内默认监听应为 0.0.0.0:18099，得到 %q", got)
	}
	if got := defaultConfigFile(); got != "/config/qbitfm.json" {
		t.Fatalf("容器内默认配置路径应为 /config/qbitfm.json，得到 %q", got)
	}

	containerMarker = filepath.Join(t.TempDir(), "not-a-container")
	if got := defaultListenAddr(); got != "127.0.0.1:18080" {
		t.Fatalf("非容器默认监听应为 127.0.0.1:18080，得到 %q", got)
	}
}

// parseTags：qBittorrent 的 tags 是逗号分隔字符串，前端要的是数组。
// 这里的约定：去空白、丢空串、去重、保持 qbit 给的顺序，且永远不返回 nil。
func TestParseTags(t *testing.T) {
	cases := []struct {
		raw  string
		want []string
	}{
		{"", []string{}},                          // 无标签（含 4.x 早期版本不返回字段的情况）
		{"a,b", []string{"a", "b"}},               // 普通两个
		{" a , b ,, c ", []string{"a", "b", "c"}}, // 空白、连续逗号、首尾空白都要吃掉
		{"PT,PT, 保种 ", []string{"PT", "保种"}},      // 去重 + 排序保持首次出现的位置
		{"   ", []string{}},                       // 只有空白
		{",,,", []string{}},                       // 只有逗号
		{"单个", []string{"单个"}},                    // 单个标签
	}
	for _, c := range cases {
		got := parseTags(c.raw)
		if got == nil {
			t.Fatalf("parseTags(%q) 返回 nil，必须返回空切片（否则 JSON 里是 null，前端 .length 会炸）", c.raw)
		}
		if len(got) != len(c.want) {
			t.Fatalf("parseTags(%q) = %v，应为 %v", c.raw, got, c.want)
		}
		for i := range c.want {
			if got[i] != c.want[i] {
				t.Fatalf("parseTags(%q) = %v，应为 %v", c.raw, got, c.want)
			}
		}
	}
}

// qBittorrent 的 /torrents/info 响应里 tags 的两种情况：有值 / 空串。
// 用真实形状的 JSON 走解码，保证字段名没写错。
func TestTorrentTagsJSON(t *testing.T) {
	raw := `[{"hash":"aaaa1111","name":"a","tags":"PT, 保种"},{"hash":"bbbb2222","name":"b","tags":""},{"hash":"cccc3333","name":"c"}]`
	var ts []torrent
	if err := json.Unmarshal([]byte(raw), &ts); err != nil {
		t.Fatal(err)
	}
	if got := parseTags(ts[0].Tags); len(got) != 2 || got[0] != "PT" || got[1] != "保种" {
		t.Fatalf("有标签的种子解析不对：%v", got)
	}
	for _, idx := range []int{1, 2} { // 空串 / 字段缺失
		if got := parseTags(ts[idx].Tags); got == nil || len(got) != 0 {
			t.Fatalf("第 %d 个种子的标签应为空切片，得到 %v", idx, got)
		}
	}
}

// item.Tags 序列化必须是 []（不是 null）：前端拿 tags.length 直接算「无标签」。
func TestItemTagsMarshalEmpty(t *testing.T) {
	b, err := json.Marshal(item{Tags: parseTags("")})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"tags":[]`) {
		t.Fatalf("空标签应序列化成 \"tags\":[]，得到 %s", string(b))
	}
}

func TestClassifySeverityMissingFilesIsNotIncomplete(t *testing.T) {
	cases := []struct {
		name           string
		missing, files int
		progress       float64
		state          string
		want           string
	}{
		{"ok", 0, 10, 1, "stalledUP", "ok"},
		// 用户手动删文件后 qbit 会落到 missingFiles 且 progress=0，应按缺失归类
		{"missingFiles partial", 1, 110, 0, "missingFiles", "partial"},
		{"missingFiles zombie", 10, 10, 0, "missingFiles", "zombie"},
		{"error partial", 2, 10, 0, "error", "partial"},
		// 仍在下载流程中的才算未下完
		{"downloading", 3, 10, 0.4, "downloading", "incomplete"},
		{"stalledDL", 3, 10, 0.4, "stalledDL", "incomplete"},
		{"pausedDL", 3, 10, 0.4, "pausedDL", "partial"},
	}
	for _, c := range cases {
		if got := classifySeverity(c.missing, c.files, c.progress, c.state); got != c.want {
			t.Errorf("%s: got %s, want %s", c.name, got, c.want)
		}
	}
}

// parsePathMapPairs：冒号（docker-compose 风格）与旧等号写法都接受，可混用。
func TestParsePathMapPairs(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want map[string]string
	}{
		{"冒号", "/a:/b,/c:/d", map[string]string{"/a": "/b", "/c": "/d"}},
		{"等号", "/a=/b,/c=/d", map[string]string{"/a": "/b", "/c": "/d"}},
		{"混用", "/a:/b,/c=/d,/e:/f", map[string]string{"/a": "/b", "/c": "/d", "/e": "/f"}},
		{"空段", ",,/a:/b,,", map[string]string{"/a": "/b"}},
		{"无分隔符跳过", "/a,/b:/c,/d", map[string]string{"/b": "/c"}},
		{"行首分隔符跳过", ":/a,=x,/b:/c", map[string]string{"/b": "/c"}},
		{"取最早分隔符", "/a:b=c", map[string]string{"/a": "b=c"}},
		{"空串", "", map[string]string{}},
	}
	for _, c := range cases {
		out := map[string]string{}
		parsePathMapPairs(c.raw, out)
		if len(out) != len(c.want) {
			t.Fatalf("%s：得到 %v，应为 %v", c.name, out, c.want)
		}
		for k, v := range c.want {
			if out[k] != v {
				t.Fatalf("%s：得到 %v，应为 %v", c.name, out, c.want)
			}
		}
	}
}

// pathMap 新语义与 docker-compose 卷挂载一致：{"本地路径": "容器内路径"}。
func TestResolvePathComposeSemantics(t *testing.T) {
	saved := cfg
	defer func() { cfg = saved }()
	cfg.pathMap = map[string]string{
		"/vol1/1000/qbittorrent/downloads": "/downloads",
		"/vol1/1000/other":                 "/downloads/other",
	}
	cases := map[string]string{
		"/downloads/A.Treat.mkv": "/vol1/1000/qbittorrent/downloads/A.Treat.mkv",
		"/downloads":             "/vol1/1000/qbittorrent/downloads",
		"/downloads/other/x.mkv": "/vol1/1000/other/x.mkv",
		"/downloads2/x.mkv":      "/downloads2/x.mkv",
		"/elsewhere/file":        "/elsewhere/file",
	}
	for in, want := range cases {
		if got := resolvePath(in); got != want {
			t.Errorf("resolvePath(%q)=%q，应为 %q", in, got, want)
		}
	}
}

// 兼容 0.8.6 以前的旧方向写法：{qBit 路径: 本地路径} 仍能解析。
func TestResolvePathLegacyDirection(t *testing.T) {
	saved := cfg
	defer func() { cfg = saved }()
	cfg.pathMap = map[string]string{"/downloads": "/vol1/1000/qbittorrent/downloads"}
	if got := resolvePath("/downloads/a.mkv"); got != "/vol1/1000/qbittorrent/downloads/a.mkv" {
		t.Fatalf("旧方向应兼容，得到 %q", got)
	}
}

// 配置文件里的旧方向写法（本地存在 value、key 不存在）在加载时自动交换成新写法。
func TestLoadConfigSwapsLegacyPathMap(t *testing.T) {
	saved := cfg
	defer func() { cfg = saved }()
	dir := t.TempDir()
	local := filepath.Join(dir, "downloads")
	if err := os.Mkdir(local, 0o755); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(dir, "qbitfm.json")
	body := fmt.Sprintf(`{"pathMap":{"/downloads":%q}}`, local)
	if err := os.WriteFile(cfgPath, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	loadConfig(cfgPath)
	if got := cfg.pathMap[local]; got != "/downloads" {
		t.Fatalf("加载时应交换为 本地→qBit，得到 %v", cfg.pathMap)
	}
	if _, ok := cfg.pathMap["/downloads"]; ok {
		t.Fatalf("旧 key 不应保留：%v", cfg.pathMap)
	}
}
