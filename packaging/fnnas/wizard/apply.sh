#!/bin/sh
# qbitfm · 把安装向导的答案写进配置文件
#
# 安装器把表单值以环境变量传给「本脚本」（不是传给 qbitfm 进程）：
#   QBITFM_QBIT_URL    qBittorrent WebUI 地址，例如 http://127.0.0.1:10001
#   QBITFM_QBIT_USER   可选：WebUI 用户名（留空 = 按 IP 白名单免登录访问）
#   QBITFM_QBIT_PASS   可选：WebUI 密码
#   QBITFM_TOKEN       可选：访问令牌；留空则由程序首次启动自动生成
#
# 这些 QBITFM_* 变量只在本脚本里读取，绝不落进服务进程的环境（qbitfm 只吃 -config）。
#
# 写法上只做「就地改 qbit 三个字段」，不动 listen / pathMap / sessionTTL 等其它字段：
# 配置文件是唯一真相，向导不该把用户已有的其它设置冲掉。
#
# 令牌处理原则（与规格一致）：令牌只写文件 <配置目录>/token（0600），
# 程序启动时读文件复用，语义仍是「文件来源」，界面照样能轮换。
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

# 读配置文件里某个字符串字段的现有值（缺省留空）
json_field() { # $1=key
	[ -f "$CONFIG_FILE" ] || return 0
	sed -n 's/.*"'\''$1'\''"[[:space:]]*:[[:space:]]*"\(\([^"\\]\|\\.\)*\)".*/\1/p' "$CONFIG_FILE" | head -n 1
}

# set_field 就地替换 "key": "旧值"（保留同一文件里的其它字段）。
# sed 的替换串里只需要转义 \ & | 三类字符。
set_field() { # $1=key $2=value
	_key=$1
	_val=$(printf '%s' "$2" | sed -e 's/[\\&|]/\\&/g')
	sed -i "s|\"$_key\"[[:space:]]*:[[:space:]]*\"[^\"]*\"|\"$_key\": \"$_val\"|" "$CONFIG_FILE" 2>/dev/null || return 1
	chmod 600 "$CONFIG_FILE" 2>/dev/null || true
	return 0
}

if [ -n "$_url$_user$_pass" ]; then
	if [ ! -f "$CONFIG_FILE" ]; then
		echo "警告：配置文件不存在（$CONFIG_FILE），跳过向导填写，请先在界面里配置" >&2
	else
		# 没传的字段沿用文件里的现值
		[ -n "$_url" ] || _url=$(json_field qbitUrl)
		[ -n "$_user" ] || _user=$(json_field qbitUser)
		[ -z "$_pass" ] && _pass=$(json_field qbitPass)

		_ok=1
		set_field qbitUrl "$_url" || _ok=0
		if ! grep -q '"qbitUser"[[:space:]]*:' "$CONFIG_FILE"; then _ok=0; fi
		set_field qbitUser "$_user" || _ok=0
		if ! grep -q '"qbitPass"[[:space:]]*:' "$CONFIG_FILE"; then _ok=0; fi
		set_field qbitPass "$_pass" || _ok=0

		if [ "$_ok" = "1" ]; then
			echo "已写入 qbit 连接配置：$CONFIG_FILE（qbit=$_url）"
		else
			echo "警告：配置文件字段不全（缺 qbitUrl/qbitUser/qbitPass 之一），请在界面里修改" >&2
		fi
	fi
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
