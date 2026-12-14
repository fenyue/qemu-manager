#!/usr/bin/env bash
# 在宿主机上调用 Docker，下载某个 Debian/Ubuntu 世代的离线包。
# 用法：bash fetch-deb.sh <xenial|buster|focal|jammy> <arm64|amd64>
set -euo pipefail

SUITE=${1:-}
ARCH=${2:-}
if [ -z "$SUITE" ] || [ -z "$ARCH" ]; then
    echo "用法：bash $0 <xenial|buster|focal|jammy> <arm64|amd64>" >&2
    exit 2
fi

case "$SUITE" in
    xenial) IMAGE=ubuntu:16.04 ;;
    buster) IMAGE=debian:10 ;;
    focal) IMAGE=ubuntu:20.04 ;;
    jammy) IMAGE=ubuntu:22.04 ;;
    *) echo "未知 suite：$SUITE" >&2; exit 2 ;;
esac

case "$ARCH" in
    arm64) PLATFORM=linux/arm64 ;;
    amd64) PLATFORM=linux/amd64 ;;
    *) echo "未知架构：$ARCH" >&2; exit 2 ;;
esac

command -v docker >/dev/null 2>&1 || { echo "需要 Docker（OrbStack/Docker Desktop）" >&2; exit 2; }

ROOT=$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)
OUT="$ROOT/packages/deb/${SUITE}-${ARCH}"
mkdir -p "$OUT/qga" "$OUT/spice"
rm -f "$OUT/qga"/*.deb "$OUT/spice"/*.deb "$OUT"/packages.txt "$OUT"/SHA256SUMS

echo "==> ${SUITE}/${ARCH}（${IMAGE}, ${PLATFORM}）"
docker run --rm --platform "$PLATFORM" \
    -v "$ROOT/scripts/fetch-deb-container.sh:/fetch.sh:ro" \
    -v "$OUT:/out" \
    "$IMAGE" bash /fetch.sh "$SUITE" "$ARCH"
