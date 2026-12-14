package utm

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"qemu-manager/internal/qmerr"
	"qemu-manager/internal/store"
)

type fakeProber struct {
	efi     ImageInfo
	efiErr  error
	disk    ImageInfo
	diskErr error
}

func (f *fakeProber) Info(_ context.Context, path string) (ImageInfo, error) {
	if filepath.Base(path) == "efi_vars.fd" {
		return f.efi, f.efiErr
	}
	return f.disk, f.diskErr
}

func defaultDiskInfo() ImageInfo {
	return ImageInfo{Format: "qcow2", VirtualSize: 20 << 30, ActualSize: 5 << 30}
}

func defaultVarsInfo() ImageInfo {
	return ImageInfo{Format: "qcow2", VirtualSize: EFIVarsSize, ActualSize: 3 << 30, Snapshots: []string{"suspend"}}
}

func fixtureBundle(t *testing.T, name string, createVars bool) *Bundle {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", name+".json"))
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	bundlePath := filepath.Join(t.TempDir(), strings.TrimSuffix(name, ".json")+".utm")
	dataDir := filepath.Join(bundlePath, "Data")
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatalf("mkdir data: %v", err)
	}
	b, err := ParseConfigJSON(raw, bundlePath)
	if err != nil {
		t.Fatalf("parse fixture: %v", err)
	}
	for _, d := range b.Config.Drive {
		if strings.TrimSpace(d.ImageName) == "" {
			continue
		}
		if err := os.WriteFile(filepath.Join(dataDir, d.ImageName), []byte("x"), 0o600); err != nil {
			t.Fatalf("create drive file: %v", err)
		}
	}
	if createVars {
		if err := os.WriteFile(filepath.Join(dataDir, "efi_vars.fd"), []byte("x"), 0o600); err != nil {
			t.Fatalf("create vars: %v", err)
		}
	}
	return b
}

func normalizerForTest(t *testing.T) *Normalizer {
	t.Helper()
	return &Normalizer{
		Prober:  &fakeProber{efi: defaultVarsInfo(), disk: defaultDiskInfo()},
		VarsDir: filepath.Join(t.TempDir(), "vars"),
	}
}

func newSyntheticBundle(t *testing.T, mutate func(*plistConfig), createVars bool, varsInfo ImageInfo) (*Bundle, *Normalizer) {
	t.Helper()
	cfg := plistConfig{
		Backend: "QEMU",
		Drive: []plistDrive{{
			Interface: "VirtIO",
			ImageName: "disk.qcow2",
			ImageType: "Disk",
			ReadOnly:  false,
		}},
		Display: []plistDisplay{{Hardware: "virtio-gpu-pci"}},
		QEMU: plistQEMU{
			Hypervisor: true,
			UEFIBoot:   true,
			RNGDevice:  true,
		},
		Information: plistInformation{
			Name: "synthetic",
			UUID: "11111111-2222-3333-4444-555555555555",
		},
		Network: []plistNetwork{{
			Mode:       "Shared",
			MacAddress: "52:54:00:AA:BB:CC",
			Hardware:   "virtio-net-pci",
		}},
		Input:  &plistInput{UsbBusSupport: "3.0"},
		System: plistSystem{CPU: "default", CPUCount: 2, MemorySize: 2048, Architecture: "aarch64", Target: "virt"},
	}
	if mutate != nil {
		mutate(&cfg)
	}
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatalf("marshal config: %v", err)
	}
	bundlePath := filepath.Join(t.TempDir(), "synthetic.utm")
	dataDir := filepath.Join(bundlePath, "Data")
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatalf("mkdir data: %v", err)
	}
	for _, d := range cfg.Drive {
		if strings.TrimSpace(d.ImageName) == "" {
			continue
		}
		if err := os.WriteFile(filepath.Join(dataDir, d.ImageName), []byte("x"), 0o600); err != nil {
			t.Fatalf("create drive: %v", err)
		}
	}
	if createVars {
		if err := os.WriteFile(filepath.Join(dataDir, "efi_vars.fd"), []byte("x"), 0o600); err != nil {
			t.Fatalf("create vars: %v", err)
		}
	}
	b, err := ParseConfigJSON(raw, bundlePath)
	if err != nil {
		t.Fatalf("parse synthetic: %v", err)
	}
	n := &Normalizer{
		Prober:  &fakeProber{efi: varsInfo, disk: defaultDiskInfo()},
		VarsDir: filepath.Join(t.TempDir(), "vars"),
	}
	return b, n
}

