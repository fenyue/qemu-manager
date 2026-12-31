package qemu

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"qemu-manager/internal/config"
)

// Exit is the result of a child QEMU process.
type Exit struct {
	Code int
	// Signal is the signal name when the child was killed (SIGKILL, SIGBUS,
	// ...); empty for a normal exit. Code is -1 in that case. Windows has no
	// signal concept, so Signal stays empty there.
	Signal string
	Err    error
	At     time.Time
}

// Process is a supervised QEMU child. The manager never daemonizes QEMU: it
// owns the child handle but runs it in its own process group so manager exit
// does not signal the VM.
type Process struct {
	PID     int
	LogPath string
	WaitCh  chan Exit
}

// Spawn starts argv with stdout/stderr appended to logPath and Setpgid=true.
func Spawn(cfg config.Config, argv []string, logPath string) (*Process, error) {
	if len(argv) == 0 || argv[0] == "" {
		return nil, fmt.Errorf("empty argv")
	}
	if err := os.MkdirAll(filepath.Dir(logPath), 0o700); err != nil {
		return nil, fmt.Errorf("create log dir: %w", err)
	}
	logFile, err := os.OpenFile(logPath, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open qemu log: %w", err)
	}
	if err := logFile.Chmod(0o600); err != nil {
		logFile.Close()
		return nil, fmt.Errorf("chmod qemu log: %w", err)
	}

	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	configureProcess(cmd)

	if err := cmd.Start(); err != nil {
		logFile.Close()
		return nil, fmt.Errorf("start qemu: %w", err)
	}
	// The child inherited the descriptor; the manager must not keep it open.
	if err := logFile.Close(); err != nil {
		_ = cmd.Process.Kill()
		return nil, fmt.Errorf("close qemu log parent handle: %w", err)
	}

	p := &Process{PID: cmd.Process.Pid, LogPath: logPath, WaitCh: make(chan Exit, 1)}
	go func() {
		err := cmd.Wait()
		code := 0
		signal := ""
		if err != nil {
			code = -1
			if ee, ok := err.(*exec.ExitError); ok {
				code = ee.ExitCode()
			}
			signal = exitSignalName(err)
		}
		p.WaitCh <- Exit{Code: code, Signal: signal, Err: err, At: time.Now()}
		close(p.WaitCh)
	}()
	return p, nil
}

// Signal sends sig to the process group when QEMU is the group leader, else to
// the PID. ESRCH is treated as already gone.
func (p *Process) Signal(sig syscall.Signal) error {
	return signalPID(p.PID, sig)
}

// Alive reports whether the pid still exists (zombies count as alive until
// reaped; the Wait goroutine handles that quickly).
func (p *Process) Alive() bool { return processAlive(p.PID) }

// WriteStartHeader appends a human-readable start banner before QEMU output.
func WriteStartHeader(logPath, vmID string, argv []string) error {
	if err := os.MkdirAll(filepath.Dir(logPath), 0o700); err != nil {
		return fmt.Errorf("create log dir: %w", err)
	}
	f, err := os.OpenFile(logPath, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return fmt.Errorf("open qemu log: %w", err)
	}
	defer f.Close()
	if err := f.Chmod(0o600); err != nil {
		return fmt.Errorf("chmod qemu log: %w", err)
	}
	header := fmt.Sprintf("=== qemu-manager start %s vm=%s ===\n%s\n",
		time.Now().Format(time.RFC3339), vmID, strings.Join(argv, " "))
	if _, err := f.WriteString(header); err != nil {
		return fmt.Errorf("write qemu log header: %w", err)
	}
	// No fsync: the header is diagnostic text on the VM start critical path and
	// does not need crash durability.
	return nil
}
