//go:build darwin

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"sort"
	"strings"
)

func setupLocalNetworkPlatform(opts setupLocalNetworkOptions, stdout, stderr io.Writer) int {
	subnets, err := resolveSubnets(opts)
	if err != nil {
		fmt.Fprintf(stderr, "setup-local-network: %v\n", err)
		return exitError
	}
	if len(subnets) == 0 {
		fmt.Fprintln(stderr, "setup-local-network: 未检测到物理网卡的 IPv4 局域网地址（可能未联网）；跳过本地网络放行配置。联网后重试。")
		return exitError
	}

	existing, err := readLocalNetworkDefaults()
	if err != nil {
		fmt.Fprintf(stderr, "setup-local-network: 读取现有本地网络配置失败：%v\n", err)
		fmt.Fprintln(stderr, "为避免覆盖已有条目，本次未写入；可先检查：sudo defaults read "+localNetworkPlistPath)
		return exitError
	}
	merged := make(map[string][]string, len(localNetworkKeys))
	var added []string
	// TN3179 has separate keys for Ethernet and Wi-Fi. We add every detected
	// physical subnet to both keys so a wired/Wi-Fi classification mismatch
	// cannot silently leave the active interface blocked. Existing per-key
	// entries are preserved by mergeCIDRs.
	for _, key := range localNetworkKeys {
		mergedForKey, addedForKey := mergeCIDRs(existing[key], subnets)
		merged[key] = mergedForKey
		added = append(added, addedForKey...)
	}
	sort.Strings(added)
	added = dedupeStrings(added)

	if !opts.quiet {
		if len(opts.subnets) > 0 {
			fmt.Fprintf(stdout, "使用手动指定网段：%s\n", strings.Join(subnets, ", "))
		} else {
			fmt.Fprintf(stdout, "检测到局域网网段：%s\n", strings.Join(subnets, ", "))
		}
	}

	if len(added) == 0 {
		if !opts.quiet {
			fmt.Fprintf(stdout, "当前网段 %s 已在放行列表中，无需修改。\n", strings.Join(subnets, ", "))
		}
		return exitOK
	}
	if !opts.quiet {
		fmt.Fprintf(stdout, "将新增放行：%s\n", strings.Join(added, ", "))
	}

	if opts.dryRun {
		printMergedCommands(stdout, merged, os.Geteuid() == 0)
		fmt.Fprintln(stdout, "（--dry-run：未写入）")
		return exitOK
	}
	if opts.printOnly {
		printMergedCommands(stdout, merged, os.Geteuid() == 0)
		fmt.Fprintln(stdout, "（--print：未写入；请用管理员权限执行上述命令）")
		return exitOK
	}

	if os.Geteuid() == 0 {
		if err := writeLocalNetworkDefaults(merged); err != nil {
			fmt.Fprintf(stderr, "setup-local-network: 写入失败：%v\n", err)
			return exitError
		}
		if err := verifyLocalNetworkDefaults(merged); err != nil {
			fmt.Fprintf(stderr, "setup-local-network: 写入后校验失败：%v\n", err)
			return exitError
		}
		printWritten(stdout, added)
		return exitOK
	}

	mode := choosePromptMode(opts)
	if mode == promptNone {
		fmt.Fprintln(stderr, "setup-local-network: 需要管理员权限，但当前没有可用的 GUI 或终端提权方式。")
		printMergedCommands(stdout, merged, false)
		return exitError
	}
	if err := runElevated(merged, mode, stdout, stderr); err != nil {
		fmt.Fprintf(stderr, "setup-local-network: 管理员授权/写入失败：%v\n", err)
		fmt.Fprintln(stderr, "也可手动执行以下命令：")
		printMergedCommands(stdout, merged, false)
		return exitError
	}
	printWritten(stdout, added)
	return exitOK
}

func resolveSubnets(opts setupLocalNetworkOptions) ([]string, error) {
	if len(opts.subnets) == 0 {
		return detectLANSubnets()
	}
	var out []string
	for _, raw := range opts.subnets {
		canon, err := validateCIDR(raw)
		if err != nil {
			return nil, err
		}
		out = append(out, canon)
	}
	sort.Strings(out)
	return dedupeStrings(out), nil
}

func detectLANSubnets() ([]string, error) {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil, err
	}
	var out []string
	for _, iface := range ifaces {
		if !isPhysicalLANInterface(iface.Name, iface.Flags) {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		out = append(out, lanSubnetsFromAddrs(addrs)...)
	}
	sort.Strings(out)
	return dedupeStrings(out), nil
}

