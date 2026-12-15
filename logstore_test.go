package main

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func readLogLines(t *testing.T, path string) []actionLogEntry {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读日志失败：%v", err)
	}
	var out []actionLogEntry
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var e actionLogEntry
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			t.Fatalf("日志行不是合法 JSON：%v（%q）", err, line)
		}
		out = append(out, e)
	}
	return out
}

func writeTestLog(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func writeTestZip(t *testing.T, path string, entries map[string]string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	for name, body := range entries {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

func zipEntryNames(t *testing.T, path string) map[string][]byte {
	t.Helper()
	zr, err := zip.OpenReader(path)
	if err != nil {
		t.Fatalf("打开 zip 失败：%v", err)
	}
	defer zr.Close()
	out := map[string][]byte{}
	for _, f := range zr.File {
		rc, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		b, err := io.ReadAll(rc)
		rc.Close()
		if err != nil {
			t.Fatal(err)
		}
		out[f.Name] = b
	}
	return out
}

// 写入：JSONL 一行一条，时间带时区，字段齐全；按天滚动到不同文件。
func TestActionLogWriteAndDailyRoll(t *testing.T) {
	testEnv(t, "tok-log")
	dir := logsDir()
	day1 := logDay(time.Now())
	day2 := day1.AddDate(0, 0, 1)

	appendActionLogAt([]actionLogEntry{{Action: "delete", Hash: "aaaa1111", Name: "测试种子", OK: true}}, day1)
	appendActionLogAt([]actionLogEntry{{Action: "pause", Hash: "bbbb2222", OK: false, Error: "qbit 500"}}, day1)
	appendActionLogAt([]actionLogEntry{{Action: "resume", Hash: "cccc3333", OK: true}}, day2)

	p1 := filepath.Join(dir, dailyLogName(day1))
	lines := readLogLines(t, p1)
	if len(lines) != 2 {
		t.Fatalf("第一天应有 2 条日志，得到 %d：%+v", len(lines), lines)
	}
	if lines[0].Action != "delete" || lines[0].Hash != "aaaa1111" || lines[0].Name != "测试种子" || !lines[0].OK {
		t.Fatalf("第一条日志字段不对：%+v", lines[0])
	}
	if _, err := time.Parse(time.RFC3339, lines[0].Time); err != nil {
		t.Fatalf("时间应为 RFC3339（带时区），得到 %q：%v", lines[0].Time, err)
	}
	if lines[1].OK || lines[1].Error == "" {
		t.Fatalf("失败日志应带 ok=false 与 error 摘要：%+v", lines[1])
	}
	if fi, err := os.Stat(p1); err != nil {
		t.Fatal(err)
	} else if fi.Mode().Perm() != 0o600 {
		t.Fatalf("日志文件权限应为 0600，得到 %o", fi.Mode().Perm())
	}
	p2 := filepath.Join(dir, dailyLogName(day2))
	if p2 == p1 {
		t.Fatal("按天滚动应生成不同文件")
	}
	if lines2 := readLogLines(t, p2); len(lines2) != 1 || lines2[0].Action != "resume" {
		t.Fatalf("第二天日志不对：%+v", lines2)
	}
}

// 日志不得包含令牌、qbit 密码、Cookie 等敏感值。
func TestActionLogRedactsSecrets(t *testing.T) {
	testEnv(t, "very-secret-token-123")
	connMu.Lock()
	cfg.pass = "qbit-super-secret"
	connMu.Unlock()

	err := fmt.Errorf("boom token=very-secret-token-123 password=qbit-super-secret Cookie: SID=abcdef; SID=legacy qbit-super-secret")
	logTorrentAction("delete", []string{"aaaa1111", "bbbb2222"}, err)

	path := filepath.Join(logsDir(), dailyLogName(time.Now()))
	lines := readLogLines(t, path)
	if len(lines) != 2 || lines[0].Hash != "aaaa1111" || lines[1].Hash != "bbbb2222" {
		t.Fatalf("应为每个 hash 记一条：%+v", lines)
	}
	raw, _ := os.ReadFile(path)
	for _, secret := range []string{"very-secret-token-123", "qbit-super-secret", "abcdef", "legacy"} {
		if strings.Contains(string(raw), secret) {
			t.Fatalf("日志泄露了敏感值 %q：%s", secret, string(raw))
		}
	}
	if !strings.Contains(string(raw), "***") {
		t.Fatalf("错误摘要应做脱敏占位：%s", string(raw))
	}
	if lines[0].OK || lines[0].Error == "" || lines[0].Error != lines[1].Error {
		t.Fatalf("失败日志字段不对：%+v", lines)
	}
}

// 轮换：超过 rotateDays 的明文合并进按月 zip（保留原文件名），压缩后删明文；重复执行幂等。
func TestActionLogRotateCompressMonthly(t *testing.T) {
	testEnv(t, "tok-rot")
	connMu.Lock()
	cfg.logRotateDays = 7
	connMu.Unlock()
	dir := logsDir()
	now := time.Date(2026, 12, 15, 10, 0, 0, 0, time.Local)

	old1 := "actions-2026-12-07.jsonl"
	old2 := "actions-2026-12-08.jsonl" // 正好 7 天前 → 压缩
	keep1 := "actions-2026-12-09.jsonl"
	today := "actions-2026-12-15.jsonl"
	writeTestLog(t, dir, old1, "{\"action\":\"delete\",\"hash\":\"a\"}\n")
	writeTestLog(t, dir, old2, "{\"action\":\"pause\",\"hash\":\"b\"}\n")
	writeTestLog(t, dir, keep1, "{\"action\":\"resume\",\"hash\":\"c\"}\n")
	writeTestLog(t, dir, today, "{\"action\":\"fill\",\"hash\":\"d\"}\n")

	if err := rotateActionLogs(now); err != nil {
		t.Fatalf("轮换失败：%v", err)
	}
	zipPath := filepath.Join(dir, "archive", "actions-2026-12.zip")
	entries := zipEntryNames(t, zipPath)
	if len(entries) != 2 {
		t.Fatalf("归档应包含 2 个明文文件，得到 %v", entries)
	}
	if len(entries[old1]) == 0 || len(entries[old2]) == 0 {
		t.Fatalf("归档内应保留原文件名：%v", entries)
	}
	for _, gone := range []string{old1, old2} {
		if _, err := os.Stat(filepath.Join(dir, gone)); !os.IsNotExist(err) {
			t.Fatalf("压缩后明文应删除：%s（err=%v）", gone, err)
		}
	}
	for _, kept := range []string{keep1, today} {
		if _, err := os.Stat(filepath.Join(dir, kept)); err != nil {
			t.Fatalf("未超过轮换天数的明文应保留：%s（%v）", kept, err)
		}
	}

	// 幂等：重复轮换不改变归档、不产生重复条目
	if err := rotateActionLogs(now); err != nil {
		t.Fatalf("重复轮换失败：%v", err)
	}
	if again := zipEntryNames(t, zipPath); len(again) != 2 {
		t.Fatalf("重复轮换不应产生重复条目，得到 %v", again)
	}

	// 新增同月旧文件：合并进已有 zip，保留旧条目、不覆盖
	old3 := "actions-2026-12-06.jsonl"
	writeTestLog(t, dir, old3, "{\"action\":\"recheck\",\"hash\":\"e\"}\n")
	if err := rotateActionLogs(now); err != nil {
		t.Fatalf("再次轮换失败：%v", err)
	}
	merged := zipEntryNames(t, zipPath)
	if len(merged) != 3 || len(merged[old1]) == 0 || len(merged[old3]) == 0 {
		t.Fatalf("应合并进同一月归档并保留旧条目：%v", merged)
	}
}

// 总保留 30 天：超期明文删除；月份整体超期的归档删除；未超期的归档保留。
func TestActionLogRetention30Days(t *testing.T) {
	testEnv(t, "tok-ret")
	connMu.Lock()
	cfg.logRotateDays = 7
	connMu.Unlock()
	dir := logsDir()
	now := time.Date(2026, 12, 15, 10, 0, 0, 0, time.Local)

	writeTestLog(t, dir, "actions-2026-11-14.jsonl", "old\n") // 31 天前 → 删除
	writeTestLog(t, dir, "actions-2026-11-16.jsonl", "ok\n")  // 29 天前 → 压缩保留
	writeTestZip(t, filepath.Join(dir, "archive", "actions-2026-10.zip"), map[string]string{"actions-2026-10-01.jsonl": "old\n"})
	writeTestZip(t, filepath.Join(dir, "archive", "actions-2026-11.zip"), map[string]string{"actions-2026-11-01.jsonl": "recent\n"})

	if err := rotateActionLogs(now); err != nil {
		t.Fatalf("轮换失败：%v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "actions-2026-11-14.jsonl")); !os.IsNotExist(err) {
		t.Fatalf("超过 30 天的明文应删除，err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "archive", "actions-2026-10.zip")); !os.IsNotExist(err) {
		t.Fatalf("整月超过 30 天的归档应删除，err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "archive", "actions-2026-11.zip")); err != nil {
		t.Fatalf("未超期的归档应保留：%v", err)
	}
	merged := zipEntryNames(t, filepath.Join(dir, "archive", "actions-2026-11.zip"))
	if len(merged) != 2 || len(merged["actions-2026-11-01.jsonl"]) == 0 || len(merged["actions-2026-11-16.jsonl"]) == 0 {
		t.Fatalf("11-16 应压缩进 2026-11 归档并保留已有条目：%v", merged)
	}
}

// 配置校验：logRotateDays 默认 7、1..30 合法、非法值在读取时退回默认并在界面保存时 400。
func TestLogRotateDaysConfigValidation(t *testing.T) {
	c, prob := configFromDoc(configDoc{})
	if c.logRotateDays != defaultLogRotateDays || prob != "" {
		t.Fatalf("默认应为 %d 且无问题，得到 %d / %q", defaultLogRotateDays, c.logRotateDays, prob)
	}
	c, prob = configFromDoc(configDoc{LogRotateDays: 14})
	if c.logRotateDays != 14 || prob != "" {
		t.Fatalf("合法值 14 应保留：%d / %q", c.logRotateDays, prob)
	}
	c, prob = configFromDoc(configDoc{LogRotateDays: 31})
	if c.logRotateDays != defaultLogRotateDays || !strings.Contains(prob, "logRotateDays") {
		t.Fatalf("越界值应退回默认并报问题：%d / %q", c.logRotateDays, prob)
	}
	c, prob = configFromDoc(configDoc{LogRotateDays: -1})
	if c.logRotateDays != defaultLogRotateDays || !strings.Contains(prob, "logRotateDays") {
		t.Fatalf("负数应退回默认并报问题：%d / %q", c.logRotateDays, prob)
	}

	base := baseDoc()
	base.LogRotateDays = 14
	if err := validateConfigDoc(base); err != nil {
		t.Fatalf("合法 logRotateDays 不该报错：%v", err)
	}
	for _, bad := range []int{0, 31, -3} {
		d := baseDoc()
		d.LogRotateDays = bad
		if err := validateConfigDoc(d); err == nil || !strings.Contains(err.Error(), "logRotateDays") {
			t.Fatalf("validateConfigDoc(%d) 应报错，得到 %v", bad, err)
		}
	}

	// 界面保存：合法值落盘并立即生效；非法值 400 且文件不变
	cfgPath := testEnv(t, "tok-cfg")
	if w := postConfig(t, "tok-cfg", `{"logRotateDays":14}`); w.Code != http.StatusOK {
		t.Fatalf("保存 logRotateDays=14 应 200，得到 %d：%s", w.Code, w.Body.String())
	}
	doc, _, err := readConfigDoc(cfgPath)
	if err != nil || doc.LogRotateDays != 14 {
		t.Fatalf("文件应写入 14：doc=%+v err=%v", doc, err)
	}
	if live := liveNow(); live.logRotateDays != 14 {
		t.Fatalf("保存后应立刻生效，得到 %d", live.logRotateDays)
	}
	before := fileMD5(t, cfgPath)
	if w := postConfig(t, "tok-cfg", `{"logRotateDays":31}`); w.Code != http.StatusBadRequest {
		t.Fatalf("非法 logRotateDays 应 400，得到 %d：%s", w.Code, w.Body.String())
	}
	if after := fileMD5(t, cfgPath); after != before {
		t.Fatalf("校验失败不得改文件：%s != %s", before, after)
	}
}

// 下载接口：未登录 403（同现有 API）；登录后返回近 30 天明文 + 归档合并 zip；旧文件与无关文件不打包。
func TestLogsDownloadEndpoint(t *testing.T) {
	testEnv(t, "tok-dl")
	dir := logsDir()
	today := logDay(time.Now())
	recent := today.AddDate(0, 0, -5)
	old := today.AddDate(0, 0, -40)
	writeTestLog(t, dir, dailyLogName(today), "today\n")
	writeTestLog(t, dir, dailyLogName(recent), "recent\n")
	writeTestLog(t, dir, dailyLogName(old), "too-old\n")
	writeTestLog(t, dir, "secret.txt", "do-not-package\n")

	// 归档：包含一条 30 天内、一条 30 天外的明文；下载时只带出近 30 天的那条
	archDir := filepath.Join(dir, actionLogArchiveDir)
	if err := os.MkdirAll(archDir, 0o700); err != nil {
		t.Fatal(err)
	}
	archPath := filepath.Join(archDir, "actions-"+today.Format("2006-01")+".zip")
	af, err := os.Create(archPath)
	if err != nil {
		t.Fatal(err)
	}
	azw := zip.NewWriter(af)
	for _, name := range []string{dailyLogName(today.AddDate(0, 0, -3)), dailyLogName(old)} {
		w, err := azw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = w.Write([]byte("archived-" + name + "\n"))
	}
	if err := azw.Close(); err != nil {
		t.Fatal(err)
	}
	_ = af.Close()

	// 未鉴权：403 + token 无效（同现有 API 语义）
	unauth := httptest.NewRequest(http.MethodGet, "/api/logs/download", nil)
	w := doReq(newMux(), unauth)
	if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "token 无效") {
		t.Fatalf("未鉴权应 403 token 无效，得到 %d：%s", w.Code, w.Body.String())
	}

	// 非 GET：405
	post := httptest.NewRequest(http.MethodPost, "/api/logs/download", nil)
	post.Header.Set("X-Token", "tok-dl")
	if w := doReq(newMux(), post); w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("非 GET 应 405，得到 %d", w.Code)
	}

	req := httptest.NewRequest(http.MethodGet, "/api/logs/download", nil)
	req.Header.Set("X-Token", "tok-dl")
	w = doReq(newMux(), req)
	if w.Code != http.StatusOK {
		t.Fatalf("下载应 200，得到 %d：%s", w.Code, w.Body.String())
	}
	if ct := w.Header().Get("Content-Type"); ct != "application/zip" {
		t.Fatalf("Content-Type 应为 application/zip，得到 %q", ct)
	}
	if cd := w.Header().Get("Content-Disposition"); !strings.Contains(cd, "qbitfm-logs-"+time.Now().Format("20060102")+".zip") {
		t.Fatalf("Content-Disposition 应带 qbitfm-logs-YYYYMMDD.zip，得到 %q", cd)
	}
	zr, err := zip.NewReader(bytes.NewReader(w.Body.Bytes()), int64(w.Body.Len()))
	if err != nil {
		t.Fatalf("响应不是合法 zip：%v", err)
	}
	names := map[string]bool{}
	for _, f := range zr.File {
		names[f.Name] = true
	}
	if !names[dailyLogName(today)] || !names[dailyLogName(recent)] {
		t.Fatalf("应包含近 30 天明文：%v", names)
	}
	if !names["archive/"+dailyLogName(today.AddDate(0, 0, -3))] {
		t.Fatalf("应包含归档内近 30 天的明文：%v", names)
	}
	for bad := range map[string]bool{dailyLogName(old): true, "archive/" + dailyLogName(old): true, "secret.txt": true} {
		if names[bad] {
			t.Fatalf("不应包含旧文件或无关文件 %q：%v", bad, names)
		}
	}
}

// 文件名严格解析：只认 actions-YYYY-MM-DD.jsonl / actions-YYYY-MM.zip。
func TestLogNameParsing(t *testing.T) {
	if _, ok := parseActionLogName("actions-2026-12-15.jsonl"); !ok {
		t.Fatal("应识别合法日文件名")
	}
	for _, bad := range []string{"actions-2026-12-15.txt", "actions-2026-1-5.jsonl", "actions-2026-12-15.jsonl.bak", "../actions-2026-12-15.jsonl", "secret"} {
		if _, ok := parseActionLogName(bad); ok {
			t.Fatalf("不应识别 %q", bad)
		}
	}
	if _, ok := parseArchiveName("actions-2026-12.zip"); !ok {
		t.Fatal("应识别合法月归档名")
	}
	for _, bad := range []string{"actions-2026-12.7z", "actions-2026-1.zip", "x/actions-2026-12.zip"} {
		if _, ok := parseArchiveName(bad); ok {
			t.Fatalf("不应识别 %q", bad)
		}
	}
}

func TestLogsListAndDownloadWindows(t *testing.T) {
	testEnv(t, "tok-w")
	dir := logsDir()
	today := logDay(time.Now())
	now := time.Now()
	line := func(action, hash string, ts time.Time) string {
		b, _ := json.Marshal(actionLogEntry{Time: ts.Format(time.RFC3339), Action: action, Hash: hash, Name: "n-" + hash, OK: true})
		return string(b) + "\n"
	}
	writeTestLog(t, dir, dailyLogName(today), line("delete", "h1", now)+"not-json\n"+line("fill", "h2", now))
	writeTestLog(t, dir, dailyLogName(today.AddDate(0, 0, -10)), line("pause", "h3", now.AddDate(0, 0, -10)))
	writeTestLog(t, dir, dailyLogName(today.AddDate(0, 0, -20)), line("resume", "h4", now.AddDate(0, 0, -20)))

	// 未鉴权 403
	req := httptest.NewRequest(http.MethodGet, "/api/logs", nil)
	if w := doReq(newMux(), req); w.Code != http.StatusForbidden {
		t.Fatalf("未鉴权应 403，得到 %d", w.Code)
	}

	get := func(path string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, path, nil)
		r.Header.Set("X-Token", "tok-w")
		return doReq(newMux(), r)
	}
	// 默认 7 天：只有今天的 2 条，坏行被跳过
	w := get("/api/logs")
	if w.Code != http.StatusOK {
		t.Fatalf("/api/logs 应 200，得到 %d：%s", w.Code, w.Body.String())
	}
	var entries []actionLogEntry
	if err := json.Unmarshal(w.Body.Bytes(), &entries); err != nil {
		t.Fatalf("响应不是 JSON 数组：%v", err)
	}
	if len(entries) != 2 {
		t.Fatalf("默认 7 天应有 2 条，得到 %d：%+v", len(entries), entries)
	}

	// 15 天含 10 天前，30 天含 20 天前；31 天非法 400
	if n := len(loadActionLogEntries(now, 15)); n != 3 {
		t.Fatalf("15 天应有 3 条，得到 %d", n)
	}
	if n := len(loadActionLogEntries(now, 30)); n != 4 {
		t.Fatalf("30 天应有 4 条，得到 %d", n)
	}
	if w := get("/api/logs?days=31"); w.Code != http.StatusBadRequest {
		t.Fatalf("days=31 应 400，得到 %d", w.Code)
	}
	if w := get("/api/logs/download?days=2"); w.Code != http.StatusBadRequest {
		t.Fatalf("download days=2 应 400，得到 %d", w.Code)
	}

	// 下载 1 天只含今天；15 天含 10 天前；30 天含 20 天前
	zipNames := func(days string) map[string]bool {
		w := get("/api/logs/download?days=" + days)
		if w.Code != http.StatusOK {
			t.Fatalf("download days=%s 应 200，得到 %d：%s", days, w.Code, w.Body.String())
		}
		zr, err := zip.NewReader(bytes.NewReader(w.Body.Bytes()), int64(w.Body.Len()))
		if err != nil {
			t.Fatalf("响应不是合法 zip：%v", err)
		}
		m := map[string]bool{}
		for _, f := range zr.File {
			m[f.Name] = true
		}
		return m
	}
	m1 := zipNames("1")
	if !m1[dailyLogName(today)] || m1[dailyLogName(today.AddDate(0, 0, -10))] {
		t.Fatalf("1 天窗口不对：%v", m1)
	}
	m15 := zipNames("15")
	if !m15[dailyLogName(today)] || !m15[dailyLogName(today.AddDate(0, 0, -10))] || m15[dailyLogName(today.AddDate(0, 0, -20))] {
		t.Fatalf("15 天窗口不对：%v", m15)
	}
	m30 := zipNames("30")
	if !m30[dailyLogName(today.AddDate(0, 0, -20))] {
		t.Fatalf("30 天窗口应含 20 天前：%v", m30)
	}
}
