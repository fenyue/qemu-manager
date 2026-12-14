#!/usr/bin/env bash
# 客户机工具盘安装脚本：qemu-guest-agent（必需）+ spice-vdagent（图形桌面可选）。
# 只应在 Linux 客户机内以 root 运行；安装前会校验 ISO 根目录的 SHA256SUMS。
set -euo pipefail

SCRIPT_DIR=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
LOG=/var/log/qm-guest-tools-install.log
DRY_RUN=0
QGA_ONLY=0
FORCE_SPICE=0
BUNDLE_OVERRIDE=""

usage() {
    cat <<'EOF'
用法：sudo bash install.sh [选项]

选项：
  --dry-run          只识别系统和包组，不安装任何东西
  --qga-only         只装 qemu-guest-agent（服务器/无图形桌面）
  --with-spice       即使没检测到 GTK3，也尝试安装 spice-vdagent
  --bundle <名字>    手工指定包组，例如 focal-arm64、el8-aarch64
  -h, --help         显示本帮助
EOF
}

log() {
    printf '%s\n' "$*"
    if [ "$DRY_RUN" -eq 0 ] && [ -d /var/log ]; then
        printf '%s\n' "$*" >>"$LOG" 2>/dev/null || true
    fi
}

warn() {
    printf '提示：%s\n' "$*" >&2
}

die() {
    printf '错误：%s\n' "$*" >&2
    exit 1
}

while [ "$#" -gt 0 ]; do
    case "$1" in
        --dry-run) DRY_RUN=1 ;;
        --qga-only) QGA_ONLY=1 ;;
        --with-spice) FORCE_SPICE=1 ;;
        --bundle)
            shift
            [ "$#" -gt 0 ] || die "--bundle 后面要跟包组名字"
            BUNDLE_OVERRIDE=$1
            ;;
        -h|--help) usage; exit 0 ;;
        *) die "未知参数：$1（用 --help 看用法）" ;;
    esac
    shift
done

# 没有 /etc/os-release 或包管理器时，基本可以判定不是 Linux 客户机。
if [ ! -r /etc/os-release ] && ! command -v dpkg >/dev/null 2>&1 && ! command -v rpm >/dev/null 2>&1; then
    printf '这不是 Linux 客户机（找不到 /etc/os-release，也没有 dpkg/rpm）。\n' >&2
    printf '这个脚本只能在 Linux 客户机里运行；Windows 请用 windows\\install.ps1。\n' >&2
    exit 2
fi

if [ "$DRY_RUN" -eq 0 ] && [ "$(id -u)" -ne 0 ]; then
    die "请用 root 运行：sudo bash $0"
fi

if [ -e /lib/ld-musl-*.so.1 ] 2>/dev/null || [ -e /lib/ld-musl-*.so ] 2>/dev/null; then
    die "检测到 musl（Alpine 等），这套 glibc 离线包不适用；请用系统自带的 apk 安装 qemu-guest-agent。"
fi

detect_arch() {
    case "$(uname -m)" in
        aarch64|arm64) printf 'arm64\n' ;;
        x86_64|amd64) printf 'amd64\n' ;;
        *) return 1 ;;
    esac
}

detect_glibc() {
    local v=""
    if command -v getconf >/dev/null 2>&1; then
        v=$(getconf GNU_LIBC_VERSION 2>/dev/null | awk '{print $2}' || true)
        if [ -n "$v" ]; then
            printf '%s\n' "$v"
            return 0
        fi
    fi
    ldd --version 2>/dev/null | head -n1 | grep -oE '[0-9]+\.[0-9]+$' || true
}

ver_ge() {
    # ver_ge A B：A >= B 时为真
    [ "$(printf '%s\n%s\n' "$2" "$1" | sort -V | head -n1)" = "$2" ]
}

os_field() {
    # 从 /etc/os-release 取字段；变量不要 export，避免污染外部环境。
    local key=$1
    ( . /etc/os-release 2>/dev/null || true; eval "printf '%s' \"\${$key:-}\"" )
}

