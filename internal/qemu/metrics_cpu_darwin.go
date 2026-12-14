//go:build darwin

package qemu

import (
	"context"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// processCPUTime returns the cumulative user+system CPU time of pid as printed
// by ps' TIME column. ps' %cpu column is a decaying average, so the sampler
// differentiates this cumulative value instead of reading pcpu.
func processCPUTime(ctx context.Context, psPath string, pid int) (time.Duration, error) {
	if pid <= 0 {
		return 0, fmt.Errorf("无效进程号 %d", pid)
	}
	if psPath == "" {
		return 0, fmt.Errorf("ps 路径为空")
	}
	out, err := exec.CommandContext(ctx, psPath, "-o", "time=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		return 0, fmt.Errorf("读取进程 %d 的 CPU 时间：%w", pid, err)
	}
	return parsePsCPUTime(string(out))
}

// parsePsCPUTime parses ps' TIME format "minutes:seconds.centiseconds" as
// printed on macOS (for example "0:00.12" or "111:52.05"). Minutes may exceed
// two digits; ps does not emit an hours field.
func parsePsCPUTime(text string) (time.Duration, error) {
	s := strings.TrimSpace(text)
	if s == "" {
		return 0, fmt.Errorf("ps 输出为空")
	}
	parts := strings.Split(s, ":")
	if len(parts) != 2 {
		return 0, fmt.Errorf("无法解析 ps 时间 %q", s)
	}
	minutes, err := parsePsUint(parts[0])
	if err != nil {
		return 0, fmt.Errorf("无法解析 ps 时间 %q 的分钟", s)
	}
	secParts := strings.Split(parts[1], ".")
	if len(secParts) != 2 {
		return 0, fmt.Errorf("无法解析 ps 时间 %q 的秒", s)
	}
	seconds, err := parsePsUint(secParts[0])
	if err != nil || seconds > 59 {
		return 0, fmt.Errorf("无法解析 ps 时间 %q 的秒", s)
	}
	centis, err := parsePsUint(secParts[1])
	if err != nil || len(secParts[1]) > 2 || len(secParts[1]) == 0 || centis > 99 {
		return 0, fmt.Errorf("无法解析 ps 时间 %q 的百分秒", s)
	}
	// "5" means 50 centiseconds, not 5.
	if len(secParts[1]) == 1 {
		centis *= 10
	}
	return time.Duration(minutes)*time.Minute +
		time.Duration(seconds)*time.Second +
		time.Duration(centis)*10*time.Millisecond, nil
}

func parsePsUint(s string) (int64, error) {
	if s == "" {
		return 0, fmt.Errorf("empty")
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, fmt.Errorf("not a non-negative integer")
		}
	}
	return strconv.ParseInt(s, 10, 64)
}
