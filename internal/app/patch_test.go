package app

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"qemu-manager/internal/qmerr"
	"qemu-manager/internal/store"
	"qemu-manager/internal/utm"
)

func TestPatchNetworkModeBridged(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("socket_vmnet bridged network is macOS-only")
	}
	svc, _, st, cfg := newTestService(t)
	seedVM(t, st, cfg, nil)

	view, err := svc.Patch(context.Background(), testVMID, PatchRequest{
		NetworkMode: stringPtr("bridged"),
	})
	if err != nil {
		t.Fatalf("Patch bridged: %v", err)
	}
	if view.Network == nil || view.Network.Mode != "bridged" {
		t.Fatalf("network = %+v", view.Network)
	}
	if view.Network.Bridge != cfg.BridgedInterface {
		t.Fatalf("bridge = %q, want %q", view.Network.Bridge, cfg.BridgedInterface)
	}
	if len(view.Network.HostFwd) != 0 {
		t.Fatalf("bridged view must hide hostfwd: %+v", view.Network.HostFwd)
	}

	view, err = svc.Patch(context.Background(), testVMID, PatchRequest{
		NetworkMode: stringPtr("user"),
	})
	if err != nil {
		t.Fatalf("Patch user: %v", err)
	}
	if view.Network.Mode != "user" || len(view.Network.HostFwd) == 0 {
		t.Fatalf("switch back to user lost hostfwd: %+v", view.Network)
	}
}

func TestPatchBasic(t *testing.T) {
	svc, mgr, st, cfg := newTestService(t)
	seedVM(t, st, cfg, func(vm *store.VM) {
		vm.Source = store.SourceUTM
		vm.UTMPath = filepath.Join(t.TempDir(), "source.utm")
		vm.Display.VNCPort = 0
	})

	view, err := svc.Patch(context.Background(), testVMID, PatchRequest{
		Name:        stringPtr("renamed"),
		MemoryMB:    intPtr(1536),
		CPUs:        intPtr(4),
		CPUModel:    stringPtr("cortex-a72"),
		VNCPort:     intPtr(0),
		SSHHostPort: intPtr(2205),
		XRes:        intPtr(1600),
		YRes:        intPtr(900),
		Input:       stringPtr("usb"),
		Audio:       boolPtr(true),
		ExtraArgs:   &[]string{"-device", "virtio-serial"},
	})
	if err != nil {
		t.Fatalf("Patch: %v", err)
	}
	if view.Name != "renamed" || view.MemoryMB != 1536 || view.CPUs != 4 {
		t.Fatalf("basic fields not applied: %+v", view)
	}
	if view.Display.VNCPort != testVNC || view.Display.XRes != 1600 || view.Display.YRes != 900 {
		t.Fatalf("display not applied: %+v", view.Display)
	}
	if view.Input != store.InputUSB || !view.Audio {
		t.Fatalf("input/audio not applied: %+v", view)
	}
	ssh := sshHostPort(mustGet(t, st, testVMID))
	if ssh != 2205 {
		t.Fatalf("ssh port = %d", ssh)
	}
	stored := mustGet(t, st, testVMID)
	if stored.Overrides.Name == nil || *stored.Overrides.Name != "renamed" {
		t.Fatalf("name override missing: %+v", stored.Overrides)
	}
	if stored.Overrides.MemoryMB == nil || *stored.Overrides.MemoryMB != 1536 {
		t.Fatalf("memory override missing: %+v", stored.Overrides)
	}
	if stored.Overrides.ExtraArgs == nil || len(*stored.Overrides.ExtraArgs) != 2 {
		t.Fatalf("extra args override missing: %+v", stored.Overrides)
	}
	if mgr.state != "stopped" {
		t.Fatalf("patch must not change runtime state: %s", mgr.state)
	}
}

func mustGet(t *testing.T, st *store.Store, id string) *store.VM {
	t.Helper()
	vm, ok := st.Get(id)
	if !ok {
		t.Fatalf("VM %s missing", id)
	}
	return vm
}

