package config

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

// platformDefaults builds the portable layout described in README: the binary,
// an optional qemu/ directory and the state directory are independent so the
// whole bundle can be copied to another machine.
func platformDefaults() (Config, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return Config{}, err
	}
	exe, err := os.Executable()
	if err != nil {
		exe = ""
	}
	base := filepath.Dir(exe)
	qemuName := "qemu-system-" + qemuArch()
	fwCode, fwVars := firmwareNames()

	cfg := Config{
		Version:    Version,
		ListenAddr: "127.0.0.1:8787",
		Addr:       "127.0.0.1:8787",
		Ports: Ports{
			VNC:    Range{Start: 5910, End: 5999},
			SSH:    Range{Start: 2200, End: 2299},
			Serial: Range{Start: 4400, End: 4499},
		},
		ReservedPorts:  append([]int{2222, 5901, 5902}, intRange(4320, 4329)...),
		LANIP:          detectLANIP(),
		StopGrace:      15e9,
		StartupTimeout: 10e9,
		LogTailDefault: 200,
		LogTailMax:     2000,
		DriversDir:     firstDir(filepath.Join(base, "drivers"), "drivers"),
		// The managed qemu/ download is gated on darwin in cmd/qemu-manager;
		// keeping the default true here lets a copied bundle work on first run
		// without a config.json.
		AutoInstallQEMU: true,
		// Bridged mode is opt-in per VM; en0 is the usual macOS LAN interface.
		BridgedInterface: "en0",
		SocketVMNetClient: resolveExecutable("socket_vmnet_client", base,
			[]string{"/opt/homebrew/opt/socket_vmnet/bin", "/usr/local/opt/socket_vmnet/bin", "/opt/socket_vmnet/bin"}),
	}

	switch runtime.GOOS {
	case "darwin":
		cfg.StateDir = filepath.Join(home, "Library", "Application Support", "QemuManager")
		cfg.VMsDir = "/Volumes/data/qemu-manager/vms"
		cfg.UTMRoot = defaultUTMRoot(home)
		cfg.ISODirs = []string{
			"/Volumes/data/isos",
			"/Volumes/data/utm",
			filepath.Join(home, "Downloads"),
		}
		cfg.QEMUBin = resolveExecutable(qemuName, base,
			[]string{"/opt/homebrew/bin", "/usr/local/bin"})
		cfg.QEMUImg = resolveExecutable("qemu-img", base,
			[]string{"/opt/homebrew/bin", "/usr/local/bin"})
		cfg.FirmwareCode = resolveData(fwCode, base,
			[]string{"/opt/homebrew/share/qemu", "/usr/local/share/qemu"})
		cfg.FirmwareVars = resolveData(fwVars, base,
			[]string{"/opt/homebrew/share/qemu", "/usr/local/share/qemu"})
		cfg.VNCViewer = resolveExecutable("vncviewer", base,
			[]string{"/Applications/TigerVNC.app/Contents/MacOS"})
		cfg.Lsof = resolveExecutable("lsof", base, []string{"/usr/sbin"})
		cfg.Ps = resolveExecutable("ps", base, []string{"/bin"})
		cfg.Plutil = resolveExecutable("plutil", base, []string{"/usr/bin"})
	case "windows":
		local := os.Getenv("LOCALAPPDATA")
		if local == "" {
			local = filepath.Join(home, "AppData", "Local")
		}
		cfg.StateDir = filepath.Join(local, "QemuManager")
		cfg.VMsDir = filepath.Join(home, "QemuManager", "vms")
		cfg.UTMRoot = filepath.Join(home, "QemuManager", "utm")
		cfg.ISODirs = []string{
			filepath.Join(home, "Downloads"),
			filepath.Join(home, "isos"),
			filepath.Join(home, "QemuManager", "isos"),
		}
		cfg.QEMUBin = resolveExecutable(qemuName, base,
			[]string{`C:\Program Files\qemu`, `C:\Program Files\qemu\bin`})
		cfg.QEMUImg = resolveExecutable("qemu-img", base,
			[]string{`C:\Program Files\qemu`, `C:\Program Files\qemu\bin`})
		cfg.FirmwareCode = resolveData(fwCode, base,
			[]string{`C:\Program Files\qemu\share\qemu`, `C:\Program Files\qemu`})
		cfg.FirmwareVars = resolveData(fwVars, base,
			[]string{`C:\Program Files\qemu\share\qemu`, `C:\Program Files\qemu`})
		cfg.VNCViewer = resolveExecutable("vncviewer", base, nil)
		cfg.Plutil = resolveExecutable("plutil", base, nil)
	default: // linux and other unixes
		cfg.StateDir = filepath.Join(xdgDir("XDG_STATE_HOME", home, ".local", "state"), "qemu-manager")
		cfg.VMsDir = filepath.Join(home, "QemuManager", "vms")
		cfg.UTMRoot = filepath.Join(home, "QemuManager", "utm")
		cfg.ISODirs = []string{
			filepath.Join(home, "Downloads"),
			filepath.Join(home, "isos"),
			filepath.Join(home, "QemuManager", "isos"),
		}
		cfg.QEMUBin = resolveExecutable(qemuName, base, []string{"/usr/bin", "/usr/local/bin"})
		cfg.QEMUImg = resolveExecutable("qemu-img", base, []string{"/usr/bin", "/usr/local/bin"})
		cfg.FirmwareCode = resolveData(fwCode, base,
			[]string{"/usr/share/qemu", "/usr/local/share/qemu"})
		cfg.FirmwareVars = resolveData(fwVars, base,
			[]string{"/usr/share/qemu", "/usr/local/share/qemu"})
		cfg.VNCViewer = resolveExecutable("vncviewer", base, []string{"/usr/bin", "/usr/local/bin"})
		cfg.Lsof = resolveExecutable("lsof", base, []string{"/usr/sbin", "/usr/bin"})
		cfg.Ps = resolveExecutable("ps", base, []string{"/bin", "/usr/bin"})
	}
	return cfg, nil
}

