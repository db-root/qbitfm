#!/bin/sh
# qbitfm · 飞牛 fnOS 应用公共环境（官方 1.x 生命周期布局）
# APP_ROOT=/var/apps/qbitfm，target=TRIM_APPDEST，etc=TRIM_PKGETC，var=TRIM_PKGVAR
set -u

APP_NAME="qbitfm"
DEFAULT_PORT="18099"

_app_root="$(cd -- "${TRIM_APPDEST:-/var/apps/qbitfm/target}/.." 2>/dev/null && pwd || printf '%s' "/var/apps/qbitfm")"
TARGET_DIR="${TRIM_APPDEST:-$_app_root/target}"
BIN_DIR="$TARGET_DIR/bin"
BIN="$BIN_DIR/qbitfm"
ETC_DIR="${TRIM_PKGETC:-$_app_root/etc}"
VAR_DIR="${TRIM_PKGVAR:-$_app_root/var}"
CONFIG_FILE="$ETC_DIR/qbitfm.json"
TOKEN_FILE="$ETC_DIR/token"
LOG_DIR="$VAR_DIR/logs"
LOG_FILE="$LOG_DIR/qbitfm.log"
PID_FILE="$VAR_DIR/qbitfm.pid"
SERVICE_PORT="${TRIM_SERVICE_PORT:-$DEFAULT_PORT}"

service_port() {
	_p=""
	if [ -f "$CONFIG_FILE" ]; then
		_p=$(sed -n 's/.*"listen"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' "$CONFIG_FILE" | head -n 1 | sed -n 's/.*:\([0-9][0-9]*\)$/\1/p')
	fi
	[ -n "$_p" ] || _p="${TRIM_SERVICE_PORT:-$DEFAULT_PORT}"
	printf '%s\n' "$_p"
}

ensure_dirs() {
	mkdir -p "$ETC_DIR" "$VAR_DIR" "$LOG_DIR" 2>/dev/null || true
}

ensure_default_config() {
	ensure_dirs
	if [ -f "$CONFIG_FILE" ]; then
		return 0
	fi
	_qport="${wizard_port:-${TRIM_SERVICE_PORT:-$DEFAULT_PORT}}"
	case "$_qport" in ''|*[!0-9]*) _qport="$DEFAULT_PORT" ;; esac
	if [ "$_qport" -lt 1024 ] || [ "$_qport" -gt 65535 ]; then _qport="$DEFAULT_PORT"; fi
	umask 077
	cat >"$CONFIG_FILE" <<JSON
{
  "listen": "0.0.0.0:$_qport",
  "qbitUrl": "http://127.0.0.1:10001",
  "qbitUser": "",
  "qbitPass": "",
  "pathMap": {},
  "sessionTTL": "168h",
  "rotateGrace": "10m",
  "timeoutSeconds": 30
}
JSON
	chmod 600 "$CONFIG_FILE" 2>/dev/null || true
	return 0
}

read_pid() {
	[ -f "$PID_FILE" ] || return 1
	_pid=$(tr -dc '0-9' <"$PID_FILE" 2>/dev/null)
	[ -n "$_pid" ] || return 1
	[ -d "/proc/$_pid" ] || return 1
	tr '\0' ' ' <"/proc/$_pid/cmdline" 2>/dev/null | grep -q "$APP_NAME" || return 1
	printf '%s\n' "$_pid"
}

http_ok() {
	_url="http://127.0.0.1:$(service_port)/healthz"
	if command -v curl >/dev/null 2>&1; then
		curl -fsS --max-time 2 "$_url" >/dev/null 2>&1
	elif command -v wget >/dev/null 2>&1; then
		wget -q -T 2 -O /dev/null "$_url" >/dev/null 2>&1
	else
		return 1
	fi
}
