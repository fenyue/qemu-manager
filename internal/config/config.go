// Package config owns filesystem locations, defaults, port ranges and the
// access token used by the HTTP layer. Nothing here starts processes or touches
// VM data: callers use it to build paths and to validate the runtime layout.
package config

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Version is the manager version reported by the CLI and /api/health.
const Version = "0.2.8"

// Range is an inclusive TCP port range.
type Range struct {
	Start int `json:"start"`
	End   int `json:"end"`
}

// Contains reports whether p falls inside the inclusive range.
func (r Range) Contains(p int) bool { return p >= r.Start && p <= r.End }

// String renders the range as "start-end".
func (r Range) String() string { return fmt.Sprintf("%d-%d", r.Start, r.End) }

// Ports groups the three port pools the manager allocates from.
type Ports struct {
	VNC    Range `json:"vnc"`
	SSH    Range `json:"ssh"`
	Serial Range `json:"serial"`
}

// Config is the resolved runtime configuration.
type Config struct {
	Version string

	// ListenAddr is the canonical HTTP listen address. Defaults to
	// 127.0.0.1:8787; non-loopback hosts (e.g. 0.0.0.0:8787) are allowed and
	// serve plain HTTP without certificates.
	ListenAddr string

	// Addr is the legacy alias of ListenAddr, kept for callers that still read
	// it. Load and Default keep both fields in sync.
	Addr string

	// TLS, TLSCert, TLSKey and TLSHosts are deprecated compatibility fields.
	// They are still parsed from old flags/env/config.json and their syntax is
	// validated so old configs load, but the server always serves plain HTTP
	// and ignores them at runtime.
	TLS      bool
	TLSCert  string
	TLSKey   string
	TLSHosts []string

	// ConfigFile is the config.json that was actually loaded, if any.
	ConfigFile string

	StateDir   string
	VMsDir     string
	UTMRoot    string
	DriversDir string

	QEMUBin      string
	QEMUImg      string
	FirmwareCode string
	FirmwareVars string
	VNCViewer    string
	Lsof         string
	Ps           string
	Plutil       string

	// QEMUBinExplicit/QEMUImgExplicit record that the path came from a flag,
	// environment variable or config.json. The managed QEMU auto-install must
	// never override an explicit choice; it only warns and keeps the system
	// QEMU.
	QEMUBinExplicit bool
	QEMUImgExplicit bool

	// AutoInstallQEMU allows the first macOS run to download the pinned QEMU
	// (see internal/qemudist) into <exe>/qemu. Disabled by --no-auto-qemu or
	// QM_AUTO_QEMU=false.
	AutoInstallQEMU bool

	// Bridged networking on macOS is provided by the root socket_vmnet daemon.
	// The manager never elevates privileges: it only runs socket_vmnet_client
	// against the daemon's unix socket.
	BridgedInterface  string
	SocketVMNetClient string
	SocketVMNetSocket string

	Ports         Ports
	ReservedPorts []int

	// LANIP is the host private IPv4 advertised to the LAN for VNC/SSH. It is
	// detected at startup and may be overridden with QM_LAN_IP; empty means no
	// LAN address was found and bindings stay on loopback.
	LANIP string

	StopGrace      time.Duration
	StartupTimeout time.Duration
	LogTailDefault int
	LogTailMax     int

	ISODirs []string
}

// Default returns the platform defaults documented in README: the binary and
// its optional qemu/ directory stay portable, state lives in the user profile.
func Default() (Config, error) {
	return platformDefaults()
}

func intRange(start, end int) []int {
	out := make([]int, 0, end-start+1)
	for i := start; i <= end; i++ {
		out = append(out, i)
	}
	return out
}

// detectLANIP returns the first private IPv4 address on an up, non-loopback
// interface. en0/en1 are preferred because they are the usual macOS uplinks.
func detectLANIP() string {
	ifaces, err := net.Interfaces()
	if err != nil {
		return ""
	}
	addrs := make(map[string][]net.Addr, len(ifaces))
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		list, err := iface.Addrs()
		if err != nil {
			continue
		}
		addrs[iface.Name] = list
	}
	return pickLANIP(addrs)
}

