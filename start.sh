#!/usr/bin/env bash
# Start the manager from the directory containing this script.
set -euo pipefail

DIR="$(cd "$(dirname "$0")" && pwd)"
BIN="$DIR/qemu-manager"
if [[ ! -x "$BIN" ]]; then
    echo "找不到可执行文件：$BIN" >&2
    exit 1
fi

# macOS 15+ 的本地网络隐私会拦住 LaunchAgent 下的 Homebrew QEMU。启动前按当前
# 网段自动放行；已配置时静默跳过，需要管理员权限时提示。设置 QM_SKIP_LOCAL_NETWORK=1
# 可跳过。非 macOS 平台不进入这段。
if [[ "$(uname -s)" == "Darwin" && "${QM_SKIP_LOCAL_NETWORK:-0}" != "1" ]]; then
    "$BIN" setup-local-network --auto --quiet || \
        echo "警告：本地网络放行未完成；NAT 客户机可能无法访问局域网。可运行：$BIN setup-local-network" >&2
fi

ARGS=(serve)
if [[ -f "$DIR/config.json" ]]; then
    ARGS+=(--config "$DIR/config.json")
fi
exec "$BIN" "${ARGS[@]}" "$@"
