package main

import (
	"errors"
	"path/filepath"
	"testing"
)

func TestQemuVersionLineMissingBinary(t *testing.T) {
	if _, err := qemuVersionLine(filepath.Join(t.TempDir(), "missing-qemu")); err == nil {
		t.Fatal("qemuVersionLine should return an error for a missing binary")
	}
}

func TestQemuVersionMismatch(t *testing.T) {
	cases := []struct {
		name     string
		version  string
		probeErr error
		want     bool
	}{
		{"pinned version", "QEMU emulator version 10.2.2", nil, false},
		{"different version", "QEMU emulator version 11.1.0", nil, true},
		{"probe failed", "版本未知", errors.New("timeout"), false},
		{"probe failed empty", "", errors.New("exec failed"), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := qemuVersionMismatch(tc.version, tc.probeErr); got != tc.want {
				t.Fatalf("qemuVersionMismatch(%q, %v) = %v, want %v", tc.version, tc.probeErr, got, tc.want)
			}
		})
	}
}
