package main

import (
	"archive/zip"
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// ---------------- 操作日志：JSONL + 7 天轮换压缩 + 30 天保留 ----------------
//
// 设计要点（2026-12-15 甲方规格）：
//   - 只记录写操作：delete / recheck / fill / pause / resume；不记录读请求（登录、查询、巡检）。
//   - 每条一行 JSON：时间（RFC3339，带时区）/ action / 种子 hash 与名称 / 结果（ok + error 摘要）。
//   - 绝不记录令牌、qbit 密码、Cookie 等敏感值：只写上面这些字段，错误文案再兜底脱敏。
//   - 目录固定为 <配置目录>/logs/；当天文件 actions-YYYY-MM-DD.jsonl。
//   - 明文超过 logRotateDays（默认 7）天后，按自然月合并进 archive/actions-YYYY-MM.zip
//     （zip 内保留原文件名），成功后删除明文；总保留 30 天，更早的日志/归档直接删除。
//   - 日志目录不可写不影响主功能：写日志失败静默忽略，仅启动时打印一次警告。

const (
	defaultLogRotateDays = 7
	maxLogRotateDays     = 30
	logRetentionDays     = 30

	actionLogPrefix      = "actions-"
	actionLogDailySuffix = ".jsonl"
	actionLogZipSuffix   = ".zip"
	actionLogArchiveDir  = "archive"
	actionLogDateFormat  = "2006-01-02"
	actionLogMonthFormat = "2006-01"
	maxLogErrorRunes     = 300
)

// actionLogEntry 是 JSONL 的一行。字段保持精简，绝不加入请求头/表单/密码等原始内容。
type actionLogEntry struct {
	Time   string `json:"time"`
	Action string `json:"action"`
	Hash   string `json:"hash"`
	Name   string `json:"name,omitempty"`
	OK     bool   `json:"ok"`
	Error  string `json:"error,omitempty"`
}

// actionLogMu 串行化「追加日志 + 轮换压缩」，避免并发写与 zip 重写互相踩踏。
var actionLogMu sync.Mutex

var (
	logCookieRe = regexp.MustCompile(`(?i)(cookie\s*:\s*)[^\r\n]+`)
	logKVRe     = regexp.MustCompile(`(?i)\b(SID|token|password|passwd|qbitpass)=([^&\s;]+)`)
)

// normalizedLogRotateDays 把非法/未设置的 0 值归一到默认值，供运行态读取与写盘统一使用。
func normalizedLogRotateDays(v int) int {
	if v < 1 || v > maxLogRotateDays {
		return defaultLogRotateDays
	}
	return v
}

// logRotateDaysNow 读取当前生效的轮换天数（读锁保护，允许运行中改配置）。
func logRotateDaysNow() int {
	connMu.RLock()
	v := cfg.logRotateDays
	connMu.RUnlock()
	return normalizedLogRotateDays(v)
}

// logsDir 返回操作日志目录：与配置文件同目录的 logs/（Docker 下即 /config/logs）。
// 没有配置文件路径（极少见，只会在测试里）时返回空串，调用方跳过日志。
func logsDir() string {
	connMu.RLock()
	f := cfg.configFile
	connMu.RUnlock()
	f = strings.TrimSpace(f)
	if f == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(f), "logs")
}

func logDay(t time.Time) time.Time {
	t = t.Local()
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.Local)
}

func dailyLogName(day time.Time) string {
	return actionLogPrefix + day.Format(actionLogDateFormat) + actionLogDailySuffix
}

func archiveLogName(day time.Time) string {
	return actionLogPrefix + day.Format(actionLogMonthFormat) + actionLogZipSuffix
}

// parseActionLogName 只认严格的 actions-YYYY-MM-DD.jsonl（长度与回写格式都校验），
// 其它文件一律不动也不打进下载包，避免误删/越权打包。
func parseActionLogName(name string) (time.Time, bool) {
	if !strings.HasPrefix(name, actionLogPrefix) || !strings.HasSuffix(name, actionLogDailySuffix) {
		return time.Time{}, false
	}
	datePart := strings.TrimSuffix(strings.TrimPrefix(name, actionLogPrefix), actionLogDailySuffix)
	if len(datePart) != len(actionLogDateFormat) {
		return time.Time{}, false
	}
	d, err := time.ParseInLocation(actionLogDateFormat, datePart, time.Local)
	if err != nil || d.Format(actionLogDateFormat) != datePart {
		return time.Time{}, false
	}
	return d, true
}

