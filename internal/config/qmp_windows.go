//go:build windows

package config

import (
	"os"
	"path/filepath"
)

// QMPDir is only a scratch directory on Windows: QEMU does not support unix
// sockets there, so QMP uses a loopback TCP port instead.
func (c Config) QMPDir() string {
	return filepath.Join(os.TempDir(), "qm")
}

func verifyQMPOwner(os.FileInfo) error { return nil }
