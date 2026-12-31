package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"qemu-manager/internal/qmerr"
	"qemu-manager/internal/store"
)

const (
	minAddDiskGB   = 1
	maxAddDiskGB   = 2048
	maxMACAttempts = 16
)

// AddDisk creates a new qcow2 file under VMsDir/<id>/ and appends it to the
// VM record. It is only allowed for stopped local VMs; a failed qemu-img run
// removes the partial file so the record and disk directory stay consistent.
func (s *Service) AddDisk(ctx context.Context, id string, req AddDiskRequest) (VMView, error) {
	vm, err := s.get(id)
	if err != nil {
		return VMView{}, err
	}
	if vm.Remote != nil || vm.Source == store.SourceVMwareRemote {
		return VMView{}, qmerr.New("invalid_argument", 400,
			"远程 VMware 虚拟机不支持在本机新增磁盘").WithDetail("id", id)
	}
	if stateBusy(string(s.mgr.Runtime(id).State)) {
		return VMView{}, qmerr.New("vm_running", 409, "虚拟机运行中，新增磁盘只能在停止时进行").
			WithDetail("id", id)
	}
	if req.SizeGB < minAddDiskGB || req.SizeGB > maxAddDiskGB {
		return VMView{}, qmerr.New("invalid_argument", 400,
			fmt.Sprintf("磁盘容量必须是 %d-%d GiB 之间的整数", minAddDiskGB, maxAddDiskGB)).
			WithDetail("field", "size_gb")
	}
	iface := strings.ToLower(strings.TrimSpace(req.Interface))
	if iface == "" {
		iface = "virtio"
	}
	switch iface {
	case "virtio", "nvme":
	default:
		return VMView{}, qmerr.New("invalid_argument", 400, "磁盘接口只支持 virtio 或 nvme").
			WithDetail("field", "interface")
	}
	if err := ctx.Err(); err != nil {
		return VMView{}, qmerr.Wrap("internal", 500, "请求已取消", err)
	}

	s.assignMu.Lock()
	defer s.assignMu.Unlock()

	// Re-read under the lock so recorded disk paths (including missing ones)
	// are current when choosing the next data-N.qcow2 name.
	latest, err := s.get(id)
	if err != nil {
		return VMView{}, err
	}
	dir := filepath.Join(s.cfg.VMsDir, latest.ID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return VMView{}, qmerr.Wrap("internal", 500, "创建虚拟机目录失败", err).
			WithDetail("path", dir)
	}
	path, err := nextDataDiskPath(dir, diskPathSet(latest.Disks))
	if err != nil {
		return VMView{}, err
	}
	absPath, err := filepath.Abs(path)
	if err != nil {
		return VMView{}, qmerr.Wrap("internal", 500, "解析磁盘路径失败", err).
			WithDetail("path", path)
	}
	if err := s.createDisk(ctx, absPath, req.SizeGB); err != nil {
		s.removePartialDisk(id, absPath)
		return VMView{}, err
	}
	info, err := os.Stat(absPath)
	if err != nil {
		s.removePartialDisk(id, absPath)
		return VMView{}, qmerr.Wrap("internal", 500, "读取新磁盘文件大小失败", err).
			WithDetail("path", absPath)
	}
	disk := store.Disk{
		Path:             absPath,
		Interface:        iface,
		Media:            "disk",
		Format:           "qcow2",
		VirtualSizeBytes: int64(req.SizeGB) << 30,
		ActualSizeBytes:  info.Size(),
	}
	updated, err := s.store.Update(id, func(c *store.VM) error {
		maxBoot := -1
		for _, d := range c.Disks {
			if d.BootIndex > maxBoot {
				maxBoot = d.BootIndex
			}
		}
		disk.BootIndex = maxBoot + 1
		c.Disks = append(c.Disks, disk)
		return nil
	})
	if err != nil {
		s.removePartialDisk(id, absPath)
		return VMView{}, err
	}
	if updated.PortablePath != "" {
		if err := writePortableVM(updated); err != nil {
			s.log.Warn("write portable vm.json failed", "vm", id, "error", err)
		}
	}
	s.log.Info("disk added", "vm", id, "path", absPath, "size_gb", req.SizeGB, "interface", iface)
	return s.view(updated, s.mgr.Runtime(id)), nil
}

