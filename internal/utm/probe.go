package utm

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"time"
)

// QemuImgProber runs "qemu-img info -U --output=json". -U is mandatory: UTM may
// hold a write lock on a running VM's images.
type QemuImgProber struct {
	Binary  string
	Timeout time.Duration
}

// NewQemuImgProber returns a prober using the configured qemu-img path.
func NewQemuImgProber(binary string) *QemuImgProber {
	return &QemuImgProber{Binary: binary, Timeout: 10 * time.Second}
}

type qemuImgInfo struct {
	Format      string `json:"format"`
	VirtualSize int64  `json:"virtual-size"`
	ActualSize  int64  `json:"actual-size"`
	Snapshots   []struct {
		Name string `json:"name"`
	} `json:"snapshots"`
}

// Info implements Prober.
func (p *QemuImgProber) Info(ctx context.Context, path string) (ImageInfo, error) {
	if p == nil || p.Binary == "" {
		return ImageInfo{}, fmt.Errorf("qemu-img path is not configured")
	}
	timeout := p.Timeout
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, p.Binary, "info", "-U", "--output=json", "--", path)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		if ctx.Err() != nil {
			return ImageInfo{}, fmt.Errorf("qemu-img info %s timed out: %w", path, ctx.Err())
		}
		return ImageInfo{}, fmt.Errorf("qemu-img info %s: %v: %s", path, err, tailText(stderr.String(), 500))
	}
	var raw qemuImgInfo
	if err := json.Unmarshal(out, &raw); err != nil {
		return ImageInfo{}, fmt.Errorf("parse qemu-img info %s: %w", path, err)
	}
	info := ImageInfo{
		Format:      raw.Format,
		VirtualSize: raw.VirtualSize,
		ActualSize:  raw.ActualSize,
	}
	for _, snap := range raw.Snapshots {
		if snap.Name != "" {
			info.Snapshots = append(info.Snapshots, snap.Name)
		}
	}
	return info, nil
}
