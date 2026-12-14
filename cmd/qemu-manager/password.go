package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"strings"

	"qemu-manager/internal/auth"
)

// runSetPassword reads one password line from stdin and replaces auth.json. The
// password is never echoed by this command, never logged by the manager, and
// never passed as an argv element (where `ps` could read it).
func runSetPassword(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if hasHelpFlag(args) {
		printSetPasswordUsage(stdout)
		return exitOK
	}
	cfg, err := loadConfig(args)
	if err != nil {
		fmt.Fprintf(stderr, "set-password: %v\n", err)
		return exitError
	}
	password, err := readPasswordLine(stdin)
	if err != nil {
		fmt.Fprintf(stderr, "set-password: %v\n", err)
		return exitError
	}
	manager := auth.New(auth.Options{StateDir: cfg.StateDir})
	if err := manager.SetPassword(password); err != nil {
		fmt.Fprintf(stderr, "set-password: %v\n", err)
		return exitError
	}
	fmt.Fprintf(stdout, "账号 %s 的登录密码已更新：%s\n", manager.Username(), manager.PasswordPath())
	fmt.Fprintln(stdout, "请重启 qemu-manager 服务，使新密码和新的会话生效；多端已登录的会话会全部退出。")
	return exitOK
}

func readPasswordLine(r io.Reader) (string, error) {
	reader := bufio.NewReader(io.LimitReader(r, 4096))
	line, err := reader.ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return "", fmt.Errorf("读取密码失败: %w", err)
	}
	if len(line) >= 4096 {
		return "", fmt.Errorf("密码过长")
	}
	password := strings.TrimRight(line, "\r\n")
	if password == "" {
		return "", fmt.Errorf("未从 stdin 读取到密码")
	}
	return password, nil
}

func printSetPasswordUsage(w io.Writer) {
	fmt.Fprint(w, `用法: qemu-manager set-password [--data <state-dir>]

从 stdin 读取一行新密码并写入 state/auth.json，同时删除 initial-password.txt。
账号名保持 auth.json 里的值（默认 admin），支持多台设备同时登录。
密码不会回显，也不会出现在进程参数或日志中。

  printf 'new-password\n' | qemu-manager set-password --data <state-dir>

密码不能为空（建议至少 8 个字符）。修改后需重启 serve / LaunchAgent 才生效。
`)
}
