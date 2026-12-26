#!/usr/bin/env bash
# datadict 构建脚本：本地编译 / 交叉编译 / 清理
#
# 用法：
#   ./deploy/build.sh              # 构建当前平台二进制到 bin/
#   ./deploy/build.sh release      # 交叉编译多平台二进制到 bin/
#   ./deploy/build.sh clean        # 清理构建产物
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
cd "$ROOT"

BINARY=datadict
VERSION="$(git describe --tags --always --dirty 2>/dev/null || echo dev)"
LDFLAGS="-s -w -X main.Version=${VERSION}"
OUT_DIR="bin"

build_local() {
    echo "==> 构建 ${BINARY} ${VERSION} ($(go env GOOS)/$(go env GOARCH))"
    CGO_ENABLED=0 go build -ldflags "${LDFLAGS}" -o "${OUT_DIR}/${BINARY}" ./cmd/datadict
    echo "==> 完成: ${OUT_DIR}/${BINARY}"
    "${OUT_DIR}/${BINARY}" version
}

build_release() {
    echo "==> 交叉编译 ${VERSION}"
    local targets=(
        "linux/amd64"
        "linux/arm64"
        "darwin/amd64"
        "darwin/arm64"
        "windows/amd64"
    )
    for t in "${targets[@]}"; do
        local os="${t%/*}" arch="${t#*/}" ext=""
        [ "${os}" = "windows" ] && ext=".exe"
        echo "  -> ${os}/${arch}"
        CGO_ENABLED=0 GOOS="${os}" GOARCH="${arch}" \
            go build -ldflags "${LDFLAGS}" \
            -o "${OUT_DIR}/${BINARY}-${os}-${arch}${ext}" ./cmd/datadict
    done
    echo "==> 完成，产物在 ${OUT_DIR}/"
    ls -lh "${OUT_DIR}"
}

clean() {
    echo "==> 清理 ${OUT_DIR}/"
    rm -rf "${OUT_DIR}"
}

case "${1:-build}" in
    build)          build_local ;;
    release)        build_release ;;
    clean)          clean ;;
    *)
        echo "用法: $0 {build|release|clean}"
        exit 1
        ;;
esac
