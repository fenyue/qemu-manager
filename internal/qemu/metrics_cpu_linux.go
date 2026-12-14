//go:build linux

package qemu

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// linuxClockTicks is USER_HZ, the unit of utime/stime in /proc/<pid>/stat.
// Without cgo there is no sysconf(_SC_CLK_TCK), so this follows the kernel's
// exported USER_HZ (100 on all mainstream architectures). The value comes from
// documentation only: this source has not been verified against a real Linux
// host, and a host with a different USER_HZ would scale CPU percentages.
const linuxClockTicks = 100

// processCPUTime returns the cumulative user+system CPU time of pid from
// /proc/<pid>/stat fields 14 and 15. Any read or parse failure is reported as
// an error; the sampler then publishes "unknown" instead of a wrong number.
func processCPUTime(ctx context.Context, psPath string, pid int) (time.Duration, error) {
	_ = ctx
	_ = psPath
	if pid <= 0 {
		return 0, fmt.Errorf("无效进程号 %d", pid)
	}
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return 0, fmt.Errorf("读取 /proc/%d/stat：%w", pid, err)
	}
	utime, stime, err := parseProcStatCPU(data)
	if err != nil {
		return 0, fmt.Errorf("解析 /proc/%d/stat：%w", pid, err)
	}
	return time.Duration((utime + stime) * (int64(time.Second) / linuxClockTicks)), nil
}

// parseProcStatCPU extracts fields 14 and 15 (utime, stime) of proc stat.
// Field 2 (comm) is parenthesised and may itself contain spaces or ')', so the
// fixed-width prefix ends at the LAST ')'. After it, the first field is stat
// field 3 (state), which puts utime and stime at offsets 11 and 12.
func parseProcStatCPU(data []byte) (int64, int64, error) {
	text := string(data)
	end := strings.LastIndexByte(text, ')')
	if end < 0 || end+1 >= len(text) {
		return 0, 0, fmt.Errorf("缺少命令名结束符")
	}
	fields := strings.Fields(text[end+1:])
	const utimeIndex, stimeIndex = 11, 12
	if len(fields) <= stimeIndex {
		return 0, 0, fmt.Errorf("字段不足：%d", len(fields))
	}
	utime, err := strconv.ParseInt(fields[utimeIndex], 10, 64)
	if err != nil {
		return 0, 0, fmt.Errorf("utime 不是整数：%w", err)
	}
	stime, err := strconv.ParseInt(fields[stimeIndex], 10, 64)
	if err != nil {
		return 0, 0, fmt.Errorf("stime 不是整数：%w", err)
	}
	return utime, stime, nil
}
