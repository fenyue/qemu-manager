package app

import (
	"context"
	"io"
	"os"
	"strings"

	"qemu-manager/internal/qmerr"
)

// logWindowBytes bounds how much of qemu.log is read per request. A multi-GB
// log stays cheap because only the tail window is loaded.
const logWindowBytes = 256 * 1024

// Logs returns the tail of the VM's QEMU log. Paths are fixed by config; a
// missing file yields an empty list rather than an error.
func (s *Service) Logs(ctx context.Context, id string, tail int) (LogResult, error) {
	if err := ctx.Err(); err != nil {
		return LogResult{}, qmerr.Wrap("internal", 500, "请求已取消", err)
	}
	if _, err := s.get(id); err != nil {
		return LogResult{}, err
	}
	if tail <= 0 {
		tail = s.cfg.LogTailDefault
	}
	if tail <= 0 {
		tail = 200
	}
	max := s.cfg.LogTailMax
	if max <= 0 {
		max = 2000
	}
	if tail > max {
		return LogResult{}, qmerr.New("log_tail_too_large", 400,
			"日志行数超过上限").WithDetail("max", max)
	}

	path := s.cfg.LogPath(id)
	lines, truncated, size, err := readTail(path, logWindowBytes, tail)
	if err != nil {
		return LogResult{}, qmerr.Wrap("internal", 500, "读取 QEMU 日志失败", err).
			WithDetail("path", path)
	}
	return LogResult{Path: path, Lines: lines, Truncated: truncated, SizeBytes: size}, nil
}

func readTail(path string, windowBytes, maxLines int) ([]string, bool, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return []string{}, false, 0, nil
		}
		return nil, false, 0, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, false, 0, err
	}
	size := st.Size()
	if size == 0 {
		return []string{}, false, 0, nil
	}
	start := int64(0)
	if size > int64(windowBytes) {
		start = size - int64(windowBytes)
	}
	buf := make([]byte, size-start)
	if _, err := f.ReadAt(buf, start); err != nil && err != io.EOF {
		return nil, false, size, err
	}
	text := strings.TrimSuffix(string(buf), "\n")
	lines := []string{}
	if text != "" {
		lines = strings.Split(text, "\n")
	}
	truncated := start > 0
	if len(lines) > maxLines {
		lines = lines[len(lines)-maxLines:]
		truncated = true
	}
	return lines, truncated, size, nil
}
