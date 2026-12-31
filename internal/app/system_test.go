package app

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"qemu-manager/internal/store"
)

func TestISOs(t *testing.T) {
	svc, _, _, cfg := newTestService(t)
	dir := cfg.ISODirs[0]
	oldISO := filepath.Join(dir, "old.iso")
	newISO := filepath.Join(dir, "new.iso")
	if err := os.WriteFile(oldISO, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(newISO, []byte("newer"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "note.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	nested := filepath.Join(dir, "a", "b")
	if err := os.MkdirAll(nested, 0o700); err != nil {
		t.Fatal(err)
	}
	deepISO := filepath.Join(nested, "deep.iso")
	if err := os.WriteFile(deepISO, []byte("d"), 0o600); err != nil {
		t.Fatal(err)
	}
	tooDeep := filepath.Join(dir, "a", "b", "c")
	if err := os.MkdirAll(tooDeep, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tooDeep, "skip.iso"), []byte("s"), 0o600); err != nil {
		t.Fatal(err)
	}
	past := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(oldISO, past, past); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(-1 * time.Hour)
	if err := os.Chtimes(newISO, future, future); err != nil {
		t.Fatal(err)
	}
	older := time.Now().Add(-72 * time.Hour)
	if err := os.Chtimes(deepISO, older, older); err != nil {
		t.Fatal(err)
	}

	isos, err := svc.ISOs(context.Background(), "")
	if err != nil {
		t.Fatalf("ISOs: %v", err)
	}
	if len(isos) != 3 {
		t.Fatalf("want 3 ISOs (old,new,deep), got %+v", isos)
	}
	if isos[0].Path != newISO {
		t.Fatalf("newest first, got %q", isos[0].Path)
	}
	if isos[0].Name != "new.iso" || isos[0].SizeBytes != 5 {
		t.Fatalf("unexpected ISO row: %+v", isos[0])
	}
}

func TestSystem(t *testing.T) {
	svc, mgr, st, cfg := newTestService(t)
	for _, path := range []string{cfg.FirmwareCode, cfg.FirmwareVars} {
		if err := os.WriteFile(path, []byte("fw"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	svc.versionOutput = func(context.Context, string) (string, error) {
		return "QEMU emulator version 11.1.0", nil
	}
	svc.diskFree = func(path string) (int64, int64, error) {
		if path == cfg.VMsDir {
			return 77 << 30, 1000 << 30, nil
		}
		return 5 << 30, 100 << 30, nil
	}
	seedVM(t, st, cfg, func(vm *store.VM) {
		vm.StartBlocked = true
		vm.StartBlockReasons = []string{"需要 TPM"}
	})
	mgr.state = "running"

	info, err := svc.System(context.Background())
	if err != nil {
		t.Fatalf("System: %v", err)
	}
	if !info.QEMU.OK || info.QEMU.Version != "QEMU emulator version 11.1.0" {
		t.Fatalf("qemu tool: %+v", info.QEMU)
	}
	if !info.QEMUImg.OK || !info.VNCViewer.OK {
		t.Fatalf("tool checks: %+v %+v", info.QEMUImg, info.VNCViewer)
	}
	if !info.Firmware.OK {
		t.Fatalf("firmware should be ok: %+v", info.Firmware)
	}
	if info.Disk.VMsFreeBytes != 77<<30 || info.Disk.VMsTotalBytes != 1000<<30 {
		t.Fatalf("disk: %+v", info.Disk)
	}
	if info.Disk.StateFreeBytes != 5<<30 {
		t.Fatalf("state disk: %+v", info.Disk)
	}
	if info.Counts.VMs != 1 || info.Counts.Running != 1 || info.Counts.Blocked != 1 {
		t.Fatalf("counts: %+v", info.Counts)
	}
	if info.Paths.UTMRoot != cfg.UTMRoot || info.Ports.VNC[0] != 5910 {
		t.Fatalf("paths/ports: %+v %+v", info.Paths, info.Ports)
	}
	if info.Go == "" || info.Platform == "" {
		t.Fatalf("runtime info missing: %+v", info)
	}
}

func TestSystemMissingFirmware(t *testing.T) {
	svc, _, _, cfg := newTestService(t)
	os.Remove(cfg.FirmwareCode)
	info, err := svc.System(context.Background())
	if err != nil {
		t.Fatalf("System: %v", err)
	}
	if info.Firmware.OK || info.Firmware.Error == "" {
		t.Fatalf("missing firmware not reported: %+v", info.Firmware)
	}
}

func TestSystemMissingTool(t *testing.T) {
	svc, _, _, cfg := newTestService(t)
	cfg.QEMUBin = filepath.Join(cfg.StateDir, "nope")
	svc.cfg = cfg
	info, err := svc.System(context.Background())
	if err != nil {
		t.Fatalf("System: %v", err)
	}
	if info.QEMU.OK || info.QEMU.Error == "" {
		t.Fatalf("missing qemu not reported: %+v", info.QEMU)
	}
}

func TestCommandVersionCacheInvalidatesOnFileChange(t *testing.T) {
	dir := t.TempDir()
	tool := filepath.Join(dir, "fake-qemu")
	if err := os.WriteFile(tool, []byte("qemu-v1"), 0o755); err != nil {
		t.Fatalf("write tool: %v", err)
	}
	calls := 0
	probe := func(_ context.Context, path string) (string, error) {
		calls++
		data, err := os.ReadFile(path)
		if err != nil {
			return "", err
		}
		return string(data), nil
	}

	first, err := cachedVersionProbe(context.Background(), tool, probe)
	if err != nil || first != "qemu-v1" {
		t.Fatalf("first probe = %q, %v", first, err)
	}
	second, err := cachedVersionProbe(context.Background(), tool, probe)
	if err != nil || second != first {
		t.Fatalf("second probe = %q, %v", second, err)
	}
	if calls != 1 {
		t.Fatalf("cached probe ran %d times, want 1", calls)
	}

	// Replacing the file (new size and mtime) must bypass the cached answer.
	if err := os.WriteFile(tool, []byte("qemu-version-2"), 0o755); err != nil {
		t.Fatalf("replace tool: %v", err)
	}
	third, err := cachedVersionProbe(context.Background(), tool, probe)
	if err != nil || third != "qemu-version-2" {
		t.Fatalf("probe after change = %q, %v", third, err)
	}
	if calls != 2 {
		t.Fatalf("probe after change ran %d times total, want 2", calls)
	}

	// A failed probe is not cached, so the next call retries.
	failing := func(context.Context, string) (string, error) {
		calls++
		return "", os.ErrNotExist
	}
	if err := os.WriteFile(tool, []byte("qemu-version-3-is-new"), 0o755); err != nil {
		t.Fatalf("replace tool again: %v", err)
	}
	if _, err := cachedVersionProbe(context.Background(), tool, failing); err == nil {
		t.Fatal("failing probe must return an error")
	}
	if _, err := cachedVersionProbe(context.Background(), tool, failing); err == nil {
		t.Fatal("failing probe must retry and return an error")
	}
	if calls != 4 {
		t.Fatalf("failing probe ran %d times total, want 4 (two retries)", calls)
	}
}
