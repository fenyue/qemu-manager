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
