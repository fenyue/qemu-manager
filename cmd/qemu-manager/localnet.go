package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"sort"
	"strings"
)

// localNetworkDomain is the system-wide macOS preference domain documented in
// Apple TN3179. The values are CIDR arrays; macOS treats addresses in those
// networks as non-local, so local network privacy no longer blocks QEMU.
const localNetworkDomain = "com.apple.network.local-network"

// localNetworkPlistPath is the system-wide store for that domain. Use the full
// path with `defaults`: when an admin script runs as root, the bare domain form
// resolves to /var/root/Library/Preferences and silently misses the system
// domain (observed on macOS 26; verification then failed).
const localNetworkPlistPath = "/Library/Preferences/com.apple.network.local-network.plist"

var localNetworkKeys = []string{
	"AllowedEthernetLocalNetworkAddresses",
	"AllowedWiFiLocalNetworkAddresses",
}

type setupLocalNetworkOptions struct {
	auto      bool
	gui       bool
	terminal  bool
	printOnly bool
	dryRun    bool
	quiet     bool
	subnets   stringList
}

type stringList []string

func (s *stringList) String() string { return strings.Join(*s, ",") }

func (s *stringList) Set(v string) error {
	*s = append(*s, v)
	return nil
}

// runSetupLocalNetwork implements `qemu-manager setup-local-network`. The
// platform-specific part only writes preferences on darwin; other platforms
// are a no-op so the same start scripts work everywhere.
func runSetupLocalNetwork(args []string, stdout, stderr io.Writer) int {
	if hasHelpFlag(args) {
		printSetupLocalNetworkUsage(stdout)
		return exitOK
	}
	opts := setupLocalNetworkOptions{}
	fs := flag.NewFlagSet("setup-local-network", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.BoolVar(&opts.auto, "auto", false, "自动选择 GUI 或终端提权")
	fs.BoolVar(&opts.gui, "gui", false, "使用 macOS 管理员授权框")
	fs.BoolVar(&opts.terminal, "terminal", false, "使用终端 sudo 提示")
	fs.BoolVar(&opts.printOnly, "print", false, "只打印命令，不提权、不写入")
	fs.BoolVar(&opts.dryRun, "dry-run", false, "只显示检测结果，不写入")
	fs.BoolVar(&opts.quiet, "quiet", false, "已配置或无需配置时不输出")
	fs.Var(&opts.subnets, "subnet", "手动指定 CIDR（可重复；默认自动检测）")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return exitOK
		}
		return exitError
	}
	if fs.NArg() != 0 {
		fmt.Fprintf(stderr, "setup-local-network: 不支持的参数：%v\n", fs.Args())
		return exitError
	}
	if opts.gui && opts.terminal {
		fmt.Fprintln(stderr, "setup-local-network: --gui 与 --terminal 不能同时使用")
		return exitError
	}
	return setupLocalNetworkPlatform(opts, stdout, stderr)
}

func printSetupLocalNetworkUsage(w io.Writer) {
	fmt.Fprint(w, `用法: qemu-manager setup-local-network [flags]

macOS 上把当前局域网网段加入系统级本地网络放行列表，让 NAT 客户机可以访问
局域网机器。网段从当前物理网卡自动检测，不写死；已有条目会保留，已覆盖时
不重复写入、不弹授权框。写入系统偏好需要管理员权限，且重启 macOS 后生效。

  --dry-run       只打印检测到的网段和将执行的命令，不写入
  --print         只打印命令；适合手动复制到终端执行
  --gui           强制使用 macOS 管理员授权框（osascript）
  --terminal      强制使用终端 sudo 提示
  --auto          自动选择：有终端用 sudo，无终端用授权框（默认行为）
  --quiet         已配置/无需配置时不输出；写入成功和错误仍会显示
  --subnet CIDR   手动指定网段，可重复；不传则自动检测

非 macOS 平台该命令只打印说明并以 0 退出。
`)
}

// canonicalCIDR returns the network address form of a CIDR (host bits cleared)
// so 192.168.1.51/24 and 192.168.1.0/24 compare equal.
func canonicalCIDR(s string) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", errors.New("空网段")
	}
	ip, ipnet, err := net.ParseCIDR(s)
	if err != nil {
		return "", err
	}
	network := &net.IPNet{IP: ip.Mask(ipnet.Mask), Mask: ipnet.Mask}
	return network.String(), nil
}