// pickLANIP is pure so tests can supply synthetic interfaces. It prefers en0,
// then en1, then the lexicographically first interface name.
func pickLANIP(addrs map[string][]net.Addr) string {
	names := make([]string, 0, len(addrs))
	for name := range addrs {
		names = append(names, name)
	}
	sort.Strings(names)
	ordered := make([]string, 0, len(names))
	for _, preferred := range []string{"en0", "en1"} {
		if _, ok := addrs[preferred]; ok {
			ordered = append(ordered, preferred)
		}
	}
	for _, name := range names {
		if name == "en0" || name == "en1" {
			continue
		}
		ordered = append(ordered, name)
	}
	for _, name := range ordered {
		for _, addr := range addrs[name] {
			if ip := ipv4FromAddr(addr); isPrivateIPv4(ip) {
				return ip.String()
			}
		}
	}
	return ""
}

func ipv4FromAddr(addr net.Addr) net.IP {
	switch v := addr.(type) {
	case *net.IPNet:
		return v.IP.To4()
	case *net.IPAddr:
		return v.IP.To4()
	default:
		host, _, err := net.ParseCIDR(addr.String())
		if err != nil {
			return nil
		}
		return host.To4()
	}
}

// isPrivateIPv4 reports whether ip is inside 10/8, 172.16/12 or 192.168/16.
func isPrivateIPv4(ip net.IP) bool {
	ip4 := ip.To4()
	if ip4 == nil {
		return false
	}
	switch {
	case ip4[0] == 10:
		return true
	case ip4[0] == 172 && ip4[1] >= 16 && ip4[1] <= 31:
		return true
	case ip4[0] == 192 && ip4[1] == 168:
		return true
	default:
		return false
	}
}

// stringList collects a repeatable, comma-separated flag value. Both
// "--tls-host a --tls-host b" and "--tls-host=a,b" are accepted.
type stringList []string

func (l *stringList) String() string { return strings.Join(*l, ",") }

func (l *stringList) Set(raw string) error {
	for _, item := range strings.Split(raw, ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			return fmt.Errorf("空值")
		}
		*l = append(*l, item)
	}
	return nil
}

