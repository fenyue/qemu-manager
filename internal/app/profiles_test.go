package app

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"qemu-manager/internal/qemu"
)

func TestCreateWith9000Profile(t *testing.T) {
	svc, _, st, cfg := newTestService(t)
	drivers := t.TempDir()
	profileDir := filepath.Join(drivers, "profiles")
	kernelDir := filepath.Join(drivers, "9000c")
	if err := os.MkdirAll(profileDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(kernelDir, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"vmlinuz-hvf", "initrd-patched.gz"} {
		if err := os.WriteFile(filepath.Join(kernelDir, name), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	profile := `{
	  "id": "9000c-2403",
	  "name": "9000C",
	  "machine": "virt,highmem=on",
	  "memory_mb": 2048,
	  "cpus": 4,
	  "disk_bus": "nvme",
	  "network_hardware": "virtio-net-pci",
	  "serial": true,
	  "kernel": "9000c/vmlinuz-hvf",
	  "initrd": "9000c/initrd-patched.gz",
	  "append_live": "boot=casper nopersistent",
	  "append_run": "boot=local root=/dev/nvme0n1p1",
	  "requires_iso": true
	}`
	if err := os.WriteFile(filepath.Join(profileDir, "9000c-2403.json"), []byte(profile), 0o600); err != nil {
		t.Fatal(err)
	}
	svc.cfg.DriversDir = drivers

	iso := filepath.Join(t.TempDir(), "install.iso")
	if err := os.WriteFile(iso, []byte("iso"), 0o600); err != nil {
		t.Fatal(err)
	}
	view, err := svc.Create(context.Background(), CreateRequest{
		Name: "profile-vm", Profile: "9000c-2403", ISOPath: iso, DiskGB: 20,
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if view.CPUs != 4 || view.MemoryMB != 2048 || view.Firmware != "kernel" {
		t.Fatalf("profile defaults not applied: %+v", view)
	}
	stored := mustGet(t, st, view.ID)
	if stored.Profile != "9000c-2403" || stored.Machine != "virt,highmem=on" ||
		stored.KernelPath == "" || stored.InitrdPath == "" {
		t.Fatalf("profile fields missing: %+v", stored)
	}
	if !strings.Contains(stored.KernelCmdline, "boot=casper") {
		t.Fatalf("live cmdline = %q", stored.KernelCmdline)
	}
	if len(stored.Disks) != 2 || stored.Disks[0].Interface != "nvme" || stored.Disks[1].Interface != "nvme" {
		t.Fatalf("disk bus = %+v", stored.Disks)
	}
	if stored.Network == nil || stored.Network.Hardware != "virtio-net-pci" || len(stored.Serial) != 1 {
		t.Fatalf("profile network/serial = %+v %+v", stored.Network, stored.Serial)
	}
	// Serial port is assigned before persist; dry-run must not report zero ports.
	plan, err := qemu.BuildPlan(cfg, stored)
	if err != nil {
		t.Fatalf("BuildPlan: %v", err)
	}
	joined := strings.Join(plan.Argv, " ")
	for _, want := range []string{"-machine virt,highmem=on", "-kernel", "-append boot=casper", "-device nvme", "pci-serial"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("argv missing %q: %s", want, joined)
		}
	}

	patched, err := svc.Patch(context.Background(), view.ID, PatchRequest{BootMode: stringPtr("run")})
	if err != nil {
		t.Fatalf("Patch run: %v", err)
	}
	if !strings.Contains(mustGet(t, st, patched.ID).KernelCmdline, "boot=local") {
		t.Fatalf("run cmdline = %q", mustGet(t, st, patched.ID).KernelCmdline)
	}
	if _, err := svc.Patch(context.Background(), view.ID, PatchRequest{BootMode: stringPtr("install")}); err != nil {
		t.Fatalf("Patch install: %v", err)
	}
	if !strings.Contains(mustGet(t, st, view.ID).KernelCmdline, "boot=casper") {
		t.Fatalf("install cmdline = %q", mustGet(t, st, view.ID).KernelCmdline)
	}
}
