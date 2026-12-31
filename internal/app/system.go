package app

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"qemu-manager/internal/qmerr"
)

// ISOs scans the configured image directories, or one explicit root, at depth
// 3 with 500 rows sorted by mtime. Missing configured directories are ignored;
// an explicit missing root is a 400 because the user asked for it by name.
func (s *Service) ISOs(ctx context.Context, root string) ([]ISO, error) {
	dirs := s.cfg.ISODirs
	if strings.TrimSpace(root) != "" {
		abs, err := filepath.Abs(strings.TrimSpace(root))
		if err != nil {
			return nil, qmerr.Wrap("invalid_argument", 400, "ISO 目录非法", err).
				WithDetail("root", root)
		}
		st, err := os.Stat(abs)
		if err != nil || !st.IsDir() {
			return nil, qmerr.New("invalid_argument", 400, "ISO 目录不存在或不是目录").
				WithDetail("root", abs)
		}
		dirs = []string{abs}
	}
	seen := make(map[string]struct{})
	out := make([]ISO, 0)
	for _, dir := range dirs {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		root, err := filepath.Abs(dir)
		if err != nil {
			continue
		}
		err = filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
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
			if d.IsDir() {
				if path == root {
					return nil
				}
				rel, err := filepath.Rel(root, path)
				if err != nil {
					return filepath.SkipDir
				}
				if len(strings.Split(rel, string(filepath.Separator))) >= 3 {
					return filepath.SkipDir
				}
				return nil
			}
			if !strings.EqualFold(filepath.Ext(path), ".iso") {
				return nil
			}
			info, err := d.Info()
			if err != nil || !info.Mode().IsRegular() {
				return nil
			}
			clean := filepath.Clean(path)
			if _, ok := seen[clean]; ok {
				return nil
			}
			seen[clean] = struct{}{}
			out = append(out, ISO{
				Path:      clean,
				Name:      filepath.Base(clean),
				SizeBytes: info.Size(),
				MTime:     info.ModTime(),
			})
			if len(out) >= 500 {
				return filepath.SkipAll
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].MTime.Equal(out[j].MTime) {
			return out[i].Path < out[j].Path
		}
		return out[i].MTime.After(out[j].MTime)
	})
	return out, nil
}

// System reports the resolved environment. External checks have a 3 s budget
// and degrade to ok:false instead of failing the whole request.
func (s *Service) System(ctx context.Context) (SystemInfo, error) {
	info := SystemInfo{
		Version:   s.cfg.Version,
		Go:        runtime.Version(),
		Platform:  runtime.GOOS + "/" + runtime.GOARCH,
		PID:       os.Getpid(),
		UptimeS:   int64(s.now().Sub(s.started).Seconds()),
		QEMU:      s.toolInfo(ctx, s.cfg.QEMUBin, true),
		QEMUImg:   s.toolInfo(ctx, s.cfg.QEMUImg, true),
		VNCViewer: s.toolInfo(ctx, s.cfg.VNCViewer, false),
		Paths: PathsInfo{
			State:   s.cfg.StateDir,
			VMs:     s.cfg.VMsDir,
			UTMRoot: s.cfg.UTMRoot,
			Config:  s.cfg.ConfigFile,
			Drivers: s.cfg.DriversDir,
		},
		Ports: PortsView{
			VNC:      []int{s.cfg.Ports.VNC.Start, s.cfg.Ports.VNC.End},
			SSH:      []int{s.cfg.Ports.SSH.Start, s.cfg.Ports.SSH.End},
			Serial:   []int{s.cfg.Ports.Serial.Start, s.cfg.Ports.Serial.End},
			Reserved: append([]int(nil), s.cfg.ReservedPorts...),
		},
	}
	if info.Ports.Reserved == nil {
		info.Ports.Reserved = []int{}
	}

	codeOK := s.fileOK(s.cfg.FirmwareCode)
	varsOK := s.fileOK(s.cfg.FirmwareVars)
	info.Firmware = FirmwareInfo{Code: s.cfg.FirmwareCode, Vars: s.cfg.FirmwareVars, OK: codeOK && varsOK}
	if !codeOK {
		info.Firmware.Error = fmt.Sprintf("固件文件缺失：%s", s.cfg.FirmwareCode)
	} else if !varsOK {
		info.Firmware.Error = fmt.Sprintf("固件模板缺失：%s", s.cfg.FirmwareVars)
	}

	if free, total, err := s.diskFree(s.cfg.VMsDir); err == nil {
		info.Disk.VMsFreeBytes = free
		info.Disk.VMsTotalBytes = total
	} else {
		s.log.Warn("statfs vms dir failed", "path", s.cfg.VMsDir, "error", err)
	}
	if free, _, err := s.diskFree(s.cfg.StateDir); err == nil {
		info.Disk.StateFreeBytes = free
	} else {
		s.log.Warn("statfs state dir failed", "path", s.cfg.StateDir, "error", err)
	}

	for _, vm := range s.store.List() {
		info.Counts.VMs++
		if vm.StartBlocked {
			info.Counts.Blocked++
		}
		if s.mgr.Runtime(vm.ID).State == "running" {
			info.Counts.Running++
		}
	}
	return info, nil
}

