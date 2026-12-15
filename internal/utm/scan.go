package utm

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// ScanBundles walks root and returns every .utm directory containing a
// config.plist. Symlinks are not followed, nested bundles are not entered, and
// results are sorted by absolute path. maxDepth <= 0 means 6.
func ScanBundles(ctx context.Context, root string, maxDepth int) ([]*Bundle, error) {
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, fmt.Errorf("resolve UTM root: %w", err)
	}
	info, err := os.Stat(abs)
	if err != nil {
		return nil, fmt.Errorf("stat UTM root %s: %w", abs, err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("UTM root %s is not a directory", abs)
	}
	if maxDepth <= 0 {
		maxDepth = 6
	}

	seen := make(map[string]struct{})
	var bundles []*Bundle
	err = filepath.WalkDir(abs, func(path string, d os.DirEntry, walkErr error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if walkErr != nil {
			// One unreadable subtree must not discard bundles found elsewhere.
			// Skip directories we cannot read and ignore unreadable files.
			if d != nil && d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if !d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(abs, path)
		if err != nil {
			return err
		}
		depth := 0
		if rel != "." {
			depth = len(strings.Split(rel, string(os.PathSeparator)))
		}
		if depth > maxDepth {
			return filepath.SkipDir
		}
		if strings.HasSuffix(d.Name(), ".utm") {
			configPath := filepath.Join(path, "config.plist")
			if st, err := os.Stat(configPath); err == nil && st.Mode().IsRegular() {
				if _, ok := seen[path]; !ok {
					seen[path] = struct{}{}
					bundles = append(bundles, &Bundle{
						Path:       path,
						ConfigPath: configPath,
						DataDir:    filepath.Join(path, "Data"),
					})
				}
				return filepath.SkipDir
			}
		}
		if depth >= maxDepth {
			return filepath.SkipDir
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(bundles, func(i, j int) bool { return bundles[i].Path < bundles[j].Path })
	return bundles, nil
}

// Candidate builds the scan-table row without probing disk contents.
func (b *Bundle) Candidate() Candidate {
	c := &b.Config
	cand := Candidate{
		Path:         b.Path,
		Name:         strings.TrimSpace(c.Information.Name),
		UUID:         strings.ToUpper(strings.TrimSpace(c.Information.UUID)),
		Backend:      c.Backend,
		Architecture: c.System.Architecture,
		MemoryMB:     c.System.MemorySize,
		CPUs:         c.System.CPUCount,
		HasTPM:       c.QEMU.TPMDevice,
	}
	if cand.CPUs == 0 {
		cand.CPUs = 4
		cand.addWarning("CPUCount=0，导入时将归一为 4 vCPU")
	}
	if len(c.Network) > 0 {
		cand.NetworkMode = c.Network[0].Mode
	}
	if !strings.EqualFold(strings.TrimSpace(c.Backend), "QEMU") {
		cand.Error = fmt.Sprintf("unsupported backend %q (only QEMU is supported; Apple VZ is rejected)", c.Backend)
	}
	if !strings.EqualFold(strings.TrimSpace(c.System.Architecture), "aarch64") ||
		!strings.EqualFold(strings.TrimSpace(c.System.Target), "virt") {
		if cand.Error == "" {
			cand.Error = fmt.Sprintf("unsupported architecture %q/%q (need aarch64/virt)",
				c.System.Architecture, c.System.Target)
		}
	}
	if c.QEMU.TPMDevice {
		cand.addWarning(warnTPM)
	}
	if hw := firstDisplayHardware(c); hw != "" && hw != "virtio-gpu-pci" {
		cand.addWarning(fmt.Sprintf("%s：%s", warnGLDisplay, hw))
	}
	if !c.QEMU.Hypervisor {
		cand.addWarning("QEMU.Hypervisor=false，将使用 TCG 软件模拟（较慢）")
	}
	switch strings.ToLower(strings.TrimSpace(cand.NetworkMode)) {
	case "bridged":
		cand.addWarning("原网络模式 Bridged：导入后为桥接模式，启动前需安装并运行 socket_vmnet")
	case "shared":
		cand.addWarning("原网络模式 Shared 将映射为 user NAT")
	case "emulated":
		cand.addWarning("原网络模式 Emulated 本身即 user NAT")
	}
	if len(c.Network) > 1 {
		cand.addWarning("存在多块网卡，首版仅迁移第一块")
	}
	for _, d := range c.Drive {
		switch strings.ToLower(strings.TrimSpace(d.ImageType)) {
		case "linuxkernel":
			cand.DirectKernel = true
		case "disk", "cd":
			if strings.TrimSpace(d.ImageName) == "" {
				continue
			}
			cand.DiskCount++
			p, err := resolveImage(b.DataDir, d.ImageName)
			if err != nil {
				cand.addWarning(err.Error())
				continue
			}
			cand.DiskPaths = append(cand.DiskPaths, p)
			st, err := os.Stat(p)
			if err != nil {
				cand.addWarning(fmt.Sprintf("磁盘文件缺失：%s", p))
				continue
			}
			cand.DiskBytes += st.Size()
		}
	}
	return cand
}

func firstDisplayHardware(c *plistConfig) string {
	if len(c.Display) == 0 {
		return ""
	}
	return strings.TrimSpace(c.Display[0].Hardware)
}

func (c *Candidate) addWarning(w string) {
	if w == "" {
		return
	}
	for _, existing := range c.Warnings {
		if existing == w {
			return
		}
	}
	c.Warnings = append(c.Warnings, w)
}

// MarkDuplicates marks later candidates that share a UTM UUID or a disk path
// with an earlier one (kylin-v4_副本 style). It is intentionally independent of
// the store; app.Scan also checks already_imported.
func MarkDuplicates(cands []*Candidate) {
	byUUID := make(map[string]string)
	byDisk := make(map[string]string)
	for _, cand := range cands {
		if cand == nil {
			continue
		}
		if cand.UUID != "" {
			key := strings.ToUpper(cand.UUID)
			if first, ok := byUUID[key]; ok {
				if cand.DuplicateOf == "" {
					cand.DuplicateOf = first
				}
				cand.addWarning(fmt.Sprintf("与 %s 的 UTM UUID 相同", first))
			} else {
				byUUID[key] = cand.Path
			}
		}
		for _, disk := range cand.DiskPaths {
			key := strings.ToLower(filepath.Clean(disk))
			if first, ok := byDisk[key]; ok && first != cand.Path {
				if cand.DuplicateOf == "" {
					cand.DuplicateOf = first
				}
				cand.addWarning(fmt.Sprintf("与 %s 共用磁盘：%s", first, disk))
			} else if !ok {
				byDisk[key] = cand.Path
			}
		}
	}
}
