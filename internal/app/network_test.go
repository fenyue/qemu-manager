package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"qemu-manager/internal/qmerr"
	"qemu-manager/internal/store"
)

var localMACPattern = regexp.MustCompile(`^52:54:00:[0-9A-Fa-f]{2}:[0-9A-Fa-f]{2}:[0-9A-Fa-f]{2}$`)

func TestAddDisk(t *testing.T) {
	ctx := context.Background()
	svc, mgr, st, cfg := newTestService(t)
	origCreateDisk := svc.createDisk
	var createdPath string
	var createdSize int
	svc.createDisk = func(ctx context.Context, path string, sizeGB int) error {
		createdPath, createdSize = path, sizeGB
		return origCreateDisk(ctx, path, sizeGB)
	}
	vm := seedVM(t, st, cfg, nil)

	view, err := svc.AddDisk(ctx, vm.ID, AddDiskRequest{SizeGB: 20})
	if err != nil {
		t.Fatalf("AddDisk: %v", err)
	}
	if len(view.Disks) != 1 {
		t.Fatalf("disks = %d, want 1", len(view.Disks))
	}
	d := view.Disks[0]
	wantPath := filepath.Join(cfg.VMDir(vm.ID), "data-1.qcow2")
	if d.Path != wantPath {
		t.Fatalf("disk path = %q, want %q", d.Path, wantPath)
	}
	if createdPath != wantPath || createdSize != 20 {
		t.Fatalf("createDisk called with path=%q size=%d, want %q 20", createdPath, createdSize, wantPath)
	}
	if d.Interface != "virtio" || d.Media != "disk" || d.Format != "qcow2" {
		t.Fatalf("disk fields = %+v", d)
	}
	if d.VirtualSizeBytes != int64(20)<<30 {
		t.Fatalf("virtual size = %d, want %d", d.VirtualSizeBytes, int64(20)<<30)
	}
	info, err := os.Stat(wantPath)
	if err != nil {
		t.Fatalf("stat created disk: %v", err)
	}
	if d.ActualSizeBytes != info.Size() {
		t.Fatalf("actual size = %d, want %d", d.ActualSizeBytes, info.Size())
	}
	if d.BootIndex != 0 {
		t.Fatalf("boot index = %d, want 0", d.BootIndex)
	}

	view, err = svc.AddDisk(ctx, vm.ID, AddDiskRequest{SizeGB: 5, Interface: "nvme"})
	if err != nil {
		t.Fatalf("second AddDisk: %v", err)
	}
	if len(view.Disks) != 2 {
		t.Fatalf("disks = %d, want 2", len(view.Disks))
	}
	d2 := view.Disks[1]
	if d2.Path != filepath.Join(cfg.VMDir(vm.ID), "data-2.qcow2") {
		t.Fatalf("second disk path = %q", d2.Path)
	}
	if createdPath != d2.Path || createdSize != 5 {
		t.Fatalf("second createDisk call path=%q size=%d", createdPath, createdSize)
	}
	if d2.Interface != "nvme" || d2.BootIndex != 1 || d2.VirtualSizeBytes != int64(5)<<30 {
		t.Fatalf("second disk = %+v", d2)
	}

	if _, err := svc.AddDisk(ctx, vm.ID, AddDiskRequest{SizeGB: 0}); !qmerr.IsCode(err, "invalid_argument") {
		t.Fatalf("size 0 err = %v, want invalid_argument", err)
	}
	if _, err := svc.AddDisk(ctx, vm.ID, AddDiskRequest{SizeGB: 2049}); !qmerr.IsCode(err, "invalid_argument") {
		t.Fatalf("size 2049 err = %v, want invalid_argument", err)
	}
	if _, err := svc.AddDisk(ctx, vm.ID, AddDiskRequest{SizeGB: 10, Interface: "sata"}); !qmerr.IsCode(err, "invalid_argument") {
		t.Fatalf("bad interface err = %v, want invalid_argument", err)
	}

	mgr.state = "running"
	if _, err := svc.AddDisk(ctx, vm.ID, AddDiskRequest{SizeGB: 10}); !qmerr.IsCode(err, "vm_running") {
		t.Fatalf("running err = %v, want vm_running", err)
	}
	mgr.state = "stopped"

	// A failing qemu-img must leave the record untouched and remove the file.
	// The stub writes a partial file first, mirroring a real interrupted create.
	svc.createDisk = func(_ context.Context, path string, _ int) error {
		if err := os.WriteFile(path, []byte("partial"), 0o600); err != nil {
			return err
		}
		return qmerr.Wrap("internal", 500, "qemu-img create 失败：boom: disk full", errors.New("exit status 1"))
	}
	if _, err := svc.AddDisk(ctx, vm.ID, AddDiskRequest{SizeGB: 10}); err == nil {
		t.Fatal("failing qemu-img should error")
	} else if msg := errorMessage(err); !strings.Contains(msg, "disk full") {
		t.Fatalf("error message should include stderr: %q", msg)
	}
	latest, ok := st.Get(vm.ID)
	if !ok || len(latest.Disks) != 2 {
		t.Fatalf("record changed after failure: %+v", latest)
	}
	orphan := filepath.Join(cfg.VMDir(vm.ID), "data-3.qcow2")
	if _, err := os.Stat(orphan); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("partial disk file %s must be removed, stat err = %v", orphan, err)
	}

	// Remote records have no local disks.
	remote := seedRemoteVM(t, st, "RM-AAAAAAAAAAAA", "remote-one")
	if _, err := svc.AddDisk(ctx, remote.ID, AddDiskRequest{SizeGB: 10}); !qmerr.IsCode(err, "invalid_argument") {
		t.Fatalf("remote AddDisk err = %v, want invalid_argument", err)
	}
}

