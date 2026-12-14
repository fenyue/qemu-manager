package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestConfigFilePrecedence(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	body := `{
	  "listen": "127.0.0.1:9999",
	  "state_dir": "state",
	  "vms_dir": "vms",
	  "utm_root": "utm",
	  "iso_dirs": ["isos"],
	  "drivers_dir": "drivers",
	  "stop_grace": "20s"
	}`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, err := Load([]string{"--config", path})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.EffectiveListen() != "127.0.0.1:9999" {
		t.Fatalf("listen = %q", cfg.EffectiveListen())
	}
	if cfg.StateDir != filepath.Join(dir, "state") || cfg.VMsDir != filepath.Join(dir, "vms") {
		t.Fatalf("relative dirs not resolved: %q %q", cfg.StateDir, cfg.VMsDir)
	}
	if cfg.UTMRoot != filepath.Join(dir, "utm") || cfg.DriversDir != filepath.Join(dir, "drivers") {
		t.Fatalf("relative dirs not resolved: %q %q", cfg.UTMRoot, cfg.DriversDir)
	}
	if len(cfg.ISODirs) != 1 || cfg.ISODirs[0] != filepath.Join(dir, "isos") {
		t.Fatalf("iso dirs = %v", cfg.ISODirs)
	}
	if cfg.StopGrace != 20*time.Second {
		t.Fatalf("stop grace = %s", cfg.StopGrace)
	}

	cfg, err = Load([]string{"--config", path, "--listen", "127.0.0.1:10000"})
	if err != nil {
		t.Fatalf("Load with flag: %v", err)
	}
	if cfg.EffectiveListen() != "127.0.0.1:10000" {
		t.Fatalf("flag should win: %q", cfg.EffectiveListen())
	}

	t.Setenv("QM_LISTEN", "127.0.0.1:9998")
	cfg, err = Load([]string{"--config", path})
	if err != nil {
		t.Fatalf("Load with env: %v", err)
	}
	if cfg.EffectiveListen() != "127.0.0.1:9998" {
		t.Fatalf("env should win over file: %q", cfg.EffectiveListen())
	}
}

func TestConfigFileExpandsTilde(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		t.Skip("no home directory")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	body := `{"vms_dir": "~/QemuManager/vms", "iso_dirs": ["~/isos"]}`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load([]string{"--config", path})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if want := filepath.Join(home, "QemuManager", "vms"); cfg.VMsDir != want {
		t.Fatalf("vms_dir = %q, want %q", cfg.VMsDir, want)
	}
	if len(cfg.ISODirs) == 0 || cfg.ISODirs[0] != filepath.Join(home, "isos") {
		t.Fatalf("iso_dirs = %v", cfg.ISODirs)
	}
}

func TestResolveExecutablePrefersPortable(t *testing.T) {
	base := t.TempDir()
	binDir := filepath.Join(base, "qemu", "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	name := exeName("qemu-system-aarch64")
	portable := filepath.Join(binDir, name)
	if err := os.WriteFile(portable, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got := resolveExecutable("qemu-system-aarch64", base, nil); got != portable {
		t.Fatalf("resolveExecutable = %q, want %q", got, portable)
	}
}
