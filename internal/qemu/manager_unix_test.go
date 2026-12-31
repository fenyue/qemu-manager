//go:build !windows

package qemu

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"qemu-manager/internal/config"
	"qemu-manager/internal/store"
)

func TestManagerStopEscalatesToKill(t *testing.T) {
	cfg := config.Config{StateDir: t.TempDir()}
	m := NewManager(cfg, nil)
	defer m.Shutdown()

	// A shell that ignores SIGTERM forces the stop path to escalate to SIGKILL.
	ready := filepath.Join(t.TempDir(), "ready")
	script := fmt.Sprintf(`trap "" TERM; : > %q; while true; do sleep 1; done`, ready)
	cmd := exec.Command("/bin/sh", "-c", script)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start child: %v", err)
	}
	go func() { _, _ = cmd.Process.Wait() }()
	deadline := time.Now().Add(2 * time.Second)
	for {
		if _, err := os.Stat(ready); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("child did not install SIGTERM trap")
		}
		time.Sleep(10 * time.Millisecond)
	}

	vm := &store.VM{ID: testVMID, Name: "stubborn"}
	m.mu.Lock()
	m.runtimes[vm.ID] = &Runtime{State: StateRunning, PID: cmd.Process.Pid, Paths: nil}
	m.mu.Unlock()

	start := time.Now()
	if err := m.Stop(context.Background(), vm, true, time.Second); err != nil {
		t.Fatalf("stop: %v", err)
	}
	if elapsed := time.Since(start); elapsed < 4*time.Second {
		t.Fatalf("expected SIGTERM timeout before SIGKILL, elapsed=%s", elapsed)
	}
	view := m.Runtime(vm.ID)
	if view.State != StateStopped || view.PID != 0 {
		t.Fatalf("runtime after stop = %+v", view)
	}
}

// TestManagerReconcileFillsBridgeMAC pins the adoption wiring: a reconciled
// bridged VM carries its normalized MAC so the ARP fallback can locate its IP.
func TestManagerReconcileFillsBridgeMAC(t *testing.T) {
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	const id = "C0C0C0C0-1212-4212-8212-C0C0C0C0C0C0"
	vm := &store.VM{
		ID:        id,
		Name:      "reconcile-bridge",
		Source:    store.SourceNew,
		MemoryMB:  2048,
		CPUs:      2,
		CPUModel:  "host",
		Accel:     "hvf",
		Firmware:  store.FirmwareUEFI,
		Input:     store.InputVirtIO,
		Display:   store.Display{XRes: 1280, YRes: 800, Hardware: "virtio-gpu-pci"},
		Network:   &store.Network{Mode: "bridged", Hardware: "virtio-net-pci", MAC: "00:0c:29:4e:4e:f0"},
		CreatedAt: time.Now(),
		UpdatedAt: time.Now(),
	}
	if err := st.Create(vm); err != nil {
		t.Fatalf("create: %v", err)
	}

	fakeQEMU := filepath.Join(t.TempDir(), "qemu-system-aarch64")
	script := "#!/bin/sh\nwhile true; do sleep 1; done\n"
	if err := os.WriteFile(fakeQEMU, []byte(script), 0o700); err != nil {
		t.Fatalf("write fake qemu: %v", err)
	}
	cmd := exec.Command(fakeQEMU, "-uuid", id)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start fake qemu: %v", err)
	}
	defer func() {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
	}()

	cfg := config.Config{
		StateDir: t.TempDir(),
		QEMUBin:  fakeQEMU,
		Ps:       "/bin/ps",
		Lsof:     "/usr/sbin/lsof",
	}
	if err := os.MkdirAll(cfg.RunDir(id), 0o700); err != nil {
		t.Fatalf("mkdir run dir: %v", err)
	}
	if err := os.WriteFile(cfg.PIDFile(id), []byte(fmt.Sprintf("%d\n", cmd.Process.Pid)), 0o600); err != nil {
		t.Fatalf("write pid file: %v", err)
	}

	m := NewManager(cfg, st)
	defer m.Shutdown()
	if err := m.Reconcile(context.Background()); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	m.mu.Lock()
	rt := m.runtimes[id]
	m.mu.Unlock()
	if rt == nil || !rt.Adopted || rt.BridgeMAC != "00:0C:29:4E:4E:F0" {
		t.Fatalf("reconciled runtime = %+v, want adopted with BridgeMAC 00:0C:29:4E:4E:F0", rt)
	}
}

func TestManagerCommandMatches(t *testing.T) {
	cfg := config.Config{
		StateDir: t.TempDir(),
		QEMUBin:  "/opt/homebrew/bin/qemu-system-aarch64",
		Ps:       "/bin/ps",
	}
	m := NewManager(cfg, nil)
	defer m.Shutdown()
	ctx := context.Background()

	foreign := exec.Command("/bin/sleep", "10")
	if err := foreign.Start(); err != nil {
		t.Fatalf("start foreign: %v", err)
	}
	if m.commandMatches(ctx, foreign.Process.Pid, &store.VM{ID: testVMID}) {
		t.Fatalf("foreign process must not be adopted")
	}
	_ = foreign.Process.Kill()
	_, _ = foreign.Process.Wait()

	// A process whose command line looks like our QEMU must be accepted.
	script := filepath.Join(t.TempDir(), "qemu-system-aarch64")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nwhile true; do sleep 1; done\n"), 0o700); err != nil {
		t.Fatalf("write fake qemu: %v", err)
	}
	fake := exec.Command(script, "-uuid", testVMID)
	fake.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := fake.Start(); err != nil {
		t.Fatalf("start fake qemu: %v", err)
	}
	defer func() {
		_ = syscall.Kill(-fake.Process.Pid, syscall.SIGKILL)
		_, _ = fake.Process.Wait()
	}()
	if !m.commandMatches(ctx, fake.Process.Pid, &store.VM{ID: testVMID}) {
		t.Fatalf("fake qemu command line not recognised")
	}
}