// validateCIDR also rejects extremely broad prefixes: writing 0.0.0.0/0 would
// effectively disable local network privacy for every destination.
func validateCIDR(s string) (string, error) {
	canon, err := canonicalCIDR(s)
	if err != nil {
		return "", err
	}
	_, network, err := net.ParseCIDR(canon)
	if err != nil {
		return "", err
	}
	ones, bits := network.Mask.Size()
	switch bits {
	case 32:
		if ones < 8 {
			return "", fmt.Errorf("IPv4 网段 %q 过宽（前缀至少 /8）", s)
		}
	case 128:
		if ones < 16 {
			return "", fmt.Errorf("IPv6 网段 %q 过宽（前缀至少 /16）", s)
		}
	}
	return canon, nil
}

// cidrContains reports whether parent covers child (same address family).
func cidrContains(parent, child string) bool {
	_, pnet, err := net.ParseCIDR(parent)
	if err != nil {
		return false
	}
	_, cnet, err := net.ParseCIDR(child)
	if err != nil {
		return false
	}
	pOnes, pBits := pnet.Mask.Size()
	cOnes, cBits := cnet.Mask.Size()
	if pBits != cBits || pOnes > cOnes {
		return false
	}
	return pnet.Contains(cnet.IP)
}

// mergeCIDRs preserves existing entries, adds detected networks that are not
// already covered, and returns the full merged list plus only the new ones.
// Existing invalid strings are preserved verbatim rather than silently
// dropped; a malformed admin entry should not be destroyed by this command.
func mergeCIDRs(existing, detected []string) (merged, added []string) {
	seen := make(map[string]bool)
	for _, raw := range existing {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		canon, err := canonicalCIDR(raw)
		if err != nil {
			if !seen[raw] {
				seen[raw] = true
				merged = append(merged, raw)
			}
			continue
		}
		if !seen[canon] {
			seen[canon] = true
			merged = append(merged, canon)
		}
	}
	for _, raw := range detected {
		canon, err := validateCIDR(raw)
		if err != nil {
			continue
		}
		covered := false
		for _, have := range merged {
			if cidrContains(have, canon) {
				covered = true
				break
			}
		}
		if covered || seen[canon] {
			continue
		}
		seen[canon] = true
		merged = append(merged, canon)
		added = append(added, canon)
	}
	sort.Strings(merged)
	sort.Strings(added)
	return merged, added
}

// lanSubnetsFromAddrs extracts usable IPv4 LAN CIDRs from interface addresses.
// It intentionally ignores IPv6 for now: the common case is IPv4 DHCP and the
// user asked for the actual IPv4 range (192.168.x, 10.x, ...).
func lanSubnetsFromAddrs(addrs []net.Addr) []string {
	var out []string
	for _, addr := range addrs {
		ipnet, ok := addr.(*net.IPNet)
		if !ok {
			continue
		}
		ip4 := ipnet.IP.To4()
		if ip4 == nil {
			continue
		}
		ones, bits := ipnet.Mask.Size()
		if bits != 32 || ones < 8 {
			continue
		}
		network := &net.IPNet{IP: ip4.Mask(ipnet.Mask), Mask: ipnet.Mask}
		if network.IP.IsLoopback() || network.IP.IsMulticast() || network.IP.IsUnspecified() {
			continue
		}
		if ip4.IsLinkLocalUnicast() {
			continue
		}
		out = append(out, network.String())
	}
	sort.Strings(out)
	return dedupeStrings(out)
}

// isPhysicalLANInterface filters out loopback, VPN and virtual interfaces so
// the exemption only covers the real Ethernet/Wi-Fi LAN.
func isPhysicalLANInterface(name string, flags net.Flags) bool {
	if flags&net.FlagUp == 0 || flags&net.FlagLoopback != 0 {
		return false
	}
	lower := strings.ToLower(name)
	for _, prefix := range []string{
		"utun", "bridge", "vmnet", "vnic", "awdl", "llw",
		"gif", "stf", "p2p", "ap", "anpi", "tap", "tun",
	} {
		if strings.HasPrefix(lower, prefix) {
			return false
		}
	}
	return true
}

// dedupeStrings removes adjacent duplicates; the caller must sort first.
func dedupeStrings(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := in[:0]
	last := ""
	for i, s := range in {
		if i == 0 || s != last {
			out = append(out, s)
			last = s
		}
	}
	return out
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func defaultsCommand(key string, cidrs []string) string {
	parts := []string{"/usr/bin/defaults", "write", localNetworkPlistPath, key, "-array"}
	for _, cidr := range cidrs {
		parts = append(parts, shellQuote(cidr))
	}
	return strings.Join(parts, " ")
}
