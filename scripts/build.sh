#!/usr/bin/env bash
# FinalHalo 构建脚本 —— 单二进制（本地终端 TUI + 内嵌 Agent）
#
# 产物入口：cmd/finalhalo
#
# 用法:
#   ./scripts/build.sh            本机平台编译 → build/finalhalo
#   ./scripts/build.sh local      同上
#   ./scripts/build.sh linux      交叉编译 linux/amd64 → build/linux/finalhalo
#   ./scripts/build.sh clean      清理 build/
#
# 环境变量:
#   OUT=path     覆盖输出路径
#   STRIP=1      去符号表（体积约 -25%，调试堆栈会丢行号）
#   LDFLAGS=...  追加 go build -ldflags
set -euo pipefail
cd "$(dirname "$0")/.."

die() { printf '错误: %s\n' "$*" >&2; exit 1; }
usage() { sed -n '2,15p' "$0"; }

command -v go >/dev/null 2>&1 || die "未找到 go，请先安装 Go 工具链"

target=${1:-local}
case "$target" in
  local)
    GOOS=$(go env GOOS)
    GOARCH=$(go env GOARCH)
    out=${OUT:-build/finalhalo}
    ;;
  linux)
    GOOS=linux
    GOARCH=amd64
    out=${OUT:-build/linux/finalhalo}
    ;;
  clean)
    rm -rf build
    echo "已清理 build/"
    exit 0
    ;;
  -h|--help|help)
    usage
    exit 0
    ;;
  *)
    usage >&2
    die "未知目标: $target"
    ;;
esac

version=${VERSION:-$(git describe --tags --exact-match 2>/dev/null || echo dev)}
commit=$(git rev-parse --short HEAD 2>/dev/null || echo unknown)
ldflags="${LDFLAGS:-} -X main.version=$version -X main.commit=$commit"
[ "${STRIP:-0}" = "1" ] && ldflags="${ldflags:+$ldflags }-s -w"

mkdir -p "$(dirname "$out")"
printf '[build] finalhalo  %s/%s  → %s\n' "$GOOS" "$GOARCH" "$out"
GOOS=$GOOS GOARCH=$GOARCH CGO_ENABLED=0 go build -trimpath -ldflags "$ldflags" -o "$out" ./cmd/finalhalo
printf '        %s  %s\n' "$(ls -lh "$out" | awk '{print $5}')" "$out"

if [ "$target" = local ]; then
  cat <<EOF

使用提示：
  1. 配置：在项目根放 config.toml（参考 config.toml.example），或用 FINALHALO_* 环境变量；
     查找顺序：-config → \$FINALHALO_CONFIG → ./config.toml → ~/.finalhalo/config.toml
  2. 启动：在项目根执行 ./build/finalhalo（-prompt 选提示词，-session 恢复会话）
EOF
fi
