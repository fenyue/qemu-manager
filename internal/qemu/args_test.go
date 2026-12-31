package qemu

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"qemu-manager/internal/config"
	"qemu-manager/internal/qmerr"
	"qemu-manager/internal/store"
)

func writeTestFile(t *testing.T, path string, content string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
	return path
}

func testConfig(t *testing.T) config.Config {
	t.Helper()
	dir := t.TempDir()
	return config.Config{
		StateDir:     filepath.Join(dir, "state"),
		QEMUBin:      writeTestFile(t, filepath.Join(dir, "bin", "qemu-system-aarch64"), "#!/bin/sh\n"),
		QEMUImg:      writeTestFile(t, filepath.Join(dir, "bin", "qemu-img"), ""),
		FirmwareCode: writeTestFile(t, filepath.Join(dir, "fw", "code.fd"), "code"),
		FirmwareVars: writeTestFile(t, filepath.Join(dir, "fw", "vars.fd"), "vars"),
		Ports: config.Ports{
			VNC:    config.Range{Start: 5910, End: 5999},
			SSH:    config.Range{Start: 2200, End: 2299},
			Serial: config.Range{Start: 4400, End: 4499},
		},
		ReservedPorts:  []int{2222, 5901, 5902},
		StartupTimeout: 10_000_000_000,
	}
}

const testVMID = "D8FF9A09-2247-4EB9-B548-00380CDBB88E"

func testVM(t *testing.T, cfg config.Config, disks []store.Disk) *store.VM {
	t.Helper()
	return &store.VM{
		ID:       testVMID,
		Name:     "2403-5902",
		Machine:  "virt",
		Source:   store.SourceUTM,
		MemoryMB: 2048,
		CPUs:     2,
		CPUModel: "host",
		Accel:    "hvf",
		Firmware: store.FirmwareUEFI,
		Disks:    disks,
		Network: &store.Network{
			Mode:         "user",
			OriginalMode: "Shared",
			Hardware:     "virtio-net-pci",
			MAC:          "FA:53:03:42:91:CF",
			HostFwd: []store.HostFwd{{
				Protocol:    "tcp",
				HostAddress: "127.0.0.1",
				HostPort:    2200,
				GuestPort:   22,
			}},
		},
		Display: store.Display{
			XRes: 1280, YRes: 800, VNCPort: 5910, Hardware: "virtio-gpu-pci",
		},
		Input:      store.InputVirtIO,
		VarsPath:   cfg.FirmwareVars,
		VarsFormat: "raw",
		VarsSource: "fresh",
	}
}

func diskFile(t *testing.T, name, format string, iface string, boot int) store.Disk {
	t.Helper()
	path := writeTestFile(t, filepath.Join(t.TempDir(), name), "disk")
	return store.Disk{
		Path: path, Interface: iface, Media: "disk", Format: format, BootIndex: boot,
	}
}

func indexOf(argv []string, arg string) int {
	for i, v := range argv {
		if v == arg {
			return i
		}
	}
	return -1
}

func argAfter(t *testing.T, argv []string, arg string) string {
	t.Helper()
	i := indexOf(argv, arg)
	if i < 0 || i+1 >= len(argv) {
		t.Fatalf("argv missing %s: %v", arg, argv)
	}
	return argv[i+1]
}

func containsArg(argv []string, want string) bool {
	for _, v := range argv {
		if v == want {
			return true
		}
	}
	return false
}

