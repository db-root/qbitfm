package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

var tokenHexRe = regexp.MustCompile("^[0-9a-f]{32}$")

// 显式 TOKEN 永远优先，而且不会被写进任何文件（避免把用户设的密钥落盘）。
func TestResolveTokenExplicitWins(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "qbitfm.json")
	tok, src := resolveToken("  my-fixed-token  ", cfgPath)
	if tok != "my-fixed-token" {
		t.Fatalf("显式 token 应原样生效，得到 %q", tok)
	}
	if src != "env" {
		t.Fatalf("来源应为 env，得到 %q", src)
	}
	if _, err := os.Stat(filepath.Join(dir, tokenFileName)); !os.IsNotExist(err) {
		t.Fatalf("显式 token 不应落盘，err=%v", err)
	}
}

// 留空时生成 32 位十六进制、0600 落盘，并在下次启动复用同一个（书签不失效）。
func TestResolveTokenGeneratesAndPersists(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "qbitfm.json")
	tok, src := resolveToken("", cfgPath)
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
	again, src2 := resolveToken("", cfgPath)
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
	tok, src := resolveToken("", cfgPath)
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
	tok, src := resolveToken("", cfgPath)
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

// 令牌与连接配置文件同目录：/config/qbitfm.json → /config/token。
func TestTokenFilePath(t *testing.T) {
	if got := tokenFilePath("/config/qbitfm.json"); got != "/config/token" {
		t.Fatalf("容器内路径应为 /config/token，得到 %q", got)
	}
	if got := tokenFilePath("qbitfm.json"); got != "token" {
		t.Fatalf("无目录时应在当前目录，得到 %q", got)
	}
}
