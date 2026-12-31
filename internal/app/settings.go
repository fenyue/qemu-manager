package app

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"

	"qemu-manager/internal/qemu"
	"qemu-manager/internal/qmerr"
)

// The settings page backend: StateDir/settings.json storage (0600, atomic
// write, save applies immediately), the SSH reachability test and the
// read-only server facts. The stored password never leaves this package's
// file; every API view carries only the password_set boolean.

const (
	// defaultSSHPort applies when the stored SSH port is unset (0).
	defaultSSHPort = 22
	// maxHostsPerCIDR caps one scan subnet; anything larger is refused at
	// save time so a typo like 10.0.0.0/8 cannot turn into an IP storm.
	maxHostsPerCIDR = 4096
	// maxScanCIDRs caps how many subnets one settings save may contain, so a
	// pasted dump of hundreds of lines cannot stall the scan loop either.
	maxScanCIDRs = 32
	// sshTestTimeout bounds one SSH reachability probe.
	sshTestTimeout = 5 * time.Second
	// settingsFileName is the settings.json name inside StateDir.
	settingsFileName = "settings.json"
)

// ScanSettings is the LAN scan section: one switch plus the CIDR list that
// drives the bridged-guest IP discovery fallback.
type ScanSettings struct {
	Enabled bool     `json:"enabled"`
	CIDRs   []string `json:"cidrs"`
}

// SSHSettings is the guest SSH credential section. Password is write-only:
// it lives in the 0600 file and is never echoed back by any API.
type SSHSettings struct {
	Port     int    `json:"port,omitempty"` // 0 means the default 22
	User     string `json:"user,omitempty"`
	Password string `json:"password,omitempty"`
}

// Settings is the settings.json on-disk shape.
type Settings struct {
	Scan ScanSettings `json:"scan"`
	SSH  SSHSettings  `json:"ssh"`
}

// withDefaults fills the unset port so callers never see a zero port.
func (c Settings) withDefaults() Settings {
	if c.SSH.Port <= 0 {
		c.SSH.Port = defaultSSHPort
	}
	if c.Scan.CIDRs == nil {
		c.Scan.CIDRs = []string{}
	}
	return c
}

// validate checks the stored form. All messages are user-facing Chinese.
func (c Settings) validate() error {
	if c.SSH.Port < 0 || c.SSH.Port > 65535 {
		return qmerr.New(qmerr.CodeInvalidArgument, 400, "SSH 端口必须在 1-65535").
			WithDetail("field", "ssh.port")
	}
	// 手工改 settings.json 或历史文件可能超限：启动加载时同样拒收，避免
	// 扫描链路把几十条网段全量展开（每网段最多 4096 主机）。
	if len(c.Scan.CIDRs) > maxScanCIDRs {
		return qmerr.New(qmerr.CodeInvalidArgument, 400,
			fmt.Sprintf("网段数量超过上限：最多 %d 条，当前 %d 条，请删除多余网段", maxScanCIDRs, len(c.Scan.CIDRs))).
			WithDetail("field", "scan_cidrs")
	}
	for _, raw := range c.Scan.CIDRs {
		if _, err := canonicalScanCIDR(raw); err != nil {
			return err
		}
	}
	return nil
}