func TestBuildPlanUEFI(t *testing.T) {
	cfg := testConfig(t)
	vm := testVM(t, cfg, []store.Disk{diskFile(t, "disk.qcow2", "qcow2", "virtio", 0)})
	plan, err := BuildPlan(cfg, vm)
	if err != nil {
		t.Fatalf("build plan: %v", err)
	}
	argv := plan.Argv
	want := []string{
		cfg.QEMUBin,
		"-machine", "virt",
		"-accel", "hvf",
		"-cpu", "host",
		"-smp", "2,sockets=1,cores=2,threads=1",
		"-m", "2048",
		"-name", "2403-5902",
		"-uuid", testVMID,
		"-nodefaults", "-no-user-config", "-display", "none",
		"-vnc", "127.0.0.1:10,share=ignore,lossy=on",
		"-qmp", "unix:" + cfg.QMPSocket(testVMID) + ",server=on,wait=off",
		"-pidfile", cfg.PIDFile(testVMID),
		"-drive", "if=pflash,format=raw,unit=0,file=" + cfg.FirmwareCode + ",readonly=on,file.locking=off",
		"-drive", "if=pflash,format=raw,unit=1,file=" + cfg.FirmwareVars,
		"-drive", "if=none,id=drive0,file=" + vm.Disks[0].Path + ",format=qcow2,discard=unmap,detect-zeroes=unmap",
		"-device", "virtio-blk-pci,drive=drive0,bootindex=0",
		"-device", "virtio-net-pci,mac=FA:53:03:42:91:CF,netdev=net0",
		"-netdev", "user,id=net0,hostfwd=tcp:127.0.0.1:2200-:22",
		"-device", "virtio-gpu-pci,xres=1280,yres=800",
		"-device", "virtio-keyboard-pci",
		"-device", "virtio-tablet-pci",
		"-chardev", "qemu-vdagent,id=vdagent,clipboard=on",
		"-device", "virtio-serial-pci",
		"-device", "virtserialport,chardev=vdagent,name=com.redhat.spice.0",
		"-chardev", "socket,id=qga,path=" + cfg.QGASocket(testVMID) + ",server=on,wait=off",
		"-device", "virtserialport,chardev=qga,name=org.qemu.guest_agent.0",
	}
	if !reflect.DeepEqual(argv, want) {
		t.Fatalf("golden argv mismatch:\n got = %#v\n want = %#v", argv, want)
	}
	if argv[0] != cfg.QEMUBin {
		t.Fatalf("argv[0] = %s", argv[0])
	}
	if argAfter(t, argv, "-machine") != "virt" {
		t.Fatalf("machine")
	}
	if argAfter(t, argv, "-accel") != "hvf" {
		t.Fatalf("accel")
	}
	if argAfter(t, argv, "-cpu") != "host" {
		t.Fatalf("cpu")
	}
	if argAfter(t, argv, "-smp") != "2,sockets=1,cores=2,threads=1" {
		t.Fatalf("smp")
	}
	if argAfter(t, argv, "-m") != "2048" {
		t.Fatalf("memory")
	}
	if argAfter(t, argv, "-uuid") != testVMID {
		t.Fatalf("uuid")
	}
	if !containsArg(argv, "-nodefaults") || !containsArg(argv, "-display") {
		t.Fatalf("nodefaults/display missing")
	}
	if got := argAfter(t, argv, "-vnc"); got != "127.0.0.1:10,share=ignore,lossy=on" {
		t.Fatalf("vnc = %q", got)
	}
	if got := argAfter(t, argv, "-qmp"); !strings.Contains(got, "unix:"+cfg.QMPSocket(testVMID)+",server=on,wait=off") {
		t.Fatalf("qmp = %q", got)
	}
	if got := argAfter(t, argv, "-pidfile"); got != cfg.PIDFile(testVMID) {
		t.Fatalf("pidfile = %q", got)
	}
	if !containsArg(argv, "if=pflash,format=raw,unit=0,file="+cfg.FirmwareCode+",readonly=on,file.locking=off") {
		t.Fatalf("firmware code pflash missing: %v", argv)
	}
	if !containsArg(argv, "if=pflash,format=raw,unit=1,file="+cfg.FirmwareVars) {
		t.Fatalf("vars pflash missing")
	}
	if !containsArg(argv, "if=none,id=drive0,file="+vm.Disks[0].Path+",format=qcow2,discard=unmap,detect-zeroes=unmap") {
		t.Fatalf("virtio drive missing: %v", argv)
	}
	if !containsArg(argv, "virtio-blk-pci,drive=drive0,bootindex=0") {
		t.Fatalf("virtio device missing")
	}
	if !containsArg(argv, "virtio-net-pci,mac=FA:53:03:42:91:CF,netdev=net0") {
		t.Fatalf("net device missing")
	}
	if !containsArg(argv, "user,id=net0,hostfwd=tcp:127.0.0.1:2200-:22") {
		t.Fatalf("netdev hostfwd missing")
	}
	if !containsArg(argv, "virtio-gpu-pci,xres=1280,yres=800") {
		t.Fatalf("gpu missing")
	}
	if !containsArg(argv, "virtio-keyboard-pci") || !containsArg(argv, "virtio-tablet-pci") {
		t.Fatalf("virtio input missing")
	}
	if containsArg(argv, "-audio") || containsArg(argv, "-audiodev") {
		t.Fatalf("audio must be off by default")
	}
	if containsArg(argv, "-S") {
		t.Fatalf("-S must never be generated")
	}
	if len(plan.Warnings) == 0 {
		t.Fatalf("Shared network should produce a NAT warning")
	}
	if plan.VNCPort != 5910 || plan.SSHHostPort != 2200 {
		t.Fatalf("plan ports = %d/%d", plan.VNCPort, plan.SSHHostPort)
	}
}

func TestAudioBackendSelection(t *testing.T) {
	old := audioHostGOOS
	defer func() { audioHostGOOS = old }()
	t.Setenv("QM_AUDIO_BACKEND", "")
	for _, tc := range []struct{ goos, want string }{
		{"darwin", "coreaudio"},
		{"windows", "dsound"},
		{"linux", "pipewire"},
	} {
		audioHostGOOS = tc.goos
		if got := audioBackend(); got != tc.want {
			t.Errorf("GOOS=%s: backend = %q, want %q", tc.goos, got, tc.want)
		}
	}
}

func TestAudioBackendEnvOverride(t *testing.T) {
	old := audioHostGOOS
	defer func() { audioHostGOOS = old }()
	audioHostGOOS = "darwin"
	t.Setenv("QM_AUDIO_BACKEND", "pipewire")
	if got := audioBackend(); got != "pipewire" {
		t.Fatalf("override backend = %q, want pipewire", got)
	}
}

func TestBuildPlanAudio(t *testing.T) {
	old := audioHostGOOS
	defer func() { audioHostGOOS = old }()
	audioHostGOOS = "windows"
	t.Setenv("QM_AUDIO_BACKEND", "")
	cfg := testConfig(t)
	vm := testVM(t, cfg, []store.Disk{diskFile(t, "disk.qcow2", "qcow2", "virtio", 0)})
	vm.Audio = true
	plan, err := BuildPlan(cfg, vm)
	if err != nil {
		t.Fatalf("build plan: %v", err)
	}
	if got := argAfter(t, plan.Argv, "-audiodev"); got != "dsound,id=audio0" {
		t.Fatalf("audiodev = %q", got)
	}
	if !containsArg(plan.Argv, "intel-hda") || !containsArg(plan.Argv, "hda-duplex,audiodev=audio0") {
		t.Fatalf("hda devices missing: %v", plan.Argv)
	}
}

