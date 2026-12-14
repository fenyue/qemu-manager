package qemu

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"
)

// A QMP socket path that was unlinked while QEMU still holds it can never be
// reattached, so cleanupRuntimeFiles must leave it alone even when it believes
// the process is gone.
func TestCleanupRuntimeFilesKeepsQMPSocket(t *testing.T) {
	cfg := testConfig(t)
	if err := cfg.EnsureQMPDir(); err != nil {
		t.Fatalf("ensure QMP dir: %v", err)
	}
	const id = "cleanup-test-stale"
	sock := cfg.QMPSocket(id)
	if err := os.WriteFile(sock, nil, 0o600); err != nil {
		t.Fatalf("write socket placeholder: %v", err)
	}
	defer os.Remove(sock)

	pidPath := cfg.PIDFile(id)
	if err := os.MkdirAll(filepath.Dir(pidPath), 0o700); err != nil {
		t.Fatalf("create run dir: %v", err)
	}
	// An unparsable pidfile stands in for a process that is already gone.
	if err := os.WriteFile(pidPath, []byte("0\n"), 0o600); err != nil {
		t.Fatalf("write pidfile: %v", err)
	}

	cleanupRuntimeFiles(cfg, id)

	if _, err := os.Stat(pidPath); !os.IsNotExist(err) {
		t.Fatalf("pidfile of a dead process should be removed, stat err = %v", err)
	}
	if _, err := os.Stat(sock); err != nil {
		t.Fatalf("QMP socket must survive cleanup: %v", err)
	}
}

func TestCleanupRuntimeFilesKeepsPidfileForLiveProcess(t *testing.T) {
	cfg := testConfig(t)
	const id = "cleanup-test-live"
	pidPath := cfg.PIDFile(id)
	if err := os.MkdirAll(filepath.Dir(pidPath), 0o700); err != nil {
		t.Fatalf("create run dir: %v", err)
	}
	if err := os.WriteFile(pidPath, []byte(strconv.Itoa(os.Getpid())+"\n"), 0o600); err != nil {
		t.Fatalf("write pidfile: %v", err)
	}

	cleanupRuntimeFiles(cfg, id)

	// Keeping the pidfile of a live QEMU is what lets a restarted manager adopt
	// an already running VM instead of treating it as orphaned.
	if _, err := os.Stat(pidPath); err != nil {
		t.Fatalf("pidfile of a live process must survive cleanup: %v", err)
	}
}