// Load resolves flags > environment > config.json > platform defaults. args
// must not contain a subcommand name; the CLI parses that first.
func Load(args []string) (Config, error) {
	cfg, err := Default()
	if err != nil {
		return Config{}, err
	}
	// 显式配置了 utm_root（文件 / 环境变量 / 参数任一）时不再做默认目录探测：
	// 探测会读 App Store 版 UTM 的容器目录并触发 TCC「访问其他 App 的数据」弹窗。
	explicitUTM := false
	configPath, explicitConfig, err := resolveConfigPath(args, cfg)
	if err != nil {
		return Config{}, err
	}
	if configPath != "" {
		fc, err := readConfigFile(configPath)
		if err != nil {
			return Config{}, err
		}
		if strings.TrimSpace(fc.UTMRoot) != "" {
			explicitUTM = true
		}
		if err := applyFile(&cfg, fc); err != nil {
			return Config{}, fmt.Errorf("%s: %w", configPath, err)
		}
		cfg.ConfigFile = configPath
	} else if explicitConfig {
		return Config{}, fmt.Errorf("未找到配置文件")
	}
	if strings.TrimSpace(os.Getenv("QM_UTM_ROOT")) != "" {
		explicitUTM = true
	}
	if err := applyEnv(&cfg); err != nil {
		return Config{}, err
	}

	fs := flag.NewFlagSet("qemu-manager", flag.ContinueOnError)
	fs.SetOutput(io.Discard)

	var (
		addr, listenAddr           string
		tlsEnabled                 bool
		tlsCert, tlsKey            string
		tlsHosts                   stringList
		data, stateDir             string
		vmsDir, utmRoot            string
		qemuBin, qemuImg           string
		fwCode, fwVars, vncViewer  string
		driversDir, configPathFlag string
		isoDirs                    stringList
		stopGrace                  time.Duration
		startupTimeout             time.Duration
		noAutoQEMU                 bool
		bridgeIf                   string
		socketVMNetClient          string
		socketVMNetSocket          string
	)
	fs.StringVar(&addr, "addr", "", "listen address (alias of --listen)")
	fs.StringVar(&listenAddr, "listen", "", "listen address, e.g. 0.0.0.0:8787")
	fs.BoolVar(&tlsEnabled, "tls", false, "deprecated: ignored, server always serves plain HTTP")
	fs.StringVar(&tlsCert, "tls-cert", "", "deprecated TLS certificate path (ignored)")
	fs.StringVar(&tlsKey, "tls-key", "", "deprecated TLS private key path (ignored)")
	fs.Var(&tlsHosts, "tls-host", "deprecated extra DNS SAN for old certificates (ignored)")
	fs.StringVar(&data, "data", "", "state directory (alias of --state-dir)")
	fs.StringVar(&stateDir, "state-dir", "", "state directory")
	fs.StringVar(&vmsDir, "vms-dir", "", "directory for new VM disks")
	fs.StringVar(&utmRoot, "utm-root", "", "UTM bundle root")
	fs.StringVar(&qemuBin, "qemu-bin", "", "qemu-system-<arch> path")
	fs.StringVar(&qemuImg, "qemu-img", "", "qemu-img path")
	fs.StringVar(&fwCode, "firmware-code", "", "edk2 code firmware")
	fs.StringVar(&fwVars, "firmware-vars", "", "edk2 vars template")
	fs.StringVar(&vncViewer, "vncviewer", "", "TigerVNC viewer path")
	fs.StringVar(&driversDir, "drivers-dir", "", "9000c/9000x profiles and drivers directory")
	fs.StringVar(&configPathFlag, "config", "", "config.json path")
	fs.Var(&isoDirs, "iso-dir", "ISO search directory (repeatable)")
	fs.DurationVar(&stopGrace, "stop-grace", 0, "graceful stop timeout, e.g. 60s")
	fs.DurationVar(&startupTimeout, "startup-timeout", 0, "QMP startup timeout, e.g. 10s")
	fs.BoolVar(&noAutoQEMU, "no-auto-qemu", false, "do not auto-install the managed QEMU")
	fs.StringVar(&bridgeIf, "bridge-if", "", "macOS bridged interface (default en0)")
	fs.StringVar(&socketVMNetClient, "socket-vmnet-client", "", "socket_vmnet_client path")
	fs.StringVar(&socketVMNetSocket, "socket-vmnet-socket", "", "socket_vmnet daemon socket path")
	if err := fs.Parse(args); err != nil {
		return Config{}, err
	}

	set := make(map[string]bool)
	fs.Visit(func(f *flag.Flag) { set[f.Name] = true })

	if set["listen"] && set["addr"] {
		return Config{}, fmt.Errorf("--listen 与 --addr 不能同时使用")
	}
	if set["listen"] || set["addr"] {
		if set["listen"] {
			cfg.ListenAddr = listenAddr
		} else {
			cfg.ListenAddr = addr
		}
	}
	cfg.Addr = cfg.ListenAddr
	if set["tls"] {
		cfg.TLS = tlsEnabled
	}
	if set["tls-cert"] {
		cfg.TLSCert = tlsCert
	}
	if set["tls-key"] {
		cfg.TLSKey = tlsKey
	}
	if set["tls-host"] {
		cfg.TLSHosts = append([]string(nil), tlsHosts...)
	}
	switch {
	case set["state-dir"]:
		cfg.StateDir = stateDir
	case set["data"]:
		cfg.StateDir = data
	}
	if set["vms-dir"] {
		cfg.VMsDir = vmsDir
	}
	if set["utm-root"] {
		cfg.UTMRoot = utmRoot
		explicitUTM = true
	}
	if set["qemu-bin"] {
		cfg.QEMUBin = qemuBin
		if strings.TrimSpace(qemuBin) != "" {
			cfg.QEMUBinExplicit = true
		}
	}
	if set["qemu-img"] {
		cfg.QEMUImg = qemuImg
		if strings.TrimSpace(qemuImg) != "" {
			cfg.QEMUImgExplicit = true
		}
	}
	if set["no-auto-qemu"] && noAutoQEMU {
		cfg.AutoInstallQEMU = false
	}
	if set["bridge-if"] {
		cfg.BridgedInterface = bridgeIf
	}
	if set["socket-vmnet-client"] {
		cfg.SocketVMNetClient = socketVMNetClient
	}
	if set["socket-vmnet-socket"] {
		cfg.SocketVMNetSocket = socketVMNetSocket
	}
	if set["firmware-code"] {
		cfg.FirmwareCode = fwCode
	}
	if set["firmware-vars"] {
		cfg.FirmwareVars = fwVars
	}
	if set["vncviewer"] {
		cfg.VNCViewer = vncViewer
	}
	if set["drivers-dir"] {
		cfg.DriversDir = driversDir
	}
	if set["config"] && configPathFlag != "" && cfg.ConfigFile == "" {
		return Config{}, fmt.Errorf("配置文件未加载：%s", configPathFlag)
	}
	if set["iso-dir"] {
		cfg.ISODirs = append([]string(nil), isoDirs...)
	}
	if set["stop-grace"] {
		cfg.StopGrace = stopGrace
	}
	if set["startup-timeout"] {
		cfg.StartupTimeout = startupTimeout
	}

	// UTM 根目录默认值延后到这里解析：探测会读 App Store 版 UTM 的容器目录并
	// 触发 TCC 弹窗；显式配置了 utm_root 时保持原样，完全不碰受限目录。
	if !explicitUTM {
		if home, herr := os.UserHomeDir(); herr == nil {
			cfg.UTMRoot = defaultUTMRoot(home)
		}
	}

	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

func applyEnv(cfg *Config) error {
	str := func(key string, dst *string) {
		if v := strings.TrimSpace(os.Getenv(key)); v != "" {
			*dst = v
		}
	}
	// QM_LISTEN wins over the legacy QM_ADDR. Flags override both later.
	if v := strings.TrimSpace(os.Getenv("QM_LISTEN")); v != "" {
		cfg.ListenAddr = v
	} else if v := strings.TrimSpace(os.Getenv("QM_ADDR")); v != "" {
		cfg.ListenAddr = v
	}
	cfg.Addr = cfg.ListenAddr
	if v := strings.TrimSpace(os.Getenv("QM_TLS")); v != "" {
		enabled, err := strconv.ParseBool(v)
		if err != nil {
			return fmt.Errorf("invalid QM_TLS %q: want true/false", v)
		}
		cfg.TLS = enabled
	}
	str("QM_STATE_DIR", &cfg.StateDir)
	str("QM_VMS_DIR", &cfg.VMsDir)
	str("QM_UTM_ROOT", &cfg.UTMRoot)
	if v := strings.TrimSpace(os.Getenv("QM_QEMU_BIN")); v != "" {
		cfg.QEMUBin = v
		cfg.QEMUBinExplicit = true
	}
	if v := strings.TrimSpace(os.Getenv("QM_QEMU_IMG")); v != "" {
		cfg.QEMUImg = v
		cfg.QEMUImgExplicit = true
	}
	if v := strings.TrimSpace(os.Getenv("QM_AUTO_QEMU")); v != "" {
		enabled, err := strconv.ParseBool(v)
		if err != nil {
			return fmt.Errorf("invalid QM_AUTO_QEMU %q: want true/false", v)
		}
		cfg.AutoInstallQEMU = enabled
	}
	str("QM_BRIDGE_IF", &cfg.BridgedInterface)
	str("QM_SOCKET_VMNET_CLIENT", &cfg.SocketVMNetClient)
	str("QM_SOCKET_VMNET_SOCKET", &cfg.SocketVMNetSocket)
	str("QM_FIRMWARE_CODE", &cfg.FirmwareCode)
	str("QM_FIRMWARE_VARS", &cfg.FirmwareVars)
	str("QM_VNCVIEWER", &cfg.VNCViewer)
	str("QM_DRIVERS_DIR", &cfg.DriversDir)
	str("QM_LAN_IP", &cfg.LANIP)
	if v := strings.TrimSpace(os.Getenv("QM_ISO_DIRS")); v != "" {
		dirs := make([]string, 0, 4)
		for _, dir := range strings.Split(v, string(os.PathListSeparator)) {
			if dir = strings.TrimSpace(dir); dir != "" {
				dirs = append(dirs, dir)
			}
		}
		if len(dirs) > 0 {
			cfg.ISODirs = dirs
		}
	}
	if v := strings.TrimSpace(os.Getenv("QM_STARTUP_TIMEOUT")); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			cfg.StartupTimeout = d
		}
	}
	if v := strings.TrimSpace(os.Getenv("QM_STOP_GRACE")); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			cfg.StopGrace = d
		} else if secs, err := strconv.Atoi(v); err == nil {
			cfg.StopGrace = time.Duration(secs) * time.Second
		}
	}
	return nil
}

