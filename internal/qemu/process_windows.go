//go:build windows

package qemu

import (
	"os"
	"os/exec"
	"syscall"
)

const (
	processQueryLimitedInformation = 0x1000
	stillActive                    = 259 // STATUS_PENDING
)

// exitSignalName is a no-op on Windows: QEMU is stopped with TerminateProcess,
// which reports an exit code instead of a signal, so there is no name to show.
func exitSignalName(err error) string { return "" }

// configureProcess creates QEMU in a new process group and hides the console
// window when the manager is launched from Explorer.
func configureProcess(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CreationFlags: syscall.CREATE_NEW_PROCESS_GROUP,
		HideWindow:    true,
	}
}

// signalPID terminates the QEMU process. Windows has no SIGTERM equivalent for
// a GUI-less process, so both TERM and KILL map to TerminateProcess; graceful
// shutdown goes through QMP system_powerdown before this is called.
func signalPID(pid int, sig syscall.Signal) error {
	if pid <= 0 {
		return nil
	}
	p, err := os.FindProcess(pid)
	if err != nil {
		return err
	}
	return p.Kill()
}

func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	h, err := syscall.OpenProcess(processQueryLimitedInformation, false, uint32(pid))
	if err != nil {
		return false
	}
	defer syscall.CloseHandle(h)
	var code uint32
	if err := syscall.GetExitCodeProcess(h, &code); err != nil {
		return false
	}
	return code == stillActive
}
