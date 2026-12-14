#!/usr/bin/env bash
# Build and install the binary under ~/apps/tools/qemu-manager/bin.
# --service additionally installs the user LaunchAgent.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
BIN_DIR="${QM_BIN_DIR:-/Users/example/apps/tools/qemu-manager/bin}"
BIN="${BIN_DIR}/qemu-manager"

SERVICE=0
NO_BUILD=0
SERVICE_ARGS=()

usage() {
  cat <<'EOF'
用法: scripts/install.sh [--service] [--no-build] [-- <install-service flags>]

  --service   复制二进制后执行 install-service
  --no-build  跳过 scripts/build.sh，直接复制已有的 bin/qemu-manager
  --          后续参数原样传给 install-service（如 --dry-run --manager-port 8899）

环境变量:
  QM_BIN_DIR  安装目录，默认 /Users/example/apps/tools/qemu-manager/bin
EOF
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --service) SERVICE=1 ;;
    --no-build) NO_BUILD=1 ;;
    --) shift; SERVICE_ARGS=("$@"); break ;;
    -h|--help) usage; exit 0 ;;
    *) echo "install.sh: 未知参数 $1" >&2; usage >&2; exit 2 ;;
  esac
  shift
done

if [[ "$NO_BUILD" -eq 0 ]]; then
  "$ROOT/scripts/build.sh"
fi

if [[ ! -x "$ROOT/bin/qemu-manager" ]]; then
  echo "install.sh: $ROOT/bin/qemu-manager 不存在，请先运行 scripts/build.sh" >&2
  exit 1
fi

install -d -m 0755 "$BIN_DIR"
install -m 0755 "$ROOT/bin/qemu-manager" "$BIN"
echo "installed $BIN"

if [[ "$SERVICE" -eq 1 ]]; then
  if [[ ${#SERVICE_ARGS[@]} -gt 0 ]]; then
    "$BIN" install-service "${SERVICE_ARGS[@]}"
  else
    "$BIN" install-service
  fi
fi