func TestBuildPlanDirectKernel(t *testing.T) {
	cfg := testConfig(t)
	vm := testVM(t, cfg, []store.Disk{diskFile(t, "disk.qcow2", "qcow2", "nvme", 0)})
	vm.ID = "F2623B06-F1C5-4694-9885-F49063AF88BB"
	vm.Firmware = store.FirmwareKernel
	vm.KernelPath = writeTestFile(t, filepath.Join(t.TempDir(), "vmlinuz-hvf"), "kernel")
	vm.InitrdPath = writeTestFile(t, filepath.Join(t.TempDir(), "initrd.gz"), "initrd")
	vm.KernelCmdline = `selinux=0 root=/dev/nvme0n1p1 rw earlycon=pl011,mmio32`
	vm.VarsPath = ""
	vm.VarsFormat = ""
	vm.Input = store.InputVirtIO
	vm.Serial = []store.Serial{{Hardware: "pci-serial", Port: 4400}}

	plan, err := BuildPlan(cfg, vm)
	if err != nil {
		t.Fatalf("build plan: %v", err)
	}
	argv := plan.Argv
	want := []string{
		cfg.QEMUBin,
		"-machine", "virt",
		"-accel", "hvf",
		"-cpu", "host",
		"-smp", "2,sockets=1,cores=2,threads=1",
		"-m", "2048",
		"-name", "2403-5902",
		"-uuid", vm.ID,
		"-nodefaults", "-no-user-config", "-display", "none",
		"-vnc", "127.0.0.1:10,share=ignore,lossy=on",
		"-qmp", "unix:" + cfg.QMPSocket(vm.ID) + ",server=on,wait=off",
		"-pidfile", cfg.PIDFile(vm.ID),
		"-kernel", vm.KernelPath,
		"-initrd", vm.InitrdPath,
		"-append", vm.KernelCmdline,
		"-drive", "if=none,id=drive0,file=" + vm.Disks[0].Path + ",format=qcow2,discard=unmap,detect-zeroes=unmap",
		"-device", "nvme,drive=drive0,serial=F2623B06F1C546949800,bootindex=0",
		"-device", "virtio-net-pci,mac=FA:53:03:42:91:CF,netdev=net0",
		"-netdev", "user,id=net0,hostfwd=tcp:127.0.0.1:2200-:22",
		"-device", "virtio-gpu-pci,xres=1280,yres=800",
		"-device", "virtio-keyboard-pci",
		"-device", "virtio-tablet-pci",
		"-chardev", "qemu-vdagent,id=vdagent,clipboard=on",
		"-device", "virtio-serial-pci",
		"-device", "virtserialport,chardev=vdagent,name=com.redhat.spice.0",
		"-chardev", "socket,id=qga,path=" + cfg.QGASocket(vm.ID) + ",server=on,wait=off",
		"-device", "virtserialport,chardev=qga,name=org.qemu.guest_agent.0",
		"-chardev", "socket,id=ser0,host=127.0.0.1,port=4400,server=on,wait=off",
		"-device", "pci-serial,chardev=ser0",
	}
	if !reflect.DeepEqual(argv, want) {
		t.Fatalf("golden argv mismatch:\n got = %#v\n want = %#v", argv, want)
	}
	for _, v := range argv {
		if strings.HasPrefix(v, "if=pflash") {
			t.Fatalf("direct kernel must not use pflash: %q", v)
		}
	}
	if got := argAfter(t, argv, "-kernel"); got != vm.KernelPath {
		t.Fatalf("kernel = %q", got)
	}
	if got := argAfter(t, argv, "-initrd"); got != vm.InitrdPath {
		t.Fatalf("initrd = %q", got)
	}
	if got := argAfter(t, argv, "-append"); got != vm.KernelCmdline {
		t.Fatalf("append = %q", got)
	}
	if !containsArg(argv, "nvme,drive=drive0,serial=F2623B06F1C546949800,bootindex=0") {
		t.Fatalf("nvme device missing: %v", argv)
	}
	if !containsArg(argv, "socket,id=ser0,host=127.0.0.1,port=4400,server=on,wait=off") {
		t.Fatalf("serial chardev missing")
	}
	if !containsArg(argv, "pci-serial,chardev=ser0") {
		t.Fatalf("pci-serial missing")
	}
	if !containsArg(argv, "-device") {
		t.Fatalf("no devices")
	}
	if containsArg(argv, "-S") {
		t.Fatalf("-S must never be generated")
	}
}

func TestBuildPlanTCG(t *testing.T) {
	cfg := testConfig(t)
	vm := testVM(t, cfg, []store.Disk{diskFile(t, "disk.qcow2", "qcow2", "virtio", 0)})
	vm.Accel = "tcg"
	vm.CPUModel = "cortex-a72"
	vm.TCGThreadMulti = true
	vm.TCGSizeMB = 512
	plan, err := BuildPlan(cfg, vm)
	if err != nil {
		t.Fatalf("build plan: %v", err)
	}
	if got := argAfter(t, plan.Argv, "-accel"); got != "tcg,thread=multi,tb-size=512" {
		t.Fatalf("accel = %q", got)
	}
	if got := argAfter(t, plan.Argv, "-cpu"); got != "cortex-a72" {
		t.Fatalf("cpu = %q", got)
	}
}

func TestBuildPlanReadOnly(t *testing.T) {
	cfg := testConfig(t)
	d := diskFile(t, "ral.qcow2", "qcow2", "virtio", 0)
	d.ReadOnly = true
	vm := testVM(t, cfg, []store.Disk{d})
	plan, err := BuildPlan(cfg, vm)
	if err != nil {
		t.Fatalf("build plan: %v", err)
	}
	drive := ""
	for _, v := range plan.Argv {
		if strings.HasPrefix(v, "if=none,id=drive0") {
			drive = v
		}
	}
	if !strings.Contains(drive, "readonly=on,file.locking=off") {
		t.Fatalf("readonly drive = %q", drive)
	}
	if strings.Contains(drive, "discard=unmap") {
		t.Fatalf("readonly drive must not use discard: %q", drive)
	}
}

func TestBuildPlanNoDashS(t *testing.T) {
	cfg := testConfig(t)
	vm := testVM(t, cfg, []store.Disk{diskFile(t, "disk.qcow2", "qcow2", "virtio", 0)})
	plan, err := BuildPlan(cfg, vm)
	if err != nil {
		t.Fatalf("build plan: %v", err)
	}
	if containsArg(plan.Argv, "-S") {
		t.Fatalf("-S must never be generated")
	}
	vm.ExtraArgs = []string{"-S", "true"}
	if _, err := BuildPlan(cfg, vm); !qmerr.IsCode(err, "unsupported_extra_arg") {
		t.Fatalf("ExtraArgs -S err = %v, want unsupported_extra_arg", err)
	}
}

