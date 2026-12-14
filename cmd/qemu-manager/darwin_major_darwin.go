//go:build darwin

package main

import (
	"strconv"
	"strings"
	"syscall"
)

// darwinMajor returns the Darwin kernel major version (25 for macOS 26, 24 for
// macOS 15, 23 for macOS 14). It selects the Homebrew bottle tag; 0 means
// "unknown", which qemudist.PinFor treats as unmatched so the caller falls back
// to the system QEMU instead of downloading a bottle the host cannot run.
func darwinMajor() int {
	release, err := syscall.Sysctl("kern.osrelease")
	if err != nil {
		return 0
	}
	major, _, _ := strings.Cut(strings.TrimSpace(release), ".")
	n, err := strconv.Atoi(major)
	if err != nil {
		return 0
	}
	return n
}