func TestParseConfigJSON(t *testing.T) {
	b := fixtureBundle(t, "2403-5902", true)
	if b.Config.Information.Name != "2403-5902" {
		t.Fatalf("name = %q", b.Config.Information.Name)
	}
	if b.Config.Information.UUID != "D8FF9A09-2247-4EB9-B548-00380CDBB88E" {
		t.Fatalf("uuid = %q", b.Config.Information.UUID)
	}
	if len(b.Config.Drive) != 2 {
		t.Fatalf("drives = %d", len(b.Config.Drive))
	}
	if b.Config.Drive[0].ImageName != "" {
		t.Fatalf("expected empty CD tray, got %q", b.Config.Drive[0].ImageName)
	}
	if len(b.ConfigSHA256) != 64 {
		t.Fatalf("sha256 length = %d", len(b.ConfigSHA256))
	}
	if !strings.HasSuffix(b.ConfigPath, "config.plist") || !strings.HasSuffix(b.DataDir, "Data") {
		t.Fatalf("paths: %s %s", b.ConfigPath, b.DataDir)
	}
}

func TestNormalizeEmptyCDBootIndex(t *testing.T) {
	b := fixtureBundle(t, "2403-5902", true)
	vm, err := normalizerForTest(t).Normalize(context.Background(), b)
	if err != nil {
		t.Fatalf("normalize: %v", err)
	}
	if len(vm.Disks) != 1 {
		t.Fatalf("disks = %d, want 1 (empty CD skipped)", len(vm.Disks))
	}
	d := vm.Disks[0]
	if d.BootIndex != 0 {
		t.Fatalf("boot_index = %d, want 0", d.BootIndex)
	}
	if d.Media != "disk" || d.Interface != "virtio" || d.Format != "qcow2" {
		t.Fatalf("disk = %+v", d)
	}
	if d.Missing {
		t.Fatalf("disk unexpectedly missing")
	}
	if vm.Firmware != store.FirmwareUEFI {
		t.Fatalf("firmware = %s", vm.Firmware)
	}
	if vm.Input != store.InputUSB {
		t.Fatalf("input = %s, want usb", vm.Input)
	}
}

func TestNormalizeDirectKernelAppend(t *testing.T) {
	b := fixtureBundle(t, "9000c-2403", false)
	vm, err := normalizerForTest(t).Normalize(context.Background(), b)
	if err != nil {
		t.Fatalf("normalize: %v", err)
	}
	if vm.Firmware != store.FirmwareKernel {
		t.Fatalf("firmware = %s", vm.Firmware)
	}
	if !strings.HasSuffix(vm.KernelPath, "vmlinuz-hvf") {
		t.Fatalf("kernel = %q", vm.KernelPath)
	}
	if !strings.HasSuffix(vm.InitrdPath, "initrd-patched.gz") {
		t.Fatalf("initrd = %q", vm.InitrdPath)
	}
	if !strings.HasPrefix(vm.KernelCmdline, "selinux=0 ") || !strings.Contains(vm.KernelCmdline, " ") {
		t.Fatalf("cmdline = %q", vm.KernelCmdline)
	}
	if strings.HasPrefix(vm.KernelCmdline, "\"") || strings.HasSuffix(vm.KernelCmdline, "\"") {
		t.Fatalf("cmdline still quoted: %q", vm.KernelCmdline)
	}
	if vm.Input != store.InputVirtIO {
		t.Fatalf("input = %s, want virtio", vm.Input)
	}
	if len(vm.ExtraArgs) != 0 {
		t.Fatalf("extra args = %v, want managed virtio input dropped", vm.ExtraArgs)
	}
	if len(vm.Serial) != 1 || vm.Serial[0].OriginalTCPPort != 4322 || vm.Serial[0].Port != 0 {
		t.Fatalf("serial = %+v", vm.Serial)
	}
	if len(vm.Disks) != 1 || vm.Disks[0].Interface != "nvme" || vm.Disks[0].BootIndex != 0 {
		t.Fatalf("disks = %+v", vm.Disks)
	}
	if vm.Network == nil || len(vm.Network.HostFwd) != 1 ||
		vm.Network.HostFwd[0].GuestPort != 22 || vm.Network.HostFwd[0].HostPort != 0 {
		t.Fatalf("network = %+v", vm.Network)
	}
	if vm.Network.OriginalMode != "Emulated" {
		t.Fatalf("original mode = %s", vm.Network.OriginalMode)
	}
	if !vm.RNG {
		t.Fatalf("rng = false")
	}
	if vm.VarsPath != "" {
		t.Fatalf("kernel VM should not use UEFI vars, got %q", vm.VarsPath)
	}
	if !hasNote(vm.Notes, "已忽略") {
		t.Fatalf("notes should mention ignored UTM args: %v", vm.Notes)
	}
}