func TestArgvAppendSingleElement(t *testing.T) {
	cfg := testConfig(t)
	vm := testVM(t, cfg, []store.Disk{diskFile(t, "disk.qcow2", "qcow2", "virtio", 0)})
	vm.Firmware = store.FirmwareKernel
	vm.KernelPath = writeTestFile(t, filepath.Join(t.TempDir(), "Image"), "kernel")
	vm.KernelCmdline = `console=ttyAMA0 root=/dev/vda rw`
	vm.VarsPath = ""
	vm.VarsFormat = ""

	plan, err := BuildPlan(cfg, vm)
	if err != nil {
		t.Fatalf("build plan: %v", err)
	}
	count := 0
	for i, v := range plan.Argv {
		if v != "-append" {
			continue
		}
		count++
		if i+1 >= len(plan.Argv) {
			t.Fatalf("append without value")
		}
		got := plan.Argv[i+1]
		if got != vm.KernelCmdline {
			t.Fatalf("append value = %q", got)
		}
		if !strings.Contains(got, " ") {
			t.Fatalf("append value lost spaces: %q", got)
		}
		if strings.HasPrefix(got, "\"") {
			t.Fatalf("append value still quoted: %q", got)
		}
	}
	if count != 1 {
		t.Fatalf("append count = %d", count)
	}
}

func TestBuildPlanUSBCD(t *testing.T) {
	cfg := testConfig(t)
	cdPath := writeTestFile(t, filepath.Join(t.TempDir(), "install.iso"), "iso")
	vm := testVM(t, cfg, []store.Disk{
		{Path: cdPath, Interface: "usb", Media: "cdrom", Format: "raw", ReadOnly: true, BootIndex: 0},
		diskFile(t, "disk.qcow2", "qcow2", "virtio", 1),
	})
	plan, err := BuildPlan(cfg, vm)
	if err != nil {
		t.Fatalf("build plan: %v", err)
	}
	xhci := indexOf(plan.Argv, "qemu-xhci,id=usb-bus")
	usb := indexOf(plan.Argv, "usb-storage,drive=drive0,removable=on,bootindex=0")
	if xhci < 0 || usb < 0 || xhci > usb {
		t.Fatalf("xhci must precede usb-storage: xhci=%d usb=%d", xhci, usb)
	}
	if !containsArg(plan.Argv, "if=none,id=drive0,media=cdrom,readonly=on,file="+cdPath+",format=raw,file.locking=off") {
		t.Fatalf("cd drive missing: %v", plan.Argv)
	}
	if !containsArg(plan.Argv, "virtio-blk-pci,drive=drive1,bootindex=1") {
		t.Fatalf("disk bootindex = 1 missing")
	}
}

func TestBuildPlanEmptyCDSkipped(t *testing.T) {
	cfg := testConfig(t)
	vm := testVM(t, cfg, []store.Disk{
		{Path: "", Interface: "usb", Media: "cdrom", Format: "raw", ReadOnly: true, BootIndex: 0},
		diskFile(t, "disk.qcow2", "qcow2", "virtio", 1),
	})
	plan, err := BuildPlan(cfg, vm)
	if err != nil {
		t.Fatalf("build plan: %v", err)
	}
	drives := 0
	for _, v := range plan.Argv {
		if strings.HasPrefix(v, "if=none,id=drive") {
			drives++
		}
	}
	if drives != 1 {
		t.Fatalf("drives = %d, want 1 (empty CD skipped)", drives)
	}
	if !containsArg(plan.Argv, "virtio-blk-pci,drive=drive0,bootindex=0") {
		t.Fatalf("boot index not renumbered: %v", plan.Argv)
	}
}

func TestBuildPlanSharedNAT(t *testing.T) {
	cfg := testConfig(t)
	vm := testVM(t, cfg, []store.Disk{diskFile(t, "disk.qcow2", "qcow2", "virtio", 0)})
	vm.Network.OriginalMode = "Bridged"
	plan, err := BuildPlan(cfg, vm)
	if err != nil {
		t.Fatalf("build plan: %v", err)
	}
	if !containsArg(plan.Argv, "user,id=net0,hostfwd=tcp:127.0.0.1:2200-:22") {
		t.Fatalf("bridged must map to loopback hostfwd")
	}
	if len(plan.Warnings) == 0 || !strings.Contains(plan.Warnings[0], "NAT") {
		t.Fatalf("warnings = %v", plan.Warnings)
	}
}

func TestBuildPlanBridged(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("socket_vmnet bridged network is macOS-only")
	}
	cfg := testConfig(t)
	vm := testVM(t, cfg, []store.Disk{diskFile(t, "disk.qcow2", "qcow2", "virtio", 0)})
	vm.Network.Mode = "bridged"
	vm.Network.Bridge = "en0"
	vm.Network.HostFwd = nil

	dir := t.TempDir()
	cfg.SocketVMNetClient = writeTestFile(t, filepath.Join(dir, "socket_vmnet_client"), "#!/bin/sh\n")
	cfg.SocketVMNetSocket = filepath.Join(dir, "socket_vmnet.bridged.en0")
	if err := os.WriteFile(cfg.SocketVMNetSocket, nil, 0o600); err != nil {
		t.Fatalf("write socket: %v", err)
	}
	plan, err := BuildPlan(cfg, vm)
	if err != nil {
		t.Fatalf("build plan: %v", err)
	}
	if len(plan.Argv) < 3 || plan.Argv[0] != cfg.SocketVMNetClient || plan.Argv[1] != cfg.SocketVMNetSocket {
		t.Fatalf("argv must start with client + socket: %v", plan.Argv)
	}
	if !containsArg(plan.Argv, "socket,id=net0,fd=3") {
		t.Fatalf("missing socket netdev: %v", plan.Argv)
	}
	if strings.Contains(strings.Join(plan.Argv, " "), "hostfwd") {
		t.Fatalf("bridged argv must not carry hostfwd: %v", plan.Argv)
	}
	if plan.SSHHostPort != 0 {
		t.Fatalf("bridged SSHHostPort = %d, want 0", plan.SSHHostPort)
	}
}