// canonicalScanCIDR normalizes one scan CIDR: trims spaces, rejects IPv6 and
// oversized subnets, clears host bits ("192.168.1.51/24" becomes
// "192.168.1.0/24") so duplicates compare equal.
func canonicalScanCIDR(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", qmerr.New(qmerr.CodeInvalidArgument, 400, "网段不能为空（示例 192.168.1.0/24）").
			WithDetail("field", "scan_cidrs")
	}
	ip, ipnet, err := net.ParseCIDR(s)
	if err != nil {
		return "", qmerr.New(qmerr.CodeInvalidArgument, 400,
			fmt.Sprintf("网段 %q 不是合法的 CIDR（示例 192.168.1.0/24）", s)).
			WithDetail("field", "scan_cidrs")
	}
	ip4 := ip.To4()
	ones, bits := ipnet.Mask.Size()
	if ip4 == nil || bits != 32 {
		return "", qmerr.New(qmerr.CodeInvalidArgument, 400,
			fmt.Sprintf("网段 %q 不是 IPv4 网段，暂仅支持 IPv4", s)).
			WithDetail("field", "scan_cidrs")
	}
	if hosts := usableHostCount(ones); hosts > maxHostsPerCIDR {
		return "", qmerr.New(qmerr.CodeInvalidArgument, 400,
			fmt.Sprintf("网段 %q 主机数 %d 超过单网段上限 %d，请改用更小的网段（如 /22 及更长前缀）", s, hosts, maxHostsPerCIDR)).
			WithDetail("field", "scan_cidrs")
	}
	network := &net.IPNet{IP: ip4.Mask(ipnet.Mask), Mask: ipnet.Mask}
	return network.String(), nil
}

// usableHostCount returns the scannable host count of an IPv4 prefix: /31
// point-to-point keeps both addresses, /32 keeps the one address, everything
// else drops network and broadcast.
func usableHostCount(ones int) uint32 {
	hostBits := 32 - ones
	switch {
	case hostBits <= 0:
		return 1
	case hostBits == 1:
		return 2
	default:
		return uint32((uint64(1) << hostBits) - 2)
	}
}

// SettingsView is the GET/PUT /api/settings response shape (API contract).
type SettingsView struct {
	ScanEnabled bool     `json:"scan_enabled"`
	ScanCIDRs   []string `json:"scan_cidrs"`
	SSH         SSHView  `json:"ssh"`
}

// SSHView exposes the port/user and the password_set boolean only. The
// password value itself is never serialized into any view.
type SSHView struct {
	Port        int    `json:"port"`
	User        string `json:"user"`
	PasswordSet bool   `json:"password_set"`
}

// SettingsRequest is the PUT /api/settings body. SSHRequest.Password keeps
// the fixed semantics: absent (nil) = keep, "" = clear, non-empty = set.
type SettingsRequest struct {
	ScanEnabled bool       `json:"scan_enabled"`
	ScanCIDRs   []string   `json:"scan_cidrs"`
	SSH         SSHRequest `json:"ssh"`
}

// SSHRequest carries the editable SSH fields of one PUT.
type SSHRequest struct {
	Port     int     `json:"port"`
	User     string  `json:"user"`
	Password *string `json:"password"`
}

// settingsViewOf converts stored settings into the external view; the
// password value is dropped here, so nothing downstream can leak it.
func settingsViewOf(c Settings) SettingsView {
	cidrs := append([]string(nil), c.Scan.CIDRs...)
	if cidrs == nil {
		cidrs = []string{}
	}
	return SettingsView{
		ScanEnabled: c.Scan.Enabled,
		ScanCIDRs:   cidrs,
		SSH: SSHView{
			Port:        c.SSH.Port,
			User:        c.SSH.User,
			PasswordSet: c.SSH.Password != "",
		},
	}
}

// settingsStore owns StateDir/settings.json: 0600 atomic writes, load with
// defaults, save applies immediately (no restart needed).
type settingsStore struct {
	// mu serialises the Load→Save read-modify-write cycle of SetSettings:
	// without it two concurrent PUTs each read the same stored state and the
	// later write silently drops the other request's change (lost update).
	mu       sync.Mutex
	stateDir string
	log      *slog.Logger
}

func newSettingsStore(stateDir string, log *slog.Logger) *settingsStore {
	if log == nil {
		log = slog.Default()
	}
	return &settingsStore{stateDir: stateDir, log: log}
}

func (s *settingsStore) path() string {
	return filepath.Join(s.stateDir, settingsFileName)
}

