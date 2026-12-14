// Package launchd owns the per-user LaunchAgent used to keep qemu-manager
// running. Rendering is pure; install/uninstall accept a Runner so tests never
// invoke launchctl.
package launchd

import (
	"encoding/xml"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	qmconfig "qemu-manager/internal/config"
)

const (
	// Label is fixed by design.md §11.3 and plan.md §2.2.
	Label = "com.qemumanager.app"

	// DefaultAddr is the external-mode listen address used by install-service
	// when no --listen/--addr is given.
	DefaultAddr = "0.0.0.0:8787"

	// DefaultWorkDir is the installed tool directory.
	DefaultWorkDir = "/Users/example/apps/tools/qemu-manager"

	// PathEnv gives launchd the Homebrew bin directories QEMU lives in.
	PathEnv = "/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin"
)

// Config is everything the agent needs. Zero Home/WorkDir/Addr values fall back
// to defaults; UID 0 means the current user.
type Config struct {
	BinPath    string
	Addr       string
	TLS        bool
	TLSCert    string
	TLSKey     string
	TLSHosts   []string
	StateDir   string
	UTMRoot    string
	ConfigPath string
	WorkDir    string
	Home       string
	UID        int
}

// withDefaults resolves environment-dependent values without touching disk.
func (c Config) withDefaults() (Config, error) {
	if c.Home == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return c, fmt.Errorf("resolve home directory: %w", err)
		}
		c.Home = home
	}
	if c.UID == 0 {
		c.UID = os.Getuid()
	}
	if c.Addr == "" {
		// The agent default is external access, which mandates TLS.
		c.Addr = DefaultAddr
		c.TLS = true
	}
	if c.WorkDir == "" {
		c.WorkDir = DefaultWorkDir
	}
	return c, nil
}

// PlistPath is ~/Library/LaunchAgents/<Label>.plist.
func (c Config) PlistPath() string {
	return filepath.Join(c.Home, "Library", "LaunchAgents", Label+".plist")
}

// OutLogPath is ~/Library/Logs/qemu-manager.log.
func (c Config) OutLogPath() string {
	return filepath.Join(c.Home, "Library", "Logs", "qemu-manager.log")
}

// ErrLogPath is ~/Library/Logs/qemu-manager.err.
func (c Config) ErrLogPath() string {
	return filepath.Join(c.Home, "Library", "Logs", "qemu-manager.err")
}

