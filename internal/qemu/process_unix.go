//go:build !windows

package qemu

import (
	"os/exec"
	"syscall"
)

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