// parseArchiveName 只认严格的 actions-YYYY-MM.zip。
func parseArchiveName(name string) (time.Time, bool) {
	if !strings.HasPrefix(name, actionLogPrefix) || !strings.HasSuffix(name, actionLogZipSuffix) {
		return time.Time{}, false
	}
	monthPart := strings.TrimSuffix(strings.TrimPrefix(name, actionLogPrefix), actionLogZipSuffix)
	if len(monthPart) != len(actionLogMonthFormat) {
		return time.Time{}, false
	}
	m, err := time.ParseInLocation(actionLogMonthFormat, monthPart, time.Local)
	if err != nil || m.Format(actionLogMonthFormat) != monthPart {
		return time.Time{}, false
	}
	return m, true
}

// redactLogError 把错误文案压成安全摘要：脱敏令牌/qbit 密码/常见 Cookie 与 token= 形式，
// 去换行并截断。错误文案只用于失败诊断，绝不包含请求表单或响应体。
func redactLogError(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	tok := currentToken()
	_, _, pass, _ := connNow()
	for _, secret := range []string{tok, pass} {
		if secret != "" {
			s = strings.ReplaceAll(s, secret, "***")
		}
	}
	s = logCookieRe.ReplaceAllString(s, "${1}***")
	s = logKVRe.ReplaceAllString(s, "${1}=***")
	s = strings.NewReplacer("\r", " ", "\n", " ").Replace(s)
	s = strings.TrimSpace(s)
	if utf8.RuneCountInString(s) > maxLogErrorRunes {
		r := []rune(s)
		s = string(r[:maxLogErrorRunes]) + "…"
	}
	return s
}

// cachedTorrentName 从当前巡检缓存里找种子名（不额外请求 qbit，也不触发扫描）。
func cachedTorrentName(hash string) string {
	// 巡检进行中会长时间持有 cacheMu：拿不到锁就直接不带名字，绝不让写操作的响应被巡检拖住。
	if !cacheMu.TryLock() {
		return ""
	}
	defer cacheMu.Unlock()
	if cacheRep == nil {
		return ""
	}
	for _, it := range cacheRep.Items {
		if strings.EqualFold(it.Hash, hash) {
			return it.Name
		}
	}
	return ""
}

// appendActionLog 追加一组日志到当天的 actions-YYYY-MM-DD.jsonl，随后顺手做一次幂等轮换。
// 任何错误都静默忽略：日志写不进去不能影响主功能与写操作的结果。
func appendActionLog(entries []actionLogEntry) {
	appendActionLogAt(entries, time.Now())
}

// appendActionLogAt 与 appendActionLog 相同，但显式指定时间（单测用来验证按天滚动）。
func appendActionLogAt(entries []actionLogEntry, now time.Time) {
	if len(entries) == 0 {
		return
	}
	dir := logsDir()
	if dir == "" {
		return
	}
	actionLogMu.Lock()
	defer actionLogMu.Unlock()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return
	}
	path := filepath.Join(dir, dailyLogName(now))
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return
	}
	w := bufio.NewWriter(f)
	ts := now.Format(time.RFC3339)
	for i := range entries {
		if entries[i].Time == "" {
			entries[i].Time = ts
		}
		b, err := json.Marshal(entries[i])
		if err != nil {
			continue
		}
		if _, err := w.Write(b); err != nil {
			break
		}
		if err := w.WriteByte('\n'); err != nil {
			break
		}
	}
	_ = w.Flush()
	_ = f.Close()
	// 写日志时顺手检查：幂等，无需全局计时器也不会重复压缩（已压缩的明文已删除）。
	_ = rotateLocked(dir, now)
}

// logTorrentAction 记录一次批量/单个写操作的结果（同一错误摘要应用到本次涉及的每个 hash）。
func logTorrentAction(action string, hashes []string, err error) {
	if len(hashes) == 0 {
		return
	}
	ok := err == nil
	errText := ""
	if err != nil {
		errText = redactLogError(err.Error())
	}
	entries := make([]actionLogEntry, 0, len(hashes))
	for _, h := range hashes {
		h = strings.TrimSpace(h)
		if h == "" {
			continue
		}
		entries = append(entries, actionLogEntry{
			Action: action,
			Hash:   h,
			Name:   cachedTorrentName(h),
			OK:     ok,
			Error:  errText,
		})
	}
	appendActionLog(entries)
}

// logFillResults 逐条记录 fill 的结果（不同种子可能部分失败）。
func logFillResults(results []fillResult) {
	entries := make([]actionLogEntry, 0, len(results))
	for _, res := range results {
		ok := res.Error == ""
		entries = append(entries, actionLogEntry{
			Action: "fill",
			Hash:   res.Hash,
			Name:   cachedTorrentName(res.Hash),
			OK:     ok,
			Error:  redactLogError(res.Error),
		})
	}
	appendActionLog(entries)
}