func validateBase(c Config) error {
	if c.Home == "" || !filepath.IsAbs(c.Home) {
		return fmt.Errorf("home directory must be an absolute path, got %q", c.Home)
	}
	if c.BinPath == "" || !filepath.IsAbs(c.BinPath) {
		return fmt.Errorf("binary path must be absolute, got %q", c.BinPath)
	}
	if c.StateDir == "" || !filepath.IsAbs(c.StateDir) {
		return fmt.Errorf("state directory must be absolute, got %q", c.StateDir)
	}
	if c.UTMRoot == "" || !filepath.IsAbs(c.UTMRoot) {
		return fmt.Errorf("UTM root must be absolute, got %q", c.UTMRoot)
	}
	if c.WorkDir == "" || !filepath.IsAbs(c.WorkDir) {
		return fmt.Errorf("working directory must be absolute, got %q", c.WorkDir)
	}
	host, portStr, err := net.SplitHostPort(c.Addr)
	if err != nil {
		return fmt.Errorf("invalid addr %q: %w", c.Addr, err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 1 || port > 65535 {
		return fmt.Errorf("invalid addr port %q", portStr)
	}
	if !qmconfig.IsLoopbackHost(host) && !c.TLS {
		return fmt.Errorf("非回环监听 %q 必须启用 TLS", c.Addr)
	}
	if (c.TLSCert == "") != (c.TLSKey == "") {
		return fmt.Errorf("TLS 证书与私钥必须同时提供或同时留空")
	}
	for _, name := range c.TLSHosts {
		if !qmconfig.ValidDNSName(name) {
			return fmt.Errorf("tls host %q 不是合法的 DNS 名", name)
		}
	}
	return nil
}

// ValidateForInstall adds the real-install-only checks: the binary must exist,
// be executable, and not live on /Volumes (TCC/EX_CONFIG risk).
func ValidateForInstall(c Config) error {
	resolved, err := c.withDefaults()
	if err != nil {
		return err
	}
	if err := validateBase(resolved); err != nil {
		return err
	}
	if underVolumes(resolved.BinPath) {
		return fmt.Errorf("拒绝从 /Volumes 安装 LaunchAgent（外置盘 TCC/EX_CONFIG 风险）：%s", resolved.BinPath)
	}
	info, err := os.Stat(resolved.BinPath)
	if err != nil {
		return fmt.Errorf("binary not found: %w", err)
	}
	if info.IsDir() || info.Mode()&0o111 == 0 {
		return fmt.Errorf("binary is not executable: %s", resolved.BinPath)
	}
	return nil
}

func underVolumes(path string) bool {
	cleaned := filepath.Clean(path)
	return cleaned == "/Volumes" || strings.HasPrefix(cleaned, "/Volumes/")
}

// Render produces the plist from design.md §11.3. All values are XML-escaped so
// state directories containing '&', '<' or spaces stay valid.
func Render(c Config) ([]byte, error) {
	resolved, err := c.withDefaults()
	if err != nil {
		return nil, err
	}
	if err := validateBase(resolved); err != nil {
		return nil, err
	}

	var b strings.Builder
	b.WriteString(xml.Header)
	b.WriteString("<!DOCTYPE plist PUBLIC \"-//Apple//DTD PLIST 1.0//EN\" \"http://www.apple.com/DTDs/PropertyList-1.0.dtd\">\n")
	b.WriteString("<plist version=\"1.0\">\n")
	b.WriteString("<dict>\n")

	writeKey(&b, 1, "Label")
	writeString(&b, 1, Label)

	b.WriteString("  <key>ProgramArguments</key>\n")
	b.WriteString("  <array>\n")
	args := []string{
		resolved.BinPath,
		"serve",
	}
	if resolved.ConfigPath != "" {
		args = append(args, "--config", resolved.ConfigPath)
	} else {
		args = append(args, "--listen", resolved.Addr)
		if resolved.TLS {
			args = append(args, "--tls")
			if resolved.TLSCert != "" {
				args = append(args, "--tls-cert", resolved.TLSCert)
			}
			if resolved.TLSKey != "" {
				args = append(args, "--tls-key", resolved.TLSKey)
			}
			for _, host := range resolved.TLSHosts {
				args = append(args, "--tls-host", host)
			}
		}
		args = append(args,
			"--data", resolved.StateDir,
			"--utm-root", resolved.UTMRoot,
		)
	}
	for _, arg := range args {
		writeString(&b, 2, arg)
	}
	b.WriteString("  </array>\n")

	writeKey(&b, 1, "RunAtLoad")
	b.WriteString("  <true/>\n")
	writeKey(&b, 1, "KeepAlive")
	b.WriteString("  <true/>\n")
	writeKey(&b, 1, "ThrottleInterval")
	b.WriteString("  <integer>10</integer>\n")
	writeKey(&b, 1, "AbandonProcessGroup")
	b.WriteString("  <true/>\n")

	b.WriteString("  <key>EnvironmentVariables</key>\n")
	b.WriteString("  <dict>\n")
	writeKey(&b, 2, "PATH")
	writeString(&b, 2, PathEnv)
	b.WriteString("  </dict>\n")

	writeKey(&b, 1, "WorkingDirectory")
	writeString(&b, 1, resolved.WorkDir)
	writeKey(&b, 1, "StandardOutPath")
	writeString(&b, 1, resolved.OutLogPath())
	writeKey(&b, 1, "StandardErrorPath")
	writeString(&b, 1, resolved.ErrLogPath())

	b.WriteString("</dict>\n")
	b.WriteString("</plist>\n")
	return []byte(b.String()), nil
}

func writeKey(b *strings.Builder, depth int, key string) {
	b.WriteString(strings.Repeat("  ", depth))
	b.WriteString("<key>")
	escapeXML(b, key)
	b.WriteString("</key>\n")
}

func writeString(b *strings.Builder, depth int, value string) {
	b.WriteString(strings.Repeat("  ", depth))
	b.WriteString("<string>")
	escapeXML(b, value)
	b.WriteString("</string>\n")
}

func escapeXML(b *strings.Builder, value string) {
	// xml.EscapeText never fails when writing to a strings.Builder.
	_ = xml.EscapeText(b, []byte(value))
}