func TestPatchRejectsRunning(t *testing.T) {
	svc, mgr, st, cfg := newTestService(t)
	seedVM(t, st, cfg, nil)
	mgr.state = "running"
	_, err := svc.Patch(context.Background(), testVMID, PatchRequest{MemoryMB: intPtr(4096)})
	mustCode(t, err, "vm_running")
	mgr.state = "starting"
	_, err = svc.Patch(context.Background(), testVMID, PatchRequest{MemoryMB: intPtr(4096)})
	mustCode(t, err, "vm_running")
}

func TestPatchValidation(t *testing.T) {
	svc, _, st, cfg := newTestService(t)
	seedVM(t, st, cfg, nil)
	seedVM(t, st, cfg, func(vm *store.VM) {
		vm.ID = testVM2ID
		vm.Name = "vm-two"
	})

	_, err := svc.Patch(context.Background(), testVMID, PatchRequest{Name: stringPtr("vm-two")})
	mustCode(t, err, "name_conflict")
	_, err = svc.Patch(context.Background(), testVMID, PatchRequest{MemoryMB: intPtr(100)})
	mustCode(t, err, "invalid_argument")
	_, err = svc.Patch(context.Background(), testVMID, PatchRequest{Input: stringPtr("bogus")})
	mustCode(t, err, "invalid_argument")
	_, err = svc.Patch(context.Background(), testVMID, PatchRequest{ExtraArgs: &[]string{"-smp", "2"}})
	mustCode(t, err, "unsupported_extra_arg")
	_, err = svc.Patch(context.Background(), testVMID, PatchRequest{VNCPort: intPtr(6000)})
	mustCode(t, err, "invalid_port")
}

func TestPatchSSHForward(t *testing.T) {
	svc, _, st, cfg := newTestService(t)
	seedVM(t, st, cfg, func(vm *store.VM) {
		vm.Network.HostFwd[0].HostPort = 2200
	})

	view, err := svc.Patch(context.Background(), testVMID, PatchRequest{SSHForward: boolPtr(false)})
	if err != nil {
		t.Fatalf("disable ssh: %v", err)
	}
	if len(view.Network.HostFwd) != 0 {
		t.Fatalf("ssh forward not removed: %+v", view.Network)
	}
	view, err = svc.Patch(context.Background(), testVMID, PatchRequest{SSHForward: boolPtr(true)})
	if err != nil {
		t.Fatalf("enable ssh: %v", err)
	}
	if port := view.Network.HostFwd[0].HostPort; port != testSSH {
		t.Fatalf("ssh port = %d", port)
	}
	view, err = svc.Patch(context.Background(), testVMID, PatchRequest{SSHHostPort: intPtr(2210)})
	if err != nil || sshHostPort(mustGet(t, st, testVMID)) != 2210 {
		t.Fatalf("explicit ssh port: %v %+v", err, view)
	}
	_, err = svc.Patch(context.Background(), testVMID, PatchRequest{SSHHostPort: intPtr(2222)})
	mustCode(t, err, "port_reserved")
}

func TestPatchExplicitPortPins(t *testing.T) {
	svc, _, st, cfg := newTestService(t)
	seedVM(t, st, cfg, func(vm *store.VM) {
		vm.Display.VNCPort = 5910
		vm.Network.HostFwd[0].HostPort = 2200
	})

	view, err := svc.Patch(context.Background(), testVMID, PatchRequest{VNCPort: intPtr(5925)})
	if err != nil {
		t.Fatalf("patch vnc: %v", err)
	}
	stored := mustGet(t, st, testVMID)
	if stored.Overrides.VNCPort == nil || *stored.Overrides.VNCPort != 5925 {
		t.Fatalf("VNC pin missing: %+v", stored.Overrides)
	}
	if view.Display.VNCPortAuto {
		t.Fatal("explicit VNC port must not be reported as automatic")
	}

	view, err = svc.Patch(context.Background(), testVMID, PatchRequest{SSHHostPort: intPtr(2210)})
	if err != nil {
		t.Fatalf("patch ssh: %v", err)
	}
	stored = mustGet(t, st, testVMID)
	if stored.Overrides.SSHHostPort == nil || *stored.Overrides.SSHHostPort != 2210 {
		t.Fatalf("SSH pin missing: %+v", stored.Overrides)
	}
	if view.Network == nil || view.Network.SSHPortAuto {
		t.Fatalf("explicit SSH port must not be reported as automatic: %+v", view.Network)
	}
}

