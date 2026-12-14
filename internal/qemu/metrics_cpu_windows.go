//go:build windows

package qemu

import (
	"context"
	"fmt"
	"syscall"
	"time"
)

// processCPUTime returns the cumulative user+system CPU time of pid through
// GetProcessTimes. This source comes from Windows API documentation only: it
// has not been verified on a real Windows host. Any failure is reported as an
// error so the sampler publishes "unknown" rather than zero.
func processCPUTime(ctx context.Context, psPath string, pid int) (time.Duration, error) {
	_ = ctx
	_ = psPath
	if pid <= 0 {
		return 0, fmt.Errorf("无效进程号 %d", pid)
	}
	h, err := syscall.OpenProcess(processQueryLimitedInformation, false, uint32(pid))
	if err != nil {
		return 0, fmt.Errorf("打开进程 %d：%w", pid, err)
	}
	defer syscall.CloseHandle(h)

	var creation, exit, kernel, user syscall.Filetime
	if err := syscall.GetProcessTimes(h, &creation, &exit, &kernel, &user); err != nil {
		return 0, fmt.Errorf("读取进程 %d 的 CPU 时间：%w", pid, err)
	}
	return time.Duration(kernel.Nanoseconds()) + time.Duration(user.Nanoseconds()), nil
}