// AddNetwork appends a user or bridged NIC with a freshly generated local MAC.
// The primary NIC and its host forwards are never touched.
func (s *Service) AddNetwork(ctx context.Context, id string, req AddNetworkRequest) (VMView, error) {
	vm, err := s.get(id)
	if err != nil {
		return VMView{}, err
	}
	if vm.Remote != nil || vm.Source == store.SourceVMwareRemote {
		return VMView{}, qmerr.New("invalid_argument", 400,
			"远程 VMware 虚拟机不支持在本机新增网卡").WithDetail("id", id)
	}
	if stateBusy(string(s.mgr.Runtime(id).State)) {
		return VMView{}, qmerr.New("vm_running", 409, "虚拟机运行中，新增网卡只能在停止时进行").
			WithDetail("id", id)
	}
	mode := strings.ToLower(strings.TrimSpace(req.Mode))
	switch mode {
	case "user", "bridged":
	default:
		return VMView{}, qmerr.New("invalid_argument", 400, "网卡模式必须是 user 或 bridged").
			WithDetail("field", "mode")
	}
	if err := ctx.Err(); err != nil {
		return VMView{}, qmerr.Wrap("internal", 500, "请求已取消", err)
	}

	s.assignMu.Lock()
	defer s.assignMu.Unlock()

	updated, err := s.store.Update(id, func(c *store.VM) error {
		if mode == "bridged" && hasBridgedNIC(c) {
			return qmerr.New("invalid_argument", 400,
				"同一虚拟机最多一块桥接网卡：socket_vmnet 一次只能提供一条桥接通道").
				WithDetail("field", "extra_networks")
		}
		mac, err := generateUniqueMAC(c)
		if err != nil {
			return err
		}
		c.ExtraNetworks = append(c.ExtraNetworks, store.Network{
			Mode:     mode,
			Hardware: "virtio-net-pci",
			MAC:      mac,
		})
		return nil
	})
	if err != nil {
		return VMView{}, err
	}
	if updated.PortablePath != "" {
		if err := writePortableVM(updated); err != nil {
			s.log.Warn("write portable vm.json failed", "vm", id, "error", err)
		}
	}
	s.log.Info("network added", "vm", id, "mode", mode)
	return s.view(updated, s.mgr.Runtime(id)), nil
}

// RemoveNetwork deletes one additional NIC by its index in ExtraNetworks.
func (s *Service) RemoveNetwork(ctx context.Context, id string, index int) (VMView, error) {
	vm, err := s.get(id)
	if err != nil {
		return VMView{}, err
	}
	if vm.Remote != nil || vm.Source == store.SourceVMwareRemote {
		return VMView{}, qmerr.New("invalid_argument", 400,
			"远程 VMware 虚拟机不支持在本机删除网卡").WithDetail("id", id)
	}
	if stateBusy(string(s.mgr.Runtime(id).State)) {
		return VMView{}, qmerr.New("vm_running", 409, "虚拟机运行中，删除网卡只能在停止时进行").
			WithDetail("id", id)
	}
	if index < 0 || index >= len(vm.ExtraNetworks) {
		return VMView{}, qmerr.New("invalid_argument", 400,
			fmt.Sprintf("网卡序号 %d 超出范围（共 %d 块额外网卡）", index, len(vm.ExtraNetworks))).
			WithDetail("field", "index")
	}
	if err := ctx.Err(); err != nil {
		return VMView{}, qmerr.Wrap("internal", 500, "请求已取消", err)
	}

	s.assignMu.Lock()
	defer s.assignMu.Unlock()

	updated, err := s.store.Update(id, func(c *store.VM) error {
		if index < 0 || index >= len(c.ExtraNetworks) {
			return qmerr.New("invalid_argument", 400, "网卡序号超出范围").
				WithDetail("field", "index")
		}
		c.ExtraNetworks = append(c.ExtraNetworks[:index], c.ExtraNetworks[index+1:]...)
		return nil
	})
	if err != nil {
		return VMView{}, err
	}
	if updated.PortablePath != "" {
		if err := writePortableVM(updated); err != nil {
			s.log.Warn("write portable vm.json failed", "vm", id, "error", err)
		}
	}
	s.log.Info("network removed", "vm", id, "index", index)
	return s.view(updated, s.mgr.Runtime(id)), nil
}