func TestPatchPortZeroRestoresAutomatic(t *testing.T) {
	svc, _, st, cfg := newTestService(t)
	seedVM(t, st, cfg, func(vm *store.VM) {
		vm.Display.VNCPort = 5920
		vm.Network.HostFwd[0].HostPort = 2221
		vm.Overrides.VNCPort = intPtr(5920)
		vm.Overrides.SSHHostPort = intPtr(2221)
	})

	view, err := svc.Patch(context.Background(), testVMID, PatchRequest{VNCPort: intPtr(0)})
	if err != nil {
		t.Fatalf("patch vnc auto: %v", err)
	}
	stored := mustGet(t, st, testVMID)
	if stored.Display.VNCPort != 5920 {
		t.Fatalf("auto conversion must keep the current VNC port, got %d", stored.Display.VNCPort)
	}
	if stored.Overrides.VNCPort != nil {
		t.Fatalf("VNC pin not cleared: %+v", stored.Overrides)
	}
	if !view.Display.VNCPortAuto {
		t.Fatal("VNC port should report automatic")
	}

	view, err = svc.Patch(context.Background(), testVMID, PatchRequest{SSHHostPort: intPtr(0)})
	if err != nil {
		t.Fatalf("patch ssh auto: %v", err)
	}
	stored = mustGet(t, st, testVMID)
	if got := sshHostPort(stored); got != 2221 {
		t.Fatalf("auto conversion must keep the current SSH port, got %d", got)
	}
	if stored.Overrides.SSHHostPort != nil {
		t.Fatalf("SSH pin not cleared: %+v", stored.Overrides)
	}
	if view.Network == nil || len(view.Network.HostFwd) != 1 || !view.Network.SSHPortAuto {
		t.Fatalf("SSH forward must stay enabled and automatic: %+v", view.Network)
	}
}

func TestPatchPortsAllowedWhileRunning(t *testing.T) {
	svc, mgr, st, cfg := newTestService(t)
	seedVM(t, st, cfg, func(vm *store.VM) {
		vm.Display.VNCPort = 5910
	})
	mgr.state = "running"

	view, err := svc.Patch(context.Background(), testVMID, PatchRequest{VNCPort: intPtr(5925)})
	if err != nil {
		t.Fatalf("port patch while running: %v", err)
	}
	if view.Display.VNCPort != 5925 || view.State != "running" {
		t.Fatalf("view = %+v", view)
	}
	if got := mustGet(t, st, testVMID).Display.VNCPort; got != 5925 {
		t.Fatalf("stored vnc = %d", got)
	}

	_, err = svc.Patch(context.Background(), testVMID, PatchRequest{MemoryMB: intPtr(4096)})
	mustCode(t, err, "vm_running")
	_, err = svc.Patch(context.Background(), testVMID, PatchRequest{
		VNCPort:  intPtr(5926),
		MemoryMB: intPtr(4096),
	})
	mustCode(t, err, "vm_running")
}

