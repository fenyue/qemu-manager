#!/usr/bin/env bash
# Start the manager from the directory containing this script.
set -euo pipefail

DIR="$(cd "$(dirname "$0")" && pwd)"
BIN="$DIR/qemu-manager"
if [[ ! -x "$BIN" ]]; then
    echo "找不到可执行文件：$BIN" >&2
    exit 1
fi

ARGS=(serve)
if [[ -f "$DIR/config.json" ]]; then
    ARGS+=(--config "$DIR/config.json")
fi
exec "$BIN" "${ARGS[@]}" "$@"