func TestBuildPlanBridgedMissingService(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("socket_vmnet bridged network is macOS-only")
	}
	cfg := testConfig(t)
	vm := testVM(t, cfg, []store.Disk{diskFile(t, "disk.qcow2", "qcow2", "virtio", 0)})
	vm.Network.Mode = "bridged"
	vm.Network.Bridge = "en0"
	dir := t.TempDir()
	cfg.SocketVMNetClient = writeTestFile(t, filepath.Join(dir, "socket_vmnet_client"), "#!/bin/sh\n")
	cfg.SocketVMNetSocket = filepath.Join(dir, "missing.sock")
	if _, err := BuildPlan(cfg, vm); !qmerr.IsCode(err, "network_unavailable") {
		t.Fatalf("err = %v, want network_unavailable", err)
	}
}

func TestBuildPlanBlocked(t *testing.T) {
	cfg := testConfig(t)
	vm := testVM(t, cfg, []store.Disk{diskFile(t, "disk.qcow2", "qcow2", "virtio", 0)})
	vm.StartBlocked = true
	vm.StartBlockReasons = []string{"需要 TPM (swtpm)"}
	if _, err := BuildPlan(cfg, vm); !qmerr.IsCode(err, "vm_blocked") {
		t.Fatalf("err = %v, want vm_blocked", err)
	}
}

func TestBuildPlanExtraArgsWhitelist(t *testing.T) {
	cfg := testConfig(t)
	vm := testVM(t, cfg, []store.Disk{diskFile(t, "disk.qcow2", "qcow2", "virtio", 0)})
	vm.ExtraArgs = []string{"-device", "virtio-serial"}
	plan, err := BuildPlan(cfg, vm)
	if err != nil {
		t.Fatalf("allowed extra arg rejected: %v", err)
	}
	if !containsArg(plan.Argv, "virtio-serial") {
		t.Fatalf("allowed extra arg missing")
	}
	vm.ExtraArgs = []string{"-device", "usb-redir"}
	if _, err := BuildPlan(cfg, vm); !qmerr.IsCode(err, "unsupported_extra_arg") {
		t.Fatalf("denied extra arg err = %v", err)
	}
}

func TestBuildPlanUSBInput(t *testing.T) {
	cfg := testConfig(t)
	vm := testVM(t, cfg, []store.Disk{diskFile(t, "disk.qcow2", "qcow2", "virtio", 0)})
	vm.Input = store.InputUSB
	plan, err := BuildPlan(cfg, vm)
	if err != nil {
		t.Fatalf("build plan: %v", err)
	}
	if indexOf(plan.Argv, "qemu-xhci,id=usb-bus") < 0 {
		t.Fatalf("xhci missing")
	}
	if !containsArg(plan.Argv, "usb-tablet,bus=usb-bus.0") {
		t.Fatalf("usb-tablet missing")
	}
	if !containsArg(plan.Argv, "usb-kbd,bus=usb-bus.0") {
		t.Fatalf("usb-kbd missing")
	}
	if containsArg(plan.Argv, "usb-mouse,bus=usb-bus.0") {
		t.Fatalf("usb-mouse must not be generated alongside usb-tablet: %v", plan.Argv)
	}
}

func TestBuildPlanLANAccess(t *testing.T) {
	cfg := testConfig(t)
	cfg.LANIP = "192.168.1.51"
	vm := testVM(t, cfg, []store.Disk{diskFile(t, "disk.qcow2", "qcow2", "virtio", 0)})
	plan, err := BuildPlan(cfg, vm)
	if err != nil {
		t.Fatalf("build plan: %v", err)
	}
	if got := argAfter(t, plan.Argv, "-vnc"); got != "192.168.1.51:10,share=ignore,lossy=on" {
		t.Fatalf("vnc bind = %q", got)
	}
	netdev := argAfter(t, plan.Argv, "-netdev")
	want := "user,id=net0,hostfwd=tcp:127.0.0.1:2200-:22,hostfwd=tcp:192.168.1.51:2200-:22"
	if netdev != want {
		t.Fatalf("netdev = %q, want %q", netdev, want)
	}
	if bind := BindHost(cfg, vm); bind != "192.168.1.51" {
		t.Fatalf("BindHost = %q", bind)
	}
	for _, warning := range plan.Warnings {
		if strings.Contains(warning, "未检测到局域网 IPv4") || strings.Contains(warning, "已关闭局域网访问") {
			t.Fatalf("unexpected LAN warning with LAN IP set: %v", plan.Warnings)
		}
	}
}

func TestBuildPlanLANAccessDisabled(t *testing.T) {
	cfg := testConfig(t)
	cfg.LANIP = "192.168.1.51"
	off := false
	vm := testVM(t, cfg, []store.Disk{diskFile(t, "disk.qcow2", "qcow2", "virtio", 0)})
	vm.Network.LANAccess = &off
	plan, err := BuildPlan(cfg, vm)
	if err != nil {
		t.Fatalf("build plan: %v", err)
	}
	if got := argAfter(t, plan.Argv, "-vnc"); got != "127.0.0.1:10,share=ignore,lossy=on" {
		t.Fatalf("vnc bind = %q", got)
	}
	if netdev := argAfter(t, plan.Argv, "-netdev"); netdev != "user,id=net0,hostfwd=tcp:127.0.0.1:2200-:22" {
		t.Fatalf("netdev = %q", netdev)
	}
	if bind := BindHost(cfg, vm); bind != "127.0.0.1" {
		t.Fatalf("BindHost = %q", bind)
	}
	found := false
	for _, warning := range plan.Warnings {
		if strings.Contains(warning, "已关闭局域网访问") {
			found = true
		}
	}
	if !found {
		t.Fatalf("missing LAN disabled warning: %v", plan.Warnings)
	}
}

func TestBuildPlanLANWithoutAddress(t *testing.T) {
	cfg := testConfig(t)
	vm := testVM(t, cfg, []store.Disk{diskFile(t, "disk.qcow2", "qcow2", "virtio", 0)})
	plan, err := BuildPlan(cfg, vm)
	if err != nil {
		t.Fatalf("build plan: %v", err)
	}
	if got := argAfter(t, plan.Argv, "-vnc"); got != "127.0.0.1:10,share=ignore,lossy=on" {
		t.Fatalf("vnc bind = %q", got)
	}
	found := false
	for _, warning := range plan.Warnings {
		if strings.Contains(warning, "未检测到局域网 IPv4") {
			found = true
		}
	}
	if !found {
		t.Fatalf("missing no-LAN-IP warning: %v", plan.Warnings)
	}
}