func splitHashList(raw string) []string {
	out := make([]string, 0, 4)
	for _, h := range strings.Split(raw, "|") {
		if h = strings.TrimSpace(h); h != "" {
			out = append(out, h)
		}
	}
	return out
}

// actionOfEndpoint 把 qbit 写接口映射成日志里的动作名。
func actionOfEndpoint(endpoint string) string {
	switch endpoint {
	case "/api/v2/torrents/delete":
		return "delete"
	case "/api/v2/torrents/recheck":
		return "recheck"
	case "/api/v2/torrents/stop":
		return "pause"
	case "/api/v2/torrents/start":
		return "resume"
	}
	return "unknown"
}

// rotateActionLogs 对外入口：按当前时间执行一次轮换（启动时 / 每小时定时调用）。
func rotateActionLogs(now time.Time) error {
	dir := logsDir()
	if dir == "" {
		return nil
	}
	actionLogMu.Lock()
	defer actionLogMu.Unlock()
	return rotateLocked(dir, now)
}

// rotateLocked 幂等轮换：
//  1. 明文文件日期 < today-30：直接删除（总保留 30 天）。
//  2. 明文文件日期 <= today-logRotateDays：合并进当月 archive/actions-YYYY-MM.zip 后删明文。
//     例：rotateDays=7、今天 12-15 → 保留 12-09..12-15 共 7 天明文，12-08 及更早压缩。
//  3. 归档文件的月份最后一天 < today-30：删除整个归档。
func rotateLocked(dir string, now time.Time) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	today := logDay(now)
	rotateDays := logRotateDaysNow()
	cutoffRotate := today.AddDate(0, 0, -rotateDays)
	cutoffKeep := today.AddDate(0, 0, -logRetentionDays)
	archiveDir := filepath.Join(dir, actionLogArchiveDir)

	var firstErr error
	note := func(err error) {
		if err != nil && firstErr == nil {
			firstErr = err
		}
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		d, ok := parseActionLogName(e.Name())
		if !ok {
			continue
		}
		p := filepath.Join(dir, e.Name())
		if d.Before(cutoffKeep) {
			note(os.Remove(p))
			continue
		}
		if !d.After(cutoffRotate) {
			if err := compressLogToArchive(p, e.Name(), d, archiveDir); err != nil {
				note(err)
			}
		}
	}

	if ents, err := os.ReadDir(archiveDir); err == nil {
		for _, e := range ents {
			if e.IsDir() {
				continue
			}
			m, ok := parseArchiveName(e.Name())
			if !ok {
				continue
			}
			monthEnd := time.Date(m.Year(), m.Month()+1, 0, 0, 0, 0, 0, time.Local)
			if monthEnd.Before(cutoffKeep) {
				note(os.Remove(filepath.Join(archiveDir, e.Name())))
			}
		}
	}
	return firstErr
}

// compressLogToArchive 把一个明文日志文件加入当月 zip（保留已有条目、替换同名条目），
// 写临时文件后 rename 原子落盘，成功后才删除明文。任一步失败都会保留明文等下次重试。
func compressLogToArchive(src, name string, day time.Time, archiveDir string) error {
	data, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	mod := time.Now()
	if fi, err := os.Stat(src); err == nil {
		mod = fi.ModTime()
	}
	if err := os.MkdirAll(archiveDir, 0o700); err != nil {
		return err
	}
	zipPath := filepath.Join(archiveDir, archiveLogName(day))

	var existing []byte
	if b, err := os.ReadFile(zipPath); err == nil {
		existing = b
	}
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	if len(existing) > 0 {
		zr, err := zip.NewReader(bytes.NewReader(existing), int64(len(existing)))
		if err != nil {
			return fmt.Errorf("已有归档 %s 无法读取：%w", zipPath, err)
		}
		for _, f := range zr.File {
			if f.FileInfo().IsDir() || f.Name == name {
				continue
			}
			rc, err := f.Open()
			if err != nil {
				return err
			}
			hdr := &zip.FileHeader{Name: f.Name, Method: zip.Deflate, Modified: f.Modified}
			w, err := zw.CreateHeader(hdr)
			if err != nil {
				rc.Close()
				return err
			}
			_, err = io.Copy(w, rc)
			rc.Close()
			if err != nil {
				return err
			}
		}
	}
	hdr := &zip.FileHeader{Name: name, Method: zip.Deflate, Modified: mod}
	w, err := zw.CreateHeader(hdr)
	if err != nil {
		return err
	}
	if _, err := w.Write(data); err != nil {
		return err
	}
	if err := zw.Close(); err != nil {
		return err
	}
	tmp := zipPath + ".tmp"
	if err := writeFileMode0600(tmp, buf.Bytes()); err != nil {
		return err
	}
	if err := os.Rename(tmp, zipPath); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Remove(src)
}

