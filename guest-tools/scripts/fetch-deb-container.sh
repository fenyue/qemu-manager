#!/usr/bin/env bash
# 在对应发行版容器内运行：求 qemu-guest-agent / spice-vdagent 的依赖闭包并下载。
# 只输出到 /out/qga 和 /out/spice；不修改容器外的系统。
set -euo pipefail

SUITE=${1:?suite}
ARCH=${2:?arch}
export DEBIAN_FRONTEND=noninteractive

case "$ARCH" in
    arm64) UBUNTU_HOST="http://ports.ubuntu.com/ubuntu-ports" ;;
    amd64) UBUNTU_HOST="http://archive.ubuntu.com/ubuntu" ;;
    *) echo "不支持的架构：$ARCH" >&2; exit 2 ;;
esac

case "$SUITE" in
    xenial)
        cat >/etc/apt/sources.list <<EOF
deb $UBUNTU_HOST xenial main universe
deb $UBUNTU_HOST xenial-updates main universe
deb $UBUNTU_HOST xenial-security main universe
EOF
        apt-get -o Acquire::Check-Valid-Until=false -o Acquire::AllowInsecureRepositories=true update -qq
        ;;
    buster)
        cat >/etc/apt/sources.list <<EOF
deb http://archive.debian.org/debian buster main
deb http://archive.debian.org/debian-security buster/updates main
EOF
        apt-get -o Acquire::Check-Valid-Until=false -o Acquire::AllowInsecureRepositories=true update -qq
        ;;
    focal)
        cat >/etc/apt/sources.list <<EOF
deb $UBUNTU_HOST focal main universe
deb $UBUNTU_HOST focal-updates main universe
deb $UBUNTU_HOST focal-security main universe
EOF
        apt-get update -qq
        ;;
    jammy)
        cat >/etc/apt/sources.list <<EOF
deb $UBUNTU_HOST jammy main universe
deb $UBUNTU_HOST jammy-updates main universe
deb $UBUNTU_HOST jammy-security main universe
EOF
        apt-get update -qq
        ;;
    *)
        echo "未知 suite：$SUITE" >&2
        exit 2
        ;;
esac

if [ "$(dpkg --print-architecture)" != "$ARCH" ]; then
    echo "容器架构是 $(dpkg --print-architecture)，不是 $ARCH" >&2
    exit 3
fi

apt-get install -y -qq apt-rdepends >/dev/null

WORK=$(mktemp -d)
trap 'rm -rf "$WORK"' EXIT
cd "$WORK"

# 包名行以字母/数字开头，依赖说明行是缩进的；这里只取包名。
resolve() {
    apt-rdepends --follow=Depends,PreDepends "$1" 2>/dev/null \
        | awk '/^[a-zA-Z0-9]/ {print $1}' \
        | sort -u
}

resolve qemu-guest-agent >qga.all
resolve spice-vdagent >spice.all
resolve libgtk-3-0 >gtk.all || true

# spice 的直接依赖里包含 GTK；先记下来，后面把 GTK 整棵子树从精简包里去掉。
apt-cache depends --no-recommends --no-suggests spice-vdagent 2>/dev/null \
    | awk '/^[[:space:]]+(Depends|PreDepends):/ {print $2}' \
    | sed 's/:any$//' \
    | sort -u >spice.direct

cat >core.txt <<'EOF'
base-files
base-passwd
bash
coreutils
dash
debconf
diffutils
dpkg
findutils
gcc-10-base
gcc-11-base
gcc-12-base
gcc-5-base
gcc-6-base
gcc-7-base
gcc-8-base
gcc-9-base
grep
hostname
init-system-helpers
insserv
libacl1
libattr1
libblkid1
libbz2-1.0
libc-bin
libc6
libcrypt1
libgcc-s1
libgcc1
liblzma5
libmount1
libselinux1
libzstd1
login
lsb-base
mawk
mount
passwd
perl-base
sed
sensible-utils
startpar
sysvinit-utils
tar
tzdata
ucf
util-linux
zlib1g
EOF
sort -u core.txt -o core.txt

# 去掉虚拟包（apt-cache policy 的 Candidate 为 (none)）。
# 注意：这里不能写 `apt-cache policy ... | grep -q`。grep -q 命中后立刻退出，
# 会让 apt-cache 收到 SIGPIPE；在 pipefail 下整条判断变成失败，包会被静默漏掉。
filter_real() {
    while IFS= read -r p; do
        [ -n "$p" ] || continue
        policy=$(apt-cache policy "$p" 2>/dev/null || true)
        case "$policy" in
            *"Candidate: ("*) ;;
            *"Candidate: "*) printf '%s\n' "$p" ;;
        esac
    done
}

resolve qemu-guest-agent | filter_real >qga.real
resolve spice-vdagent | filter_real >spice.real
resolve libgtk-3-0 2>/dev/null | filter_real >gtk.real || true
filter_real <spice.direct >spice.direct.real

# 精简包 = qga 闭包 + spice 直接依赖 + (spice 闭包 - GTK 闭包)，再减去核心系统包。
comm -23 spice.real gtk.real >spice.without-gtk
cat spice.direct.real spice.without-gtk | sort -u >spice.keep
comm -23 qga.real core.txt >qga.final
comm -23 spice.keep core.txt >spice.step1
comm -23 spice.step1 qga.real >spice.final
printf 'libgtk-3-0\n' >gtk.name
comm -23 spice.final gtk.name >spice.final2

for f in qga.final spice.final2; do
    if [ ! -s "$f" ]; then
        echo "$f 为空，依赖解析异常" >&2
        exit 4
    fi
done

mkdir -p "$WORK/debs/qga" "$WORK/debs/spice"
(
    cd "$WORK/debs/qga"
    while IFS= read -r p; do
        apt-get download "$p" >/dev/null 2>&1 || { echo "下载失败：$p" >&2; exit 5; }
    done <"$WORK/qga.final"
)
(
    cd "$WORK/debs/spice"
    while IFS= read -r p; do
        apt-get download "$p" >/dev/null 2>&1 || { echo "下载失败：$p" >&2; exit 5; }
    done <"$WORK/spice.final2"
)

rm -f /out/qga/*.deb /out/spice/*.deb
cp "$WORK"/debs/qga/*.deb /out/qga/
cp "$WORK"/debs/spice/*.deb /out/spice/

{
    for f in /out/qga/*.deb /out/spice/*.deb; do
        dpkg-deb -f "$f" Package Version Architecture
    done
} >/out/packages.txt
(
    cd /out
    find qga spice -type f -name '*.deb' -print0 | sort -z | xargs -0 sha256sum >SHA256SUMS
)
echo "完成：qga=$(find /out/qga -name '*.deb' | wc -l | tr -d ' ') spice=$(find /out/spice -name '*.deb' | wc -l | tr -d ' ')"
