package app

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"qemu-manager/internal/store"
)

func makePortableVM(t *testing.T, root string) (string, *store.VM) {
	t.Helper()
	dir := filepath.Join(root, "portable-a")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "disk0.qcow2"), []byte("disk"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "efi_vars.fd"), []byte("vars"), 0o600); err != nil {
		t.Fatal(err)
	}
	vm := &store.VM{
		ID:         testVMID,
		Name:       "portable-a",
		Source:     store.SourceNew,
		MemoryMB:   2048,
		CPUs:       2,
		CPUModel:   "host",
		Accel:      "hvf",
		Firmware:   store.FirmwareUEFI,
		Input:      store.InputVirtIO,
		VarsPath:   "efi_vars.fd",
		VarsFormat: "raw",
		Disks: []store.Disk{{
			Path: "disk0.qcow2", Interface: "virtio", Media: "disk", Format: "qcow2", BootIndex: 0,
		}},
		Network: &store.Network{
			Mode: "user", Hardware: "virtio-net-pci", MAC: "52:54:00:AA:BB:CD",
			HostFwd: []store.HostFwd{{Protocol: "tcp", HostAddress: "127.0.0.1", GuestPort: 22}},
		},
		Display: store.Display{XRes: 1280, YRes: 800, Hardware: "virtio-gpu-pci"},
	}
	vm.PortablePath = dir
	if err := writePortableVM(vm); err != nil {
		t.Fatal(err)
	}
	return dir, vm
}

func TestScanAndImportPortable(t *testing.T) {
	svc, st, cfg, _ := setupScanImport(t)
	dir, _ := makePortableVM(t, cfg.UTMRoot)

	result, err := svc.Scan(context.Background(), cfg.UTMRoot)
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	var row *ScanCandidate
	for i := range result.Candidates {
		if result.Candidates[i].Path == dir {
			row = &result.Candidates[i]
		}
	}
	if row == nil || row.Kind != "portable" || row.UUID != testVMID ||
		row.MemoryMB != 2048 || row.DiskCount != 1 || row.Error != "" {
		t.Fatalf("portable row: %+v", result.Candidates)
	}

	imported, err := svc.Import(context.Background(), []string{dir})
	if err != nil {
		t.Fatalf("Import: %v", err)
	}
	if len(imported.Imported) != 1 {
		t.Fatalf("import result: %+v", imported)
	}
	view := imported.Imported[0]
	if view.Source != store.SourcePortable {
		t.Fatalf("source = %q", view.Source)
	}
	got := mustGet(t, st, testVMID)
	if got.PortablePath != dir {
		t.Fatalf("portable path = %q", got.PortablePath)
	}
	if got.Disks[0].Path != filepath.Join(dir, "disk0.qcow2") {
		t.Fatalf("disk path = %q", got.Disks[0].Path)
	}
	if got.VarsPath != filepath.Join(dir, "efi_vars.fd") {
		t.Fatalf("vars path = %q", got.VarsPath)
	}
	if got.Display.VNCPort == 0 {
		t.Fatalf("vnc port not assigned")
	}
}
