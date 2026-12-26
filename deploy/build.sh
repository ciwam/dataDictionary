#!/usr/bin/env bash
# datadict 构建脚本
#
# 用法：
#   ./deploy/build.sh build    # 清理缓存 -> 构建 linux/amd64 -> 清理缓存（只留产物）
#   ./deploy/build.sh clean    # 清理构建缓存与产物
#   ./deploy/build.sh          # 输出帮助信息
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
cd "$ROOT"

BINARY=datadict
OUT_DIR="bin"
# Go 构建缓存目录（隔离在项目内，便于清理）
GOCACHE_DIR="${ROOT}/.gocache"

VERSION="$(git describe --tags --always --dirty 2>/dev/null || echo dev)"
# 构建时间注入 version 子命令输出（格式 2026-12-26 13:40:38）。
# go -ldflags 会对值按空格拆参，空格需以 \' 转义传入链接器（链接器解析
# 单引号字面量），直接传 "2026-12-26 13:40:38" 会把 -X 截成两个参数
BUILD_TIME="$(date '+%Y-%m-%d %H:%M:%S')"
BUILD_TIME_ESC="${BUILD_TIME//\'/\'\\\'\'}"
LDFLAGS="-s -w -X main.Version=${VERSION} -X 'main.BuildTime=${BUILD_TIME_ESC}'"

usage() {
    cat <<EOF
用法: $0 <command>

命令:
  build    构建前清理缓存，构建 linux/amd64 二进制到 bin/，构建后再次清理缓存（只保留产物）
  clean    清理构建缓存与产物（bin/ 与 .gocache/）

示例:
  $0 build
  $0 clean
EOF
}

clean_cache() {
    rm -rf "${GOCACHE_DIR}"
    rm -rf "${OUT_DIR}/.tmp"
}

clean_all() {
    echo "==> 清理构建缓存与产物"
    rm -rf "${GOCACHE_DIR}"
    rm -rf "${OUT_DIR}"
    echo "==> 完成"
}

do_build() {
    echo "==> [1/3] 清理旧缓存"
    clean_cache

    echo "==> [2/3] 构建 ${BINARY} ${VERSION} (linux/amd64)"
    mkdir -p "${OUT_DIR}"
    CGO_ENABLED=0 GOOS=linux GOARCH=amd64 GOCACHE="${GOCACHE_DIR}" \
        go build -ldflags "${LDFLAGS[*]}" -o "${OUT_DIR}/${BINARY}-linux-amd64" ./cmd/datadict

    echo "==> [3/3] 清理构建缓存（保留产物）"
    clean_cache

    echo "==> 完成，产物:"
    ls -lh "${OUT_DIR}"
}

case "${1:-}" in
    build)  do_build ;;
    clean)  clean_all ;;
    ""|help|-h|--help) usage ;;
    *)
        echo "未知命令: $1" >&2
        usage >&2
        exit 1
        ;;
esac