// Validate enforces the safety invariants from design.md §3 and §12.
func (c Config) Validate() error {
	listen := c.EffectiveListen()
	_, portStr, err := net.SplitHostPort(listen)
	if err != nil {
		return fmt.Errorf("invalid listen address %q: %w", listen, err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 1 || port > 65535 {
		return fmt.Errorf("invalid listen port %q", portStr)
	}
	// HTTPS was removed: non-loopback listens serve plain HTTP and need no TLS.
	// The deprecated TLS fields below are still syntax-checked so old configs
	// keep loading and are ignored by the server at runtime.
	if (c.TLSCert == "") != (c.TLSKey == "") {
		return fmt.Errorf("--tls-cert 与 --tls-key 必须同时提供或同时留空")
	}
	for name, p := range map[string]string{"tls cert": c.TLSCert, "tls key": c.TLSKey} {
		if p != "" && !filepath.IsAbs(p) {
			return fmt.Errorf("%s path must be absolute, got %q", name, p)
		}
	}
	if strings.TrimSpace(c.BridgedInterface) == "" {
		return fmt.Errorf("bridge_if 不能为空")
	}
	if strings.ContainsAny(c.BridgedInterface, " \t/\\") {
		return fmt.Errorf("bridge_if %q 不是合法的网络接口名", c.BridgedInterface)
	}
	for name, p := range map[string]string{
		"socket_vmnet_client": c.SocketVMNetClient,
		"socket_vmnet_socket": c.SocketVMNetSocket,
	} {
		if p != "" && !filepath.IsAbs(p) {
			return fmt.Errorf("%s path must be absolute, got %q", name, p)
		}
	}
	for _, h := range c.TLSHosts {
		if !ValidDNSName(h) {
			return fmt.Errorf("--tls-host %q 不是合法的 DNS 名", h)
		}
	}
	for _, rp := range c.ReservedPorts {
		if rp == port {
			return fmt.Errorf("manager port %d collides with a reserved port", port)
		}
	}

	ranges := []struct {
		name string
		r    Range
	}{
		{"vnc", c.Ports.VNC},
		{"ssh", c.Ports.SSH},
		{"serial", c.Ports.Serial},
	}
	for _, item := range ranges {
		if item.r.Start < 1024 || item.r.End > 65535 || item.r.Start > item.r.End {
			return fmt.Errorf("%s port range %s is invalid (need 1024-65535 and start<=end)", item.name, item.r)
		}
		for _, other := range ranges {
			if item.name != other.name && rangesOverlap(item.r, other.r) {
				return fmt.Errorf("%s range %s overlaps %s range %s", item.name, item.r, other.name, other.r)
			}
		}
		if item.r.Contains(port) {
			return fmt.Errorf("%s range %s contains manager port %d", item.name, item.r, port)
		}
	}
	for _, rp := range c.ReservedPorts {
		if rp < 1 || rp > 65535 {
			return fmt.Errorf("reserved port %d out of range", rp)
		}
	}

	if c.LANIP != "" {
		ip := net.ParseIP(c.LANIP)
		if ip == nil || ip.To4() == nil {
			return fmt.Errorf("lan ip %q must be an IPv4 literal", c.LANIP)
		}
	}

	if c.StopGrace < 5*time.Second || c.StopGrace > 120*time.Second {
		return fmt.Errorf("stop grace %s must be 5s-120s", c.StopGrace)
	}
	if c.StartupTimeout < 3*time.Second || c.StartupTimeout > 30*time.Second {
		return fmt.Errorf("startup timeout %s must be 3s-30s", c.StartupTimeout)
	}
	if c.LogTailDefault < 1 || c.LogTailMax < c.LogTailDefault || c.LogTailMax > 10000 {
		return fmt.Errorf("invalid log tail defaults %d/%d", c.LogTailDefault, c.LogTailMax)
	}

	for name, p := range map[string]string{
		"state dir":   c.StateDir,
		"vms dir":     c.VMsDir,
		"utm root":    c.UTMRoot,
		"drivers dir": c.DriversDir,
	} {
		if p == "" {
			if name == "drivers dir" {
				continue
			}
			return fmt.Errorf("%s must be an absolute path, got %q", name, p)
		}
		if !filepath.IsAbs(p) {
			return fmt.Errorf("%s must be an absolute path, got %q", name, p)
		}
	}
	// macOS sockaddr_un.sun_path is 104 bytes including the terminating NUL.
	if len(c.QMPSocket(strings.Repeat("A", 36))) > 103 {
		return fmt.Errorf("QMP socket path too long for unix socket: %q", c.QMPSocket(strings.Repeat("A", 36)))
	}
	if len(c.QGASocket(strings.Repeat("A", 36))) > 103 {
		return fmt.Errorf("QGA socket path too long for unix socket: %q", c.QGASocket(strings.Repeat("A", 36)))
	}
	return nil
}

func rangesOverlap(a, b Range) bool { return a.Start <= b.End && b.Start <= a.End }

// EnsureDirs creates the state layout with 0700 permissions. VMsDir lives on an
// external volume that may be unavailable; that is not fatal for serving.
func (c Config) EnsureDirs() error {
	for _, dir := range []string{c.StateDir, c.RunRoot(), c.VarsDir()} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("create directory %s: %w", dir, err)
		}
		if err := os.Chmod(dir, 0o700); err != nil {
			return fmt.Errorf("chmod directory %s: %w", dir, err)
		}
	}
	if err := c.EnsureQMPDir(); err != nil {
		return err
	}
	// Best effort: /Volumes may be offline, the UI reports it via /api/system.
	_ = os.MkdirAll(c.VMsDir, 0o700)
	return nil
}