func TestBuildPlanVDAgent(t *testing.T) {
	cfg := testConfig(t)
	vm := testVM(t, cfg, []store.Disk{diskFile(t, "disk.qcow2", "qcow2", "virtio", 0)})
	plan, err := BuildPlan(cfg, vm)
	if err != nil {
		t.Fatalf("build plan: %v", err)
	}
	if !containsArg(plan.Argv, "qemu-vdagent,id=vdagent,clipboard=on") {
		t.Fatalf("vdagent chardev missing: %v", plan.Argv)
	}
	if !containsArg(plan.Argv, "virtserialport,chardev=vdagent,name=com.redhat.spice.0") {
		t.Fatalf("virtserialport missing: %v", plan.Argv)
	}
	if countArg(plan.Argv, "virtio-serial-pci") != 1 {
		t.Fatalf("virtio-serial-pci count = %d", countArg(plan.Argv, "virtio-serial-pci"))
	}

	vm.ExtraArgs = []string{"-device", "virtio-serial-pci"}
	plan, err = BuildPlan(cfg, vm)
	if err != nil {
		t.Fatalf("build plan with extra serial: %v", err)
	}
	if countArg(plan.Argv, "virtio-serial-pci") != 1 {
		t.Fatalf("ExtraArgs virtio-serial-pci must be reused, argv = %v", plan.Argv)
	}
}

func countArg(argv []string, want string) int {
	count := 0
	for _, v := range argv {
		if v == want {
			count++
		}
	}
	return count
}

// TestBuildPlanQGA pins the unix-platform guest-agent wiring: the plan carries
// the socket path, the chardev matches it, and vdagent+qga share exactly one
// virtio-serial-pci bus.
func TestBuildPlanQGA(t *testing.T) {
	cfg := testConfig(t)
	vm := testVM(t, cfg, []store.Disk{diskFile(t, "disk.qcow2", "qcow2", "virtio", 0)})
	plan, err := BuildPlan(cfg, vm)
	if err != nil {
		t.Fatalf("build plan: %v", err)
	}
	wantPath := "unix:" + cfg.QGASocket(vm.ID)
	if plan.QGAPath != wantPath {
		t.Fatalf("QGAPath = %q, want %q", plan.QGAPath, wantPath)
	}
	if !containsArg(plan.Argv, "socket,id=qga,path="+cfg.QGASocket(vm.ID)+",server=on,wait=off") {
		t.Fatalf("qga chardev missing: %v", plan.Argv)
	}
	if !containsArg(plan.Argv, "virtserialport,chardev=qga,name=org.qemu.guest_agent.0") {
		t.Fatalf("qga virtserialport missing: %v", plan.Argv)
	}
	if countArg(plan.Argv, "virtio-serial-pci") != 1 {
		t.Fatalf("virtio-serial-pci count = %d, want 1 (vdagent and qga share one bus)", countArg(plan.Argv, "virtio-serial-pci"))
	}
}

// TestBuildPlanQGAWindows mirrors QMPEndpoint's Windows branch: loopback TCP
// derived from the VNC port (+2000, the 7910-7999 band, disjoint from QMP's
// 6910-6999), chardev in host/port form, and no unix socket path anywhere in
// the argv.
func TestBuildPlanQGAWindows(t *testing.T) {
	old := qgaHostGOOS
	defer func() { qgaHostGOOS = old }()
	qgaHostGOOS = "windows"

	cfg := testConfig(t)
	vm := testVM(t, cfg, []store.Disk{diskFile(t, "disk.qcow2", "qcow2", "virtio", 0)})
	plan, err := BuildPlan(cfg, vm)
	if err != nil {
		t.Fatalf("build plan: %v", err)
	}
	if plan.QGAPath != "tcp:127.0.0.1:7910" { // VNCPort 5910 + 2000
		t.Fatalf("QGAPath = %q, want tcp:127.0.0.1:7910", plan.QGAPath)
	}
	if !containsArg(plan.Argv, "socket,id=qga,host=127.0.0.1,port=7910,server=on,wait=off") {
		t.Fatalf("qga tcp chardev missing: %v", plan.Argv)
	}
	if !containsArg(plan.Argv, "virtserialport,chardev=qga,name=org.qemu.guest_agent.0") {
		t.Fatalf("qga virtserialport missing: %v", plan.Argv)
	}
	for _, arg := range plan.Argv {
		if strings.Contains(arg, cfg.QGASocket(vm.ID)) || strings.Contains(arg, "path=") {
			t.Fatalf("windows argv must not carry unix socket paths: %v", plan.Argv)
		}
	}
}

func TestQGAChardevSpec(t *testing.T) {
	spec, err := qgaChardevSpec("unix:/tmp/qga.sock")
	if err != nil || spec != "socket,id=qga,path=/tmp/qga.sock,server=on,wait=off" {
		t.Fatalf("unix spec = %q err = %v", spec, err)
	}
	spec, err = qgaChardevSpec("tcp:127.0.0.1:6911")
	if err != nil || spec != "socket,id=qga,host=127.0.0.1,port=6911,server=on,wait=off" {
		t.Fatalf("tcp spec = %q err = %v", spec, err)
	}
	if _, err := qgaChardevSpec("tcp:not-an-addr"); err == nil {
		t.Fatalf("malformed tcp endpoint must error, got nil")
	}
}

