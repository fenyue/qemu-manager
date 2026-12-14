#!/usr/bin/env bash
# 在宿主机上调用 Docker，下载某个 EL 世代/架构的离线 RPM。
# 用法：bash fetch-rpm.sh <8|9> <aarch64|x86_64>
set -euo pipefail

EL=${1:-}
ARCH=${2:-}
if [ -z "$EL" ] || [ -z "$ARCH" ]; then
    echo "用法：bash $0 <8|9> <aarch64|x86_64>" >&2
    exit 2
fi

case "$EL" in
    8|9) IMAGE="almalinux:${EL}" ;;
    *) echo "未知 EL 版本：$EL" >&2; exit 2 ;;
esac

case "$ARCH" in
    aarch64) PLATFORM=linux/arm64 ;;
    x86_64) PLATFORM=linux/amd64 ;;
    *) echo "未知架构：$ARCH" >&2; exit 2 ;;
esac

command -v docker >/dev/null 2>&1 || { echo "需要 Docker（OrbStack/Docker Desktop）" >&2; exit 2; }

ROOT=$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)
OUT="$ROOT/packages/rpm/el${EL}-${ARCH}"
mkdir -p "$OUT/qga" "$OUT/spice"
rm -f "$OUT/qga"/*.rpm "$OUT/spice"/*.rpm "$OUT"/packages.txt "$OUT"/SHA256SUMS

echo "==> el${EL}/${ARCH}（${IMAGE}, ${PLATFORM}）"
docker run --rm --platform "$PLATFORM" \
    -v "$ROOT/scripts/fetch-rpm-container.sh:/fetch.sh:ro" \
    -v "$OUT:/out" \
    "$IMAGE" bash /fetch.sh "$EL" "$ARCH"
