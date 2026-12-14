package app

import (
	"context"
	"strconv"
	"time"

	"qemu-manager/internal/qemu"
)

// Clipboard status values.
//
// open means the guest opened the virtio port. In a normal guest that is
// spice-vdagent, but firmware (UEFI) opens the same port on its own, so open
// does not prove the agent is running. agent_missing means the VM runs, QMP
// answered and the port is closed: that direction is reliable. unknown means
// there is no QMP channel or the query failed; stopped means the VM is not
// running.
const (
	ClipboardStatusOpen         = "open"
	ClipboardStatusAgentMissing = "agent_missing"
	ClipboardStatusUnknown      = "unknown"
	ClipboardStatusStopped      = "stopped"
)

// clipboardQueryTimeout bounds the whole status lookup. The manager applies a
// shorter per-QMP-command deadline; this is a safety net for the HTTP request.
const clipboardQueryTimeout = time.Second

// Clipboard returns the host-side clipboard configuration and guest-side setup
// commands. Text only: the manager never implements file transfer.
func (s *Service) Clipboard(ctx context.Context, id string) (ClipboardInfo, error) {
	vm, err := s.get(id)
	if err != nil {
		return ClipboardInfo{}, err
	}

	status := ClipboardStatusStopped
	switch s.mgr.Runtime(id).State {
	case qemu.StateRunning:
		queryCtx, cancel := context.WithTimeout(ctx, clipboardQueryTimeout)
		open, known, _ := s.mgr.ClipboardAgentOpen(queryCtx, id)
		cancel()
		switch {
		case !known:
			status = ClipboardStatusUnknown
		case open:
			status = ClipboardStatusOpen
		default:
			status = ClipboardStatusAgentMissing
		}
	case qemu.StateExternal:
		// Running outside the manager: no QMP channel exists, so the guest side
		// cannot be observed.
		status = ClipboardStatusUnknown
	}

	port := s.cfg.ManagerPort()
	scheme := "http"
	if s.cfg.TLS {
		scheme = "https"
	}
	console := scheme + "://127.0.0.1:" + strconv.Itoa(port) + "/console/" + vm.ID
	return ClipboardInfo{
		Enabled:    true,
		Status:     status,
		GuestAgent: "spice-vdagent",
		ConsoleURL: console,
		Commands: []string{
			"Debian/Ubuntu/UOS/Kylin: sudo apt install spice-vdagent",
			"RHEL/CentOS/openEuler: sudo dnf install spice-vdagent",
			"Windows: 安装 virtio-win 里的 spice-vdagent",
			"装好后执行: systemctl --user restart spice-vdagent（Windows 重启服务）",
		},
		Note: "剪贴板默认已开启；状态反映的是客户机是否打开了剪贴板端口，不能证明代理程序一定在运行：固件也可能打开该端口，能否真的复制粘贴请在网页控制台试一次。浏览器里 Ctrl+C/Ctrl+V 由 noVNC 的剪贴板面板转发；只支持文本，不支持文件。",
	}, nil
}
