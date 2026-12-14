#!/usr/bin/env bash
# Copy the prebuilt 9000C / 9000X kernels and initrds into drivers/.
# The binaries are large, so they are gitignored; distribution builds include
# them, and a developer runs this script once after cloning.
set -euo pipefail

HERE="$(cd "$(dirname "$0")/.." && pwd)"
SRC="${1:-/Volumes/data/utm/huawei9000}"
DEST="$HERE/drivers"

copy() {
    local src="$1" dst="$2"
    if [[ ! -f "$src" ]]; then
        echo "缺少源文件：$src" >&2
        exit 1
    fi
    mkdir -p "$(dirname "$dst")"
    cp -f "$src" "$dst"
    echo "复制 $(basename "$src") -> ${dst#"$HERE"/}"
}

copy "$SRC/9000c-2403/prebuilt/vmlinuz-hvf" "$DEST/9000c/vmlinuz-hvf"
copy "$SRC/9000c-2403/prebuilt/initrd-patched.gz" "$DEST/9000c/initrd-patched.gz"
copy "$SRC/uos1070-9000x/prebuilt/vmlinuz-patched" "$DEST/9000x/vmlinuz-patched"
copy "$SRC/uos1070-9000x/prebuilt/initrd-patched.img" "$DEST/9000x/initrd-patched.img"

if command -v sha256sum >/dev/null 2>&1; then
    HASH=(sha256sum)
else
    HASH=(shasum -a 256)
fi

(
    cd "$DEST"
    find 9000c 9000x -type f ! -name SHA256SUMS -print0 | sort -z | xargs -0 "${HASH[@]}" >SHA256SUMS
)
echo "校验和写入 drivers/SHA256SUMS"
du -sh "$DEST/9000c" "$DEST/9000x"
