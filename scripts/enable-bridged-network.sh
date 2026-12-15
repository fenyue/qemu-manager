#!/usr/bin/env bash
# 启用 macOS socket_vmnet 桥接服务（需要输入 sudo 密码）。
# 用法：./2026-12-14-启用桥接网络.sh [en0]
# 安装后，qemu-manager 的“桥接”模式会把客户机直接接到该网卡的局域网。
set -euo pipefail

IFACE="${1:-en0}"
if [[ "$(uname -s)" != "Darwin" ]]; then
  echo "此脚本只适用于 macOS" >&2
  exit 1
fi
if ! command -v brew >/dev/null 2>&1; then
  echo "需要先安装 Homebrew（https://brew.sh）" >&2
  exit 1
fi
if ! ifconfig "$IFACE" >/dev/null 2>&1; then
  echo "网络接口 $IFACE 不存在；请用 ifconfig -l 查看可用接口" >&2
  exit 1
fi

BREW="$(brew --prefix)"
CLIENT="$BREW/opt/socket_vmnet/bin/socket_vmnet_client"
DAEMON="$BREW/opt/socket_vmnet/bin/socket_vmnet"
if [[ ! -x "$CLIENT" || ! -x "$DAEMON" ]]; then
  echo "==> 安装 socket_vmnet"
  brew install socket_vmnet
fi
if [[ ! -x "$CLIENT" || ! -x "$DAEMON" ]]; then
  echo "socket_vmnet 安装后仍找不到 $CLIENT" >&2
  exit 1
fi

SOCKET="/var/run/socket_vmnet.bridged.$IFACE"
LABEL="io.github.lima-vm.socket_vmnet.bridged.$IFACE"
PLIST="/Library/LaunchDaemons/$LABEL.plist"
LOGDIR="/var/log/socket_vmnet"
sudo mkdir -p "$LOGDIR"
TMP="$(mktemp)"
trap 'rm -f "$TMP"' EXIT
cat >"$TMP" <<EOF
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key>
	<string>$LABEL</string>
	<key>ProgramArguments</key>
	<array>
		<string>$DAEMON</string>
		<string>--vmnet-mode=bridged</string>
		<string>--vmnet-interface=$IFACE</string>
		<string>$SOCKET</string>
	</array>
	<key>StandardErrorPath</key>
	<string>$LOGDIR/bridged.$IFACE.stderr</string>
	<key>StandardOutPath</key>
	<string>$LOGDIR/bridged.$IFACE.stdout</string>
	<key>RunAtLoad</key>
	<true/>
	<key>KeepAlive</key>
	<true/>
	<key>UserName</key>
	<string>root</string>
	<key>ProcessType</key>
	<string>Interactive</string>
</dict>
</plist>
EOF

echo "==> 安装 launchd 服务 $LABEL"
sudo install -m 0644 -o root -g wheel "$TMP" "$PLIST"
sudo launchctl bootout system "$PLIST" 2>/dev/null || true
sudo launchctl bootstrap system "$PLIST"
sudo launchctl enable "system/$LABEL"
sudo launchctl kickstart -kp "system/$LABEL"

for _ in $(seq 1 20); do
  [[ -S "$SOCKET" ]] && break
  sleep 1
done
if [[ ! -S "$SOCKET" ]]; then
  echo "桥接 socket 未出现：$SOCKET" >&2
  echo "查看日志：$LOGDIR/bridged.$IFACE.stderr" >&2
  sudo launchctl print "system/$LABEL" >&2 || true
  exit 1
fi

ls -l "$SOCKET"
echo
echo "桥接服务已启动：$SOCKET"
echo "回到 qemu-manager：设置 → 网络 → 模式选“桥接”，保存后启动虚拟机。"
echo "客户机会通过 DHCP 获取 $IFACE 所在局域网的 IP。"
