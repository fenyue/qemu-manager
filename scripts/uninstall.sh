#!/usr/bin/env bash
# Uninstall the user LaunchAgent. State, logs and VM disks are left untouched.
set -euo pipefail

BIN="${QM_BIN:-/Users/example/apps/tools/qemu-manager/bin/qemu-manager}"

if [[ ! -x "$BIN" ]]; then
  echo "uninstall.sh: 未找到可执行文件 $BIN（可用 QM_BIN 指定）" >&2
  exit 1
fi

exec "$BIN" uninstall-service "$@"
