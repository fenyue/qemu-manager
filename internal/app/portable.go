package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"qemu-manager/internal/qmerr"
	"qemu-manager/internal/store"
)

const (
	portableFileName = "vm.json"
	portableVersion  = 1
)

// portableFile is the self-describing wrapper written next to disk0.qcow2.
// Keeping a version field lets future formats migrate without guessing.
type portableFile struct {
	Version int       `json:"version"`
	VM      *store.VM `json:"vm"`
}

// writePortableVM persists a VM record next to its disk. Paths inside the VM
// directory are stored relative so the whole directory can be copied to
// another machine; it is best effort for imported records.
func writePortableVM(vm *store.VM) error {
	if vm == nil || vm.PortablePath == "" {
		return nil
	}
	if err := os.MkdirAll(vm.PortablePath, 0o700); err != nil {
		return fmt.Errorf("create portable dir: %w", err)
	}
	out := *vm
	out.PortablePath = ""
	out.VarsPath = relIfUnder(vm.VarsPath, vm.PortablePath)
	out.KernelPath = relIfUnder(vm.KernelPath, vm.PortablePath)
	out.InitrdPath = relIfUnder(vm.InitrdPath, vm.PortablePath)
	out.Disks = append([]store.Disk(nil), vm.Disks...)
	for i := range out.Disks {
		out.Disks[i].Path = relIfUnder(out.Disks[i].Path, vm.PortablePath)
	}
	data, err := json.MarshalIndent(portableFile{Version: portableVersion, VM: &out}, "", "  ")
	if err != nil {
		return fmt.Errorf("encode portable vm: %w", err)
	}
	data = append(data, '\n')
	tmp := filepath.Join(vm.PortablePath, portableFileName+".tmp")
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return fmt.Errorf("write portable vm: %w", err)
	}
	if err := os.Rename(tmp, filepath.Join(vm.PortablePath, portableFileName)); err != nil {
		return fmt.Errorf("replace portable vm: %w", err)
	}
	return nil
}

// relIfUnder turns an absolute path inside dir into a slash-relative path.
func relIfUnder(path, dir string) string {
	if path == "" || !filepath.IsAbs(path) {
		return path
	}
	rel, err := filepath.Rel(dir, path)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return path
	}
	return filepath.ToSlash(rel)
}

// readPortableVM accepts both the wrapper and a bare store.VM object, so a
// hand-written vm.json stays importable.
func readPortableVM(dir string) (*store.VM, error) {
	path := filepath.Join(dir, portableFileName)
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var wrapper portableFile
	if err := json.Unmarshal(data, &wrapper); err == nil && wrapper.VM != nil {
		if wrapper.Version != 0 && wrapper.Version != portableVersion {
			return nil, fmt.Errorf("不支持的 vm.json 版本 %d", wrapper.Version)
		}
	} else {
		var vm store.VM
		if err := json.Unmarshal(data, &vm); err != nil {
			return nil, fmt.Errorf("解析 %s: %w", path, err)
		}
		wrapper.VM = &vm
	}
	vm := wrapper.VM
	if vm.ID == "" {
		return nil, qmerr.New("invalid_argument", 400, "vm.json 缺少 id")
	}
	if strings.TrimSpace(vm.Name) == "" {
		vm.Name = filepath.Base(dir)
	}
	resolvePortablePaths(vm, dir)
	vm.Source = store.SourcePortable
	vm.PortablePath = dir
	return vm, nil
}

// resolvePortablePaths lets a copied directory keep relative disk/kernel paths.
func resolvePortablePaths(vm *store.VM, dir string) {
	abs := func(p string) string {
		if p == "" || filepath.IsAbs(p) {
			return p
		}
		return filepath.Join(dir, p)
	}
	vm.VarsPath = abs(vm.VarsPath)
	vm.KernelPath = abs(vm.KernelPath)
	vm.InitrdPath = abs(vm.InitrdPath)
	for i := range vm.Disks {
		vm.Disks[i].Path = abs(vm.Disks[i].Path)
	}
}

type portableCandidate struct {
	Dir string
	VM  *store.VM
	Err error
}