// Load reads the persisted settings; a missing or unreadable file yields the
// defaults (scan off, empty CIDR list, port 22, no credentials).
func (s *settingsStore) Load() Settings {
	data, err := os.ReadFile(s.path())
	if err != nil {
		if !os.IsNotExist(err) {
			s.log.Warn("settings.json 不可读，使用默认配置", "path", s.path(), "error", err)
		}
		return Settings{}.withDefaults()
	}
	var cfg Settings
	if err := json.Unmarshal(data, &cfg); err != nil {
		s.log.Warn("settings.json 已损坏，使用默认配置", "path", s.path(), "error", err)
		return Settings{}.withDefaults()
	}
	if err := cfg.validate(); err != nil {
		s.log.Warn("settings.json 内容无效，使用默认配置", "path", s.path(), "error", err)
		return Settings{}.withDefaults()
	}
	return cfg.withDefaults()
}

// Save validates and atomically rewrites settings.json with 0600.
func (s *settingsStore) Save(cfg Settings) error {
	if err := cfg.validate(); err != nil {
		return err
	}
	cfg = cfg.withDefaults()
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return qmerr.Wrap(qmerr.CodeInternal, 500, "序列化设置失败", err)
	}
	if err := writeFileAtomic(s.path(), data); err != nil {
		return qmerr.Wrap(qmerr.CodeInternal, 500, "保存设置失败", err)
	}
	return nil
}

// writeFileAtomic writes data to a 0600 temp file in the target directory,
// fsyncs and renames it over path, so a crash never leaves a truncated or
// world-readable settings file.
func writeFileAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create %s: %w", dir, err)
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+"-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp file: %w", err)
	}
	name := tmp.Name()
	// The rename makes this cleanup a no-op on success; on any failure path
	// it removes the leftover temp file.
	defer func() { _ = os.Remove(name) }()
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return fmt.Errorf("chmod temp file: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return fmt.Errorf("write temp file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return fmt.Errorf("sync temp file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp file: %w", err)
	}
	if err := os.Rename(name, path); err != nil {
		return fmt.Errorf("rename to %s: %w", path, err)
	}
	return nil
}

// Settings returns the current settings view. The stored password never
// appears in the result.
func (s *Service) Settings() SettingsView {
	return settingsViewOf(s.settings.Load())
}

// SetSettings validates, persists and applies the settings form. Password
// semantics are fixed: absent = keep, "" = clear, non-empty = set. The scan
// config is pushed to the qemu.Manager immediately (save takes effect at
// once, no restart). Concurrent PUTs are serialised so the "keep" semantics
// always read the state the previous write left behind.
func (s *Service) SetSettings(req SettingsRequest) (SettingsView, error) {
	// Serialise the Load→Save read-modify-write (same shape as RemoteManager's
	// per-host mutex): two concurrent PUTs would otherwise each read the same
	// stored password/port and the later write would silently drop the other
	// request's change.
	s.settings.mu.Lock()
	defer s.settings.mu.Unlock()

	// A negative port is a client bug; only 0/absent means "keep the stored
	// port", and values above 65535 are refused by validate.
	if req.SSH.Port < 0 {
		return SettingsView{}, qmerr.New(qmerr.CodeInvalidArgument, 400,
			"SSH 端口不能为负数（1-65535，0 表示保留当前端口）").
			WithDetail("field", "ssh.port")
	}
	cur := s.settings.Load()
	next := Settings{
		Scan: ScanSettings{Enabled: req.ScanEnabled},
		SSH: SSHSettings{
			Port:     req.SSH.Port,
			User:     strings.TrimSpace(req.SSH.User),
			Password: cur.SSH.Password,
		},
	}
	// Port 0 (or absent from a minimal client) keeps the stored port; Load
	// already defaults it to 22 for a fresh install.
	if next.SSH.Port == 0 {
		next.SSH.Port = cur.SSH.Port
	}
	seen := make(map[string]struct{}, len(req.ScanCIDRs))
	for _, raw := range req.ScanCIDRs {
		canon, err := canonicalScanCIDR(raw)
		if err != nil {
			return SettingsView{}, err
		}
		if _, dup := seen[canon]; dup {
			continue
		}
		seen[canon] = struct{}{}
		next.Scan.CIDRs = append(next.Scan.CIDRs, canon)
	}
	if len(next.Scan.CIDRs) > maxScanCIDRs {
		return SettingsView{}, qmerr.New(qmerr.CodeInvalidArgument, 400,
			fmt.Sprintf("网段数量超过上限：最多 %d 条，当前 %d 条，请删除多余网段", maxScanCIDRs, len(next.Scan.CIDRs))).
			WithDetail("field", "scan_cidrs")
	}
	if req.SSH.Password != nil {
		next.SSH.Password = *req.SSH.Password
	}
	if err := s.settings.Save(next); err != nil {
		return SettingsView{}, err
	}
	s.applyScanConfig(next)
	return settingsViewOf(next), nil
}

