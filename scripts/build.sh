#!/usr/bin/env bash
# Build, vet and test qemu-manager, then emit ./bin/qemu-manager.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT"

echo "==> gofmt -l"
UNFORMATTED="$(gofmt -l cmd internal web)"
if [[ -n "$UNFORMATTED" ]]; then
  printf 'gofmt required for:\n%s\n' "$UNFORMATTED" >&2
  exit 1
fi

echo "==> go vet ./..."
go vet ./...

echo "==> go test ./..."
go test ./...

VERSION="${QM_VERSION:-0.1.0}"
COMMIT="${QM_COMMIT:-dev}"
BUILD_DATE="${QM_BUILD_DATE:-$(date -u +%Y-%m-%dT%H:%M:%SZ)}"

echo "==> go build"
mkdir -p "$ROOT/bin"
CGO_ENABLED=0 go build -trimpath \
  -ldflags "-s -w -X main.version=${VERSION} -X main.commit=${COMMIT} -X main.buildDate=${BUILD_DATE}" \
  -o "$ROOT/bin/qemu-manager" ./cmd/qemu-manager

# macOS TCC 按代码签名识别程序：未签名的二进制每次重建都换 cdhash，已授予的
# 「可移除卷/文件夹」权限会失效并重新弹窗。用本地固定证书与固定 identifier
# 签名后，TCC 保存的是证书要求，跨构建保持授权（见 task/2026-12-13-macOS磁盘授权持久化.md）。
SIGN_ID="${QM_SIGN_ID:-QEMU Manager Local Signing}"
# 先把身份列表读进变量再匹配：security 直接接 grep -q 时可能因 SIGPIPE 让
# pipefail 把一次成功匹配判成失败。
SIGN_IDENTITIES="$(security find-identity -v -p codesigning 2>/dev/null || true)"
if [[ "$(uname -s)" == "Darwin" ]] && command -v codesign >/dev/null 2>&1 \
  && [[ "$SIGN_IDENTITIES" == *"$SIGN_ID"* ]]; then
  echo "==> codesign ($SIGN_ID)"
  codesign --force --identifier com.qemumanager.app --sign "$SIGN_ID" "$ROOT/bin/qemu-manager"
  codesign --verify --strict "$ROOT/bin/qemu-manager"
else
  echo "warning: 未找到代码签名身份「${SIGN_ID}」，本次构建未签名；替换后 macOS 会重新询问磁盘访问权限" >&2
fi

echo "built $ROOT/bin/qemu-manager (version ${VERSION})"
