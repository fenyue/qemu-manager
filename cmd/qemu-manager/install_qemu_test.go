package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestSelectHostBinaries pins the size guard: only the host emulator and
// qemu-img are copied, never every qemu-system-* from the source prefix.
func TestSelectHostBinaries(t *testing.T) {
	names := []string{
		"qemu-system-aarch64", "qemu-system-x86_64", "qemu-system-i386",
		"qemu-system-arm", "qemu-system-riscv64",
		"qemu-img", "qemu-io", "qemu-nbd",
	}
	got := selectHostBinaries(names)
	if len(got) != 2 {
		t.Fatalf("selectHostBinaries = %v, want exactly 2 entries", got)
	}
	want := map[string]bool{hostQEMUSystemName(): true, "qemu-img": true}
	for _, name := range got {
		if !want[name] {
			t.Fatalf("unexpected binary %q in %v", name, got)
		}
	}

	// Windows sources carry the .exe suffix; the base name is what matters.
	exe := []string{hostQEMUSystemName() + ".exe", "qemu-img.exe", "qemu-system-arm.exe"}
	got = selectHostBinaries(exe)
	if len(got) != 2 {
		t.Fatalf("selectHostBinaries(.exe) = %v, want 2 entries", got)
	}
}

// TestStageInstallKeepsDestinationWhenVerifyFails pins the --from/--url
// guarantee: a tree that copies but fails the post-copy self-check (only
// qemu-img, wrong architecture) must not destroy the existing qemu/.
func TestStageInstallKeepsDestinationWhenVerifyFails(t *testing.T) {
	dest := filepath.Join(t.TempDir(), "qemu")
	if err := os.MkdirAll(dest, 0o755); err != nil {
		t.Fatalf("mkdir dest: %v", err)
	}
	sentinel := filepath.Join(dest, "sentinel.txt")
	if err := os.WriteFile(sentinel, []byte("keep"), 0o644); err != nil {
		t.Fatalf("write sentinel: %v", err)
	}
	err := stageInstall(dest, func(staging string) error {
		// Same order as installAndVerifyPrefix: copy, then self-check.
		_, verifyErr := verifyInstalledQEMU(staging)
		return verifyErr
	})
	if err == nil {
		t.Fatal("stageInstall must report the failed self-check")
	}
	if _, statErr := os.Stat(sentinel); statErr != nil {
		t.Fatalf("failed install destroyed the old destination: %v", statErr)
	}
}

func TestStageInstallReplacesDestination(t *testing.T) {
	parent := t.TempDir()
	dest := filepath.Join(parent, "qemu")
	if err := os.MkdirAll(dest, 0o755); err != nil {
		t.Fatalf("mkdir dest: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dest, "old.txt"), []byte("old"), 0o644); err != nil {
		t.Fatalf("write old: %v", err)
	}
	err := stageInstall(dest, func(staging string) error {
		return os.WriteFile(filepath.Join(staging, "new.txt"), []byte("new"), 0o644)
	})
	if err != nil {
		t.Fatalf("stageInstall: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dest, "new.txt")); err != nil {
		t.Fatalf("new tree missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dest, "old.txt")); !os.IsNotExist(err) {
		t.Fatalf("old tree still present: %v", err)
	}
	entries, err := os.ReadDir(parent)
	if err != nil {
		t.Fatalf("read parent: %v", err)
	}
	for _, entry := range entries {
		if strings.Contains(entry.Name(), ".old") {
			t.Fatalf("leftover backup %q", entry.Name())
		}
	}
}

func TestIsHomebrewPlaceholder(t *testing.T) {
	cases := []struct {
		dep  string
		want bool
	}{
		{"@@HOMEBREW_PREFIX@@/opt/capstone/lib/libcapstone.5.dylib", true},
		{"@@HOMEBREW_CELLAR@@/qemu/10.2.2/lib/libqemu.dylib", true},
		{"@loader_path/../lib/libcapstone.5.dylib", false},
		{"/opt/homebrew/opt/capstone/lib/libcapstone.5.dylib", false},
	}
	for _, c := range cases {
		if got := isHomebrewPlaceholder(c.dep); got != c.want {
			t.Fatalf("isHomebrewPlaceholder(%q) = %v, want %v", c.dep, got, c.want)
		}
	}
}

func TestFindQEMUPrefix(t *testing.T) {
	bin := hostQEMUFileName()

	// Homebrew bottle layout: qemu/<version>/bin/<binary>.
	bottle := t.TempDir()
	prefix := filepath.Join(bottle, "qemu", "10.2.2")
	if err := os.MkdirAll(filepath.Join(prefix, "bin"), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(prefix, "bin", bin), []byte("bin"), 0o755); err != nil {
		t.Fatalf("write: %v", err)
	}
	got, err := findQEMUPrefix(bottle)
	if err != nil {
		t.Fatalf("findQEMUPrefix: %v", err)
	}
	if got != prefix {
		t.Fatalf("findQEMUPrefix = %q, want %q", got, prefix)
	}

	// Plain archive layout: the binary sits at the prefix root.
	plain := t.TempDir()
	if err := os.WriteFile(filepath.Join(plain, bin), []byte("bin"), 0o755); err != nil {
		t.Fatalf("write: %v", err)
	}
	got, err = findQEMUPrefix(plain)
	if err != nil {
		t.Fatalf("findQEMUPrefix(plain): %v", err)
	}
	if got != plain {
		t.Fatalf("findQEMUPrefix(plain) = %q, want %q", got, plain)
	}

	if _, err := findQEMUPrefix(t.TempDir()); err == nil {
		t.Fatal("an archive without QEMU binaries must be rejected")
	}
}
