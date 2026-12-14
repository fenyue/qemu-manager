#!/usr/bin/env bash
# 卸载客户机工具盘装上的两个代理。只删代理本体，不删可能被系统共用的依赖库。
set -euo pipefail

DRY_RUN=0
if [ "${1:-}" = "--dry-run" ]; then
    DRY_RUN=1
elif [ "${1:-}" = "-h" ] || [ "${1:-}" = "--help" ]; then
    cat <<'EOF'
用法：sudo bash uninstall.sh [--dry-run]

只停止并卸载 qemu-guest-agent 和 spice-vdagent；依赖库保留，避免影响客户机里别的程序。
EOF
    exit 0
fi

if [ "$DRY_RUN" -eq 0 ] && [ "$(id -u)" -ne 0 ]; then
    printf '错误：请用 root 运行：sudo bash %s\n' "$0" >&2
    exit 1
fi

log() { printf '%s\n' "$*"; }

stop_disable() {
    local unit=$1
    if command -v systemctl >/dev/null 2>&1; then
        systemctl stop "$unit" >/dev/null 2>&1 || true
        systemctl disable "$unit" >/dev/null 2>&1 || true
        log "已停止并禁用 $unit"
    fi
}

if [ "$DRY_RUN" -eq 1 ]; then
    log "dry-run：将停止并卸载 qemu-guest-agent、spice-vdagent，不改动系统。"
    exit 0
fi

stop_disable qemu-guest-agent
stop_disable spice-vdagentd

if command -v dpkg >/dev/null 2>&1; then
    dpkg -r qemu-guest-agent spice-vdagent 2>/dev/null || true
    log "已用 dpkg 卸载两个代理（依赖库保留）。"
elif command -v rpm >/dev/null 2>&1; then
    rpm -e qemu-guest-agent spice-vdagent 2>/dev/null || true
    log "已用 rpm 卸载两个代理（依赖库保留）。"
else
    printf '错误：系统里既没有 dpkg 也没有 rpm。\n' >&2
    exit 1
fi

log "完成。重新启动虚拟机后，管理器会回到无代理状态（IP 可能来自 QEMU 用户网络兜底）。"