// TestQGADerivedPortsDisjointFromQMP is the regression test for the Windows
// port derivation: with the earlier +1001 offset, two VMs with adjacent VNC
// ports collided — VM 5910's QGA 6911 equaled VM 5911's QMP 6911. The whole
// +2000 band must stay outside QMP's +1000 band and unique per VM. Pure
// endpoint-function assertions; no QEMU is started.
func TestQGADerivedPortsDisjointFromQMP(t *testing.T) {
	old := qgaHostGOOS
	defer func() { qgaHostGOOS = old }()
	qgaHostGOOS = "windows"

	cfg := config.Config{StateDir: t.TempDir()}
	qmpLow, qmpHigh := 5910+1000, 5999+1000 // QMPEndpoint's Windows band (args.go)
	seen := make(map[int]int)               // derived QGA port -> VNC port
	for vnc := 5910; vnc <= 5999; vnc++ {
		vm := &store.VM{ID: testVMID, Display: store.Display{VNCPort: vnc}}
		endpoint := QGAEndpoint(cfg, vm)
		port, err := strconv.Atoi(strings.TrimPrefix(endpoint, "tcp:127.0.0.1:"))
		if err != nil {
			t.Fatalf("QGAEndpoint(vnc=%d) = %q: %v", vnc, endpoint, err)
		}
		if port >= qmpLow && port <= qmpHigh {
			t.Fatalf("QGAEndpoint(vnc=%d) port %d falls inside the QMP band [%d,%d]", vnc, port, qmpLow, qmpHigh)
		}
		if prev, ok := seen[port]; ok {
			t.Fatalf("QGA port %d derived for both vnc=%d and vnc=%d", port, prev, vnc)
		}
		seen[port] = vnc
	}

	// The exact historical collision, pinned explicitly: adjacent VNC ports
	// 5910/5911 must not share a port between the first VM's QGA and the
	// second VM's QMP (+1000).
	vmA := &store.VM{ID: testVMID, Display: store.Display{VNCPort: 5910}}
	vmB := &store.VM{ID: testVMID, Display: store.Display{VNCPort: 5911}}
	if got, want := QGAEndpoint(cfg, vmA), fmt.Sprintf("tcp:127.0.0.1:%d", 5911+1000); got == want {
		t.Fatalf("VM vnc=5910 QGA endpoint %q collides with VM vnc=5911 QMP port", got)
	}
	if got := QGAEndpoint(cfg, vmA); got != "tcp:127.0.0.1:7910" {
		t.Fatalf("QGAEndpoint(vnc=5910) = %q, want tcp:127.0.0.1:7910", got)
	}
	if got := QGAEndpoint(cfg, vmB); got != "tcp:127.0.0.1:7911" {
		t.Fatalf("QGAEndpoint(vnc=5911) = %q, want tcp:127.0.0.1:7911", got)
	}
}

// TestBuildPlanVirtioNetDevice covers UTM bundles that record the MMIO NIC
// model. It must keep the exact -device <model>,mac=...,netdev=net0 shape and
// the same host forwarding as the PCI model; silently switching to PCI would
// change what the guest sees.
func TestBuildPlanVirtioNetDevice(t *testing.T) {
	cfg := testConfig(t)
	vm := testVM(t, cfg, []store.Disk{diskFile(t, "disk.qcow2", "qcow2", "virtio", 0)})
	vm.Network.Hardware = "virtio-net-device"
	plan, err := BuildPlan(cfg, vm)
	if err != nil {
		t.Fatalf("build plan: %v", err)
	}
	wantDevice := "virtio-net-device,mac=" + vm.Network.MAC + ",netdev=net0"
	if !containsArg(plan.Argv, wantDevice) {
		t.Fatalf("missing %q: %v", wantDevice, plan.Argv)
	}
	if netdev := argAfter(t, plan.Argv, "-netdev"); netdev != "user,id=net0,hostfwd=tcp:127.0.0.1:2200-:22" {
		t.Fatalf("netdev = %q", netdev)
	}
}

// TestBuildPlanManagedShareDir pins the -L wiring for a portable qemu/ tree:
// the flag appears only for qemu/bin/qemu-system-* with a sibling share/qemu,
// and points at the absolute directory. A Homebrew binary also has a sibling
// share tree but must not get -L.
func TestBuildPlanManagedShareDir(t *testing.T) {
	cfg := testConfig(t)
	vm := testVM(t, cfg, []store.Disk{diskFile(t, "disk.qcow2", "qcow2", "virtio", 0)})
	plan, err := BuildPlan(cfg, vm)
	if err != nil {
		t.Fatalf("build plan: %v", err)
	}
	if containsArg(plan.Argv, "-L") {
		t.Fatalf("system QEMU argv must not carry -L: %v", plan.Argv)
	}

	root := t.TempDir()
	cfg.QEMUBin = writeTestFile(t, filepath.Join(root, "qemu", "bin", "qemu-system-aarch64"), "#!/bin/sh\n")
	share := filepath.Join(root, "qemu", "share", "qemu")
	if err := os.MkdirAll(share, 0o755); err != nil {
		t.Fatalf("mkdir share: %v", err)
	}
	plan, err = BuildPlan(cfg, vm)
	if err != nil {
		t.Fatalf("build plan: %v", err)
	}
	want, err := filepath.Abs(share)
	if err != nil {
		t.Fatalf("abs: %v", err)
	}
	if got := argAfter(t, plan.Argv, "-L"); got != want {
		t.Fatalf("-L = %q, want %q", got, want)
	}
	if idx := indexOf(plan.Argv, "-L"); idx < indexOf(plan.Argv, "-machine") {
		t.Fatalf("-L must follow -machine: %v", plan.Argv)
	}
}