// applyScanConfig pushes the scan section to the qemu.Manager. The manager
// capability is optional (test fakes do not implement it), so this uses a
// type assertion instead of widening the Controller interface.
func (s *Service) applyScanConfig(c Settings) {
	setter, ok := s.mgr.(qemu.ScanConfigSetter)
	if !ok {
		return
	}
	setter.SetScanConfig(c.Scan.Enabled, append([]string(nil), c.Scan.CIDRs...))
}

// SSHTestRequest is the POST /api/settings/ssh-test body. Port, user and
// password fall back to the stored credentials when omitted.
type SSHTestRequest struct {
	IP       string `json:"ip"`
	Port     int    `json:"port"`
	User     string `json:"user"`
	Password string `json:"password"`
}

// SSHTestResult is the response; message is user-facing Chinese.
type SSHTestResult struct {
	OK      bool   `json:"ok"`
	Message string `json:"message"`
}

// sshClient is the minimal surface of a successful SSH dial; the test seam
// returns fakes.
type sshClient interface {
	Close() error
}

// sshDial is the test seam; production wires dialSSH in settings_test-free
// builds via the variable initializer below.
var sshDial = dialSSHWithPassword

// dialSSHWithPassword performs one real password-authenticated SSH dial.
// Host key checking is intentionally permissive: guest SSH host keys change
// on every reinstall and are unmanageable here; the password is the auth
// boundary being tested.
func dialSSHWithPassword(user, password, addr string, timeout time.Duration) (sshClient, error) {
	cfg := &ssh.ClientConfig{
		User:            user,
		Auth:            []ssh.AuthMethod{ssh.Password(password)},
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
		Timeout:         timeout,
	}
	return ssh.Dial("tcp", addr, cfg)
}