func TestNormalizeCPUCountZero(t *testing.T) {
	b := fixtureBundle(t, "windows11", true)
	vm, err := normalizerForTest(t).Normalize(context.Background(), b)
	if err != nil {
		t.Fatalf("normalize: %v", err)
	}
	if vm.CPUs != 4 {
		t.Fatalf("cpus = %d, want 4", vm.CPUs)
	}
	if !hasNote(vm.Notes, "CPUCount=0") {
		t.Fatalf("notes = %v", vm.Notes)
	}
	if !vm.StartBlocked {
		t.Fatalf("windows11 must be blocked")
	}
	if !reasonContains(vm.StartBlockReasons, "TPM") || !reasonContains(vm.StartBlockReasons, "swtpm") {
		t.Fatalf("blocked reasons missing TPM/swtpm: %v", vm.StartBlockReasons)
	}
	if !reasonContains(vm.StartBlockReasons, "OpenGL") {
		t.Fatalf("blocked reasons missing GL: %v", vm.StartBlockReasons)
	}
	if vm.Display.Hardware != "virtio-ramfb-gl" {
		t.Fatalf("display hardware = %q", vm.Display.Hardware)
	}
	if vm.VarsFormat != "qcow2" || vm.VarsSource != "utm" {
		t.Fatalf("vars = %s/%s", vm.VarsFormat, vm.VarsSource)
	}
	if len(vm.Disks) != 1 || vm.Disks[0].Interface != "nvme" {
		t.Fatalf("disks = %+v", vm.Disks)
	}
	if !hasNote(vm.Notes, "挂起快照") {
		t.Fatalf("notes should mention suspend snapshot: %v", vm.Notes)
	}
}

func TestNormalizeTCG(t *testing.T) {
	b := fixtureBundle(t, "centos8.5", true)
	vm, err := normalizerForTest(t).Normalize(context.Background(), b)
	if err != nil {
		t.Fatalf("normalize: %v", err)
	}
	if vm.Accel != "tcg" || !vm.TCGThreadMulti || vm.TCGSizeMB != 512 {
		t.Fatalf("accel=%s thread=%v tb=%d", vm.Accel, vm.TCGThreadMulti, vm.TCGSizeMB)
	}
	if vm.CPUModel != "cortex-a72" {
		t.Fatalf("cpu model = %q, want cortex-a72", vm.CPUModel)
	}
	if vm.Network == nil || vm.Network.OriginalMode != "Bridged" {
		t.Fatalf("network = %+v", vm.Network)
	}
	if len(vm.Network.HostFwd) != 1 || vm.Network.HostFwd[0].HostPort != 0 ||
		vm.Network.HostFwd[0].HostAddress != "127.0.0.1" {
		t.Fatalf("hostfwd = %+v", vm.Network.HostFwd)
	}
	if !hasNote(vm.Notes, "已映射为 user NAT") {
		t.Fatalf("notes = %v", vm.Notes)
	}
	if vm.Input != store.InputUSB {
		t.Fatalf("input = %s, want usb (UsbBusSupport 3.0)", vm.Input)
	}
}