// nextDataDiskPath finds the first unused data-<n>.qcow2 name in dir. Both
// existing files and paths already recorded on the VM (e.g. a missing disk
// whose file was deleted by hand) are skipped so no duplicate record appears.
func nextDataDiskPath(dir string, used map[string]struct{}) (string, error) {
	for n := 1; n <= 1<<20; n++ {
		path := filepath.Join(dir, fmt.Sprintf("data-%d.qcow2", n))
		abs, err := filepath.Abs(path)
		if err != nil {
			return "", qmerr.Wrap("internal", 500, "解析磁盘路径失败", err).
				WithDetail("path", path)
		}
		if _, taken := used[filepath.Clean(abs)]; taken {
			continue
		}
		_, err = os.Stat(path)
		if errors.Is(err, os.ErrNotExist) {
			return path, nil
		}
		if err != nil {
			return "", qmerr.Wrap("internal", 500, "检查磁盘文件失败", err).
				WithDetail("path", path)
		}
	}
	return "", qmerr.New("internal", 500, "磁盘文件名序号耗尽").WithDetail("dir", dir)
}

// diskPathSet canonicalizes recorded disk paths for nextDataDiskPath.
func diskPathSet(disks []store.Disk) map[string]struct{} {
	used := make(map[string]struct{}, len(disks))
	for _, d := range disks {
		if strings.TrimSpace(d.Path) == "" {
			continue
		}
		abs, err := filepath.Abs(d.Path)
		if err != nil {
			used[filepath.Clean(d.Path)] = struct{}{}
			continue
		}
		used[filepath.Clean(abs)] = struct{}{}
	}
	return used
}

// removePartialDisk cleans up a failed create. A removal failure is logged
// rather than masking the original error.
func (s *Service) removePartialDisk(id, path string) {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		s.log.Warn("remove partial disk failed", "vm", id, "path", path, "error", err)
	}
}

func hasBridgedNIC(vm *store.VM) bool {
	if vm.Network != nil && strings.EqualFold(strings.TrimSpace(vm.Network.Mode), "bridged") {
		return true
	}
	for i := range vm.ExtraNetworks {
		if strings.EqualFold(strings.TrimSpace(vm.ExtraNetworks[i].Mode), "bridged") {
			return true
		}
	}
	return false
}

// generateUniqueMAC produces a local-administered 52:54:00 MAC that does not
// collide with the primary or any extra NIC (compared case-insensitively).
func generateUniqueMAC(vm *store.VM) (string, error) {
	used := make(map[string]struct{}, len(vm.ExtraNetworks)+1)
	if vm.Network != nil {
		if mac := strings.ToUpper(strings.TrimSpace(vm.Network.MAC)); mac != "" {
			used[mac] = struct{}{}
		}
	}
	for i := range vm.ExtraNetworks {
		if mac := strings.ToUpper(strings.TrimSpace(vm.ExtraNetworks[i].MAC)); mac != "" {
			used[mac] = struct{}{}
		}
	}
	for attempt := 0; attempt < maxMACAttempts; attempt++ {
		mac, err := newMAC()
		if err != nil {
			return "", qmerr.Wrap("internal", 500, "生成网卡 MAC 失败", err)
		}
		if _, dup := used[strings.ToUpper(mac)]; !dup {
			return mac, nil
		}
	}
	return "", qmerr.New("internal", 500, "生成唯一网卡 MAC 失败")
}
