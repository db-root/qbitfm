#!/bin/sh
# qbitfm · 飞牛（fnOS）FPK 公共函数
#
# 所有 cmd/ 脚本都 source 本文件，只负责「路径解析 + 目录准备」，不做业务判断。
#
# 两个必须守住的约定（改坏会导致升级丢数据 / 令牌轮换失效）：
#   1. 安装目录 /var/apps/qbitfm 在升级时被整体替换，所以需要长期保留的东西必须落在
#      etc/ 与 var/ —— 它们在飞牛上是指向 @appconf / @appdata 的符号链接，升级不动。
#   2. 启动脚本只传 -config：qbitfm 不读任何环境变量，配置（含 listen 与 qbit 账号密码）
#      全在 etc/qbitfm.json，令牌全在 etc/token。
set -u

APP_NAME="qbitfm"
DEFAULT_PORT="18099"

# resolve_app_root [脚本路径]
# 解析顺序：QBITFM_APP_ROOT（演练/调试用）> TRIM_APPDEST（飞牛安装器传入）>
#           /var/apps/qbitfm（飞牛实际安装位置）> 脚本所在目录的上一级（最后兜底）。
resolve_app_root() {
	if [ -n "${QBITFM_APP_ROOT:-}" ]; then
		printf '%s\n' "${QBITFM_APP_ROOT}"
		return 0
	fi
	if [ -n "${TRIM_APPDEST:-}" ] && [ -d "${TRIM_APPDEST}" ]; then
		printf '%s\n' "${TRIM_APPDEST}"
		return 0
	fi
	if [ -d "/var/apps/${APP_NAME}" ]; then
		printf '%s\n' "/var/apps/${APP_NAME}"
		return 0
	fi
	_script="${1:-${0}}"
	if _dir=$(cd -- "$(dirname -- "$_script")/.." 2>/dev/null && pwd); then
		printf '%s\n' "$_dir"
	else
		printf '%s\n' "/var/apps/${APP_NAME}"
	fi
}

APP_ROOT=$(resolve_app_root "${1:-${0}}")
ETC_DIR="$APP_ROOT/etc"    # -> /vol1/@appconf/qbitfm   连接配置 + 令牌
VAR_DIR="$APP_ROOT/var"    # -> /vol1/@appdata/qbitfm   日志 + PID
HOME_DIR="$APP_ROOT/home"  # -> /vol1/@apphome/qbitfm
TMP_DIR="$APP_ROOT/tmp"    # -> /vol1/@apptemp/qbitfm

CONFIG_FILE="$ETC_DIR/qbitfm.json"
TOKEN_FILE="$ETC_DIR/token"     # 由程序自动生成（0600），脚本只需保证目录可写
LOG_DIR="$VAR_DIR/logs"
LOG_FILE="$LOG_DIR/qbitfm.log"
PID_FILE="$VAR_DIR/qbitfm.pid"

# 飞牛的持久化根：/vol1/@app<kind>/<app>
# 注意：QBITFM_APP_ROOT / QBITFM_PERSIST_BASE 只用于「本机演练」时改目录布局，
# 它们只影响脚本自己的路径解析，绝不传给 qbitfm 进程（进程只吃 -config 指定的配置文件）。
PERSIST_BASE="${QBITFM_PERSIST_BASE:-/vol1}"

# read_listen：从配置文件读 listen（如 0.0.0.0:18099）。配置是唯一来源，脚本不读环境变量。
read_listen() {
	[ -f "$CONFIG_FILE" ] || return 1
	sed -n 's/.*"listen"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' "$CONFIG_FILE" | head -n 1
}

# SERVICE_PORT：/healthz 探活端口，取自配置文件 listen 的端口部分；没有配置时用默认端口。
SERVICE_PORT=$(read_listen 2>/dev/null | sed -n 's/.*:\([0-9][0-9]*\)$/\1/p') || true
[ -n "${SERVICE_PORT:-}" ] || SERVICE_PORT="$DEFAULT_PORT"

persist_dir_of() { # $1 = appdata | appconf | apphome | apptemp
	printf '%s\n' "${PERSIST_BASE}/@$1/${APP_NAME}"
}

# _link_dir <安装目录内的名字> <@app* 种类>
# 已是符号链接（飞牛布局）→ 直接沿用；已是普通目录 → 保留；都不存在 → 尽力建链接。
_link_dir() {
	_target="$APP_ROOT/$1"
	if [ -e "$_target" ] || [ -L "$_target" ]; then
		return 0
	fi
	_base=$(persist_dir_of "$2")
	if mkdir -p "$_base" 2>/dev/null; then
		ln -s "$_base" "$_target" 2>/dev/null || mkdir -p "$_target" 2>/dev/null || true
	else
		mkdir -p "$_target" 2>/dev/null || true
	fi
}

ensure_persistent_dirs() {
	# 先建 @app* 实体目录：飞牛升级后符号链接可能已存在但目标还没被创建（悬空链接），
	# 此时只判断链接存在就跳过，会让后面的日志/PID 目录建不出来。
	for _kind in appconf appdata apphome apptemp; do
		mkdir -p "$(persist_dir_of "$_kind")" 2>/dev/null || true
	done
	_link_dir "etc" "appconf"
	_link_dir "var" "appdata"
	_link_dir "home" "apphome"
	_link_dir "tmp" "apptemp"
	mkdir -p "$LOG_DIR" 2>/dev/null || true
}

# read_pid：只有 PID 文件存在、进程存在、且命令行确实是 qbitfm 时才输出 PID。
# 这样能避免 PID 复用导致 stop 误杀别人的进程。
read_pid() {
	[ -f "$PID_FILE" ] || return 1
	_pid=$(tr -dc '0-9' <"$PID_FILE" 2>/dev/null)
	[ -n "$_pid" ] || return 1
	[ -d "/proc/$_pid" ] || return 1
	tr '\0' ' ' <"/proc/$_pid/cmdline" 2>/dev/null | grep -q "$APP_NAME" || return 1
	printf '%s\n' "$_pid"
}

# binary_path：包里同时放了 amd64/arm64 两个二进制，按本机架构选一个。
binary_path() {
	case "$(uname -m)" in
		x86_64|amd64) printf '%s\n' "$APP_ROOT/bin/qbitfm-amd64" ;;
		aarch64|arm64) printf '%s\n' "$APP_ROOT/bin/qbitfm-arm64" ;;
		*) printf '%s\n' "$APP_ROOT/bin/qbitfm-$(uname -m)" ;;
	esac
}

# http_ok：/healthz 探活。优先 curl，其次 wget；都没有则返回失败（调用方需容忍）。
http_ok() {
	_url="http://127.0.0.1:$SERVICE_PORT/healthz"
	if command -v curl >/dev/null 2>&1; then
		curl -fsS --max-time 2 "$_url" >/dev/null 2>&1
	elif command -v wget >/dev/null 2>&1; then
		wget -q -T 2 -O /dev/null "$_url" >/dev/null 2>&1
	else
		return 1
	fi
}