// TestAddDiskSkipsRecordedMissingPath pins that a recorded disk whose file was
// deleted by hand still reserves its data-N.qcow2 name.
func TestAddDiskSkipsRecordedMissingPath(t *testing.T) {
	ctx := context.Background()
	svc, _, st, cfg := newTestService(t)
	missing := filepath.Join(cfg.VMDir(testVMID), "data-1.qcow2")
	vm := seedVM(t, st, cfg, func(v *store.VM) {
		v.Disks = []store.Disk{{
			Path: missing, Interface: "virtio", Media: "disk", Format: "qcow2",
			BootIndex: 0, Missing: true,
		}}
	})
	view, err := svc.AddDisk(ctx, vm.ID, AddDiskRequest{SizeGB: 1})
	if err != nil {
		t.Fatalf("AddDisk: %v", err)
	}
	if len(view.Disks) != 2 {
		t.Fatalf("disks = %d, want 2", len(view.Disks))
	}
	if got := view.Disks[1].Path; got != filepath.Join(cfg.VMDir(testVMID), "data-2.qcow2") {
		t.Fatalf("new disk path = %q, want data-2.qcow2", got)
	}
	if view.Disks[1].BootIndex != 1 {
		t.Fatalf("boot index = %d, want 1", view.Disks[1].BootIndex)
	}
}