func TestNormalizeEfiVars(t *testing.T) {
	t.Run("qcow2_64MiB_in_place", func(t *testing.T) {
		b, n := newSyntheticBundle(t, nil, true, ImageInfo{
			Format: "qcow2", VirtualSize: EFIVarsSize, ActualSize: 3 << 30, Snapshots: []string{"suspend"},
		})
		vm, err := n.Normalize(context.Background(), b)
		if err != nil {
			t.Fatalf("normalize: %v", err)
		}
		if vm.VarsSource != "utm" || vm.VarsFormat != "qcow2" {
			t.Fatalf("vars = %s/%s", vm.VarsSource, vm.VarsFormat)
		}
		if vm.VarsPath != filepath.Join(b.DataDir, "efi_vars.fd") {
			t.Fatalf("vars path = %q", vm.VarsPath)
		}
		if !hasNote(vm.Notes, "挂起快照") {
			t.Fatalf("notes = %v", vm.Notes)
		}
	})
	t.Run("raw_64MiB_in_place", func(t *testing.T) {
		b, n := newSyntheticBundle(t, nil, true, ImageInfo{Format: "raw", VirtualSize: EFIVarsSize})
		vm, err := n.Normalize(context.Background(), b)
		if err != nil {
			t.Fatalf("normalize: %v", err)
		}
		if vm.VarsSource != "utm" || vm.VarsFormat != "raw" {
			t.Fatalf("vars = %s/%s", vm.VarsSource, vm.VarsFormat)
		}
	})
	t.Run("wrong_size_uses_fresh", func(t *testing.T) {
		b, n := newSyntheticBundle(t, nil, true, ImageInfo{Format: "qcow2", VirtualSize: 128 << 20})
		vm, err := n.Normalize(context.Background(), b)
		if err != nil {
			t.Fatalf("normalize: %v", err)
		}
		if vm.VarsSource != "fresh" || vm.VarsFormat != "raw" {
			t.Fatalf("vars = %s/%s", vm.VarsSource, vm.VarsFormat)
		}
		if !strings.HasPrefix(vm.VarsPath, n.VarsDir) {
			t.Fatalf("vars path = %q, want under %q", vm.VarsPath, n.VarsDir)
		}
		if !hasNote(vm.Notes, "不是 64 MiB") {
			t.Fatalf("notes = %v", vm.Notes)
		}
	})
	t.Run("missing_uses_fresh", func(t *testing.T) {
		b, n := newSyntheticBundle(t, nil, false, defaultVarsInfo())
		vm, err := n.Normalize(context.Background(), b)
		if err != nil {
			t.Fatalf("normalize: %v", err)
		}
		if vm.VarsSource != "fresh" || vm.VarsFormat != "raw" {
			t.Fatalf("vars = %s/%s", vm.VarsSource, vm.VarsFormat)
		}
		if !hasNote(vm.Notes, "未提供 efi_vars.fd") {
			t.Fatalf("notes = %v", vm.Notes)
		}
	})
}

func TestNormalizeSharedNetworkSSH(t *testing.T) {
	b := fixtureBundle(t, "2403-5902", true)
	vm, err := normalizerForTest(t).Normalize(context.Background(), b)
	if err != nil {
		t.Fatalf("normalize: %v", err)
	}
	if vm.Network == nil {
		t.Fatalf("network nil")
	}
	if vm.Network.Mode != "user" || vm.Network.OriginalMode != "Shared" {
		t.Fatalf("network mode = %s/%s", vm.Network.Mode, vm.Network.OriginalMode)
	}
	if vm.Network.MAC != "FA:53:03:42:91:CF" {
		t.Fatalf("mac = %s", vm.Network.MAC)
	}
	if vm.Network.LANAccess == nil || !*vm.Network.LANAccess {
		t.Fatalf("new imports must allow LAN access: %+v", vm.Network.LANAccess)
	}
	if len(vm.Network.HostFwd) != 1 {
		t.Fatalf("hostfwd = %+v", vm.Network.HostFwd)
	}
	fwd := vm.Network.HostFwd[0]
	if fwd.Protocol != "tcp" || fwd.HostAddress != "127.0.0.1" || fwd.HostPort != 0 || fwd.GuestPort != 22 {
		t.Fatalf("hostfwd = %+v", fwd)
	}
	if !hasNote(vm.Notes, "已映射为 user NAT") || !hasNote(vm.Notes, "socket_vmnet") {
		t.Fatalf("notes = %v", vm.Notes)
	}
	if !hasNote(vm.Notes, "已自动添加 SSH 转发") {
		t.Fatalf("notes = %v", vm.Notes)
	}
}

