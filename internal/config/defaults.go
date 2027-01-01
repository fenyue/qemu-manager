package config

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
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
		// Data directories must stay under the user's home: earlier defaults
		// pointed at the developer's /Volumes/data paths, which fail on a
		// normal Mac when the package has no config.json.
		cfg.VMsDir = filepath.Join(home, "QemuManager", "vms")
		// UTMRoot 给一个不探测的直装版默认路径；Load 在确认用户未显式配置
		// utm_root 后才做默认目录探测（探测会读 App Store 版 UTM 的容器目录
		// ~/Library/Containers/com.utmapp.UTM，每次启动触发 macOS「访问其他
		// App 的数据」授权弹窗）。UTMRoot is overridden below when Load probes
		// the platform UTM locations.
		cfg.UTMRoot = filepath.Join(home, "Virtual Machines.localized")
		cfg.ISODirs = []string{
			filepath.Join(home, "Downloads"),
			filepath.Join(home, "isos"),
			filepath.Join(home, "QemuManager", "isos"),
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
		if fileUsable("/dev/kvm") {
			return "kvm"
		}
		return "tcg"
	}
}

// fileUsable reports whether path can be opened read-write. Checking only
// stat is not enough for /dev/kvm: it is typically root:kvm 0660, so a
// container that mounted the device without joining the host kvm group can
// see it but not open it. Falling back to tcg is better than creating a VM
// with accel=kvm that QEMU then fails to start.
func fileUsable(path string) bool {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return false
	}
	// A close failure means the probe did not complete cleanly; treat the
	// device as unusable rather than claiming kvm just because open worked.
	if err := f.Close(); err != nil {
		return false
	}
	return true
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
// an empty App Store container must not hide the direct-download location. The
// App Store container is probed last: reading another app's container triggers
// the macOS TCC "access other app's data" prompt, so direct-download locations
// are checked first and a machine without them never touches the container.
// If none has bundles, the first existing directory is the fallback so a fresh
// machine gets a concrete default and a readable warning.
func defaultUTMRoot(home string) string {
	candidates := []string{
		filepath.Join(home, "Virtual Machines.localized"),
		"/Volumes/data/utm",
		filepath.Join(home, "Library", "Containers", "com.utmapp.UTM", "Data", "Documents"),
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
// 读取包裹超时旁路：TCC 保护的目录（如 App Store 版 UTM 的容器 Documents）
// 在无人值守的 launchd 环境下触发隐私授权弹窗时，os.ReadDir 的 open 会无限
// 挂起——超时视为无 bundle，放行启动。挂住的 goroutine 停留在内核 syscall，
// 属启动期一次性现象，随进程退出回收。
// 实测触发场景（2026-12-24）：换了未按固定证书签名的二进制后由 launchd 拉起；
// 按固定证书签名时同一路径长期正常。代价：ReadDir 超过 2 秒即判为无 bundle，
// 走回退默认目录。
func hasUTMBundle(dir string) bool {
	type utmScan struct{ found bool }
	ch := make(chan utmScan, 1)
	go func() {
		found := false
		entries, err := os.ReadDir(dir)
		if err == nil {
			for _, entry := range entries {
				if entry.IsDir() && strings.HasSuffix(entry.Name(), ".utm") {
					found = true
					break
				}
			}
		}
		ch <- utmScan{found: found}
	}()
	select {
	case r := <-ch:
		return r.found
	case <-time.After(2 * time.Second):
		return false
	}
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
