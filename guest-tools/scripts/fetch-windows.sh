#!/usr/bin/env bash
# 下载 Windows 官方 virtio-win guest tools，并拆出 4 个 MSI 供 -AgentsOnly 使用。
# 产物在 guest-tools/windows/（不入库）。
set -euo pipefail

ROOT=$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)
WIN="$ROOT/windows"
VERSION=0.1.302-1
URL="https://fedorapeople.org/groups/virt/virtio-win/direct-downloads/archive-virtio/virtio-win-${VERSION}/virtio-win-guest-tools.exe"
EXE="$WIN/virtio-win-guest-tools-0.1.302.exe"
EXPECTED_SHA256=d8ae9ea1e943384ac195e012cd36f82c3161620e5fc9529be4e42e6f420e222d

mkdir -p "$WIN/msi"

sha256_file() {
    if command -v shasum >/dev/null 2>&1; then
        shasum -a 256 "$1" | awk '{print $1}'
    else
        sha256sum "$1" | awk '{print $1}'
    fi
}

fetch_url() {
    local url=$1 out=$2
    if curl -fL --connect-timeout 15 -m 300 -o "$out" "$url" 2>/dev/null; then
        return 0
    fi
    if [ -n "${HTTPS_PROXY:-}${https_proxy:-}" ]; then
        if curl -fL --connect-timeout 15 -m 300 -o "$out" "$url" 2>/dev/null; then
            return 0
        fi
    fi
    # 本机常用代理；没有代理会立即连接失败，不阻塞。
    if curl -fL --connect-timeout 10 -m 300 -x http://127.0.0.1:7890 -o "$out" "$url" 2>/dev/null; then
        return 0
    fi
    return 1
}

if [ -f "$EXE" ] && [ "$(sha256_file "$EXE")" = "$EXPECTED_SHA256" ]; then
    echo "==> 已有 virtio-win-guest-tools，校验通过"
else
    echo "==> 下载 virtio-win-guest-tools ${VERSION}"
    rm -f "$EXE"
    fetch_url "$URL" "$EXE" || { echo "下载失败：$URL" >&2; exit 1; }
    got=$(sha256_file "$EXE")
    [ "$got" = "$EXPECTED_SHA256" ] || { echo "SHA256 不匹配：$got" >&2; exit 1; }
fi

command -v docker >/dev/null 2>&1 || { echo "拆 MSI 需要 Docker（7z）" >&2; exit 2; }

case "$(uname -m)" in
    arm64|aarch64) DOCKER_PLATFORM=linux/arm64 ;;
    x86_64|amd64) DOCKER_PLATFORM=linux/amd64 ;;
    *) echo "不支持的宿主架构：$(uname -m)" >&2; exit 2 ;;
esac

TMP="$ROOT/.cache/windows"
rm -rf "$TMP"
mkdir -p "$TMP"
cp "$EXE" "$TMP/installer.exe"

# WiX Burn 的 exe 由 PE 头 + 两个 cab 组成。第二个 cab 里是 a0..a7 八个 MSI：
# a4/a5 = Spice Agent x64/x86，a6/a7 = QEMU guest agent x64/x86。
python3 - "$TMP/installer.exe" "$TMP/second.cab" <<'PY'
import sys
data = open(sys.argv[1], 'rb').read()
offs = []
pos = 0
while True:
    pos = data.find(b'MSCF', pos)
    if pos < 0:
        break
    offs.append(pos)
    pos += 4
if len(offs) < 2:
    raise SystemExit('没有找到第二个 cab')
open(sys.argv[2], 'wb').write(data[offs[1]:])
print('second cab offset:', offs[1])
PY

docker run --rm --platform "$DOCKER_PLATFORM" \
    -v "$TMP:/in" debian:12 bash -lc '
set -e
apt-get update -qq
apt-get install -y -qq p7zip-full >/dev/null
rm -rf /in/out && mkdir -p /in/out
7z x -y /in/second.cab -o/in/out >/dev/null
' 2>&1 | tail -5

for pair in "a4:spice-vdagent-x64.msi" "a5:spice-vdagent-x86.msi" "a6:qemu-ga-x64.msi" "a7:qemu-ga-x86.msi"; do
    src=${pair%%:*}
    dst=${pair##*:}
    [ -f "$TMP/out/$src" ] || { echo "缺少 ${src}，安装器结构可能变了" >&2; exit 1; }
    cp "$TMP/out/$src" "$WIN/msi/$dst"
done

echo "==> 完成"
sha256_file "$EXE"
for f in "$WIN"/msi/*.msi; do
    printf '%s  %s\n' "$(sha256_file "$f")" "$(basename "$f")"
done