func TestScanBundlesDedup(t *testing.T) {
	root := t.TempDir()
	mk := func(rel string) string {
		dir := filepath.Join(root, rel)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.WriteFile(filepath.Join(dir, "config.plist"), []byte("x"), 0o600); err != nil {
			t.Fatalf("write config: %v", err)
		}
		return dir
	}
	b1 := mk("a.utm")
	mk("sub/b.utm")
	mk(filepath.Join("a.utm", "nested.utm"))
	if err := os.Symlink(b1, filepath.Join(root, "link.utm")); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	bundles, err := ScanBundles(context.Background(), root, 6)
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	if len(bundles) != 2 {
		t.Fatalf("bundles = %d, want 2 (nested/symlink skipped): %v", len(bundles), bundlePaths(bundles))
	}
	if bundles[0].Path != filepath.Join(root, "a.utm") {
		t.Fatalf("bundle[0] = %s", bundles[0].Path)
	}

	cands := []*Candidate{
		{Path: "/x/one.utm", UUID: "AAAAAAAA-1111-2222-3333-444444444444", DiskPaths: []string{"/d/disk.qcow2"}},
		{Path: "/x/two.utm", UUID: "AAAAAAAA-1111-2222-3333-444444444444", DiskPaths: []string{"/d/other.qcow2"}},
		{Path: "/x/three.utm", UUID: "BBBBBBBB-1111-2222-3333-444444444444", DiskPaths: []string{"/d/disk.qcow2"}},
	}
	MarkDuplicates(cands)
	if cands[1].DuplicateOf != cands[0].Path {
		t.Fatalf("dup by uuid = %q", cands[1].DuplicateOf)
	}
	if cands[2].DuplicateOf != cands[0].Path {
		t.Fatalf("dup by disk = %q", cands[2].DuplicateOf)
	}
	if len(cands[1].Warnings) == 0 || len(cands[2].Warnings) == 0 {
		t.Fatalf("duplicates should carry warnings")
	}
}

func TestUnsupportedBackend(t *testing.T) {
	b, n := newSyntheticBundle(t, func(c *plistConfig) { c.Backend = "Apple" }, false, defaultVarsInfo())
	if _, err := n.Normalize(context.Background(), b); !qmerr.IsCode(err, "unsupported_backend") {
		t.Fatalf("err = %v, want unsupported_backend", err)
	}

	b2, n2 := newSyntheticBundle(t, func(c *plistConfig) { c.System.Architecture = "x86_64" }, false, defaultVarsInfo())
	if _, err := n2.Normalize(context.Background(), b2); !qmerr.IsCode(err, "unsupported_arch") {
		t.Fatalf("err = %v, want unsupported_arch", err)
	}
}

func TestEnsureVars(t *testing.T) {
	dir := t.TempDir()
	template := filepath.Join(dir, "vars.fd")
	f, err := os.OpenFile(template, os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatalf("create template: %v", err)
	}
	if err := f.Truncate(EFIVarsSize); err != nil {
		t.Fatalf("truncate template: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close template: %v", err)
	}

	vm := &store.VM{
		Firmware:   store.FirmwareUEFI,
		VarsPath:   filepath.Join(dir, "fresh.fd"),
		VarsFormat: "raw",
		VarsSource: "fresh",
	}
	if err := EnsureVars(template, vm); err != nil {
		t.Fatalf("ensure fresh: %v", err)
	}
	st, err := os.Stat(vm.VarsPath)
	if err != nil || st.Size() != EFIVarsSize {
		t.Fatalf("fresh vars stat = %v/%v", st, err)
	}
	if st.Mode().Perm() != 0o600 {
		t.Fatalf("fresh vars mode = %o", st.Mode().Perm())
	}

	missing := &store.VM{
		Firmware:   store.FirmwareUEFI,
		VarsPath:   filepath.Join(dir, "missing.fd"),
		VarsFormat: "qcow2",
		VarsSource: "utm",
	}
	if err := EnsureVars(template, missing); !qmerr.IsCode(err, "vars_missing") {
		t.Fatalf("uts vars missing err = %v", err)
	}

	wrong := &store.VM{
		Firmware:   store.FirmwareUEFI,
		VarsPath:   filepath.Join(dir, "wrong.fd"),
		VarsFormat: "raw",
		VarsSource: "fresh",
	}
	if err := os.WriteFile(wrong.VarsPath, []byte("short"), 0o600); err != nil {
		t.Fatalf("write wrong vars: %v", err)
	}
	if err := EnsureVars(template, wrong); !qmerr.IsCode(err, "vars_missing") {
		t.Fatalf("wrong-size vars err = %v", err)
	}
	content, err := os.ReadFile(wrong.VarsPath)
	if err != nil || string(content) != "short" {
		t.Fatalf("EnsureVars overwrote an existing vars file: %q/%v", content, err)
	}
}

func hasNote(notes []string, sub string) bool {
	for _, n := range notes {
		if strings.Contains(n, sub) {
			return true
		}
	}
	return false
}

func reasonContains(reasons []string, sub string) bool {
	for _, r := range reasons {
		if strings.Contains(r, sub) {
			return true
		}
	}
	return false
}

func bundlePaths(bundles []*Bundle) []string {
	out := make([]string, 0, len(bundles))
	for _, b := range bundles {
		out = append(out, b.Path)
	}
	return out
}