func TestAddNetwork(t *testing.T) {
	ctx := context.Background()
	svc, mgr, st, cfg := newTestService(t)
	vm := seedVM(t, st, cfg, nil)

	view, err := svc.AddNetwork(ctx, vm.ID, AddNetworkRequest{Mode: "user"})
	if err != nil {
		t.Fatalf("AddNetwork user: %v", err)
	}
	if len(view.ExtraNetworks) != 1 {
		t.Fatalf("extra_networks = %d, want 1", len(view.ExtraNetworks))
	}
	n := view.ExtraNetworks[0]
	if !localMACPattern.MatchString(n.MAC) {
		t.Fatalf("MAC %q not in 52:54:00:xx:xx:xx form", n.MAC)
	}
	if strings.EqualFold(n.MAC, vm.Network.MAC) {
		t.Fatalf("new MAC %q collides with primary %q", n.MAC, vm.Network.MAC)
	}
	if n.Mode != "user" || n.Hardware != "virtio-net-pci" {
		t.Fatalf("extra network = %+v", n)
	}
	if n.SSHHost != "" || len(n.HostFwd) != 0 {
		t.Fatalf("extra network must not carry ssh_host/hostfwd: %+v", n)
	}

	view, err = svc.AddNetwork(ctx, vm.ID, AddNetworkRequest{Mode: "user"})
	if err != nil {
		t.Fatalf("second AddNetwork user: %v", err)
	}
	if len(view.ExtraNetworks) != 2 {
		t.Fatalf("extra_networks = %d, want 2", len(view.ExtraNetworks))
	}
	if strings.EqualFold(view.ExtraNetworks[0].MAC, view.ExtraNetworks[1].MAC) {
		t.Fatalf("extra MACs collide: %q", view.ExtraNetworks[0].MAC)
	}

	view, err = svc.AddNetwork(ctx, vm.ID, AddNetworkRequest{Mode: "bridged"})
	if err != nil {
		t.Fatalf("AddNetwork bridged: %v", err)
	}
	if len(view.ExtraNetworks) != 3 || view.ExtraNetworks[2].Mode != "bridged" {
		t.Fatalf("bridged not appended: %+v", view.ExtraNetworks)
	}

	if _, err := svc.AddNetwork(ctx, vm.ID, AddNetworkRequest{Mode: "bridged"}); !qmerr.IsCode(err, "invalid_argument") {
		t.Fatalf("second bridged err = %v, want invalid_argument", err)
	} else if !strings.Contains(errorMessage(err), "socket_vmnet") {
		t.Fatalf("second bridged message should mention socket_vmnet: %q", errorMessage(err))
	}
	for _, mode := range []string{"", "nat"} {
		if _, err := svc.AddNetwork(ctx, vm.ID, AddNetworkRequest{Mode: mode}); !qmerr.IsCode(err, "invalid_argument") {
			t.Fatalf("mode %q err = %v, want invalid_argument", mode, err)
		}
	}

	mgr.state = "running"
	if _, err := svc.AddNetwork(ctx, vm.ID, AddNetworkRequest{Mode: "user"}); !qmerr.IsCode(err, "vm_running") {
		t.Fatalf("running err = %v, want vm_running", err)
	}
	mgr.state = "stopped"

	// ValidateVM rejects duplicate MACs and two bridged NICs even if a caller
	// bypasses AddNetwork.
	if _, err := st.Update(vm.ID, func(c *store.VM) error {
		c.ExtraNetworks = append(c.ExtraNetworks, store.Network{
			Mode: "user", Hardware: "virtio-net-pci", MAC: c.Network.MAC,
		})
		return nil
	}); !qmerr.IsCode(err, "invalid_argument") {
		t.Fatalf("duplicate MAC update err = %v, want invalid_argument", err)
	}

	// A VM whose primary NIC is bridged cannot add another bridged NIC.
	svc2, _, st2, cfg2 := newTestService(t)
	bridgedVM := seedVM(t, st2, cfg2, func(v *store.VM) {
		v.Network.Mode = "bridged"
		v.Network.MAC = "52:54:00:AA:BB:CD"
		v.Network.HostFwd = nil
	})
	if _, err := svc2.AddNetwork(ctx, bridgedVM.ID, AddNetworkRequest{Mode: "bridged"}); !qmerr.IsCode(err, "invalid_argument") {
		t.Fatalf("bridged primary + bridged extra err = %v, want invalid_argument", err)
	}
}

func TestRemoveNetwork(t *testing.T) {
	ctx := context.Background()
	svc, mgr, st, cfg := newTestService(t)
	vm := seedVM(t, st, cfg, nil)

	if _, err := svc.AddNetwork(ctx, vm.ID, AddNetworkRequest{Mode: "user"}); err != nil {
		t.Fatalf("add first: %v", err)
	}
	view, err := svc.AddNetwork(ctx, vm.ID, AddNetworkRequest{Mode: "user"})
	if err != nil {
		t.Fatalf("add second: %v", err)
	}
	secondMAC := view.ExtraNetworks[1].MAC

	view, err = svc.RemoveNetwork(ctx, vm.ID, 0)
	if err != nil {
		t.Fatalf("RemoveNetwork 0: %v", err)
	}
	if len(view.ExtraNetworks) != 1 || view.ExtraNetworks[0].MAC != secondMAC {
		t.Fatalf("after remove = %+v, want only %s", view.ExtraNetworks, secondMAC)
	}

	if _, err := svc.RemoveNetwork(ctx, vm.ID, 5); !qmerr.IsCode(err, "invalid_argument") {
		t.Fatalf("out of range err = %v, want invalid_argument", err)
	}
	if _, err := svc.RemoveNetwork(ctx, vm.ID, -1); !qmerr.IsCode(err, "invalid_argument") {
		t.Fatalf("negative index err = %v, want invalid_argument", err)
	}

	mgr.state = "running"
	if _, err := svc.RemoveNetwork(ctx, vm.ID, 0); !qmerr.IsCode(err, "vm_running") {
		t.Fatalf("running err = %v, want vm_running", err)
	}
	mgr.state = "stopped"

	remote := seedRemoteVM(t, st, "RM-BBBBBBBBBBBB", "remote-two")
	if _, err := svc.RemoveNetwork(ctx, remote.ID, 0); !qmerr.IsCode(err, "invalid_argument") {
		t.Fatalf("remote RemoveNetwork err = %v, want invalid_argument", err)
	}
}