func TestPatchCD(t *testing.T) {
	svc, _, st, cfg := newTestService(t)
	iso := filepath.Join(cfg.ISODirs[0], "setup.iso")
	if err := os.WriteFile(iso, []byte("iso"), 0o600); err != nil {
		t.Fatal(err)
	}
	disk := filepath.Join(cfg.VMDir(testVMID), "disk0.qcow2")
	seedVM(t, st, cfg, func(vm *store.VM) {
		vm.Disks = []store.Disk{{
			Path: disk, Interface: "virtio", Media: "disk", Format: "qcow2", BootIndex: 0,
		}}
	})

	view, err := svc.Patch(context.Background(), testVMID, PatchRequest{CDISO: stringPtr(iso)})
	if err != nil {
		t.Fatalf("insert CD: %v", err)
	}
	if len(view.Disks) != 2 || view.Disks[0].Media != "cdrom" || view.Disks[0].Path != iso ||
		view.Disks[0].BootIndex != 0 || view.Disks[1].BootIndex != 1 {
		t.Fatalf("CD insert wrong: %+v", view.Disks)
	}
	view, err = svc.Patch(context.Background(), testVMID, PatchRequest{CDISO: stringPtr("")})
	if err != nil {
		t.Fatalf("remove CD: %v", err)
	}
	if len(view.Disks) != 1 || view.Disks[0].Media != "disk" || view.Disks[0].BootIndex != 0 {
		t.Fatalf("CD remove wrong: %+v", view.Disks)
	}
	_, err = svc.Patch(context.Background(), testVMID, PatchRequest{CDISO: stringPtr(filepath.Join(cfg.ISODirs[0], "missing.iso"))})
	mustCode(t, err, "invalid_argument")
}

func TestPatchLANAccess(t *testing.T) {
	svc, _, st, cfg := newTestService(t)
	seedVM(t, st, cfg, func(vm *store.VM) { vm.Source = store.SourceUTM })

	view, err := svc.Patch(context.Background(), testVMID, PatchRequest{LANAccess: boolPtr(false)})
	if err != nil {
		t.Fatalf("Patch lan_access=false: %v", err)
	}
	if view.Network == nil || view.Network.LANAccess {
		t.Fatalf("view network = %+v", view.Network)
	}
	stored := mustGet(t, st, testVMID)
	if stored.Network == nil || stored.Network.LANAccessEnabled() {
		t.Fatalf("stored network = %+v", stored.Network)
	}
	if stored.Overrides.LANAccess == nil || *stored.Overrides.LANAccess {
		t.Fatalf("override not recorded: %+v", stored.Overrides)
	}

	view, err = svc.Patch(context.Background(), testVMID, PatchRequest{LANAccess: boolPtr(true)})
	if err != nil {
		t.Fatalf("Patch lan_access=true: %v", err)
	}
	if view.Network == nil || !view.Network.LANAccess {
		t.Fatalf("view network after re-enable = %+v", view.Network)
	}
}

