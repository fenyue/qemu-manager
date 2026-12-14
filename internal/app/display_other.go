//go:build !darwin

package app

import (
	"context"
	"fmt"
	"os/exec"
	"runtime"
	"time"

	"qemu-manager/internal/qmerr"
)

func initDisplayHooks(s *Service) {
	s.launchViewer = func(string, string) error {
		return fmt.Errorf("本平台没有本地 VNC viewer，使用网页控制台")
	}
	s.findViewer = func(string) (int, bool) { return 0, false }
	s.focusViewer = func(string, int) error { return nil }
	s.openURL = openBrowserURL
}

// Display opens the built-in noVNC console in the default browser. Windows and
// Linux do not need TigerVNC, so the manager stays a single portable binary.
func (s *Service) Display(ctx context.Context, id string) (DisplayResult, error) {
	vm, err := s.get(id)
	if err != nil {
		return DisplayResult{}, err
	}
	if state := s.mgr.Runtime(id).State; state != "running" {
		return DisplayResult{}, qmerr.New("vm_not_running", 409, "虚拟机未运行，无法显示").
			WithDetail("id", id).WithDetail("state", state)
	}
	if vm.Display.VNCPort <= 0 {
		return DisplayResult{}, qmerr.New("vm_not_running", 409, "虚拟机 VNC 端口未就绪").
			WithDetail("id", id)
	}
	port := s.cfg.ManagerPort()
	if port == 0 {
		return DisplayResult{}, qmerr.New("display_failed", 500, "无法确定管理器端口")
	}
	scheme := "http"
	if s.cfg.TLS {
		scheme = "https"
	}
	consoleURL := fmt.Sprintf("%s://127.0.0.1:%d/console/%s", scheme, port, id)
	if err := s.openURL(consoleURL); err != nil {
		return DisplayResult{}, qmerr.New("display_failed", 500, "打开浏览器失败").
			WithDetail("url", consoleURL).WithDetail("error", err.Error())
	}
	s.log.Info("novnc console opened", "vm", id, "url", consoleURL)
	return DisplayResult{Launched: true, Viewer: "novnc", VNCURL: consoleURL}, nil
}

func openBrowserURL(url string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "windows":
		cmd = exec.CommandContext(ctx, "cmd", "/c", "start", "", url)
	default:
		cmd = exec.CommandContext(ctx, "xdg-open", url)
	}
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("%v %s", err, out)
	}
	return nil
}