func (s *Service) toolInfo(ctx context.Context, path string, withVersion bool) SystemTool {
	tool := SystemTool{Path: path}
	st, err := os.Stat(path)
	if err != nil || st.IsDir() {
		tool.Error = "文件不存在"
		if err != nil {
			tool.Error = err.Error()
		}
		return tool
	}
	tool.OK = true
	if !withVersion {
		return tool
	}
	version, err := s.versionOutput(ctx, path)
	if err != nil {
		tool.OK = false
		tool.Error = err.Error()
		return tool
	}
	tool.Version = version
	return tool
}

func (s *Service) fileOK(path string) bool {
	st, err := os.Stat(path)
	return err == nil && st.Mode().IsRegular()
}

// versionProbeKey fingerprints one executable: replacing or rebuilding it
// changes mtime or size, so the cached version is re-probed automatically.
type versionProbeKey struct {
	path    string
	modTime time.Time
	size    int64
}

var (
	versionProbeMu    sync.Mutex
	versionProbeCache = make(map[versionProbeKey]string)
)

// commandVersion runs `<tool> --version` and returns the first non-empty line.
// Successful answers are cached for the life of the process by (path, mtime,
// size), so the /api/system hot path does not spawn a child per request; a
// failed probe stays uncached and retries on the next call.
func commandVersion(ctx context.Context, path string) (string, error) {
	return cachedVersionProbe(ctx, path, runCommandVersion)
}

// cachedVersionProbe memoises one probe result. The key includes the path plus
// the file's mtime and size, so replacing or rebuilding the binary invalidates
// the entry automatically; probes that fail are not cached.
func cachedVersionProbe(ctx context.Context, path string, probe func(context.Context, string) (string, error)) (string, error) {
	st, err := os.Stat(path)
	if err != nil || !st.Mode().IsRegular() {
		return probe(ctx, path)
	}
	key := versionProbeKey{path: path, modTime: st.ModTime(), size: st.Size()}
	versionProbeMu.Lock()
	cached, ok := versionProbeCache[key]
	versionProbeMu.Unlock()
	if ok {
		return cached, nil
	}
	version, err := probe(ctx, path)
	if err != nil {
		return "", err
	}
	versionProbeMu.Lock()
	for old := range versionProbeCache {
		if old.path == path {
			delete(versionProbeCache, old)
		}
	}
	versionProbeCache[key] = version
	versionProbeMu.Unlock()
	return version, nil
}

// runCommandVersion runs `<tool> --version` with a 3 second grace and returns
// the first non-empty line. It never routes through a shell.
func runCommandVersion(ctx context.Context, path string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, "--version")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("执行 %s --version 失败：%v", path, err)
	}
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		if line != "" {
			return line, nil
		}
	}
	return "", fmt.Errorf("%s --version 无输出", path)
}