func TestPatchResetUTMDefaults(t *testing.T) {
	svc, _, st, cfg := newTestService(t)
	bundle := filepath.Join(cfg.UTMRoot, "source.utm")
	if err := os.MkdirAll(bundle, 0o700); err != nil {
		t.Fatal(err)
	}
	varsPath := cfg.VarsDir() + "/" + testVMID + ".fd"
	seedVM(t, st, cfg, func(vm *store.VM) {
		vm.Source = store.SourceUTM
		vm.UTMPath = bundle
		vm.UTMUUID = testVMID
		vm.Display.VNCPort = 5920
		vm.Network.HostFwd[0].HostPort = 2221
		vm.VarsSource = "fresh"
		vm.VarsPath = varsPath
		vm.Network.LANAccess = boolPtr(false)
		vm.Group = "工作"
		vm.Overrides = store.Overrides{Name: stringPtr("custom"), LANAccess: boolPtr(false)}
	})
	fixture := testFixtureJSON(testVMID, "fresh-name")
	svc.parseBundle = func(ctx context.Context, path string) (*utm.Bundle, error) {
		return utm.ParseConfigJSON([]byte(fixture), path)
	}
	svc.newNormalizer = func() *utm.Normalizer {
		return &utm.Normalizer{Prober: fakeProber{}, VarsDir: cfg.VarsDir(), VarsTemplate: cfg.FirmwareVars}
	}

	view, err := svc.Patch(context.Background(), testVMID, PatchRequest{ResetUTMDefaults: true})
	if err != nil {
		t.Fatalf("reset: %v", err)
	}
	if view.Name != "fresh-name" || view.MemoryMB != 2048 {
		t.Fatalf("bundle values not reapplied: %+v", view)
	}
	if view.Display.VNCPort != 5920 {
		t.Fatalf("VNC port should be preserved, got %d", view.Display.VNCPort)
	}
	stored := mustGet(t, st, testVMID)
	if sshHostPort(stored) != 2221 {
		t.Fatalf("SSH port should be preserved, got %d", sshHostPort(stored))
	}
	if stored.VarsPath != varsPath || stored.VarsSource != "fresh" {
		t.Fatalf("fresh vars should be preserved: %+v", stored)
	}
	if stored.Overrides.Name != nil || stored.Overrides.MemoryMB != nil {
		t.Fatalf("overrides should be cleared: %+v", stored.Overrides)
	}
	if stored.Network == nil || stored.Network.LANAccessEnabled() {
		t.Fatalf("LANAccess should survive reset: %+v", stored.Network)
	}
	if stored.Overrides.LANAccess == nil || *stored.Overrides.LANAccess {
		t.Fatalf("LANAccess override should survive reset: %+v", stored.Overrides)
	}
	if stored.Group != "工作" || view.Group != "工作" {
		t.Fatalf("group should survive reset: stored=%q view=%q", stored.Group, view.Group)
	}

	_, err = svc.Patch(context.Background(), testVMID, PatchRequest{ResetUTMDefaults: true, Name: stringPtr("x")})
	mustCode(t, err, "invalid_argument")

	svc.parseBundle = func(ctx context.Context, path string) (*utm.Bundle, error) {
		return utm.ParseConfigJSON([]byte(fixture), path)
	}
	os.RemoveAll(bundle)
	_, err = svc.Patch(context.Background(), testVMID, PatchRequest{ResetUTMDefaults: true})
	mustCode(t, err, "utm_missing")

	seedVM(t, st, cfg, func(vm *store.VM) {
		vm.ID = testVM2ID
		vm.Name = "new-source"
	})
	_, err = svc.Patch(context.Background(), testVM2ID, PatchRequest{ResetUTMDefaults: true})
	mustCode(t, err, "invalid_argument")
}

func TestPatchUnknownVM(t *testing.T) {
	svc, _, _, _ := newTestService(t)
	_, err := svc.Patch(context.Background(), "nope", PatchRequest{Name: stringPtr("x")})
	mustCode(t, err, "not_found")
	_, err = svc.Patch(context.Background(), "", PatchRequest{Name: stringPtr("x")})
	mustCode(t, err, "invalid_argument")
}

func TestPatchCDNoDiskChangesForInvalidInput(t *testing.T) {
	svc, _, st, cfg := newTestService(t)
	seedVM(t, st, cfg, nil)
	_, err := svc.Patch(context.Background(), testVMID, PatchRequest{
		CDISO: stringPtr(filepath.Join(cfg.ISODirs[0], "absent.iso")),
	})
	if err == nil || !strings.Contains(err.Error(), "ISO") {
		t.Fatalf("expected ISO error, got %v", err)
	}
}