detect_deb_suite() {
    local id ver pretty project glibc
    id=$(os_field ID)
    ver=$(os_field VERSION_ID)
    pretty=$(os_field PRETTY_NAME)
    project=$(os_field PROJECT_CODENAME)
    glibc=$(detect_glibc)

    case "$id" in
        kylin)
            case "$pretty $project" in
                *V11*) printf 'jammy\n'; return 0 ;;
                *"SP1"*|*v10sp1*|*2503*|*2403*) printf 'focal\n'; return 0 ;;
                *"V10"*|*"V4"*|*juniper*) printf 'xenial\n'; return 0 ;;
            esac
            ;;
        uos|deepin)
            case "$ver" in
                20*|20) printf 'buster\n'; return 0 ;;
                23*|25*|*) printf 'jammy\n'; return 0 ;;
            esac
            ;;
        ubuntu)
            case "$ver" in
                16.04*|18.04*) printf 'xenial\n'; return 0 ;;
                20.04*) printf 'focal\n'; return 0 ;;
                22.04*|24.04*|25.*) printf 'jammy\n'; return 0 ;;
            esac
            ;;
        debian)
            case "$ver" in
                10*) printf 'buster\n'; return 0 ;;
                11*) printf 'focal\n'; return 0 ;;
                12*|13*) printf 'jammy\n'; return 0 ;;
            esac
            ;;
    esac

    # 发行版没认出来时按 glibc 选最老的兼容包组；宁可老一点，也不要装到跑不起来的新包。
    if [ -n "$glibc" ] && ver_ge "$glibc" 2.35; then printf 'jammy\n'; return 0; fi
    if [ -n "$glibc" ] && ver_ge "$glibc" 2.31; then printf 'focal\n'; return 0; fi
    if [ -n "$glibc" ] && ver_ge "$glibc" 2.28; then printf 'buster\n'; return 0; fi
    if [ -n "$glibc" ] && ver_ge "$glibc" 2.23; then printf 'xenial\n'; return 0; fi
    return 1
}

detect_rpm_family() {
    local id ver glibc
    id=$(os_field ID)
    ver=$(os_field VERSION_ID)
    glibc=$(detect_glibc)

    case "$id" in
        centos|almalinux|rocky|rhel|ol|oracle)
            case "$ver" in
                8*|8) printf 'el8\n'; return 0 ;;
                9*|9|10*) printf 'el9\n'; return 0 ;;
            esac
            ;;
        openeuler|openEuler)
            case "$ver" in
                20.03*|20*) printf 'el8\n'; return 0 ;;
                22.03*|24.03*|*) printf 'el9\n'; return 0 ;;
            esac
            ;;
        kylin)
            case "$ver $(os_field PRETTY_NAME)" in
                *V11*) printf 'el9\n'; return 0 ;;
                *) printf 'el8\n'; return 0 ;;
            esac
            ;;
        fedora)
            printf 'el9\n'; return 0 ;;
    esac

    if [ -n "$glibc" ] && ver_ge "$glibc" 2.34; then printf 'el9\n'; return 0; fi
    if [ -n "$glibc" ] && ver_ge "$glibc" 2.28; then printf 'el8\n'; return 0; fi
    return 1
}

verify_checksums() {
    local sums="$SCRIPT_DIR/../SHA256SUMS"
    if [ ! -f "$sums" ]; then
        warn "没有找到 ${sums}，跳过整盘校验（只建议在手工拷贝的测试环境这样做）"
        return 0
    fi
    if ! command -v sha256sum >/dev/null 2>&1; then
        warn "系统没有 sha256sum，跳过整盘校验"
        return 0
    fi
    log "校验工具盘文件完整性..."
    if ( cd "$SCRIPT_DIR/.." && sha256sum -c --quiet SHA256SUMS ); then
        log "  [OK] 校验通过"
    else
        die "工具盘文件校验失败：ISO 可能损坏或被改动，请重新挂载/重新制作。"
    fi
}