// SSHTest tries one SSH password login against a guest. Reachability and
// auth failures return ok:false with a Chinese message; only a malformed
// request takes the error channel.
func (s *Service) SSHTest(ctx context.Context, req SSHTestRequest) (SSHTestResult, error) {
	ip := strings.TrimSpace(req.IP)
	if ip == "" {
		return SSHTestResult{}, qmerr.New(qmerr.CodeInvalidArgument, 400, "请填写要测试的 IP 地址").
			WithDetail("field", "ip")
	}
	stored := s.settings.Load().SSH
	port := req.Port
	if port <= 0 {
		port = stored.Port
	}
	if port <= 0 || port > 65535 {
		return SSHTestResult{}, qmerr.New(qmerr.CodeInvalidArgument, 400, "SSH 端口必须在 1-65535").
			WithDetail("field", "port")
	}
	user := strings.TrimSpace(req.User)
	if user == "" {
		user = strings.TrimSpace(stored.User)
	}
	password := req.Password
	if password == "" {
		password = stored.Password
	}
	if user == "" {
		return SSHTestResult{OK: false, Message: "未配置 SSH 用户名：请先在设置中保存，或在本请求中提供"}, nil
	}
	if password == "" {
		return SSHTestResult{OK: false, Message: "未配置 SSH 密码：请先在设置中保存，或在本请求中提供"}, nil
	}
	addr := net.JoinHostPort(ip, strconv.Itoa(port))
	// ssh.Dial's Timeout is the hard bound (it cannot observe ctx); shrink it
	// when the caller already has a nearer deadline.
	timeout := sshTestTimeout
	if dl, ok := ctx.Deadline(); ok {
		if d := time.Until(dl); d > 0 && d < timeout {
			timeout = d
		}
	}
	client, err := sshDial(user, password, addr, timeout)
	if err != nil {
		s.log.Info("ssh test failed", "addr", addr, "user", user, "error", err)
		return SSHTestResult{OK: false, Message: sshTestFailMessage(err)}, nil
	}
	if err := client.Close(); err != nil {
		s.log.Warn("ssh test close failed", "addr", addr, "error", err)
	}
	return SSHTestResult{OK: true, Message: fmt.Sprintf("连接成功：%s@%s", user, addr)}, nil
}

// sshTestFailMessage translates the driver-level error into a short Chinese
// message; the raw English text is kept as the fallback tail.
func sshTestFailMessage(err error) string {
	msg := err.Error()
	switch {
	case strings.Contains(msg, "unable to authenticate"):
		return "认证失败：用户名或密码不正确"
	case strings.Contains(msg, "i/o timeout") || strings.Contains(msg, "timeout"):
		return "连接超时：客户机无响应或端口未放行"
	case strings.Contains(msg, "connection refused"):
		return "连接被拒绝：SSH 服务未运行或端口不正确"
	case strings.Contains(msg, "no route to host"), strings.Contains(msg, "host is unreachable"):
		return "无法路由到目标主机"
	default:
		return "连接失败：" + msg
	}
}

// ServerInfo is the GET /api/server-info response (API contract).
type ServerInfo struct {
	Version     string `json:"version"`
	GoVersion   string `json:"go_version"`
	Platform    string `json:"platform"`
	DataDir     string `json:"data_dir"`
	VMsDir      string `json:"vms_dir"`
	QEMUPath    string `json:"qemu_path"`
	QEMUVersion string `json:"qemu_version"`
	Listen      string `json:"listen"`
	UptimeS     int64  `json:"uptime_s"`
}

// ServerInfo gathers the read-only server facts for the settings page. The
// qemu-img --version output is computed once and cached; failures stay
// uncached so the next request retries.
func (s *Service) ServerInfo(ctx context.Context) ServerInfo {
	return ServerInfo{
		Version:     s.cfg.Version,
		GoVersion:   runtime.Version(),
		Platform:    runtime.GOOS + "/" + runtime.GOARCH,
		DataDir:     s.cfg.StateDir,
		VMsDir:      s.cfg.VMsDir,
		QEMUPath:    s.cfg.QEMUImg,
		QEMUVersion: s.cachedQEMUVersion(ctx),
		Listen:      s.cfg.ListenAddr,
		UptimeS:     int64(s.now().Sub(s.started).Seconds()),
	}
}

// cachedQEMUVersion returns the first line of qemu-img --version, running it
// at most once per process on success.
func (s *Service) cachedQEMUVersion(ctx context.Context) string {
	s.qemuVerMu.Lock()
	defer s.qemuVerMu.Unlock()
	if s.qemuVersion != "" {
		return s.qemuVersion
	}
	v, err := s.versionOutput(ctx, s.cfg.QEMUImg)
	if err != nil {
		s.log.Warn("读取 qemu-img 版本失败", "path", s.cfg.QEMUImg, "error", err)
		return ""
	}
	s.qemuVersion = v
	return v
}
