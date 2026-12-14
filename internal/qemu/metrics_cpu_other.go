//go:build !darwin && !linux && !windows

package qemu

import (
	"context"
	"fmt"
	"time"
)

// processCPUTime is unavailable on this platform; metrics stay unknown.
func processCPUTime(ctx context.Context, psPath string, pid int) (time.Duration, error) {
	_ = ctx
	_ = psPath
	_ = pid
	return 0, fmt.Errorf("当前平台不支持读取进程累计 CPU 时间")
}