// qemuArch maps Go's architecture names to QEMU's system emulator suffixes.
func qemuArch() string {
	switch runtime.GOARCH {
	case "arm64":
		return "aarch64"
	case "amd64":
		return "x86_64"
	case "386":
		return "i386"
	default:
		return runtime.GOARCH
	}
}

// HostAccel is the hardware accelerator this platform normally provides.
func HostAccel() string {
	switch runtime.GOOS {
	case "darwin":
		return "hvf"
	case "windows":
		return "whpx"
	default:
		if st, err := os.Stat("/dev/kvm"); err == nil && !st.IsDir() {
			return "kvm"
		}
		return "tcg"
	}
}

// HostMachine is the default -machine type for the host architecture.
func HostMachine() string {
	if runtime.GOARCH == "amd64" || runtime.GOARCH == "386" {
		return "q35"
	}
	return "virt"
}

// DefaultCPUModel is the CPU model used when a new VM does not specify one.
func DefaultCPUModel(accel string) string {
	switch accel {
	case "whpx":
		return "max"
	case "tcg":
		if runtime.GOARCH == "amd64" || runtime.GOARCH == "386" {
			return "max"
		}
		return "cortex-a72"
	default:
		return "host"
	}
}

func firmwareNames() (code, vars string) {
	if runtime.GOARCH == "amd64" || runtime.GOARCH == "386" {
		return "edk2-x86_64-code.fd", "edk2-i386-vars.fd"
	}
	return "edk2-aarch64-code.fd", "edk2-arm-vars.fd"
}

func xdgDir(env, home string, parts ...string) string {
	if v := strings.TrimSpace(os.Getenv(env)); v != "" && filepath.IsAbs(v) {
		return v
	}
	return filepath.Join(append([]string{home}, parts...)...)
}

func exeName(name string) string {
	if runtime.GOOS == "windows" && !strings.HasSuffix(strings.ToLower(name), ".exe") {
		return name + ".exe"
	}
	return name
}

// resolveExecutable prefers a portable qemu/bin next to the executable, then
// PATH, then well-known installation directories. When nothing exists it
// returns the portable path so the error message tells the user where to put
// the binary.
func resolveExecutable(name, base string, knownDirs []string) string {
	file := exeName(name)
	candidates := []string{
		filepath.Join(base, "qemu", "bin", file),
		filepath.Join(base, "qemu", file),
	}
	for _, dir := range knownDirs {
		candidates = append(candidates, filepath.Join(dir, file))
	}
	for _, p := range candidates {
		if isRegular(p) {
			return p
		}
	}
	if p, err := exec.LookPath(name); err == nil {
		return p
	}
	return candidates[0]
}

func resolveData(name, base string, knownDirs []string) string {
	candidates := []string{filepath.Join(base, "qemu", "share", "qemu", name)}
	for _, dir := range knownDirs {
		candidates = append(candidates, filepath.Join(dir, name))
	}
	for _, p := range candidates {
		if isRegular(p) {
			return p
		}
	}
	return candidates[0]
}

func isRegular(path string) bool {
	st, err := os.Stat(path)
	return err == nil && st.Mode().IsRegular()
}

// defaultUTMRoot prefers a UTM directory that actually contains a .utm bundle;
// an empty App Store container must not hide the direct-download location. If
// none has bundles, the first existing directory (or the App Store path) is the
// fallback so a fresh machine gets a concrete default and a readable warning.
func defaultUTMRoot(home string) string {
	candidates := []string{
		filepath.Join(home, "Library", "Containers", "com.utmapp.UTM", "Data", "Documents"),
		filepath.Join(home, "Virtual Machines.localized"),
		"/Volumes/data/utm",
	}
	for _, dir := range candidates {
		if hasUTMBundle(dir) {
			return dir
		}
	}
	if dir := firstDir(candidates...); dir != "" {
		return dir
	}
	return candidates[0]
}

// hasUTMBundle reports whether dir directly contains a *.utm directory.
func hasUTMBundle(dir string) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, entry := range entries {
		if entry.IsDir() && strings.HasSuffix(entry.Name(), ".utm") {
			return true
		}
	}
	return false
}

func firstDir(candidates ...string) string {
	for _, p := range candidates {
		if st, err := os.Stat(p); err == nil && st.IsDir() {
			abs, err := filepath.Abs(p)
			if err == nil {
				return abs
			}
			return p
		}
	}
	return ""
}
