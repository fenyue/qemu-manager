//go:build !windows

package config

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// QMPDir is /tmp/qm-<uid>; the short path keeps unix sockets below the 104-byte
// sun_path limit on macOS.
func (c Config) QMPDir() string {
	return filepath.Join("/tmp", fmt.Sprintf("qm-%d", os.Getuid()))
}

// verifyQMPOwner rejects a pre-created QMP directory owned by another user.
// /tmp is world-writable, so ownership must be checked rather than trusted.
func verifyQMPOwner(st os.FileInfo) error {
	if sys, ok := st.Sys().(*syscall.Stat_t); ok && int(sys.Uid) != os.Getuid() {
		return fmt.Errorf("QMP directory is owned by uid %d, want %d", sys.Uid, os.Getuid())
	}
	return nil
}