// EnsureQMPDir creates the short-lived QMP directory and verifies that a
// pre-existing directory belongs to the current user. The platform files own
// the exact path and ownership check (Windows has no unix-socket path limit).
func (c Config) EnsureQMPDir() error {
	dir := c.QMPDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create QMP directory %s: %w", dir, err)
	}
	st, err := os.Lstat(dir)
	if err != nil {
		return fmt.Errorf("stat QMP directory %s: %w", dir, err)
	}
	if st.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("QMP directory %s must not be a symlink", dir)
	}
	if !st.IsDir() {
		return fmt.Errorf("QMP path %s is not a directory", dir)
	}
	if err := verifyQMPOwner(st); err != nil {
		return err
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return fmt.Errorf("chmod QMP directory %s: %w", dir, err)
	}
	return nil
}

// RunRoot is StateDir/run.
func (c Config) RunRoot() string { return filepath.Join(c.StateDir, "run") }

// RunDir is StateDir/run/<id>.
func (c Config) RunDir(id string) string { return filepath.Join(c.RunRoot(), id) }

// VarsDir is StateDir/vars.
func (c Config) VarsDir() string { return filepath.Join(c.StateDir, "vars") }

// VMDir is VMsDir/<id>.
func (c Config) VMDir(id string) string { return filepath.Join(c.VMsDir, id) }