func readLocalNetworkDefaults() (map[string][]string, error) {
	result := make(map[string][]string, len(localNetworkKeys))
	if _, err := os.Stat(localNetworkPlistPath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return result, nil
		}
		return nil, err
	}
	out, err := exec.Command("/usr/bin/plutil", "-convert", "json", "-o", "-", localNetworkPlistPath).Output()
	if err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok {
			return nil, fmt.Errorf("plutil: %v (%s)", err, strings.TrimSpace(string(exitErr.Stderr)))
		}
		return nil, err
	}
	var doc map[string]any
	if err := json.Unmarshal(out, &doc); err != nil {
		return nil, fmt.Errorf("解析 %s: %w", localNetworkPlistPath, err)
	}
	for _, key := range localNetworkKeys {
		arr, _ := doc[key].([]any)
		for _, item := range arr {
			if s, ok := item.(string); ok {
				result[key] = append(result[key], s)
			}
		}
	}
	return result, nil
}

func writeLocalNetworkDefaults(merged map[string][]string) error {
	for _, key := range localNetworkKeys {
		args := []string{"write", localNetworkPlistPath, key, "-array"}
		args = append(args, merged[key]...)
		cmd := exec.Command("/usr/bin/defaults", args...)
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("%s: %v (%s)", key, err, strings.TrimSpace(string(out)))
		}
	}
	// `defaults` may create the file 0600 when running as root. The manager
	// needs to read it on the next run to merge existing ranges; the file holds
	// only CIDRs, so world-readable is safe.
	if err := os.Chmod(localNetworkPlistPath, 0o644); err != nil {
		return fmt.Errorf("chmod %s: %w", localNetworkPlistPath, err)
	}
	return nil
}

func verifyLocalNetworkDefaults(merged map[string][]string) error {
	for _, key := range localNetworkKeys {
		out, err := exec.Command("/usr/bin/defaults", "read", localNetworkPlistPath, key).Output()
		if err != nil {
			return fmt.Errorf("defaults read %s: %w", key, err)
		}
		text := string(out)
		for _, want := range merged[key] {
			if !strings.Contains(text, want) {
				return fmt.Errorf("%s 中缺少 %s", key, want)
			}
		}
	}
	return nil
}

func printMergedCommands(w io.Writer, merged map[string][]string, root bool) {
	prefix := ""
	if !root {
		prefix = "sudo "
	}
	for _, key := range localNetworkKeys {
		fmt.Fprintf(w, "%s%s\n", prefix, defaultsCommand(key, merged[key]))
	}
}

func printWritten(w io.Writer, added []string) {
	fmt.Fprintf(w, "已写入本地网络放行配置（%s）：%s\n", localNetworkDomain, strings.Join(added, ", "))
	fmt.Fprintln(w, "macOS 需要重启后生效；重启前 NAT 客户机仍无法访问局域网。")
}

type localnetPromptMode int

const (
	promptNone localnetPromptMode = iota
	promptGUI
	promptTerminal
)

func choosePromptMode(opts setupLocalNetworkOptions) localnetPromptMode {
	if opts.gui {
		return promptGUI
	}
	if opts.terminal {
		return promptTerminal
	}
	if isTerminal(os.Stdin) {
		return promptTerminal
	}
	if _, err := os.Stat("/usr/bin/osascript"); err == nil {
		return promptGUI
	}
	return promptNone
}

func isTerminal(f *os.File) bool {
	info, err := f.Stat()
	if err != nil {
		return false
	}
	return info.Mode()&os.ModeCharDevice != 0
}

func runElevated(merged map[string][]string, mode localnetPromptMode, stdout, stderr io.Writer) error {
	f, err := os.CreateTemp("/tmp", "qm-localnet-*.sh")
	if err != nil {
		return err
	}
	name := f.Name()
	defer os.Remove(name)

	script := "#!/bin/sh\nset -eu\n"
	for _, key := range localNetworkKeys {
		script += defaultsCommand(key, merged[key]) + "\n"
		// Verify as root inside the elevated script. The file is in
		// /Library/Preferences; a user-level read can fail because of
		// permission/cache and must not turn a successful write into an error.
		script += fmt.Sprintf("/usr/bin/defaults read %s %s >/dev/null\n",
			shellQuote(localNetworkPlistPath), shellQuote(key))
	}
	script += fmt.Sprintf("/bin/chmod 0644 %s\n", shellQuote(localNetworkPlistPath))
	if _, err := f.WriteString(script); err != nil {
		f.Close()
		return err
	}
	if err := f.Chmod(0o700); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}

	switch mode {
	case promptGUI:
		appleScript := fmt.Sprintf(
			`do shell script "/bin/sh " & quoted form of %q with administrator privileges`, name)
		out, err := exec.Command("/usr/bin/osascript", "-e", appleScript).CombinedOutput()
		if err != nil {
			return fmt.Errorf("%v (%s)", err, strings.TrimSpace(string(out)))
		}
		return nil
	case promptTerminal:
		cmd := exec.Command("/usr/bin/sudo", "/bin/sh", name)
		cmd.Stdin = os.Stdin
		cmd.Stdout = stdout
		cmd.Stderr = stderr
		return cmd.Run()
	default:
		return errors.New("没有可用的提权方式")
	}
}
