package config

import (
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestValidateNonLoopbackWithoutTLS(t *testing.T) {
	cfg, err := Default()
	if err != nil {
		t.Fatalf("default: %v", err)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("default should validate: %v", err)
	}
	// HTTPS was removed: non-loopback listens serve plain HTTP and need no TLS.
	for _, addr := range []string{"0.0.0.0:8787", "192.168.1.2:8787", "[::]:8787"} {
		ext := cfg
		ext.ListenAddr = addr
		ext.Addr = addr
		if err := ext.Validate(); err != nil {
			t.Fatalf("non-loopback listen %q without TLS should validate: %v", addr, err)
		}
	}
	for _, addr := range []string{"127.0.0.1", "0.0.0.0:notaport", "0.0.0.0:70000"} {
		bad := cfg
		bad.ListenAddr = addr
		bad.Addr = addr
		if err := bad.Validate(); err == nil {
			t.Fatalf("addr %q should be rejected", addr)
		}
	}
}

func TestValidateTLSAndHosts(t *testing.T) {
	cfg, err := Default()
	if err != nil {
		t.Fatalf("default: %v", err)
	}
	ext := cfg
	ext.ListenAddr = "0.0.0.0:8787"
	ext.Addr = ext.ListenAddr
	ext.TLS = true
	ext.TLSCert = "/tmp/cert.pem"
	if err := ext.Validate(); err == nil {
		t.Fatal("cert without key must be rejected")
	}
	ext.TLSKey = "/tmp/key.pem"
	ext.TLSHosts = []string{"qm.example.test", "192.168.1.51"}
	if err := ext.Validate(); err != nil {
		t.Fatalf("valid TLS config rejected: %v", err)
	}
	ext.TLSHosts = []string{"bad host"}
	if err := ext.Validate(); err == nil {
		t.Fatal("invalid --tls-host must be rejected")
	}
	if ValidDNSName("-bad.example") || ValidDNSName("bad..example") || ValidDNSName("") {
		t.Fatal("invalid DNS names accepted")
	}
	if !ValidDNSName("localhost") || !ValidDNSName("qm.example.test") || !ValidDNSName("192.168.1.51") {
		t.Fatal("valid DNS names rejected")
	}
}

func TestValidateRejectsOverlap(t *testing.T) {
	cfg, err := Default()
	if err != nil {
		t.Fatalf("default: %v", err)
	}
	cfg.Ports.SSH = Range{Start: 5900, End: 5920}
	if err := cfg.Validate(); err == nil {
		t.Fatalf("overlapping ranges should be rejected")
	}
	cfg, _ = Default()
	cfg.StopGrace = 1
	if err := cfg.Validate(); err == nil {
		t.Fatalf("stop grace below 5s should be rejected")
	}
}

func TestEnsureToken(t *testing.T) {
	cfg := Config{StateDir: t.TempDir()}
	token, err := cfg.EnsureToken()
	if err != nil {
		t.Fatalf("ensure token: %v", err)
	}
	if len(token) != 64 {
		t.Fatalf("token length = %d", len(token))
	}
	st, err := os.Stat(cfg.TokenPath())
	if err != nil {
		t.Fatalf("stat token: %v", err)
	}
	if st.Mode().Perm() != 0o600 {
		t.Fatalf("token mode = %o", st.Mode().Perm())
	}
	again, err := cfg.EnsureToken()
	if err != nil || again != token {
		t.Fatalf("second token = %q, err=%v", again, err)
	}
	if err := os.WriteFile(cfg.TokenPath(), []byte("not-hex"), 0o600); err != nil {
		t.Fatalf("corrupt token: %v", err)
	}
	if _, err := cfg.EnsureToken(); err == nil || !strings.Contains(err.Error(), "corrupt") {
		t.Fatalf("corrupt token err = %v", err)
	}
}

func TestLoadFlags(t *testing.T) {
	dir := t.TempDir()
	cfg, err := Load([]string{"--addr", "127.0.0.1:9999", "--data", dir, "--stop-grace", "30s"})
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.Addr != "127.0.0.1:9999" || cfg.StateDir != dir || cfg.StopGrace.Seconds() != 30 {
		t.Fatalf("cfg = %+v", cfg)
	}
	if cfg.ManagerPort() != 9999 {
		t.Fatalf("manager port = %d", cfg.ManagerPort())
	}
}

func TestDefaultStopGrace(t *testing.T) {
	cfg, err := Default()
	if err != nil {
		t.Fatalf("default: %v", err)
	}
	if cfg.StopGrace != 15*time.Second {
		t.Fatalf("StopGrace = %v, want 15s", cfg.StopGrace)
	}
}

func TestPickLANIP(t *testing.T) {
	ipNet := func(cidr string) net.Addr {
		ip, network, err := net.ParseCIDR(cidr)
		if err != nil {
			t.Fatalf("ParseCIDR(%q): %v", cidr, err)
		}
		network.IP = ip
		return network
	}
	cases := []struct {
		name  string
		addrs map[string][]net.Addr
		want  string
	}{
		{"empty", map[string][]net.Addr{}, ""},
		{"only_public_and_link_local", map[string][]net.Addr{
			"en0": {ipNet("203.0.113.5/24")},
			"en2": {ipNet("169.254.1.1/16")},
		}, ""},
		{"prefers_en0", map[string][]net.Addr{
			"utun3": {ipNet("10.1.2.3/32")},
			"en0":   {ipNet("192.168.1.51/24")},
		}, "192.168.1.51"},
		{"falls_back_to_en1", map[string][]net.Addr{
			"en0": {ipNet("203.0.113.5/24")},
			"en1": {ipNet("10.8.0.4/24")},
		}, "10.8.0.4"},
		{"skips_non_private_on_en0", map[string][]net.Addr{
			"en0": {ipNet("203.0.113.5/24"), ipNet("10.9.8.7/24")},
		}, "10.9.8.7"},
		{"sorted_others", map[string][]net.Addr{
			"utun3": {ipNet("10.1.2.3/32")},
			"en5":   {ipNet("172.16.5.9/16")},
		}, "172.16.5.9"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := pickLANIP(tc.addrs); got != tc.want {
				t.Fatalf("pickLANIP = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestIsPrivateIPv4(t *testing.T) {
	private := []string{"10.0.0.1", "172.16.0.1", "172.31.255.254", "192.168.1.51"}
	for _, raw := range private {
		if !isPrivateIPv4(net.ParseIP(raw)) {
			t.Fatalf("%s should be private", raw)
		}
	}
	public := []string{"172.15.0.1", "172.32.0.1", "192.169.0.1", "8.8.8.8", "169.254.1.1", "127.0.0.1", "::1"}
	for _, raw := range public {
		if isPrivateIPv4(net.ParseIP(raw)) {
			t.Fatalf("%s should not be private", raw)
		}
	}
}

func TestLoadLANIPEnvironment(t *testing.T) {
	t.Setenv("QM_LAN_IP", "10.9.8.7")
	cfg, err := Load(nil)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.LANIP != "10.9.8.7" {
		t.Fatalf("LANIP = %q", cfg.LANIP)
	}
	t.Setenv("QM_LAN_IP", "not-an-ip")
	if _, err := Load(nil); err == nil {
		t.Fatal("invalid QM_LAN_IP must be rejected")
	}
}

func TestLoadListenAndTLS(t *testing.T) {
	dir := t.TempDir()
	cfg, err := Load([]string{
		"--listen", "0.0.0.0:8787", "--tls",
		"--tls-cert", "/tmp/cert.pem", "--tls-key", "/tmp/key.pem",
		"--tls-host", "qm.example.test", "--tls-host", "alt.example.test,third.example.test",
		"--data", dir,
	})
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.ListenAddr != "0.0.0.0:8787" || cfg.Addr != cfg.ListenAddr {
		t.Fatalf("listen = %q addr = %q", cfg.ListenAddr, cfg.Addr)
	}
	if !cfg.TLS || cfg.TLSCert != "/tmp/cert.pem" || cfg.TLSKey != "/tmp/key.pem" {
		t.Fatalf("tls = %+v", cfg)
	}
	wantHosts := []string{"qm.example.test", "alt.example.test", "third.example.test"}
	if len(cfg.TLSHosts) != len(wantHosts) {
		t.Fatalf("tls hosts = %v", cfg.TLSHosts)
	}
	for i, want := range wantHosts {
		if cfg.TLSHosts[i] != want {
			t.Fatalf("tls hosts = %v", cfg.TLSHosts)
		}
	}
	if cfg.ManagerPort() != 8787 {
		t.Fatalf("manager port = %d", cfg.ManagerPort())
	}

	if _, err := Load([]string{"--listen", "127.0.0.1:8787", "--addr", "127.0.0.1:8787"}); err == nil {
		t.Fatal("--listen with --addr must fail")
	}
	if _, err := Load([]string{"--listen", "0.0.0.0:8787"}); err != nil {
		t.Fatalf("non-loopback listen without TLS must work: %v", err)
	}
	if _, err := Load([]string{"--listen", "0.0.0.0:8787", "--tls"}); err != nil {
		t.Fatalf("legacy --tls must still load: %v", err)
	}
	if _, err := Load([]string{"--listen", "[::1]:8787"}); err != nil {
		t.Fatalf("IPv6 loopback without TLS must work: %v", err)
	}
}

func TestLoadLegacyConfigWithTLS(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	body := `{
	  "listen": "0.0.0.0:8787",
	  "tls": true,
	  "state_dir": "state",
	  "vms_dir": "vms",
	  "utm_root": "utm"
	}`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load([]string{"--config", path})
	if err != nil {
		t.Fatalf("old config with tls:true must still load: %v", err)
	}
	if cfg.ListenAddr != "0.0.0.0:8787" || !cfg.TLS {
		t.Fatalf("legacy config = listen %q tls %v", cfg.ListenAddr, cfg.TLS)
	}
}

func TestLoadListenEnvironment(t *testing.T) {
	t.Setenv("QM_LISTEN", "0.0.0.0:8787")
	t.Setenv("QM_TLS", "true")
	cfg, err := Load(nil)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.ListenAddr != "0.0.0.0:8787" || !cfg.TLS {
		t.Fatalf("env cfg = %+v", cfg)
	}
	t.Setenv("QM_TLS", "not-a-bool")
	if _, err := Load(nil); err == nil {
		t.Fatal("invalid QM_TLS must be rejected")
	}
}

func TestDefaultListenAndPaths(t *testing.T) {
	cfg, err := Default()
	if err != nil {
		t.Fatalf("default: %v", err)
	}
	if cfg.ListenAddr != "127.0.0.1:8787" || cfg.Addr != cfg.ListenAddr {
		t.Fatalf("listen = %q addr = %q", cfg.ListenAddr, cfg.Addr)
	}
	if cfg.AuthPath() != filepath.Join(cfg.StateDir, "auth.json") {
		t.Fatalf("auth path = %q", cfg.AuthPath())
	}
	if cfg.InitialPasswordPath() != filepath.Join(cfg.StateDir, "initial-password.txt") {
		t.Fatalf("initial password path = %q", cfg.InitialPasswordPath())
	}
	if cfg.DefaultTLSCertPath() != filepath.Join(cfg.StateDir, "tls", "cert.pem") {
		t.Fatalf("tls cert path = %q", cfg.DefaultTLSCertPath())
	}
}

// TestQGASocket checks the per-VM guest-agent socket convention: same 0700 QMP
// directory, "qga-" prefixed name, and a path that still fits a macOS unix
// socket for the longest realistic VM id.
func TestQGASocket(t *testing.T) {
	cfg, err := Default()
	if err != nil {
		t.Fatalf("default: %v", err)
	}
	id := strings.Repeat("A", 36)
	want := filepath.Join(cfg.QMPDir(), "qga-"+id+".sock")
	if got := cfg.QGASocket(id); got != want {
		t.Fatalf("QGASocket = %q, want %q", got, want)
	}
	if len(cfg.QGASocket(id)) > 103 {
		t.Fatalf("QGASocket path %q exceeds unix socket limit", cfg.QGASocket(id))
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("validate: %v", err)
	}
}

// TestAutoInstallQEMUDefault pins the auto-install default: a fresh bundle must
// try to fetch the managed QEMU, and only an explicit qemu_bin may override it.
func TestAutoInstallQEMUDefault(t *testing.T) {
	cfg, err := Default()
	if err != nil {
		t.Fatalf("default: %v", err)
	}
	if !cfg.AutoInstallQEMU {
		t.Fatal("AutoInstallQEMU should default to true")
	}
	if cfg.QEMUBinExplicit || cfg.QEMUImgExplicit {
		t.Fatalf("platform defaults must not count as explicit: %+v", cfg)
	}
}

func TestLoadQEMUBinExplicitFlag(t *testing.T) {
	cfg, err := Load([]string{"--qemu-bin", "/bin/sh", "--data", t.TempDir()})
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if !cfg.QEMUBinExplicit {
		t.Fatal("--qemu-bin must set QEMUBinExplicit")
	}
	if cfg.QEMUBin != "/bin/sh" {
		t.Fatalf("QEMUBin = %q", cfg.QEMUBin)
	}
}

func TestLoadQEMUBinExplicitFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	if err := os.WriteFile(path, []byte(`{"qemu_bin":"/bin/sh"}`), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	cfg, err := Load([]string{"--config", path})
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if !cfg.QEMUBinExplicit {
		t.Fatal("config.json qemu_bin must set QEMUBinExplicit")
	}
	if cfg.QEMUBin != "/bin/sh" {
		t.Fatalf("QEMUBin = %q", cfg.QEMUBin)
	}
}

func TestLoadQEMUBinExplicitEnv(t *testing.T) {
	t.Setenv("QM_QEMU_BIN", "/bin/sh")
	cfg, err := Load(nil)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if !cfg.QEMUBinExplicit || cfg.QEMUBin != "/bin/sh" {
		t.Fatalf("QM_QEMU_BIN must be explicit: %+v", cfg)
	}
}

func TestLoadAutoInstallQEMUToggle(t *testing.T) {
	cfg, err := Load([]string{"--no-auto-qemu"})
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.AutoInstallQEMU {
		t.Fatal("--no-auto-qemu must disable auto install")
	}

	// --no-auto-qemu=false keeps the default on; only an explicit true disables.
	cfg, err = Load([]string{"--no-auto-qemu=false"})
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if !cfg.AutoInstallQEMU {
		t.Fatal("--no-auto-qemu=false must keep auto install enabled")
	}

	t.Setenv("QM_AUTO_QEMU", "false")
	cfg, err = Load(nil)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.AutoInstallQEMU {
		t.Fatal("QM_AUTO_QEMU=false must disable auto install")
	}

	t.Setenv("QM_AUTO_QEMU", "not-a-bool")
	if _, err := Load(nil); err == nil {
		t.Fatal("invalid QM_AUTO_QEMU must be rejected")
	}
}

func TestLoadAutoInstallQEMUFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	if err := os.WriteFile(path, []byte(`{"auto_install_qemu":false}`), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	cfg, err := Load([]string{"--config", path})
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.AutoInstallQEMU {
		t.Fatal("config.json auto_install_qemu=false must disable auto install")
	}
}

func TestDefaultUTMRootPrefersDirectDownloadLocation(t *testing.T) {
	// 默认值探测先看直装版位置、最后才碰 App Store 容器（读容器会触发 TCC
	// 「访问其他 App 的数据」弹窗）；这里用临时 home 验证顺序与优先级。
	home := t.TempDir()
	direct := filepath.Join(home, "Virtual Machines.localized")
	if err := os.MkdirAll(filepath.Join(direct, "demo.utm"), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if got := defaultUTMRoot(home); got != direct {
		t.Fatalf("defaultUTMRoot = %q, want direct-download dir %q", got, direct)
	}
}

func TestLoadKeepsExplicitUTMRoot(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	explicit := filepath.Join(dir, "myutm")
	if err := os.WriteFile(path, []byte(`{"utm_root":"`+filepath.ToSlash(explicit)+`"}`), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	cfg, err := Load([]string{"--config", path})
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.UTMRoot != explicit {
		t.Fatalf("UTMRoot = %q, want explicit %q", cfg.UTMRoot, explicit)
	}
}
