package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func withFakeQbit(t *testing.T, h http.HandlerFunc) {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	connMu.Lock()
	cfg.qbit = srv.URL
	cfg.user = ""
	cfg.pass = ""
	cfg.pathMap = map[string]string{}
	connMu.Unlock()
	clientMu.Lock()
	oldClient := qbitClient
	qbitClient = newQbitClient()
	clientMu.Unlock()
	t.Cleanup(func() {
		clientMu.Lock()
		qbitClient = oldClient
		clientMu.Unlock()
	})
}

func writeSizedFile(t *testing.T, path string, n int) {
	t.Helper()
	if err := os.WriteFile(path, bytes.Repeat([]byte("x"), n), 0o600); err != nil {
		t.Fatal(err)
	}
}

// 大小异常：只在 progress >= 0.999 的种子上比较「已存在文件」；
// 大小不一致计入 sizeMismatchCount/Files，缺失仍按原逻辑；不改变 severity。
func TestSizeMismatchDetection(t *testing.T) {
	testEnv(t, "tok-size")
	root := t.TempDir()
	// A：进度 1.0，大小一致
	writeSizedFile(t, filepath.Join(root, "a.bin"), 10)
	// B：进度 1.0，b1 大小不一致（磁盘 7 / 期望 100），b2 缺失，b3 一致
	writeSizedFile(t, filepath.Join(root, "b1.bin"), 7)
	writeSizedFile(t, filepath.Join(root, "b3.bin"), 5)
	// C：未下完（progress 0.5），大小不一致也不比较
	writeSizedFile(t, filepath.Join(root, "c.bin"), 7)
	// D：进度 0.998 < 0.999，不比较
	writeSizedFile(t, filepath.Join(root, "d.bin"), 7)
	// E：进度正好 0.999，比较（边界）
	writeSizedFile(t, filepath.Join(root, "e.bin"), 7)

	torrents := []map[string]any{
		{"hash": "aaaa1111", "name": "A", "state": "stalledUP", "progress": 1.0, "size": 10, "save_path": root, "category": "c", "tags": ""},
		{"hash": "bbbb2222", "name": "B", "state": "stalledUP", "progress": 1.0, "size": 155, "save_path": root, "category": "c", "tags": ""},
		{"hash": "cccc3333", "name": "C", "state": "downloading", "progress": 0.5, "size": 100, "save_path": root, "category": "c", "tags": ""},
		{"hash": "dddd4444", "name": "D", "state": "downloading", "progress": 0.998, "size": 100, "save_path": root, "category": "c", "tags": ""},
		{"hash": "eeee5555", "name": "E", "state": "stalledUP", "progress": 0.999, "size": 100, "save_path": root, "category": "c", "tags": ""},
	}
	files := map[string][]map[string]any{
		"aaaa1111": {{"name": "a.bin", "size": 10, "progress": 1.0, "priority": 1}},
		"bbbb2222": {
			{"name": "b1.bin", "size": 100, "progress": 1.0, "priority": 1},
			{"name": "b2.bin", "size": 50, "progress": 1.0, "priority": 1},
			{"name": "b3.bin", "size": 5, "progress": 1.0, "priority": 1},
		},
		"cccc3333": {{"name": "c.bin", "size": 100, "progress": 0.5, "priority": 1}},
		"dddd4444": {{"name": "d.bin", "size": 100, "progress": 0.998, "priority": 1}},
		"eeee5555": {{"name": "e.bin", "size": 100, "progress": 0.999, "priority": 1}},
	}
	withFakeQbit(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v2/torrents/info":
			_ = json.NewEncoder(w).Encode(torrents)
		case "/api/v2/torrents/files":
			_ = json.NewEncoder(w).Encode(files[r.URL.Query().Get("hash")])
		default:
			http.NotFound(w, r)
		}
	})

	rep := buildReport(context.Background())
	if rep.Error != "" {
		t.Fatalf("巡检失败：%s", rep.Error)
	}
	byHash := map[string]item{}
	for _, it := range rep.Items {
		byHash[it.Hash] = it
	}

	a := byHash["aaaa1111"]
	if a.SizeMismatchCount != 0 || len(a.SizeMismatchFiles) != 0 || a.MissingCount != 0 || a.Severity != "ok" {
		t.Fatalf("大小一致不应报异常：%+v", a)
	}

	b := byHash["bbbb2222"]
	if b.SizeMismatchCount != 1 || len(b.SizeMismatchFiles) != 1 {
		t.Fatalf("B 应有 1 个大小异常：%+v", b)
	}
	sf := b.SizeMismatchFiles[0]
	if sf.Path != filepath.Join(root, "b1.bin") || sf.ExpectedSize != 100 || sf.ActualSize != 7 {
		t.Fatalf("大小异常明细不对：%+v", sf)
	}
	if b.MissingCount != 1 || b.MissingBytes != 50 || b.Severity != "partial" {
		t.Fatalf("大小异常不应改变缺失统计与 severity：%+v", b)
	}

	c := byHash["cccc3333"]
	if c.SizeMismatchCount != 0 || len(c.SizeMismatchFiles) != 0 {
		t.Fatalf("未下完种子不应比较大小：%+v", c)
	}
	d := byHash["dddd4444"]
	if d.SizeMismatchCount != 0 {
		t.Fatalf("进度 < 0.999 不应比较大小：%+v", d)
	}
	e := byHash["eeee5555"]
	if e.SizeMismatchCount != 1 || len(e.SizeMismatchFiles) != 1 {
		t.Fatalf("进度 0.999 应比较大小：%+v", e)
	}
	if e.Severity != "ok" {
		t.Fatalf("大小异常只是附加警示，severity 应仍为 ok：%+v", e)
	}

	// JSON 字段名（驼峰）与前端约定一致
	bj, err := json.Marshal(e)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{`"sizeMismatchCount"`, `"sizeMismatchFiles"`, `"path"`, `"expectedSize"`, `"actualSize"`} {
		if !strings.Contains(string(bj), key) {
			t.Fatalf("JSON 缺少字段 %s：%s", key, string(bj))
		}
	}
}
