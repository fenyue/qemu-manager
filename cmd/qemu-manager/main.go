// Command qemu-manager serves the local web UI, renders dry-run QEMU argv and
// installs the user LaunchAgent.
package main

import (
	"fmt"
	"io"
	"os"
	"runtime"

	"qemu-manager/internal/config"
)

// version/commit/buildDate are overridable with go build -ldflags -X.
var (
	version   = config.Version
	commit    = "dev"
	buildDate = "unknown"
)

// Exit codes follow design.md §11.1: 0 success, 1 argument/IO error, 2 VM not
// found, 3 VM blocked/broken.
const (
	exitOK      = 0
	exitError   = 1
	exitMissing = 2
	exitBlocked = 3
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		printUsage(stderr)
		return exitError
	}
	switch args[0] {
	case "serve":
		return runServe(args[1:], stdout, stderr)
	case "dry-run":
		return runDryRun(args[1:], stdout, stderr)
	case "install-service":
		return runInstallService(args[1:], stdout, stderr)
	case "uninstall-service":
		return runUninstallService(args[1:], stdout, stderr)
	case "set-password":
		return runSetPassword(args[1:], os.Stdin, stdout, stderr)
	case "local-token":
		return runLocalToken(args[1:], stdout, stderr)
	case "install-qemu":
		return runInstallQEMU(args[1:], stdout, stderr)
	case "setup-local-network":
		return runSetupLocalNetwork(args[1:], stdout, stderr)
	case "version":
		return runVersion(stdout)
	case "help", "-h", "--help":
		printUsage(stdout)
		return exitOK
	default:
		fmt.Fprintf(stderr, "qemu-manager: 未知子命令 %q\n\n", args[0])
		printUsage(stderr)
		return exitError
	}
}

func runVersion(out io.Writer) int {
	fmt.Fprintf(out, "qemu-manager %s\n", version)
	fmt.Fprintf(out, "commit:     %s\n", commit)
	fmt.Fprintf(out, "built:      %s\n", buildDate)
	fmt.Fprintf(out, "go:         %s %s/%s\n", runtime.Version(), runtime.GOOS, runtime.GOARCH)
	return exitOK
}

func printUsage(w io.Writer) {
	fmt.Fprint(w, `qemu-manager - local QEMU/UTM manager

用法:
  qemu-manager serve [flags]                 前台运行 Web 服务
  qemu-manager dry-run (--vm <id>|--utm <bundle>) [--json] [flags]
                                             只打印 QEMU argv，绝不启动
  qemu-manager install-service [--dry-run] [--bin <path>] [flags]
                                             安装用户 LaunchAgent
  qemu-manager uninstall-service [--dry-run] 卸载用户 LaunchAgent
  qemu-manager set-password [--data <state-dir>]
                                             从 stdin 读取一行新密码并写入 auth.json
  qemu-manager local-token [--data <state-dir>]
                                             打印本机管理口令（删除虚拟机用）
  qemu-manager install-qemu [--auto|--from <prefix>|--url <zip/tar.gz>] [--dest <dir>] [--force]
                                             把 QEMU 装到可执行文件旁的 qemu/ 目录
                                             （--auto：下载固定版本 QEMU 10.2.2）
  qemu-manager setup-local-network [--dry-run|--print] [--gui|--terminal] [--subnet <cidr>]
                                             macOS：按当前网段放行本地网络（需管理员，重启生效）
  qemu-manager version                       版本信息

常用 flags（flags > 环境变量 > config.json > 默认值）:
  --config <config.json>                     # 默认找 exe 同目录 / 状态目录
  --listen 127.0.0.1:8787                    # 默认纯 HTTP；外部访问用 0.0.0.0:8787
  --tls --tls-cert <path> --tls-key <path> --tls-host <name>
                                             # 已弃用：保留解析以兼容旧配置/plist，运行时忽略（始终纯 HTTP）
  --data <state-dir>                         # 别名 --state-dir
  --vms-dir <dir> --utm-root <dir> --iso-dir <dir> --drivers-dir <dir>
  --qemu-bin <path> --qemu-img <path> --vncviewer <path>
  --no-auto-qemu                            禁用首次运行自动下载自带 QEMU（macOS）

macOS 上 serve 首次运行会把固定版本 QEMU 10.2.2 下载到可执行文件旁 qemu/；
显式 --qemu-bin/QM_QEMU_BIN/qemu_bin 优先，可用 --no-auto-qemu 关闭自动下载。

dry-run 退出码: 0 成功; 1 参数/IO 错误; 2 VM 不存在; 3 blocked/broken。
`)
}