func TestPatchClearStartBlock(t *testing.T) {
	svc, mgr, st, cfg := newTestService(t)
	seedVM(t, st, cfg, func(vm *store.VM) {
		vm.StartBlocked = true
		vm.StartBlockReasons = []string{"TPM 设备可能不受支持", "显示设备非 virtio-gpu"}
	})

	// The gate holds before the clear: the controller refuses to start.
	_, startErr := svc.Start(context.Background(), testVMID)
	mustCode(t, startErr, "vm_blocked")
	before := mustGet(t, st, testVMID).UpdatedAt

	view, err := svc.Patch(context.Background(), testVMID, PatchRequest{ClearStartBlock: true})
	if err != nil {
		t.Fatalf("clear start block: %v", err)
	}
	if view.Blocked || len(view.BlockedReasons) != 0 {
		t.Fatalf("block flags not cleared in view: %+v", view)
	}
	stored := mustGet(t, st, testVMID)
	if stored.StartBlocked || len(stored.StartBlockReasons) != 0 {
		t.Fatalf("block flags not cleared in store: %+v", stored)
	}
	if !stored.UpdatedAt.After(before) {
		t.Fatalf("UpdatedAt not advanced: %v <= %v", stored.UpdatedAt, before)
	}

	// The released VM must pass the same start path that refused it above.
	if _, err := svc.Start(context.Background(), testVMID); err != nil {
		t.Fatalf("start after clear: %v", err)
	}
	if mgr.state != "running" {
		t.Fatalf("vm must be running after start: %s", mgr.state)
	}
}

func TestPatchKeepsStartBlock(t *testing.T) {
	svc, _, st, cfg := newTestService(t)
	seedVM(t, st, cfg, func(vm *store.VM) {
		vm.StartBlocked = true
		vm.StartBlockReasons = []string{"TPM 设备可能不受支持"}
	})

	view, err := svc.Patch(context.Background(), testVMID, PatchRequest{MemoryMB: intPtr(3072)})
	if err != nil {
		t.Fatalf("regular patch: %v", err)
	}
	if !view.Blocked || len(view.BlockedReasons) != 1 {
		t.Fatalf("regular patch must keep block flags: %+v", view)
	}
	stored := mustGet(t, st, testVMID)
	if !stored.StartBlocked || len(stored.StartBlockReasons) != 1 {
		t.Fatalf("stored block flags changed: %+v", stored)
	}
}

func TestPatchStartBlockSetRejected(t *testing.T) {
	svc, _, st, cfg := newTestService(t)
	seedVM(t, st, cfg, func(vm *store.VM) {
		vm.StartBlocked = true
		vm.StartBlockReasons = []string{"TPM 设备可能不受支持"}
	})

	_, err := svc.Patch(context.Background(), testVMID, PatchRequest{StartBlock: boolPtr(true)})
	mustCode(t, err, "invalid_argument")
	stored := mustGet(t, st, testVMID)
	if !stored.StartBlocked || len(stored.StartBlockReasons) != 1 {
		t.Fatalf("rejected patch must not touch block flags: %+v", stored)
	}
}

func TestPatchClearConflictsWithResetUTMDefaults(t *testing.T) {
	svc, _, st, cfg := newTestService(t)
	seedVM(t, st, cfg, func(vm *store.VM) {
		vm.StartBlocked = true
		vm.StartBlockReasons = []string{"TPM 设备可能不受支持"}
	})

	_, err := svc.Patch(context.Background(), testVMID, PatchRequest{
		ResetUTMDefaults: true,
		ClearStartBlock:  true,
	})
	mustCode(t, err, "invalid_argument")
	if !mustGet(t, st, testVMID).StartBlocked {
		t.Fatalf("block flag must survive the rejected patch")
	}
}

