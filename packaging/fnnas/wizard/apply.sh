#!/bin/sh
# qbitfm · 把安装向导的答案写进配置
#
# 安装器把表单值以环境变量传入：
#   QBITFM_QBIT_URL    qBittorrent WebUI 地址，例如 http://127.0.0.1:10001
#   QBITFM_QBIT_USER   可选：WebUI 用户名（留空 = 按 IP 白名单免登录访问）
#   QBITFM_QBIT_PASS   可选：WebUI 密码
#   QBITFM_TOKEN       可选：访问令牌；留空则由程序首次启动自动生成
#
# 令牌处理原则（与规格一致）：
#   - 绝不设置 TOKEN 环境变量，否则 UI 轮换变只读；
#   - 用户填了就写进 <配置目录>/token（0600，与配置同目录 → @appconf → 升级保留），
#     程序启动时读文件复用，语义仍是「文件来源」，界面照样能轮换。
set -u
_DIR=$(cd -- "$(dirname -- "$0")" && pwd)
. "$_DIR/../cmd/common.sh" "$_DIR/apply.sh"

_url="${QBITFM_QBIT_URL:-}"
_user="${QBITFM_QBIT_USER:-}"
_pass="${QBITFM_QBIT_PASS:-}"
_tok="${QBITFM_TOKEN:-}"

if [ -z "$_url$_user$_pass$_tok" ]; then
	exit 0
fi

ensure_persistent_dirs

json_escape() {
	printf '%s' "$1" | sed -e 's/\\/\\\\/g' -e 's/"/\\"/g'
}

# 没传的字段沿用现有配置里的值（缺省留空）
json_field() { # $1=key
	[ -f "$CONFIG_FILE" ] || return 0
	sed -n 's/.*"'"$1"'"[[:space:]]*:[[:space:]]*"\(\([^"\\]\|\\.\)*\)".*/\1/p' "$CONFIG_FILE" | head -n 1
}

if [ -n "$_url$_user$_pass" ]; then
	[ -n "$_url" ] || _url=$(json_field qbitUrl)
	[ -n "$_user" ] || _user=$(json_field qbitUser)
	[ -z "$_pass" ] && _pass=$(json_field qbitPass)

	umask 077
	_tmp="$CONFIG_FILE.tmp"
	{
		printf '{\n'
		printf '  "qbitUrl": "%s",\n' "$(json_escape "$_url")"
		printf '  "qbitUser": "%s",\n' "$(json_escape "$_user")"
		printf '  "qbitPass": "%s"\n' "$(json_escape "$_pass")"
		printf '}\n'
	} >"$_tmp" || { echo "写入失败：$_tmp" >&2; exit 1; }
	chmod 600 "$_tmp" 2>/dev/null || true
	mv "$_tmp" "$CONFIG_FILE" || { rm -f "$_tmp"; echo "写入失败：$CONFIG_FILE" >&2; exit 1; }
	echo "已写入连接配置：$CONFIG_FILE（qbit=$_url）"
fi

if [ -n "$_tok" ]; then
	if [ "${#_tok}" -lt 16 ]; then
		echo "警告：向导里的访问令牌少于 16 位，已忽略，将自动生成" >&2
	elif [ -f "$TOKEN_FILE" ]; then
		echo "提示：已存在令牌文件，保留原令牌不覆盖（如需更换请在界面里轮换）"
	else
		umask 077
		printf '%s\n' "$_tok" >"$TOKEN_FILE" 2>/dev/null &&
			chmod 600 "$TOKEN_FILE" 2>/dev/null &&
			echo "已写入访问令牌：$TOKEN_FILE（0600）" ||
			echo "警告：令牌写入失败（$TOKEN_FILE），将由程序启动时自动生成" >&2
	fi
fi
