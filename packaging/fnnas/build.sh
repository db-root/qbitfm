#!/bin/sh
# qbitfm · 飞牛 fnOS 官方 1.x 打包脚本（Native，run-as=package）
#
# 用法：
#   packaging/fnnas/build.sh                 # 签名构建（需要已 fnpack cert import）
#   NOSIGN=1 packaging/fnnas/build.sh        # 本地调试无签名包
#   FPK_PLATFORM=arm packaging/fnnas/build.sh
#
# 产物：dist/qbitfm-<平台>-<构建标识>.fpk
set -eu

SCRIPT_DIR=$(cd -- "$(dirname -- "$0")" && pwd)
REPO_ROOT=$(cd -- "$SCRIPT_DIR/../.." && pwd)
cd "$REPO_ROOT"

FNpack_BIN="${FNPACK_BIN:-fnpack}"
if ! command -v "$FNpack_BIN" >/dev/null 2>&1; then
	if [ -x "$HOME/.local/bin/fnpack" ]; then
		FNpack_BIN="$HOME/.local/bin/fnpack"
	else
		echo "找不到 fnpack（可设置 FNPACK_BIN 或放到 ~/.local/bin/fnpack）" >&2
		exit 1
	fi
fi

COMMIT=$(git rev-parse --short HEAD 2>/dev/null || echo dev)
PKG_VERSION=$(sed -n 's/^version=[[:space:]]*\(.*\)$/\1/p' "$SCRIPT_DIR/manifest" | head -n 1)
BUILD_ID="${VERSION:-${PKG_VERSION:-0.0.0}+$COMMIT}"
PLATFORM="${FPK_PLATFORM:-x86}"
case "$PLATFORM" in
	x86) GOARCH_TARGET=amd64 ;;
	arm) GOARCH_TARGET=arm64 ;;
	*) echo "不支持的 FPK_PLATFORM: $PLATFORM（可选 x86 / arm）" >&2; exit 1 ;;
esac

DIST_DIR="${DIST_DIR:-$REPO_ROOT/dist}"
STAGE="$DIST_DIR/stage-qbitfm-$PLATFORM"
FPK_OUT="$DIST_DIR/qbitfm-$PLATFORM-$BUILD_ID.fpk"

echo "== qbitfm fnOS FPK 构建 =="
echo "  仓库：$REPO_ROOT"
echo "  manifest 版本：$PKG_VERSION（构建标识 $BUILD_ID，commit $COMMIT）"
echo "  平台：$PLATFORM ($GOARCH_TARGET)"
echo "  $(go version 2>/dev/null || echo 'go: 未找到')"

# 1) 构建 Go 二进制
rm -rf "$STAGE"
mkdir -p "$STAGE/app/bin" "$STAGE/app/ui/images" "$STAGE/cmd" "$STAGE/config" "$STAGE/wizard"
LDFLAGS="-s -w -X main.version=$BUILD_ID -X main.commit=$COMMIT"
CGO_ENABLED=0 GOOS=linux GOARCH=$GOARCH_TARGET go build -trimpath -ldflags "$LDFLAGS" \
	-o "$STAGE/app/bin/qbitfm" .

# 2) 组装官方 1.x 布局
cp "$SCRIPT_DIR/manifest" "$STAGE/manifest"
if [ "$PLATFORM" = "arm" ]; then
	sed -i 's/^platform=.*/platform=arm/' "$STAGE/manifest"
fi
cp "$SCRIPT_DIR/config/privilege" "$SCRIPT_DIR/config/resource" "$STAGE/config/"
cp "$SCRIPT_DIR"/cmd/* "$STAGE/cmd/"
cp "$SCRIPT_DIR/wizard/install" "$STAGE/wizard/install"
cp "$SCRIPT_DIR/app/ui/config" "$STAGE/app/ui/config"
cp "$SCRIPT_DIR/app/ui/changelog.txt" "$STAGE/app/ui/changelog.txt"
cp "$SCRIPT_DIR/app/bin/qbitfm-env.sh" "$STAGE/app/bin/qbitfm-env.sh"

cp docs/brand/icon-64.png "$STAGE/ICON.PNG"
cp docs/brand/icon-256.png "$STAGE/ICON_256.PNG"
cp docs/brand/icon-64.png "$STAGE/app/ui/images/icon_64.png"
cp docs/brand/icon-256.png "$STAGE/app/ui/images/icon_256.png"

chmod 755 "$STAGE/app/bin/qbitfm" "$STAGE/app/bin/qbitfm-env.sh"
chmod 755 "$STAGE"/cmd/*
for f in "$STAGE"/cmd/* "$STAGE/app/bin/qbitfm-env.sh"; do
	sh -n "$f" || { echo "脚本语法错误：$f" >&2; exit 1; }
done

# 3) fnpack 打包（默认签名；NOSIGN=1 时本地调试）
if [ "${NOSIGN:-0}" = "1" ]; then
	echo "  fnpack build --nosign（本地调试包）"
	SIGN_ARG="--nosign"
else
	echo "  fnpack build（开发者签名）"
	SIGN_ARG=""
fi

cd "$DIST_DIR"
rm -f "$DIST_DIR/qbitfm.fpk"
# shellcheck disable=SC2086
"$FNpack_BIN" build -d "$STAGE" $SIGN_ARG

# fnpack 产物名通常为 <appname>.fpk 或 <appname>_<version>_<platform>.fpk，统一收集
PRODUCED=""
for cand in "$DIST_DIR/qbitfm.fpk" "$STAGE.fpk" "$REPO_ROOT/qbitfm.fpk"; do
	if [ -f "$cand" ]; then PRODUCED="$cand"; break; fi
done
if [ -z "$PRODUCED" ]; then
	PRODUCED=$(ls -t "$DIST_DIR"/*.fpk "$REPO_ROOT"/*.fpk 2>/dev/null | head -n 1 || true)
fi
if [ -z "$PRODUCED" ] || [ ! -f "$PRODUCED" ]; then
	echo "fnpack 未产出 .fpk，请检查上面的输出" >&2
	exit 1
fi
mv -f "$PRODUCED" "$FPK_OUT"
echo "产物：$FPK_OUT"
ls -lh "$FPK_OUT"
