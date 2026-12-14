package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"qemu-manager/internal/qemu"
	"qemu-manager/internal/qmerr"
	"qemu-manager/internal/store"
)

func TestCreateVM(t *testing.T) {
	svc, _, st, cfg := newTestService(t)
	view, err := svc.Create(context.Background(), CreateRequest{Name: "new-vm"})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if view.Name != "new-vm" || view.Source != store.SourceNew {
		t.Fatalf("unexpected view: %+v", view)
	}
	if len(view.ID) != 36 || strings.ToUpper(view.ID) != view.ID {
		t.Fatalf("ID must be an uppercase UUID, got %q", view.ID)
	}
	if view.State != "stopped" {
		t.Fatalf("new VM state = %q", view.State)
	}
	if view.MemoryMB != 2048 || view.CPUs != 2 {
		t.Fatalf("defaults not applied: %+v", view)
	}
	if view.Firmware != store.FirmwareUEFI || view.Input != store.InputVirtIO {
		t.Fatalf("unexpected firmware/input: %+v", view)
	}
	if view.Display.VNCPort != testVNC || view.Display.VNCDisplay != 10 {
		t.Fatalf("VNC port not allocated: %+v", view.Display)
	}
	if view.Network == nil || len(view.Network.HostFwd) != 1 ||
		view.Network.HostFwd[0].HostPort != testSSH || view.Network.HostFwd[0].GuestPort != 22 {
		t.Fatalf("SSH forward not allocated: %+v", view.Network)
	}
	if !view.Network.LANAccess {
		t.Fatalf("new VM must allow LAN access by default: %+v", view.Network)
	}
	if len(view.Disks) != 1 || view.Disks[0].BootIndex != 0 || view.Disks[0].Media != "disk" {
		t.Fatalf("unexpected disks: %+v", view.Disks)
	}

	stored, ok := st.Get(view.ID)
	if !ok {
		t.Fatal("record not persisted")
	}
	if _, err := os.Stat(filepath.Join(cfg.VMDir(view.ID), "disk0.qcow2")); err != nil {
		t.Fatalf("disk missing: %v", err)
	}
	if _, err := os.Stat(stored.VarsPath); err != nil {
		t.Fatalf("vars missing: %v", err)
	}
	if stored.VarsSource != "fresh" || stored.VarsFormat != "raw" {
		t.Fatalf("vars metadata: %+v", stored)
	}
	if stored.Display.VNCPort != testVNC || sshHostPort(stored) != testSSH {
		t.Fatalf("ports not persisted: %+v", stored)
	}
}

func TestCreateWithISO(t *testing.T) {
	svc, _, st, cfg := newTestService(t)
	iso := filepath.Join(cfg.ISODirs[0], "install.iso")
	if err := os.WriteFile(iso, []byte("iso-data"), 0o600); err != nil {
		t.Fatal(err)
	}
	view, err := svc.Create(context.Background(), CreateRequest{Name: "iso-vm", ISOPath: iso})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if len(view.Disks) != 2 {
		t.Fatalf("want CD + disk, got %+v", view.Disks)
	}
	if view.Disks[0].Media != "cdrom" || view.Disks[0].Path != iso ||
		view.Disks[0].BootIndex != 0 || !view.Disks[0].ReadOnly {
		t.Fatalf("CD row wrong: %+v", view.Disks[0])
	}
	if view.Disks[1].Media != "disk" || view.Disks[1].BootIndex != 1 {
		t.Fatalf("disk row wrong: %+v", view.Disks[1])
	}
	if _, ok := st.Get(view.ID); !ok {
		t.Fatal("record not persisted")
	}
}

func TestCreateValidation(t *testing.T) {
	svc, _, _, cfg := newTestService(t)
	iso := filepath.Join(cfg.ISODirs[0], "ok.iso")
	if err := os.WriteFile(iso, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	seedVM(t, svc.store, cfg, nil)

	cases := []struct {
		name string
		req  CreateRequest
		code string
	}{
		{"empty name", CreateRequest{}, "invalid_argument"},
		{"padded name", CreateRequest{Name: " x "}, "invalid_argument"},
		{"long name", CreateRequest{Name: strings.Repeat("a", 65)}, "invalid_argument"},
		{"uefi false", CreateRequest{Name: "x", UEFI: boolPtr(false)}, "invalid_argument"},
		{"memory", CreateRequest{Name: "x", MemoryMB: 100}, "invalid_argument"},
		{"cpus", CreateRequest{Name: "x", CPUs: 17}, "invalid_argument"},
		{"disk", CreateRequest{Name: "x", DiskGB: 4}, "invalid_argument"},
		{"vnc negative", CreateRequest{Name: "x", VNCPort: -1}, "invalid_argument"},
		{"iso missing", CreateRequest{Name: "x", ISOPath: filepath.Join(cfg.ISODirs[0], "nope.iso")}, "invalid_argument"},
		{"duplicate name", CreateRequest{Name: "vm-one"}, "name_conflict"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := svc.Create(context.Background(), tc.req)
			mustCode(t, err, tc.code)
		})
	}

	reservedCfg := cfg
	reservedCfg.ReservedPorts = append(append([]int(nil), cfg.ReservedPorts...), 5930)
	svc.alloc = qemu.NewAllocatorWithProbe(reservedCfg, func(int) error { return nil })
	_, err := svc.Create(context.Background(), CreateRequest{Name: "vnc-reserved", VNCPort: 5930})
	mustCode(t, err, "port_reserved")
	_, err = svc.Create(context.Background(), CreateRequest{Name: "vnc-range", VNCPort: 6000})
	mustCode(t, err, "invalid_port")
}

func TestCreateDiskSpace(t *testing.T) {
	svc, _, st, _ := newTestService(t)
	svc.diskFree = func(string) (int64, int64, error) { return 1 << 20, 1 << 40, nil }
	_, err := svc.Create(context.Background(), CreateRequest{Name: "space"})
	mustCode(t, err, "disk_space")
	if len(st.List()) != 0 {
		t.Fatal("no record should be created")
	}
}

func TestCreateCleanupOnDiskFailure(t *testing.T) {
	svc, _, st, cfg := newTestService(t)
	var dir string
	svc.createDisk = func(_ context.Context, path string, _ int) error {
		dir = filepath.Dir(path)
		return errors.New("qemu-img failed")
	}
	_, err := svc.Create(context.Background(), CreateRequest{Name: "fail"})
	if err == nil {
		t.Fatal("expected error")
	}
	if _, statErr := os.Stat(dir); !os.IsNotExist(statErr) {
		t.Fatalf("VM dir should be removed, stat err=%v", statErr)
	}
	if len(st.List()) != 0 {
		t.Fatal("record should not be persisted")
	}
	entries, _ := os.ReadDir(cfg.VMsDir)
	if len(entries) != 0 {
		t.Fatalf("VMsDir should be empty, got %d entries", len(entries))
	}
}

func TestCreateCleanupOnVarsFailure(t *testing.T) {
	svc, _, st, cfg := newTestService(t)
	svc.ensureVars = func(*store.VM) error {
		return qmerr.New("firmware_missing", 503, "template missing")
	}
	_, err := svc.Create(context.Background(), CreateRequest{Name: "no-vars"})
	mustCode(t, err, "firmware_missing")
	if len(st.List()) != 0 {
		t.Fatal("record should not be persisted")
	}
	entries, _ := os.ReadDir(cfg.VMsDir)
	if len(entries) != 0 {
		t.Fatalf("VMsDir should be empty, got %d entries", len(entries))
	}
}
