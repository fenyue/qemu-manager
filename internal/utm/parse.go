package utm

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"qemu-manager/internal/qmerr"
)

// PlutilBinary is the system plist converter. It is only read.
const PlutilBinary = "/usr/bin/plutil"

// ParseBundle converts <bundle>/config.plist to JSON with plutil and parses it.
// The bundle is never written. The plist bytes are read by us and fed to plutil
// on stdin: when the manager runs as a LaunchAgent, a plutil child opening a
// bundle on an external volume can block on TCC until the timeout fires, while
// the manager itself reads the same path fine. Reading the bytes here keeps
// plutil's JSON output byte-identical (and therefore ConfigSHA256 stable).
func ParseBundle(ctx context.Context, bundlePath string) (*Bundle, error) {
	abs, err := filepath.Abs(bundlePath)
	if err != nil {
		return nil, fmt.Errorf("resolve bundle path: %w", err)
	}
	configPath := filepath.Join(abs, "config.plist")
	raw, err := os.ReadFile(configPath)
	if err != nil {
		msg := fmt.Sprintf("UTM 配置读取失败：%s", configPath)
		if os.IsNotExist(err) {
			msg = fmt.Sprintf("UTM 配置不存在：%s", configPath)
		}
		return nil, qmerr.Wrap("utm_parse_error", 500, msg, err).WithDetail("path", abs)
	}

	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, PlutilBinary, "-convert", "json", "-o", "-", "-")
	cmd.Stdin = bytes.NewReader(raw)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		if ctx.Err() != nil {
			return nil, qmerr.Wrap("utm_parse_error", 500, "plutil 解析超时", ctx.Err()).
				WithDetail("path", abs)
		}
		detail := tailText(stderr.String(), 2000)
		if detail == "" {
			detail = err.Error()
		}
		return nil, qmerr.Wrap("utm_parse_error", 500,
			fmt.Sprintf("plutil 解析失败：%s", detail), err).WithDetail("path", abs)
	}
	return ParseConfigJSON(out, abs)
}

// ParseConfigJSON parses an already converted config.plist (unit-test entry; no
// external command is executed).
func ParseConfigJSON(data []byte, bundlePath string) (*Bundle, error) {
	abs, err := filepath.Abs(bundlePath)
	if err != nil {
		return nil, fmt.Errorf("resolve bundle path: %w", err)
	}
	var cfg plistConfig
	dec := json.NewDecoder(bytes.NewReader(data))
	if err := dec.Decode(&cfg); err != nil {
		return nil, qmerr.Wrap("utm_parse_error", 500,
			fmt.Sprintf("UTM config JSON 无法解析：%v", err), err).WithDetail("path", abs)
	}
	sum := sha256.Sum256(data)
	return &Bundle{
		Path:         abs,
		ConfigPath:   filepath.Join(abs, "config.plist"),
		DataDir:      filepath.Join(abs, "Data"),
		Config:       cfg,
		ConfigSHA256: hex.EncodeToString(sum[:]),
	}, nil
}

func tailText(s string, max int) string {
	s = strings.TrimSpace(s)
	if len(s) <= max {
		return s
	}
	return s[len(s)-max:]
}