func writeFileMode0600(path string, b []byte) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(b); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

// initActionLogs 启动时调用：创建日志目录并做一次轮换；不可写只打启动警告，不影响服务。
func initActionLogs() {
	dir := logsDir()
	if dir == "" {
		return
	}
	if err := rotateActionLogs(time.Now()); err != nil {
		log.Printf("警告：操作日志目录 %s 不可写或轮换失败（%v）：本次运行不记录操作日志，不影响其他功能", dir, err)
		return
	}
	// 目录已存在但不允许写（例如只读挂载了已有目录）时 MkdirAll 不会报错，
	// 这里实际写一个探针文件确认可写，启动日志才不会「假装正常」。
	f, err := os.CreateTemp(dir, ".write-probe-*")
	if err != nil {
		log.Printf("警告：操作日志目录 %s 不可写（%v）：本次运行不记录操作日志，不影响其他功能", dir, err)
		return
	}
	name := f.Name()
	_ = f.Close()
	_ = os.Remove(name)
}

// startActionLogRotator 启动每小时一次的轮换；重复跑幂等。
func startActionLogRotator() {
	go func() {
		t := time.NewTicker(time.Hour)
		defer t.Stop()
		for range t.C {
			_ = rotateActionLogs(time.Now())
		}
	}()
}

// ---------------- 查询 / 下载：GET /api/logs 与 GET /api/logs/download ----------------
//
// 只在 logs/ 目录与 archive/ 子目录里按严格文件名规则挑选「近 30 天」的文件，
// 合并成一个 zip 返回；不打开任何用户传入的路径，杜绝越权读取/路径穿越。
// logWindowCutoff 返回近 days 天的时间窗起点（含当天，即 days=1 只含今天）。
func logWindowCutoff(now time.Time, days int) time.Time {
	if days < 1 {
		days = 1
	}
	return logDay(now).AddDate(0, 0, -(days - 1))
}

// loadActionLogEntries 读出最近 days 天（含当天）的日志条目：明文日志与按月归档里
// 落在时间窗内的文件都读取；坏行（非法 JSON / 时间无法解析）直接跳过不报错。
// 结果按时间升序（同一时间保持文件/行顺序）。
func loadActionLogEntries(now time.Time, days int) []actionLogEntry {
	out := make([]actionLogEntry, 0, 64)
	dir := logsDir()
	if dir == "" {
		return out
	}
	cutoff := logWindowCutoff(now, days)
	seenFiles := map[string]bool{}

	readFile := func(name string, data []byte) {
		for _, line := range strings.Split(string(data), "\n") {
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			var e actionLogEntry
			if err := json.Unmarshal([]byte(line), &e); err != nil {
				continue
			}
			t, err := time.Parse(time.RFC3339, e.Time)
			if err != nil || t.Before(cutoff) {
				continue
			}
			out = append(out, e)
		}
	}

	if entries, err := os.ReadDir(dir); err == nil {
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			d, ok := parseActionLogName(e.Name())
			if !ok || d.Before(cutoff) {
				continue
			}
			data, err := os.ReadFile(filepath.Join(dir, e.Name()))
			if err != nil {
				continue
			}
			seenFiles[e.Name()] = true
			readFile(e.Name(), data)
		}
	}
	archiveDir := filepath.Join(dir, actionLogArchiveDir)
	if entries, err := os.ReadDir(archiveDir); err == nil {
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			if _, ok := parseArchiveName(e.Name()); ok {
				names = append(names, e.Name())
			}
		}
		sort.Strings(names)
		for _, an := range names {
			zr, err := zip.OpenReader(filepath.Join(archiveDir, an))
			if err != nil {
				continue
			}
			for _, f := range zr.File {
				if f.FileInfo().IsDir() {
					continue
				}
				base := filepath.Base(f.Name)
				d, ok := parseActionLogName(base)
				if !ok || d.Before(cutoff) || seenFiles[base] {
					continue
				}
				rc, err := f.Open()
				if err != nil {
					continue
				}
				data, rerr := io.ReadAll(rc)
				rc.Close()
				if rerr != nil {
					continue
				}
				seenFiles[base] = true
				readFile(base, data)
			}
			_ = zr.Close()
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		ti, ei := time.Parse(time.RFC3339, out[i].Time)
		tj, ej := time.Parse(time.RFC3339, out[j].Time)
		if ei != nil || ej != nil {
			return false
		}
		return ti.Before(tj)
	})
	return out
}