func TestPatchNotes(t *testing.T) {
	svc, _, st, cfg := newTestService(t)
	seedVM(t, st, cfg, nil)

	// Setting: trim each entry, drop blank lines, echo through view/store/GET.
	view, err := svc.Patch(context.Background(), testVMID, PatchRequest{
		Notes: &[]string{"  安装完成  ", "   ", "第二条\t"},
	})
	if err != nil {
		t.Fatalf("set notes: %v", err)
	}
	want := []string{"安装完成", "第二条"}
	if !reflect.DeepEqual(view.Notes, want) {
		t.Fatalf("view notes = %#v, want %#v", view.Notes, want)
	}
	if got, err := svc.Get(context.Background(), testVMID); err != nil || !reflect.DeepEqual(got.Notes, want) {
		t.Fatalf("GET notes = %#v (%v), want %#v", got.Notes, err, want)
	}
	if stored := mustGet(t, st, testVMID); !reflect.DeepEqual(stored.Notes, want) {
		t.Fatalf("stored notes = %#v, want %#v", stored.Notes, want)
	}

	// A patch without the notes field must not touch the stored notes.
	if _, err := svc.Patch(context.Background(), testVMID, PatchRequest{MemoryMB: intPtr(3072)}); err != nil {
		t.Fatalf("patch without notes: %v", err)
	}
	if got, err := svc.Get(context.Background(), testVMID); err != nil || !reflect.DeepEqual(got.Notes, want) {
		t.Fatalf("notes changed by unrelated patch: %#v (%v)", got.Notes, err)
	}

	// Empty array clears; view() normalizes to a non-nil empty slice.
	view, err = svc.Patch(context.Background(), testVMID, PatchRequest{Notes: &[]string{}})
	if err != nil {
		t.Fatalf("clear notes: %v", err)
	}
	if !reflect.DeepEqual(view.Notes, []string{}) {
		t.Fatalf("view notes after clear = %#v, want []", view.Notes)
	}
	if got, err := svc.Get(context.Background(), testVMID); err != nil || len(got.Notes) != 0 {
		t.Fatalf("notes not cleared: %#v (%v)", got.Notes, err)
	}

	// Every over-limit shape is a 400 and leaves the stored notes untouched.
	tooMany := make([]string, maxNoteLines+1)
	for i := range tooMany {
		tooMany[i] = "n"
	}
	tooLong := strings.Repeat("备", maxNoteLineRunes+1)
	tooTotal := make([]string, maxNoteLines)
	for i := range tooTotal {
		tooTotal[i] = strings.Repeat("备", maxNoteLineRunes-10)
	}
	for _, tc := range []struct {
		name  string
		notes []string
	}{
		{"too many entries", tooMany},
		{"single entry too long", []string{tooLong}},
		{"total too long", tooTotal},
	} {
		_, err := svc.Patch(context.Background(), testVMID, PatchRequest{Notes: &tc.notes})
		mustCode(t, err, "invalid_argument")
		if got, err := svc.Get(context.Background(), testVMID); err != nil || len(got.Notes) != 0 {
			t.Fatalf("%s: rejected patch changed notes: %#v (%v)", tc.name, got.Notes, err)
		}
	}
}

func TestPatchNotesWhileRunning(t *testing.T) {
	svc, mgr, st, cfg := newTestService(t)
	seedVM(t, st, cfg, nil)
	mgr.state = "running"

	// Notes-only patch is allowed while running: pure manager-side metadata.
	view, err := svc.Patch(context.Background(), testVMID, PatchRequest{
		Notes: &[]string{"运行中备注"},
	})
	if err != nil {
		t.Fatalf("notes-only patch while running: %v", err)
	}
	if view.State != "running" || !reflect.DeepEqual(view.Notes, []string{"运行中备注"}) {
		t.Fatalf("view state/notes = %s / %#v", view.State, view.Notes)
	}
	if stored := mustGet(t, st, testVMID); !reflect.DeepEqual(stored.Notes, []string{"运行中备注"}) {
		t.Fatalf("stored notes = %#v", stored.Notes)
	}

	// A mixed notes+memory_mb patch keeps the stopped-only rule: 409 and the
	// stored notes and memory stay untouched.
	_, err = svc.Patch(context.Background(), testVMID, PatchRequest{
		Notes:    &[]string{"不应写入"},
		MemoryMB: intPtr(4096),
	})
	mustCode(t, err, "vm_running")
	got := mustGet(t, st, testVMID)
	if !reflect.DeepEqual(got.Notes, []string{"运行中备注"}) || got.MemoryMB != 2048 {
		t.Fatalf("rejected mixed patch changed state: notes=%#v memory=%d", got.Notes, got.MemoryMB)
	}
}