// TestMultiNIC pins the multi-NIC argv contract: netdev ids increment
// net0/net1, extras never carry hostfwd, at most one bridged NIC is allowed
// and the socket_vmnet_client prefix is prepended exactly once.
func TestMultiNIC(t *testing.T) {
	bridgeCfg := func(t *testing.T) (config.Config, string, string) {
		t.Helper()
		cfg := testConfig(t)
		dir := t.TempDir()
		cfg.SocketVMNetClient = writeTestFile(t, filepath.Join(dir, "socket_vmnet_client"), "#!/bin/sh\n")
		cfg.SocketVMNetSocket = filepath.Join(dir, "socket_vmnet.bridged.en0")
		if err := os.WriteFile(cfg.SocketVMNetSocket, nil, 0o600); err != nil {
			t.Fatalf("write socket: %v", err)
		}
		return cfg, cfg.SocketVMNetClient, cfg.SocketVMNetSocket
	}

	t.Run("primary user plus extra user", func(t *testing.T) {
		cfg := testConfig(t)
		vm := testVM(t, cfg, []store.Disk{diskFile(t, "disk.qcow2", "qcow2", "virtio", 0)})
		vm.ExtraNetworks = []store.Network{{
			Mode: "user", Hardware: "virtio-net-pci", MAC: "52:54:00:11:22:33",
			HostFwd: []store.HostFwd{{Protocol: "tcp", HostAddress: "127.0.0.1", HostPort: 2201, GuestPort: 80}},
		}}
		plan, err := BuildPlan(cfg, vm)
		if err != nil {
			t.Fatalf("build plan: %v", err)
		}
		if !containsArg(plan.Argv, "virtio-net-pci,mac=FA:53:03:42:91:CF,netdev=net0") {
			t.Fatalf("missing primary device: %v", plan.Argv)
		}
		if !containsArg(plan.Argv, "virtio-net-pci,mac=52:54:00:11:22:33,netdev=net1") {
			t.Fatalf("missing extra device: %v", plan.Argv)
		}
		if !containsArg(plan.Argv, "user,id=net0,hostfwd=tcp:127.0.0.1:2200-:22") {
			t.Fatalf("missing primary netdev: %v", plan.Argv)
		}
		if !containsArg(plan.Argv, "user,id=net1") {
			t.Fatalf("missing extra netdev: %v", plan.Argv)
		}
		for _, a := range plan.Argv {
			if strings.Contains(a, "net1") && strings.Contains(a, "hostfwd") {
				t.Fatalf("extra NIC must not carry hostfwd: %q", a)
			}
		}
	})

	t.Run("extra bridged uses socket_vmnet_client", func(t *testing.T) {
		if runtime.GOOS != "darwin" {
			t.Skip("bridged mode is darwin-only")
		}
		cfg, client, socket := bridgeCfg(t)
		vm := testVM(t, cfg, []store.Disk{diskFile(t, "disk.qcow2", "qcow2", "virtio", 0)})
		vm.ExtraNetworks = []store.Network{{
			Mode: "bridged", Hardware: "virtio-net-pci", MAC: "52:54:00:11:22:33", Bridge: "en0",
		}}
		plan, err := BuildPlan(cfg, vm)
		if err != nil {
			t.Fatalf("build plan: %v", err)
		}
		if len(plan.Argv) < 2 || plan.Argv[0] != client || plan.Argv[1] != socket {
			t.Fatalf("argv must start with client + socket: %v", plan.Argv)
		}
		if !containsArg(plan.Argv, "socket,id=net1,fd=3") {
			t.Fatalf("missing bridged netdev on net1: %v", plan.Argv)
		}
		if !containsArg(plan.Argv, "virtio-net-pci,mac=52:54:00:11:22:33,netdev=net1") {
			t.Fatalf("missing bridged device: %v", plan.Argv)
		}
		if !containsArg(plan.Argv, "user,id=net0,hostfwd=tcp:127.0.0.1:2200-:22") {
			t.Fatalf("primary user netdev lost: %v", plan.Argv)
		}
		foundWarning := false
		for _, w := range plan.Warnings {
			if strings.Contains(w, "桥接模式") {
				foundWarning = true
			}
		}
		if !foundWarning {
			t.Fatalf("bridged warning missing: %v", plan.Warnings)
		}
	})

	t.Run("extra bridged alone", func(t *testing.T) {
		if runtime.GOOS != "darwin" {
			t.Skip("bridged mode is darwin-only")
		}
		cfg, client, socket := bridgeCfg(t)
		vm := testVM(t, cfg, []store.Disk{diskFile(t, "disk.qcow2", "qcow2", "virtio", 0)})
		vm.Network = nil
		vm.ExtraNetworks = []store.Network{{
			Mode: "bridged", Hardware: "virtio-net-pci", MAC: "52:54:00:11:22:33", Bridge: "en0",
		}}
		plan, err := BuildPlan(cfg, vm)
		if err != nil {
			t.Fatalf("build plan: %v", err)
		}
		if len(plan.Argv) < 2 || plan.Argv[0] != client || plan.Argv[1] != socket {
			t.Fatalf("argv must start with client + socket: %v", plan.Argv)
		}
		if !containsArg(plan.Argv, "socket,id=net0,fd=3") {
			t.Fatalf("missing bridged netdev on net0: %v", plan.Argv)
		}
	})

	t.Run("two bridged rejected", func(t *testing.T) {
		cfg, _, _ := bridgeCfg(t)
		vm := testVM(t, cfg, []store.Disk{diskFile(t, "disk.qcow2", "qcow2", "virtio", 0)})
		vm.Network.Mode = "bridged"
		vm.Network.Bridge = "en0"
		vm.Network.HostFwd = nil
		vm.ExtraNetworks = []store.Network{{
			Mode: "bridged", Hardware: "virtio-net-pci", MAC: "52:54:00:11:22:33", Bridge: "en0",
		}}
		_, err := BuildPlan(cfg, vm)
		if !qmerr.IsCode(err, "invalid_argument") {
			t.Fatalf("err = %v, want invalid_argument", err)
		}
		if !strings.Contains(err.Error(), "socket_vmnet") {
			t.Fatalf("error must mention socket_vmnet limit: %v", err)
		}
	})

	t.Run("duplicate MAC rejected", func(t *testing.T) {
		cfg := testConfig(t)
		vm := testVM(t, cfg, []store.Disk{diskFile(t, "disk.qcow2", "qcow2", "virtio", 0)})
		vm.ExtraNetworks = []store.Network{{
			Mode: "user", Hardware: "virtio-net-pci", MAC: strings.ToLower(vm.Network.MAC),
		}}
		_, err := BuildPlan(cfg, vm)
		if !qmerr.IsCode(err, "invalid_argument") {
			t.Fatalf("err = %v, want invalid_argument", err)
		}
		if !strings.Contains(err.Error(), "重复") {
			t.Fatalf("error must explain duplicate MAC: %v", err)
		}
	})
}