// readLogDaysParam 解析 days 查询参数：缺省用 def；allowed 为 nil 时允许 1..30，
// 否则只允许 allowed 列表里的值。非法值返回错误（调用方应 400）。
func readLogDaysParam(r *http.Request, def int, allowed []int) (int, error) {
	raw := strings.TrimSpace(r.URL.Query().Get("days"))
	if raw == "" {
		return def, nil
	}
	v, err := strconv.Atoi(raw)
	if err != nil {
		return 0, fmt.Errorf("days 参数非法：%q", raw)
	}
	if allowed == nil {
		if v < 1 || v > logRetentionDays {
			return 0, fmt.Errorf("days 需在 1..%d 之间", logRetentionDays)
		}
		return v, nil
	}
	for _, a := range allowed {
		if v == a {
			return v, nil
		}
	}
	parts := make([]string, 0, len(allowed))
	for _, a := range allowed {
		parts = append(parts, strconv.Itoa(a))
	}
	return 0, fmt.Errorf("days 只允许 %s", strings.Join(parts, "、"))
}

// handleLogsList 返回最近 days 天（默认 7）解析后的日志条目数组；坏行跳过不 500。
func handleLogsList(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "GET only"})
		return
	}
	days, err := readLogDaysParam(r, 7, nil)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	entries := loadActionLogEntries(time.Now(), days)
	writeJSON(w, http.StatusOK, entries)
}

func buildLogsZip(now time.Time, days int) ([]byte, error) {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	seen := map[string]bool{}
	dir := logsDir()
	if dir != "" {
		cutoff := logWindowCutoff(now, days)
		if entries, err := os.ReadDir(dir); err == nil {
			for _, e := range entries {
				if e.IsDir() {
					continue
				}
				d, ok := parseActionLogName(e.Name())
				if !ok || d.Before(cutoff) {
					continue
				}
				data, err := os.ReadFile(filepath.Join(dir, e.Name()))
				if err != nil {
					continue
				}
				mod := now
				if fi, err := e.Info(); err == nil {
					mod = fi.ModTime()
				}
				if err := addZipFile(zw, e.Name(), data, mod); err == nil {
					seen[e.Name()] = true
				}
			}
		}
		archiveDir := filepath.Join(dir, actionLogArchiveDir)
		if entries, err := os.ReadDir(archiveDir); err == nil {
			names := make([]string, 0, len(entries))
			for _, e := range entries {
				if e.IsDir() {
					continue
				}
				if _, ok := parseArchiveName(e.Name()); ok {
					names = append(names, e.Name())
				}
			}
			sort.Strings(names)
			for _, an := range names {
				zr, err := zip.OpenReader(filepath.Join(archiveDir, an))
				if err != nil {
					continue
				}
				for _, f := range zr.File {
					if f.FileInfo().IsDir() {
						continue
					}
					base := filepath.Base(f.Name)
					d, ok := parseActionLogName(base)
					if !ok || d.Before(cutoff) {
						continue
					}
					outName := "archive/" + base
					if seen[base] || seen[outName] {
						continue
					}
					rc, err := f.Open()
					if err != nil {
						continue
					}
					data, rerr := io.ReadAll(rc)
					rc.Close()
					if rerr != nil {
						continue
					}
					if err := addZipFile(zw, outName, data, f.Modified); err == nil {
						seen[outName] = true
					}
				}
				_ = zr.Close()
			}
		}
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func addZipFile(zw *zip.Writer, name string, data []byte, mod time.Time) error {
	hdr := &zip.FileHeader{Name: name, Method: zip.Deflate, Modified: mod}
	w, err := zw.CreateHeader(hdr)
	if err != nil {
		return err
	}
	_, err = w.Write(data)
	return err
}

func handleLogsDownload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "GET only"})
		return
	}
	// 统一校验：仅允许 1 / 15 / 30；不传默认 30（兼容旧的无参下载链接）。
	days, err := readLogDaysParam(r, logRetentionDays, []int{1, 15, 30})
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	now := time.Now()
	data, err := buildLogsZip(now, days)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "打包日志失败：" + err.Error()})
		return
	}
	name := "qbitfm-logs-" + now.Format("20060102") + ".zip"
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Length", fmt.Sprintf("%d", len(data)))
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return
	}
	_, _ = w.Write(data)
}