func TestPatchGroup(t *testing.T) {
	svc, mgr, st, cfg := newTestService(t)
	seedVM(t, st, cfg, nil)

	view, err := svc.Patch(context.Background(), testVMID, PatchRequest{Group: stringPtr("  工作  ")})
	if err != nil {
		t.Fatalf("Patch group: %v", err)
	}
	if view.Group != "工作" {
		t.Fatalf("view.Group = %q, want 工作", view.Group)
	}
	if got := mustGet(t, st, testVMID).Group; got != "工作" {
		t.Fatalf("stored group = %q, want 工作", got)
	}

	view, err = svc.Patch(context.Background(), testVMID, PatchRequest{Group: stringPtr("")})
	if err != nil {
		t.Fatalf("clear group: %v", err)
	}
	if view.Group != "" || mustGet(t, st, testVMID).Group != "" {
		t.Fatalf("cleared group = %q", view.Group)
	}

	// Exactly 40 runes is allowed; 41 runes is rejected with field=group.
	if _, err := svc.Patch(context.Background(), testVMID, PatchRequest{
		Group: stringPtr(strings.Repeat("组", store.MaxGroupRunes)),
	}); err != nil {
		t.Fatalf("40-rune group rejected: %v", err)
	}
	_, err = svc.Patch(context.Background(), testVMID, PatchRequest{
		Group: stringPtr(strings.Repeat("组", store.MaxGroupRunes+1)),
	})
	mustCode(t, err, "invalid_argument")
	if field := qmerr.From(err).Details["field"]; field != "group" {
		t.Fatalf("long group detail field = %v, want group", field)
	}

	_, err = svc.Patch(context.Background(), testVMID, PatchRequest{Group: stringPtr("a\x01b")})
	mustCode(t, err, "invalid_argument")
	if field := qmerr.From(err).Details["field"]; field != "group" {
		t.Fatalf("control-char group detail field = %v, want group", field)
	}
	// C1 control characters (U+0080..U+009F) are rejected too, not just ASCII.
	_, err = svc.Patch(context.Background(), testVMID, PatchRequest{Group: stringPtr("a\u0085b")})
	mustCode(t, err, "invalid_argument")

	// Running: group-only and group+notes are hot patches; mixing a stopped-only
	// field still returns 409 and leaves the record untouched.
	mgr.state = "running"
	view, err = svc.Patch(context.Background(), testVMID, PatchRequest{Group: stringPtr("运行中")})
	if err != nil {
		t.Fatalf("group-only patch while running: %v", err)
	}
	if view.Group != "运行中" {
		t.Fatalf("running group = %q", view.Group)
	}
	if _, err := svc.Patch(context.Background(), testVMID, PatchRequest{
		Group: stringPtr("运行中2"),
		Notes: &[]string{"备注"},
	}); err != nil {
		t.Fatalf("group+notes patch while running: %v", err)
	}
	_, err = svc.Patch(context.Background(), testVMID, PatchRequest{
		Group:    stringPtr("不应写入"),
		MemoryMB: intPtr(4096),
	})
	mustCode(t, err, "vm_running")
	if got := mustGet(t, st, testVMID); got.Group != "运行中2" || got.MemoryMB != 2048 {
		t.Fatalf("rejected mixed patch changed state: group=%q memory=%d", got.Group, got.MemoryMB)
	}
	mgr.state = "stopped"

	// Remote VMs allow group edits too and expose group in the remote view.
	remote := seedRemoteVM(t, st, "RM-222222222222", "remote-group")
	view, err = svc.Patch(context.Background(), remote.ID, PatchRequest{Group: stringPtr("远程组")})
	if err != nil {
		t.Fatalf("Patch remote group: %v", err)
	}
	if view.Group != "远程组" || mustGet(t, st, remote.ID).Group != "远程组" {
		t.Fatalf("remote group = %q", view.Group)
	}
}
