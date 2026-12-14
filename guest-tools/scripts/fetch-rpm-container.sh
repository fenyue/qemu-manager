#!/usr/bin/env bash
# 在 AlmaLinux 8/9 容器内运行：下载 qemu-guest-agent 和 spice-vdagent
# 以及容器里没有、客户机可能缺的运行库。只输出到 /out。
set -euo pipefail

EL=${1:?el}
ARCH=${2:?arch}
export DNF_SKIP_BROKEN_IS_FINE=1

if [ "$(uname -m)" != "$ARCH" ]; then
    echo "容器架构是 $(uname -m)，不是 $ARCH" >&2
    exit 3
fi

WORK=$(mktemp -d)
trap 'rm -rf "$WORK"' EXIT

# 基础镜像里已经有 glibc/systemd/glib2/dbus，所以这里只会下载代理本身
# 和客户机桌面常见但基础镜像没有的 X11/alsa/drm 运行库。GTK 不作为硬依赖。
dnf install -y -q --downloadonly --destdir="$WORK/all" \
    --setopt=install_weak_deps=False \
    qemu-guest-agent spice-vdagent >/dev/null

mkdir -p /out/qga /out/spice
rm -f /out/qga/*.rpm /out/spice/*.rpm

for f in "$WORK"/all/*.rpm; do
    [ -e "$f" ] || continue
    case "$(basename "$f")" in
        qemu-guest-agent-*) cp "$f" /out/qga/ ;;
        *) cp "$f" /out/spice/ ;;
    esac
done

{
    for f in /out/qga/*.rpm /out/spice/*.rpm; do
        [ -e "$f" ] || continue
        rpm -qp --qf '%{NAME} %{VERSION}-%{RELEASE} %{ARCH}\n' "$f"
    done
} >/out/packages.txt
(
    cd /out
    find qga spice -type f -name '*.rpm' -print0 | sort -z | xargs -0 sha256sum >SHA256SUMS
)
echo "完成：qga=$(find /out/qga -name '*.rpm' | wc -l | tr -d ' ') spice=$(find /out/spice -name '*.rpm' | wc -l | tr -d ' ')"
