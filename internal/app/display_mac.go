//go:build darwin

package app

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"qemu-manager/internal/qemu"
	"qemu-manager/internal/qmerr"
)

func initDisplayHooks(s *Service) {
	s.launchViewer = launchViewerProcess
	s.findViewer = findViewerProcess
	s.focusViewer = focusViewerWindow
	s.openURL = openWithLaunchServices
}

const (
	pgrepBin     = "/usr/bin/pgrep"
	osascriptBin = "/usr/bin/osascript"
)

// Display launches the local VNC viewer for a running VM. TigerVNC is preferred;
// the vnc:// URL handler is the fallback. An already running viewer for the
// same address is raised instead of launching a second window.
func (s *Service) Display(ctx context.Context, id string) (DisplayResult, error) {
	vm, err := s.get(id)
	if err != nil {
		return DisplayResult{}, err
	}
	state := s.mgr.Runtime(id).State
	if state != "running" {
		return DisplayResult{}, qmerr.New("vm_not_running", 409, "虚拟机未运行，无法显示").
			WithDetail("id", id).WithDetail("state", state)
	}
	if vm.Display.VNCPort <= 0 {
		return DisplayResult{}, qmerr.New("vm_not_running", 409, "虚拟机 VNC 端口未就绪").
			WithDetail("id", id)
	}
	bindHost := qemu.BindHost(s.cfg, vm)
	address := net.JoinHostPort(bindHost, strconv.Itoa(vm.Display.VNCPort))
	vncURL := "vnc://" + address

	if pid, ok := s.findViewer(address); ok {
		if err := s.focusViewer(vm.Name, pid); err != nil {
			s.log.Warn("vnc viewer focus failed", "vm", id, "pid", pid, "error", err)
		}
		s.log.Info("vnc viewer focused", "vm", id, "pid", pid, "address", address)
		return DisplayResult{Focused: true, Viewer: "tigervnc", VNCURL: vncURL}, nil
	}

	firstErr := s.launchViewer(s.cfg.VNCViewer, address)
	if firstErr == nil {
		s.log.Info("vnc viewer launched", "vm", id, "address", address)
		return DisplayResult{Launched: true, Viewer: "tigervnc", VNCURL: vncURL}, nil
	}
	if err := s.openURL(vncURL); err == nil {
		s.log.Info("vnc viewer fallback", "vm", id, "url", vncURL)
		return DisplayResult{Launched: true, Viewer: "open", Fallback: true, VNCURL: vncURL}, nil
	} else {
		return DisplayResult{}, qmerr.New("display_failed", 500, "TigerVNC 与 open 均启动失败").
			WithDetail("id", id).
			WithDetail("vnc_url", vncURL).
			WithDetail("tigervnc_error", firstErr.Error()).
			WithDetail("open_error", err.Error())
	}
}

// findViewerProcess looks for a vncviewer process connected to address.
func findViewerProcess(address string) (int, bool) {
	_, portText, err := net.SplitHostPort(address)
	if err != nil {
		return 0, false
	}
	port, err := strconv.Atoi(portText)
	if err != nil {
		return 0, false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	pattern := "vncviewer .*" + regexp.QuoteMeta(address)
	out, err := exec.CommandContext(ctx, pgrepBin, "-f", pattern).Output()
	if err != nil {
		return 0, false
	}
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		pid, err := strconv.Atoi(strings.TrimSpace(line))
		if err != nil || pid <= 0 || !viewerProcessAlive(pid) {
			continue
		}
		if viewerConnected(pid, port) {
			return pid, true
		}
		// A viewer left over from a previous run is disconnected; it must not
		// suppress a fresh window. Reap it before launching the replacement.
		_ = signalViewer(pid)
	}
	return 0, false
}

// viewerConnected reports whether pid has an established TCP connection to the
// VNC port. A running viewer showing "connection lost" is not reusable.
func viewerConnected(pid, port int) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "/usr/sbin/lsof",
		"-nP", "-a", "-p", strconv.Itoa(pid),
		"-iTCP:"+strconv.Itoa(port), "-sTCP:ESTABLISHED").Output()
	if err != nil {
		return false
	}
	return strings.Contains(string(out), "ESTABLISHED")
}

func signalViewer(pid int) error {
	return syscall.Kill(pid, syscall.SIGTERM)
}

// viewerProcessAlive filters zombies. pgrep keeps matching a killed viewer
// until its parent reaps it, and a zombie must not suppress a new window.
func viewerProcessAlive(pid int) bool {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "/bin/ps", "-p", strconv.Itoa(pid), "-o", "stat=").Output()
	if err != nil {
		return false
	}
	stat := strings.TrimSpace(string(out))
	return stat != "" && !strings.HasPrefix(stat, "Z")
}

// focusViewerWindow raises the TigerVNC window whose title contains the VM name.
// Automation permission is granted by macOS on first use; failures are logged by
// the caller and never block the display result.
func focusViewerWindow(name string, pid int) error {
	const script = `on run argv
	set targetPid to (item 1 of argv) as integer
	set needle to item 2 of argv
	tell application "System Events"
		repeat with p in (every process whose unix id is targetPid)
			set frontmost of p to true
			repeat with w in windows of p
				if needle is not "" and (name of w contains needle) then
					try
						perform action "AXRaise" of w
					end try
				end if
			end repeat
		end repeat
	end tell
end run`
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, osascriptBin, "-e", script, "--",
		strconv.Itoa(pid), name).CombinedOutput()
	if err != nil {
		return fmt.Errorf("osascript 置前失败：%v %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// launchViewerProcess starts the viewer in its own process group. A goroutine
// reaps it on exit; the manager must not block on a GUI application.
func launchViewerProcess(binary, address string) error {
	if binary == "" {
		return fmt.Errorf("未配置 VNC viewer 路径")
	}
	if st, err := os.Stat(binary); err != nil || st.IsDir() {
		return fmt.Errorf("VNC viewer 不可用：%s", binary)
	}
	devnull, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		return fmt.Errorf("打开 %s 失败：%w", os.DevNull, err)
	}
	defer devnull.Close()

	cmd := exec.Command(binary, address)
	cmd.Stdout = devnull
	cmd.Stderr = devnull
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("启动 TigerVNC 失败：%w", err)
	}
	go func() { _ = cmd.Wait() }()
	return nil
}

// openWithLaunchServices asks macOS to open a vnc:// URL.
func openWithLaunchServices(url string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "/usr/bin/open", url).CombinedOutput()
	if err != nil {
		return fmt.Errorf("open %s 失败：%v %s", url, err, string(out))
	}
	return nil
}
