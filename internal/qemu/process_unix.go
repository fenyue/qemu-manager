//go:build !windows

package qemu

import (
	"errors"
	"os/exec"
	"syscall"
)

// exitSignalName returns the terminating signal's name when cmd.Wait reported
// a signalled child, else "". macOS reports the HVF guard violation as
// SIGKILL/SIGBUS, so the name is what the UI needs to explain the crash.
func exitSignalName(err error) string {
	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		return ""
	}
	status, ok := ee.Sys().(syscall.WaitStatus)
	if !ok || !status.Signaled() {
		return ""
	}
	// Signal.String() gives "killed"/"bus error", which users cannot grep for
	// in README or DiagnosticReports. Report the conventional SIG* names.
	switch sig := status.Signal(); sig {
	case syscall.SIGKILL:
		return "SIGKILL"
	case syscall.SIGBUS:
		return "SIGBUS"
	case syscall.SIGSEGV:
		return "SIGSEGV"
	case syscall.SIGABRT:
		return "SIGABRT"
	case syscall.SIGTERM:
		return "SIGTERM"
	case syscall.SIGINT:
		return "SIGINT"
	default:
		return sig.String()
	}
}

// configureProcess puts QEMU in its own process group so a manager exit does
// not signal the VM and stop can address the whole group.
func configureProcess(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

// signalPID sends sig to the process group when QEMU is the group leader, else
// to the PID. ESRCH is treated as already gone.
func signalPID(pid int, sig syscall.Signal) error {
	if pid <= 0 {
		return nil
	}
	if pgid, err := syscall.Getpgid(pid); err == nil && pgid == pid {
		if err := syscall.Kill(-pid, sig); err != nil && err != syscall.ESRCH {
			return err
		}
		return nil
	}
	if err := syscall.Kill(pid, sig); err != nil && err != syscall.ESRCH {
		return err
	}
	return nil
}

func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	if err == nil {
		return true
	}
	return err == syscall.EPERM
}