install_deb_dir() {
    local dir=$1 label=$2
    local -a safe=()
    local f pkg ver inst
    for f in "$dir"/*.deb; do
        [ -e "$f" ] || continue
        pkg=$(dpkg-deb -f "$f" Package)
        ver=$(dpkg-deb -f "$f" Version)
        inst=$(dpkg-query -W -f='${Version}' "$pkg" 2>/dev/null || true)
        if [ -n "$inst" ] && dpkg --compare-versions "$inst" ge "$ver"; then
            # 客户机里已有的版本更新时不降级，避免离线包把系统库换老。
            log "  跳过 ${pkg}（已安装 ${inst}，不低于包内 ${ver}）"
            continue
        fi
        safe+=("$f")
    done
    if [ "${#safe[@]}" -eq 0 ]; then
        log "  $label 已经是最新，无需安装"
        return 0
    fi
    DEBIAN_FRONTEND=noninteractive dpkg -i "${safe[@]}"
}

install_deb() {
    local suite=$1 arch=$2 dir spice_ok=1
    dir="$SCRIPT_DIR/packages/deb/${suite}-${arch}"
    [ -d "$dir/qga" ] || die "包组不存在或不完整：$dir/qga"
    ls "$dir/qga"/*.deb >/dev/null 2>&1 || die "包组里没有 qemu-guest-agent 安装包：$dir/qga"

    [ "$(dpkg --print-architecture)" = "$arch" ] || die "系统架构是 $(dpkg --print-architecture)，不是 ${arch}；请换对应架构的工具盘。"

    if [ "$QGA_ONLY" -eq 1 ]; then
        spice_ok=0
    elif [ "$suite" != "xenial" ] && ! dpkg -s libgtk-3-0 >/dev/null 2>&1; then
        # buster/focal/jammy 的 spice-vdagent 发行版包硬依赖 GTK3；xenial 的
        # 0.15.0 不依赖 GTK，所以 xenial 不做这个检查。
        if [ "$FORCE_SPICE" -eq 1 ]; then
            warn "没有检测到 GTK3；按 --with-spice 继续尝试，失败不影响 qemu-guest-agent。"
        else
            spice_ok=0
            log "没有检测到 GTK3（通常是无图形桌面/服务器），跳过剪贴板代理 spice-vdagent。"
        fi
    fi

    log "安装 qemu-guest-agent（$dir/qga）..."
    if ! install_deb_dir "$dir/qga" "qemu-guest-agent"; then
        log "第一次 dpkg 配置没有完成，按依赖顺序再试一次..."
        install_deb_dir "$dir/qga" "qemu-guest-agent" || die "qemu-guest-agent 安装失败；可尝试 apt-get -f install 查看缺什么。"
    fi

    if [ "$spice_ok" -eq 1 ] && [ -d "$dir/spice" ] && ls "$dir/spice"/*.deb >/dev/null 2>&1; then
        log "安装 spice-vdagent（$dir/spice）..."
        if ! install_deb_dir "$dir/spice" "spice-vdagent"; then
            warn "spice-vdagent 安装失败；qemu-guest-agent 已装好，剪贴板功能暂不可用。"
            warn "可尝试：sudo apt-get -f install；或确认系统已安装 libgtk-3-0。"
        fi
    elif [ "$spice_ok" -eq 1 ]; then
        warn "包组里没有 spice-vdagent（$dir/spice），跳过剪贴板代理。"
    fi
}

install_rpm() {
    local family=$1 arch=$2 dir spice_ok=1
    dir="$SCRIPT_DIR/packages/rpm/${family}-${arch}"
    [ -d "$dir/qga" ] || die "包组不存在或不完整：$dir/qga"
    ls "$dir/qga"/*.rpm >/dev/null 2>&1 || die "包组里没有 qemu-guest-agent 安装包：$dir/qga"

    if [ "$QGA_ONLY" -eq 1 ]; then
        spice_ok=0
    elif ! rpm -q gtk3 >/dev/null 2>&1; then
        if [ "$FORCE_SPICE" -eq 1 ]; then
            warn "没有检测到 gtk3；按 --with-spice 继续尝试，失败不影响 qemu-guest-agent。"
        else
            spice_ok=0
            log "没有检测到 gtk3（通常是无图形桌面/服务器），跳过剪贴板代理 spice-vdagent。"
        fi
    fi

    log "安装 qemu-guest-agent（$dir/qga）..."
    if command -v dnf >/dev/null 2>&1; then
        dnf install -y --nogpgcheck --disablerepo='*' "$dir/qga"/*.rpm \
            || dnf install -y --nogpgcheck "$dir/qga"/*.rpm \
            || die "qemu-guest-agent 安装失败；请查看 dnf 输出里的缺失依赖。"
    elif command -v yum >/dev/null 2>&1; then
        yum --nogpgcheck --disablerepo='*' localinstall -y "$dir/qga"/*.rpm \
            || yum --nogpgcheck localinstall -y "$dir/qga"/*.rpm \
            || die "qemu-guest-agent 安装失败；请查看 yum 输出里的缺失依赖。"
    else
        rpm -Uvh --replacepkgs "$dir/qga"/*.rpm || die "qemu-guest-agent 安装失败；系统没有 dnf/yum，无法自动补依赖。"
    fi

    if [ "$spice_ok" -eq 1 ] && [ -d "$dir/spice" ] && ls "$dir/spice"/*.rpm >/dev/null 2>&1; then
        log "安装 spice-vdagent（$dir/spice）..."
        if command -v dnf >/dev/null 2>&1; then
            dnf install -y --nogpgcheck --disablerepo='*' "$dir/spice"/*.rpm \
                || dnf install -y --nogpgcheck "$dir/spice"/*.rpm \
                || warn "spice-vdagent 安装失败；qemu-guest-agent 已装好，剪贴板功能暂不可用。"
        elif command -v yum >/dev/null 2>&1; then
            yum --nogpgcheck --disablerepo='*' localinstall -y "$dir/spice"/*.rpm \
                || yum --nogpgcheck localinstall -y "$dir/spice"/*.rpm \
                || warn "spice-vdagent 安装失败；qemu-guest-agent 已装好，剪贴板功能暂不可用。"
        else
            rpm -Uvh --replacepkgs "$dir/spice"/*.rpm || warn "spice-vdagent 安装失败；qemu-guest-agent 已装好。"
        fi
    elif [ "$spice_ok" -eq 1 ]; then
        warn "包组里没有 spice-vdagent（$dir/spice），跳过剪贴板代理。"
    fi
}

enable_unit() {
    local unit=$1
    if command -v systemctl >/dev/null 2>&1; then
        systemctl enable "$unit" >/dev/null 2>&1 || true
        systemctl restart "$unit" >/dev/null 2>&1 || systemctl start "$unit" >/dev/null 2>&1 || true
        if systemctl is-active --quiet "$unit" 2>/dev/null; then
            log "  [OK] $unit 已运行"
        else
            warn "$unit 没有运行；稍后用 systemctl status $unit 查看原因"
        fi
    elif command -v service >/dev/null 2>&1; then
        service "$unit" start >/dev/null 2>&1 || true
        log "  [提示] 已尝试用 service 启动 ${unit}（系统没有 systemd）"
    else
        warn "系统没有 systemctl/service，无法自动启动 $unit"
    fi
}

check_virtio_port() {
    local port=$1 label=$2
    if [ -e "/dev/virtio-ports/$port" ]; then
        log "  [OK] $label 通道存在：/dev/virtio-ports/$port"
    else
        warn "没有找到 $label 通道 /dev/virtio-ports/$port"
        warn "这台虚拟机启动时可能没带通道。请回到管理器，停止后用管理器重新启动它（不要用 UTM 直接启动），再运行本脚本。"
    fi
}

print_installed() {
    if command -v dpkg-query >/dev/null 2>&1; then
        dpkg-query -W -f='  ${Package} ${Version}\n' qemu-guest-agent spice-vdagent 2>/dev/null || true
    elif command -v rpm >/dev/null 2>&1; then
        local p
        for p in qemu-guest-agent spice-vdagent; do
            if rpm -q "$p" >/dev/null 2>&1; then
                rpm -q "$p" | sed 's/^/  /'
            fi
        done
    fi
}

package_installed() {
    local name=$1
    if command -v dpkg-query >/dev/null 2>&1; then
        dpkg-query -W -f='${Status}' "$name" 2>/dev/null | grep 'install ok installed' >/dev/null
    elif command -v rpm >/dev/null 2>&1; then
        rpm -q "$name" >/dev/null 2>&1
    else
        return 1
    fi
}

count_pkgs() {
    [ -d "$1" ] || { printf '0\n'; return 0; }
    find "$1" -maxdepth 1 -type f \( -name '*.deb' -o -name '*.rpm' \) | wc -l | tr -d ' '
}

ARCH=$(detect_arch) || die "不支持的 CPU 架构：$(uname -m)（目前只做 arm64/aarch64 和 amd64/x86_64）"
GLIBC=$(detect_glibc || true)
[ -n "$GLIBC" ] || GLIBC="未知"

log "=== QEMU 客户机工具盘 ==="
log "系统：$(os_field PRETTY_NAME)（ID=$(os_field ID)，版本=$(os_field VERSION_ID)）"
log "架构：${ARCH}（$(uname -m)）"
log "glibc：$GLIBC"

if command -v dpkg >/dev/null 2>&1; then
    FAMILY=deb
    if [ -n "$BUNDLE_OVERRIDE" ]; then
        case "$BUNDLE_OVERRIDE" in
            */*) BUNDLE=$BUNDLE_OVERRIDE ;;
            *) BUNDLE="deb/$BUNDLE_OVERRIDE" ;;
        esac
    else
        SUITE=$(detect_deb_suite) || die "无法判断这个系统该用哪个 Debian 包组；请用 --bundle 手工指定。"
        BUNDLE="deb/${SUITE}-${ARCH}"
    fi
    BUNDLE_DIR="$SCRIPT_DIR/packages/$BUNDLE"