// QMPSocket is the per-VM QMP unix socket path. Windows uses a loopback TCP
// endpoint instead; see qemu.QMPEndpoint.
func (c Config) QMPSocket(id string) string { return filepath.Join(c.QMPDir(), id+".sock") }

// QGASocket is the per-VM qemu-guest-agent unix socket path, kept next to the
// QMP sockets under the same 0700 QMPDir (EnsureQMPDir already guards it). The
// "qga-" prefix separates it from <id>.sock. Windows uses a loopback TCP
// endpoint instead; see qemu.QGAEndpoint.
func (c Config) QGASocket(id string) string { return filepath.Join(c.QMPDir(), "qga-"+id+".sock") }

// PIDFile is the per-VM QEMU pidfile path.
func (c Config) PIDFile(id string) string { return filepath.Join(c.RunDir(id), "qemu.pid") }

// LogPath is the per-VM QEMU log path.
func (c Config) LogPath(id string) string { return filepath.Join(c.RunDir(id), "qemu.log") }

// EffectiveListen returns ListenAddr, falling back to the legacy Addr field for
// Config values built directly in tests.
func (c Config) EffectiveListen() string {
	if c.ListenAddr != "" {
		return c.ListenAddr
	}
	return c.Addr
}

// IsLoopbackHost reports whether host names the loopback interface. It accepts
// 127.0.0.0/8, ::1 and the literal name localhost; an empty host is treated as
// non-loopback because it listens on every interface.
func IsLoopbackHost(host string) bool {
	host = strings.TrimSuffix(strings.TrimPrefix(strings.ToLower(strings.TrimSpace(host)), "["), "]")
	if host == "" {
		return false
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// ValidDNSName applies the basic RFC 1123 hostname shape used by --tls-host
// validation. Trailing dots and numeric labels are accepted; IP literals pass
// the same shape.
func ValidDNSName(name string) bool {
	name = strings.TrimSpace(name)
	if name == "" || len(name) > 253 {
		return false
	}
	name = strings.TrimSuffix(name, ".")
	if name == "" {
		return false
	}
	for _, label := range strings.Split(name, ".") {
		if label == "" || len(label) > 63 {
			return false
		}
		if label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for i := 0; i < len(label); i++ {
			c := label[i]
			if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' {
				continue
			}
			return false
		}
	}
	return true
}

// ManagerPort returns the listen port parsed from ListenAddr, or 0.
func (c Config) ManagerPort() int {
	_, portStr, err := net.SplitHostPort(c.EffectiveListen())
	if err != nil {
		return 0
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		return 0
	}
	return port
}

// TokenPath is StateDir/token.
func (c Config) TokenPath() string { return filepath.Join(c.StateDir, "token") }

// AuthPath is StateDir/auth.json, the PBKDF2 password record.
func (c Config) AuthPath() string { return filepath.Join(c.StateDir, "auth.json") }

// InitialPasswordPath is StateDir/initial-password.txt.
func (c Config) InitialPasswordPath() string {
	return filepath.Join(c.StateDir, "initial-password.txt")
}

// TLSDir is StateDir/tls.
func (c Config) TLSDir() string { return filepath.Join(c.StateDir, "tls") }

// DefaultTLSCertPath is StateDir/tls/cert.pem.
func (c Config) DefaultTLSCertPath() string { return filepath.Join(c.TLSDir(), "cert.pem") }

// DefaultTLSKeyPath is StateDir/tls/key.pem.
func (c Config) DefaultTLSKeyPath() string { return filepath.Join(c.TLSDir(), "key.pem") }

// EnsureToken reads the write token or creates a fresh 32-byte hex token with
// 0600 permissions. The token never appears in logs.
func (c Config) EnsureToken() (string, error) {
	path := c.TokenPath()
	data, err := os.ReadFile(path)
	if err == nil {
		token := strings.TrimSpace(string(data))
		if !validToken(token) {
			return "", fmt.Errorf("token file %s is corrupt (want 64 hex chars)", path)
		}
		if err := os.Chmod(path, 0o600); err != nil {
			return "", fmt.Errorf("chmod token: %w", err)
		}
		return token, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("read token: %w", err)
	}
	if err := os.MkdirAll(c.StateDir, 0o700); err != nil {
		return "", fmt.Errorf("create state dir: %w", err)
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", fmt.Errorf("generate token: %w", err)
	}
	token := hex.EncodeToString(raw)
	if err := writeFile0600(path, []byte(token+"\n")); err != nil {
		return "", err
	}
	return token, nil
}

func validToken(token string) bool {
	if len(token) != 64 {
		return false
	}
	_, err := hex.DecodeString(token)
	return err == nil
}

func writeFile0600(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return fmt.Errorf("create %s: %w", path, err)
	}
	if err := f.Chmod(0o600); err != nil {
		f.Close()
		return fmt.Errorf("chmod %s: %w", path, err)
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return fmt.Errorf("write %s: %w", path, err)
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return fmt.Errorf("sync %s: %w", path, err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("close %s: %w", path, err)
	}
	return nil
}
