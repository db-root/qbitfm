#!/bin/sh
# qbitfm · 飞牛 FPK 打包脚本（无 docker 依赖，纯本机交叉编译 + zip）
#
# 用法：
#   packaging/fnnas/build.sh                  # 构建标识 = git commit 短哈希
#   VERSION=abc1234 packaging/fnnas/build.sh  # 手动指定构建标识（依旧不是递增版本号）
#   FPK_PLATFORM=aarch64 FPK_ARCH=arm64 packaging/fnnas/build.sh
#
# 产物：dist/qbitfm-<构建标识>.fpk（zip 格式）
# 铁律：不递增软件版本号。manifest 的 version 字段 = 构建标识（commit 短哈希）；
#       源码里 main.version 默认仍是 dev，只有构建时才注入。
set -eu

SCRIPT_DIR=$(cd -- "$(dirname -- "$0")" && pwd)
REPO_ROOT=$(cd -- "$SCRIPT_DIR/../.." && pwd)
cd "$REPO_ROOT"

COMMIT=$(git rev-parse --short HEAD 2>/dev/null || echo dev)
BUILD_ID="${VERSION:-$COMMIT}"
DIST_DIR="${DIST_DIR:-$REPO_ROOT/dist}"
STAGE="$DIST_DIR/stage-$BUILD_ID"
FPK="$DIST_DIR/qbitfm-$BUILD_ID.fpk"
PLATFORM="${FPK_PLATFORM:-x86_64}"
ARCH="${FPK_ARCH:-amd64}"

echo "== qbitfm FPK 打包 =="
echo "  仓库：$REPO_ROOT"
echo "  commit：$COMMIT"
echo "  构建标识（= manifest.version）：$BUILD_ID"
echo "  平台字段：platform=$PLATFORM arch=$ARCH"
echo "  $(go version 2>/dev/null || echo 'go: 未找到')"

# 1) 先做语法检查，脚本错误不要留到装机才发现
for f in "$SCRIPT_DIR"/build.sh "$SCRIPT_DIR"/cmd/* "$SCRIPT_DIR"/wizard/apply.sh; do
	[ -f "$f" ] || continue
	sh -n "$f" || { echo "语法检查失败：$f" >&2; exit 1; }
done
echo "  sh -n：全部脚本通过"

# 2) 交叉编译两个架构（纯 Go、无 cgo，本机即可完成，不需要 docker）
rm -rf "$STAGE"
mkdir -p "$STAGE/bin" "$STAGE/cmd" "$STAGE/ui" "$STAGE/wizard" "$STAGE/shares"

LDFLAGS="-s -w -X main.version=$BUILD_ID -X main.commit=$COMMIT"
for target in amd64 arm64; do
	echo "  编译 linux/$target ..."
	CGO_ENABLED=0 GOOS=linux GOARCH=$target go build -trimpath -ldflags "$LDFLAGS" \
		-o "$STAGE/bin/qbitfm-$target" .
done

# 3) 组装安装目录（照飞牛实际布局：manifest + cmd/ + ui/ + wizard/ + shares/）
cp "$SCRIPT_DIR/cmd/common.sh" "$STAGE/cmd/common.sh"
# token 必须一起打包：文档让用户用 /var/apps/qbitfm/cmd/token 取令牌，
# 少了它用户就只能去翻日志（0.8.0 漏打包，本次补上）。
for name in install upgrade start stop uninstall status token; do
	cp "$SCRIPT_DIR/cmd/$name" "$STAGE/cmd/$name"
done
chmod 755 "$STAGE/cmd/common.sh" "$STAGE/cmd/install" "$STAGE/cmd/upgrade" \
	"$STAGE/cmd/start" "$STAGE/cmd/stop" "$STAGE/cmd/uninstall" "$STAGE/cmd/status" \
	"$STAGE/cmd/token"
chmod 755 "$STAGE/bin/qbitfm-amd64" "$STAGE/bin/qbitfm-arm64"

cp "$SCRIPT_DIR/ui/config" "$STAGE/ui/config"
cp "$SCRIPT_DIR/ui/changelog.txt" "$STAGE/ui/changelog.txt"
# 图标沿用仓库既有 docs/brand 素材，不在 packaging/ 里重复存二进制
for size in 32 64 128 256; do
	cp "docs/brand/icon-$size.png" "$STAGE/ui/ICON_$size.PNG"
done

cp "$SCRIPT_DIR/wizard/install.json" "$STAGE/wizard/install.json"
cp "$SCRIPT_DIR/wizard/apply.sh" "$STAGE/wizard/apply.sh"
chmod 755 "$STAGE/wizard/apply.sh"

cp "$SCRIPT_DIR/shares/shares.json" "$STAGE/shares/shares.json"

# 4) manifest：占位符必须换成构建标识，绝不允许把占位符发出去
sed -e "s|^version=.*|version=$BUILD_ID|" \
	-e "s|^platform=.*|platform=$PLATFORM|" \
	-e "s|^arch=.*|arch=$ARCH|" \
	"$SCRIPT_DIR/manifest" >"$STAGE/manifest"
if grep -q 'VERSION}' "$STAGE/manifest"; then
	echo "错误：manifest 里仍残留版本占位符" >&2
	exit 1
fi

# 5) checksum：对载荷（manifest 之外的全部文件）做一次 sha256 汇总。
#    飞牛商店端的校验算法未经真机验证，这里给的是确定性载荷摘要，仅作占位/自检。
SUM=$(cd "$STAGE" && find . -type f ! -name manifest | LC_ALL=C sort | xargs sha256sum | sha256sum | cut -d' ' -f1)
sed -e "s|^checksum=.*|checksum=$SUM|" "$STAGE/manifest" >"$STAGE/manifest.tmp"
mv "$STAGE/manifest.tmp" "$STAGE/manifest"

# 6) 打成 zip 即 .fpk（-X 去掉多余属性，结构稳定便于 diff）
mkdir -p "$DIST_DIR"
rm -f "$FPK"
( cd "$STAGE" && zip -qr -X "$FPK" manifest cmd bin ui wizard shares )

echo "== 完成 =="
echo "  产物：$FPK（$(du -h "$FPK" | cut -f1)）"
echo "  sha256：$(sha256sum "$FPK" | cut -d' ' -f1)"
echo "  内嵌二进制自检："
"$STAGE/bin/qbitfm-amd64" -version | sed -e 's/^/    /'
echo "== 包内结构 =="
unzip -l "$FPK"
