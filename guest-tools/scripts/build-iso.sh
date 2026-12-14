#!/usr/bin/env bash
# 把 guest-tools/ 下的脚本、许可证和已下载的包装配成 ISO。
# 产物：dist/qemu-manager-guest-tools-YYYYMMDD.iso
set -euo pipefail

ROOT=$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)
REPO=$(CDPATH= cd -- "$ROOT/.." && pwd)
ISO_ROOT="$ROOT/iso-root"
DIST="$REPO/dist"
STAMP=$(date +%Y%m%d)
OUT="$DIST/qemu-manager-guest-tools-${STAMP}.iso"

sha256_file() {
    if command -v shasum >/dev/null 2>&1; then
        shasum -a 256 "$1" | awk '{print $1}'
    else
        sha256sum "$1" | awk '{print $1}'
    fi
}

[ -f "$ROOT/windows/virtio-win-guest-tools-0.1.302.exe" ] || {
    echo "缺少 Windows 安装器；先运行 scripts/fetch-windows.sh" >&2
    exit 2
}
for d in deb/xenial-arm64 deb/xenial-amd64 deb/buster-arm64 deb/buster-amd64 \
         deb/focal-arm64 deb/focal-amd64 deb/jammy-arm64 deb/jammy-amd64 \
         rpm/el8-aarch64 rpm/el8-x86_64 rpm/el9-aarch64 rpm/el9-x86_64; do
    [ -d "$ROOT/packages/$d/qga" ] || {
        echo "缺少包组：${d}；先运行 scripts/fetch-deb.sh / fetch-rpm.sh" >&2
        exit 2
    }
done

rm -rf "$ISO_ROOT"
mkdir -p "$ISO_ROOT/linux" "$ISO_ROOT/windows" "$ISO_ROOT/macos" "$ISO_ROOT/licenses"

cp "$ROOT/README.md" "$ISO_ROOT/README.txt"
cp "$ROOT/SOURCES.md" "$ISO_ROOT/SOURCES.md"
cp "$ROOT/VERSION" "$ISO_ROOT/VERSION"
cp "$ROOT/linux/install.sh" "$ROOT/linux/uninstall.sh" "$ISO_ROOT/linux/"
cp -R "$ROOT/packages" "$ISO_ROOT/linux/packages"
cp "$ROOT/windows/install.ps1" "$ROOT/windows/README.txt" "$ISO_ROOT/windows/"
cp "$ROOT/windows"/*.exe "$ISO_ROOT/windows/"
if [ -d "$ROOT/windows/msi" ]; then
    mkdir -p "$ISO_ROOT/windows/msi"
    cp "$ROOT/windows/msi"/*.msi "$ISO_ROOT/windows/msi/"
fi
cp "$ROOT/macos/README.txt" "$ISO_ROOT/macos/"
cp "$ROOT/licenses"/*.txt "$ISO_ROOT/licenses/"

# ISO 根目录的校验清单；相对路径，客户机里 cd 到挂载点后可以直接 -c。
# 不用 sort -z：macOS 的 BSD sort 没有这个参数，校验和顺序无所谓。
(
    cd "$ISO_ROOT"
    find . -type f ! -name SHA256SUMS -print0 \
        | xargs -0 shasum -a 256 >SHA256SUMS 2>/dev/null \
        || find . -type f ! -name SHA256SUMS -print0 \
            | xargs -0 sha256sum >SHA256SUMS
)

mkdir -p "$DIST"
rm -f "$OUT"
if command -v hdiutil >/dev/null 2>&1; then
    hdiutil makehybrid -o "$OUT" "$ISO_ROOT" -iso -joliet -default-volume-name QM-GUEST-TOOLS
elif command -v xorriso >/dev/null 2>&1; then
    xorriso -as mkisofs -J -R -V QM-GUEST-TOOLS -o "$OUT" "$ISO_ROOT"
elif command -v genisoimage >/dev/null 2>&1; then
    genisoimage -J -R -V QM-GUEST-TOOLS -o "$OUT" "$ISO_ROOT"
else
    echo "找不到 hdiutil/xorriso/genisoimage，无法生成 ISO" >&2
    exit 3
fi

echo "==> ISO: $OUT"
echo "==> 大小: $(du -h "$OUT" | awk '{print $1}')"
echo "==> SHA256: $(sha256_file "$OUT")"

# macOS 上做一次挂载自检；其他系统只提示。
if command -v hdiutil >/dev/null 2>&1; then
    MNT=$(mktemp -d)
    hdiutil attach -readonly -nobrowse -mountpoint "$MNT" "$OUT" >/dev/null
    for f in README.txt VERSION SHA256SUMS linux/install.sh windows/install.ps1; do
        [ -f "$MNT/$f" ] || { echo "ISO 自检失败：缺少 $f" >&2; hdiutil detach "$MNT" >/dev/null 2>&1 || true; exit 4; }
    done
    echo "==> 挂载自检通过（${MNT}）"
    hdiutil detach "$MNT" >/dev/null
    rmdir "$MNT" 2>/dev/null || true
fi
