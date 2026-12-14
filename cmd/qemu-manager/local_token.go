package main

import (
	"fmt"
	"io"

	"qemu-manager/internal/api"
)

// runLocalToken prints the host-only management token to stdout. It works
// purely from the file system (StateDir/local-token, 0600): the server exposes
// no HTTP route for the token, so a remote user can never fetch it this way.
func runLocalToken(args []string, stdout, stderr io.Writer) int {
	if hasHelpFlag(args) {
		printLocalTokenUsage(stdout)
		return exitOK
	}
	cfg, err := loadConfig(args)
	if err != nil {
		fmt.Fprintf(stderr, "local-token: %v\n", err)
		return exitError
	}
	token, err := api.ReadLocalToken(cfg.StateDir)
	if err != nil {
		fmt.Fprintf(stderr, "local-token: %v\n", err)
		return exitError
	}
	fmt.Fprintln(stdout, token)
	return exitOK
}

func printLocalTokenUsage(w io.Writer) {
	fmt.Fprint(w, `用法: qemu-manager local-token [--data <state-dir>]

把本机管理口令打印到标准输出。删除虚拟机时，Web 界面会要求输入该口令。

口令保存在状态目录的 local-token 文件（0600），首次启动 serve 时自动生成；
本命令只读取该文件，不提供任何通过 HTTP 获取口令的途径。
只有能登录这台机器并读取状态目录的人才能拿到口令。

  qemu-manager local-token --data <state-dir>
`)
}