// scanPortable finds directories containing vm.json. It does not follow
// symlinks and never descends into a directory it already recognised.
func scanPortable(ctx context.Context, root string, maxDepth int) ([]portableCandidate, error) {
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	if maxDepth <= 0 {
		maxDepth = 6
	}
	var out []portableCandidate
	err = filepath.WalkDir(abs, func(path string, d fs.DirEntry, walkErr error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if walkErr != nil {
			// One unreadable subtree must not discard portable VMs found
			// elsewhere. Skip unreadable directories and ignore files.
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
			depth = len(strings.Split(rel, string(filepath.Separator)))
		}
		if depth > maxDepth {
			return filepath.SkipDir
		}
		marker := filepath.Join(path, portableFileName)
		if st, err := os.Stat(marker); err == nil && st.Mode().IsRegular() {
			vm, err := readPortableVM(path)
			out = append(out, portableCandidate{Dir: path, VM: vm, Err: err})
			return filepath.SkipDir
		}
		if depth >= maxDepth {
			return filepath.SkipDir
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Dir < out[j].Dir })
	return out, nil
}

// portableCandidateView renders one scan row without touching its disks.
func portableCandidateView(c portableCandidate) ScanCandidate {
	row := ScanCandidate{
		Kind:     "portable",
		Path:     c.Dir,
		Name:     filepath.Base(c.Dir),
		Warnings: []string{},
	}
	if c.Err != nil {
		row.Error = errorMessage(c.Err)
		return row
	}
	vm := c.VM
	row.Name = vm.Name
	row.UUID = vm.ID
	row.MemoryMB = vm.MemoryMB
	row.CPUs = vm.CPUs
	row.DirectKernel = vm.Firmware == store.FirmwareKernel
	row.DiskCount = len(vm.Disks)
	if vm.Network != nil {
		row.NetworkMode = vm.Network.Mode
	}
	for _, disk := range vm.Disks {
		if st, err := os.Stat(disk.Path); err == nil {
			row.DiskBytes += st.Size()
		} else {
			row.Warnings = append(row.Warnings, "磁盘文件缺失："+disk.Path)
		}
	}
	return row
}

// importPortableOne imports a vm.json directory without copying or modifying
// it. Ports are reassigned so two imported copies cannot collide.
func (s *Service) importPortableOne(dir string) (*store.VM, string, string) {
	vm, err := readPortableVM(dir)
	if err != nil {
		return nil, codeOf(err), errorMessage(err)
	}
	if _, ok := s.store.Get(vm.ID); ok {
		return vm, "duplicate_uuid", fmt.Sprintf("UUID %s 已导入", vm.ID)
	}
	for _, existing := range s.store.List() {
		if existing.PortablePath == dir {
			return vm, "duplicate_uuid", fmt.Sprintf("该便携目录已由 VM %s 导入", existing.Name)
		}
	}
	for _, disk := range vm.Disks {
		if disk.Path == "" {
			continue
		}
		if other, usedPath, ok := s.store.FindByDiskPath(disk.Path); ok {
			return vm, "duplicate_disk", fmt.Sprintf("磁盘 %s 已被 VM %s 使用", usedPath, other.Name)
		}
	}
	vm.Name = s.uniqueName(vm.Name)
	if vm.Network != nil && vm.Network.MAC != "" {
		for _, other := range s.store.List() {
			if other.Network != nil && other.Network.MAC != "" &&
				strings.EqualFold(other.Network.MAC, vm.Network.MAC) {
				addNote(&vm.Notes, fmt.Sprintf("MAC 与 VM %s 相同，可能发生网络冲突", other.Name))
				break
			}
		}
	}
	s.assignMu.Lock()
	err = s.alloc.Assign(vm, s.store.UsedPorts())
	if err == nil {
		err = s.store.Create(vm)
	}
	s.assignMu.Unlock()
	if err != nil {
		return nil, codeOf(err), errorMessage(err)
	}
	s.log.Info("portable vm imported", "vm", vm.ID, "name", vm.Name, "path", dir)
	return vm, "", ""
}
