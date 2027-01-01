package config

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestFileUsable(t *testing.T) {
	dir := t.TempDir()
	rw := filepath.Join(dir, "rw")
	if err := os.WriteFile(rw, []byte("x"), 0600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	if !fileUsable(rw) {
		t.Fatalf("fileUsable(%q) = false, want true", rw)
	}
	missing := filepath.Join(dir, "missing")
	if fileUsable(missing) {
		t.Fatalf("fileUsable(%q) = true, want false", missing)
	}
	if fileUsable(dir) {
		t.Fatalf("fileUsable(%q) = true for a directory, want false", dir)
	}
}

func TestDarwinDefaultsStayUnderHome(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("darwin-only path defaults")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatalf("home dir: %v", err)
	}
	cfg, err := platformDefaults()
	if err != nil {
		t.Fatalf("platformDefaults: %v", err)
	}
	paths := append([]string{cfg.StateDir, cfg.VMsDir}, cfg.ISODirs...)
	for _, p := range paths {
		if strings.Contains(p, "/Volumes/data") {
			t.Fatalf("default path %q leaks developer volume path", p)
		}
		if p != filepath.Clean(p) || !filepath.IsAbs(p) {
			t.Fatalf("default path %q is not a clean absolute path", p)
		}
		if !strings.HasPrefix(p, home+string(filepath.Separator)) {
			t.Fatalf("default path %q is outside home %q", p, home)
		}
	}
}