elif command -v rpm >/dev/null 2>&1; then
    FAMILY=rpm
    if [ -n "$BUNDLE_OVERRIDE" ]; then
        case "$BUNDLE_OVERRIDE" in
            */*) BUNDLE=$BUNDLE_OVERRIDE ;;
            *) BUNDLE="rpm/$BUNDLE_OVERRIDE" ;;
        esac
    else
        FAMILY_NAME=$(detect_rpm_family) || die "无法判断这个系统该用哪个 RPM 包组；请用 --bundle 手工指定。"
        BUNDLE="rpm/${FAMILY_NAME}-${ARCH}"
    fi
    # RPM 目录用 aarch64/x86_64 命名，和 uname 的 arm64/amd64 不同。
    # 如果 --bundle 已经写成了 aarch64/x86_64，就不要再追加一次。
    case "$ARCH" in
        arm64)
            case "$BUNDLE" in
                *-aarch64) ;;
                *) BUNDLE="${BUNDLE%-arm64}-aarch64" ;;
            esac
            ;;
        amd64)
            case "$BUNDLE" in
                *-x86_64) ;;
                *) BUNDLE="${BUNDLE%-amd64}-x86_64" ;;
            esac
            ;;
    esac
    BUNDLE_DIR="$SCRIPT_DIR/packages/$BUNDLE"
else
    die "系统里既没有 dpkg 也没有 rpm，无法安装。"
fi

log "包组：$BUNDLE"
[ -d "$BUNDLE_DIR" ] || die "包组目录不存在：${BUNDLE_DIR}（工具盘不完整，或 --bundle 写错了）"

if [ "$DRY_RUN" -eq 1 ]; then
    log "将要安装："
    log "  qemu-guest-agent 相关文件：$(count_pkgs "$BUNDLE_DIR/qga") 个"
    if [ -d "$BUNDLE_DIR/spice" ]; then
        log "  spice-vdagent 相关文件：$(count_pkgs "$BUNDLE_DIR/spice") 个"
    fi
    log "dry-run：没有改动系统。去掉 --dry-run 即可安装。"
    exit 0
fi

verify_checksums

if [ "$FAMILY" = "deb" ]; then
    install_deb "$(basename "$BUNDLE" | cut -d- -f1)" "$ARCH"
else
    install_rpm "$(basename "$BUNDLE" | cut -d- -f1)" "$( [ "$ARCH" = "arm64" ] && printf aarch64 || printf x86_64 )"
fi

log "配置开机启动..."
enable_unit qemu-guest-agent
if [ "$QGA_ONLY" -eq 0 ] && package_installed spice-vdagent; then
    enable_unit spice-vdagentd
fi

log "检查 virtio 通道..."
check_virtio_port org.qemu.guest_agent.0 "qemu-guest-agent"
if package_installed spice-vdagent; then
    check_virtio_port com.redhat.spice.0 "spice-vdagent"
fi

log "已安装的版本："
print_installed

log "完成。回到管理器刷新页面；如果 IP 仍为空，先确认上面的通道提示。"
