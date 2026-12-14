//go:build !darwin

package main

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"qemu-manager/internal/config"
)

// installServiceOther installs a user-level autostart entry on Linux/Windows.
// It deliberately avoids system-wide services: QEMU, state and TLS keys all
// belong to the invoking user.
func installServiceOther(cfg config.Config, bin string, dryRun bool, stdout, stderr io.Writer) int {
	args := serviceArgs(cfg, bin)
	switch runtime.GOOS {
	case "windows":
		startup, err := windowsStartupDir()
		if err != nil {
			fmt.Fprintf(stderr, "install-service: %v\n", err)
			return exitError
		}
		path := filepath.Join(startup, "qemu-manager.cmd")
		content := "@echo off\r\nstart \"QEMU Manager\" " + cmdQuote(args) + "\r\n"
		if dryRun {
			fmt.Fprintf(stdout, "将写入 %s：\n%s\n", path, content)
			return exitOK
		}
		if err := os.MkdirAll(startup, 0o755); err != nil {
			fmt.Fprintf(stderr, "install-service: %v\n", err)
			return exitError
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			fmt.Fprintf(stderr, "install-service: %v\n", err)
			return exitError
		}
		fmt.Fprintf(stdout, "已写入登录启动脚本：%s\n", path)
		return exitOK
	default:
		unitDir, err := os.UserConfigDir()
		if err != nil {
			fmt.Fprintf(stderr, "install-service: %v\n", err)
			return exitError
		}
		unitDir = filepath.Join(unitDir, "systemd", "user")
		path := filepath.Join(unitDir, "qemu-manager.service")
		content := "[Unit]\nDescription=QEMU Manager\nAfter=network.target\n\n" +
			"[Service]\nType=simple\nExecStart=" + systemdQuote(args) + "\nRestart=on-failure\nRestartSec=3\n\n" +
			"[Install]\nWantedBy=default.target\n"
		if dryRun {
			fmt.Fprintf(stdout, "将写入 %s：\n%s\n", path, content)
			return exitOK
		}
		if err := os.MkdirAll(unitDir, 0o755); err != nil {
			fmt.Fprintf(stderr, "install-service: %v\n", err)
			return exitError
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			fmt.Fprintf(stderr, "install-service: %v\n", err)
			return exitError
		}
		for _, command := range [][]string{
			{"systemctl", "--user", "daemon-reload"},
			{"systemctl", "--user", "enable", "--now", "qemu-manager.service"},
		} {
			if out, err := exec.Command(command[0], command[1:]...).CombinedOutput(); err != nil {
				fmt.Fprintf(stderr, "install-service: %s 失败：%v %s\n", strings.Join(command, " "), err, out)
				return exitError
			}
		}
		fmt.Fprintf(stdout, "已安装 systemd 用户服务：%s\n", path)
		return exitOK
	}
}

func uninstallServiceOther(dryRun bool, stdout, stderr io.Writer) int {
	switch runtime.GOOS {
	case "windows":
		startup, err := windowsStartupDir()
		if err != nil {
			fmt.Fprintf(stderr, "uninstall-service: %v\n", err)
			return exitError
		}
		path := filepath.Join(startup, "qemu-manager.cmd")
		if dryRun {
			fmt.Fprintf(stdout, "将删除 %s\n", path)
			return exitOK
		}
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			fmt.Fprintf(stderr, "uninstall-service: %v\n", err)
			return exitError
		}
		fmt.Fprintf(stdout, "已删除 %s\n", path)
		return exitOK
	default:
		unitDir, err := os.UserConfigDir()
		if err != nil {
			fmt.Fprintf(stderr, "uninstall-service: %v\n", err)
			return exitError
		}
		path := filepath.Join(unitDir, "systemd", "user", "qemu-manager.service")
		if dryRun {
			fmt.Fprintf(stdout, "将停止并删除 %s\n", path)
			return exitOK
		}
		_ = exec.Command("systemctl", "--user", "disable", "--now", "qemu-manager.service").Run()
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			fmt.Fprintf(stderr, "uninstall-service: %v\n", err)
			return exitError
		}
		_ = exec.Command("systemctl", "--user", "daemon-reload").Run()
		fmt.Fprintf(stdout, "已卸载 %s\n", path)
		return exitOK
	}
}

func serviceArgs(cfg config.Config, bin string) []string {
	args := []string{bin, "serve"}
	if cfg.ConfigFile != "" {
		return append(args, "--config", cfg.ConfigFile)
	}
	args = append(args, "--listen", cfg.ListenAddr, "--data", cfg.StateDir, "--utm-root", cfg.UTMRoot)
	if cfg.TLS {
		args = append(args, "--tls")
	}
	return args
}

func systemdQuote(args []string) string {
	quoted := make([]string, len(args))
	for i, arg := range args {
		if strings.ContainsAny(arg, " \t\"'") {
			arg = `"` + strings.ReplaceAll(arg, `"`, `\"`) + `"`
		}
		quoted[i] = arg
	}
	return strings.Join(quoted, " ")
}

func cmdQuote(args []string) string {
	quoted := make([]string, len(args))
	for i, arg := range args {
		quoted[i] = `"` + strings.ReplaceAll(arg, `"`, `""`) + `"`
	}
	return strings.Join(quoted, " ")
}

func windowsStartupDir() (string, error) {
	appData := os.Getenv("APPDATA")
	if appData == "" {
		return "", fmt.Errorf("APPDATA 为空")
	}
	return filepath.Join(appData, "Microsoft", "Windows", "Start Menu", "Programs", "Startup"), nil
}
