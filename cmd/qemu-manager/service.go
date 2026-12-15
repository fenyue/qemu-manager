package main

import (
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"qemu-manager/internal/launchd"
)

type serviceOptions struct {
	bin              string
	dryRun           bool
	skipLocalNetwork bool
}

func runInstallService(args []string, stdout, stderr io.Writer) int {
	if hasHelpFlag(args) {
		printInstallServiceUsage(stdout)
		return exitOK
	}
	var opts serviceOptions
	rest, err := splitCustomFlags(args,
		map[string]*string{"--bin": &opts.bin},
		map[string]*bool{
			"--dry-run":            &opts.dryRun,
			"--skip-local-network": &opts.skipLocalNetwork,
		},
	)
	if err != nil {
		fmt.Fprintf(stderr, "install-service: %v\n", err)
		return exitError
	}
	cfg, err := loadConfig(rest)
	if err != nil {
		fmt.Fprintf(stderr, "install-service: %v\n", err)
		return exitError
	}

	bin := opts.bin
	if bin == "" {
		bin, err = os.Executable()
		if err != nil {
			fmt.Fprintf(stderr, "install-service: 无法确定当前二进制路径: %v\n", err)
			return exitError
		}
	}
	bin, err = filepath.Abs(bin)
	if err != nil {
		fmt.Fprintf(stderr, "install-service: 解析二进制路径: %v\n", err)
		return exitError
	}
	if runtime.GOOS != "darwin" {
		return installServiceOther(cfg, bin, opts.dryRun, stdout, stderr)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		fmt.Fprintf(stderr, "install-service: %v\n", err)
		return exitError
	}
	agent := launchd.Config{
		BinPath:    bin,
		Addr:       cfg.ListenAddr,
		TLS:        cfg.TLS,
		TLSCert:    cfg.TLSCert,
		TLSKey:     cfg.TLSKey,
		TLSHosts:   cfg.TLSHosts,
		StateDir:   cfg.StateDir,
		UTMRoot:    cfg.UTMRoot,
		ConfigPath: cfg.ConfigFile,
		Home:       home,
		UID:        os.Getuid(),
	}
	// The LaunchAgent template defaults to external HTTPS access. An explicit
	// --listen/--addr/--manager-port keeps whatever the user asked for, which is
	// how a machine switches back to 127.0.0.1 without TLS.
	if !hasListenFlag(rest) {
		agent.Addr = launchd.DefaultAddr
		agent.TLS = true
	}

	if !opts.dryRun {
		if err := launchd.ValidateForInstall(agent); err != nil {
			fmt.Fprintf(stderr, "install-service: %v\n", err)
			return exitError
		}
		if err := probeListen(agent.Addr); err != nil {
			fmt.Fprintf(stderr,
				"install-service: 警告：%s 当前被占用（%v）。若前台 serve 正在运行，请先停止，否则 LaunchAgent 会因端口占用反复重启。\n",
				agent.Addr, err)
		}
	}
	if err := launchd.Install(context.Background(), agent, launchd.InstallOptions{
		DryRun: opts.dryRun,
		Out:    stdout,
	}); err != nil {
		fmt.Fprintf(stderr, "install-service: %v\n", err)
		return exitError
	}
	if !opts.dryRun && !opts.skipLocalNetwork {
		fmt.Fprintln(stdout, "==> macOS 本地网络权限")
		if code := runSetupLocalNetwork([]string{"--auto", "--quiet"}, stdout, stderr); code != exitOK {
			fmt.Fprintln(stderr,
				"警告：本地网络放行未完成，NAT 客户机可能无法访问局域网。可稍后运行：qemu-manager setup-local-network")
		}
	}
	return exitOK
}

func runUninstallService(args []string, stdout, stderr io.Writer) int {
	if hasHelpFlag(args) {
		printUninstallServiceUsage(stdout)
		return exitOK
	}
	var dryRun bool
	rest, err := splitCustomFlags(args, nil, map[string]*bool{"--dry-run": &dryRun})
	if err != nil {
		fmt.Fprintf(stderr, "uninstall-service: %v\n", err)
		return exitError
	}
	if len(rest) > 0 {
		fmt.Fprintf(stderr, "uninstall-service: 不支持的参数：%v\n", rest)
		return exitError
	}
	if runtime.GOOS != "darwin" {
		return uninstallServiceOther(dryRun, stdout, stderr)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		fmt.Fprintf(stderr, "uninstall-service: %v\n", err)
		return exitError
	}
	if err := launchd.Uninstall(context.Background(), launchd.Config{
		Home: home,
		UID:  os.Getuid(),
	}, launchd.InstallOptions{DryRun: dryRun, Out: stdout}); err != nil {
		fmt.Fprintf(stderr, "uninstall-service: %v\n", err)
		return exitError
	}
	return exitOK
}

// probeListen is only called for real installs; it reports whether a foreground
// manager already owns the port.
func probeListen(addr string) error {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	return ln.Close()
}

// hasListenFlag reports whether the user chose a listen address explicitly.
func hasListenFlag(args []string) bool {
	for _, arg := range args {
		for _, name := range []string{"--listen", "-listen", "--addr", "-addr", "--manager-port", "-manager-port"} {
			if arg == name || strings.HasPrefix(arg, name+"=") {
				return true
			}
		}
	}
	return false
}

func printInstallServiceUsage(w io.Writer) {
	fmt.Fprint(w, `用法: qemu-manager install-service [--dry-run] [--bin <path>] [flags]

写入 ~/Library/LaunchAgents/com.qemumanager.app.plist 并执行
launchctl bootstrap/enable/kickstart gui/<uid>。真实安装拒绝 /Volumes 下的二进制。

  --dry-run       只打印 plist 路径/内容与将执行的 launchctl 命令
  --bin <path>    指定要常驻的二进制（默认当前可执行文件）
  --listen/--addr/--manager-port  写入 ProgramArguments
  --skip-local-network  安装后不自动配置 macOS 本地网络放行

未显式指定监听地址时，模板按外部模式安装：--listen 0.0.0.0:8787 --tls。
切回本机模式：install-service --listen 127.0.0.1:8787（不加 --tls）。
--tls --tls-cert --tls-key --tls-host 会原样透传。

macOS 真实安装后会运行 setup-local-network：自动检测当前局域网网段并提示
管理员授权；写入后需重启 macOS 才生效。不需要时可加 --skip-local-network。

真实安装会先 bootout 旧 job（未加载时忽略），可重复执行。
`)
}

func printUninstallServiceUsage(w io.Writer) {
	fmt.Fprint(w, `用法: qemu-manager uninstall-service [--dry-run]

执行 launchctl bootout gui/<uid>/com.qemumanager.app 并删除 plist。
不删除状态目录、日志、token 或任何 VM 磁盘。
`)
}
