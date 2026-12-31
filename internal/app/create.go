package app

import (
	"context"
	"crypto/rand"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"qemu-manager/internal/config"
	"qemu-manager/internal/qmerr"
	"qemu-manager/internal/store"
)

const (
	defaultMemoryMB = 2048
	defaultCPUs     = 2
	defaultDiskGB   = 40
	diskGiB         = int64(1024 * 1024 * 1024)
)

// Create validates the request, creates a qcow2 disk and a fresh NVRAM copy,
// allocates ports and persists the record. Any failure after the VM directory is
// created removes only that directory.
func (s *Service) Create(ctx context.Context, req CreateRequest) (VMView, error) {
	name := req.Name
	if name == "" || strings.TrimSpace(name) != name || len(name) > 64 {
		return VMView{}, qmerr.New("invalid_argument", 400, "名称必须为 1-64 个字符且无首尾空白").
			WithDetail("field", "name")
	}
	profile, err := s.loadProfile(ctx, req.Profile)
	if err != nil {
		return VMView{}, err
	}
	if req.UEFI != nil && !*req.UEFI && profile == nil {
		return VMView{}, qmerr.New("invalid_argument", 400, "通用虚拟机首版仅支持 UEFI 启动").
			WithDetail("field", "uefi")
	}
	memory := req.MemoryMB
	if memory == 0 {
		memory = defaultMemoryMB
		if profile != nil && profile.MemoryMB > 0 {
			memory = profile.MemoryMB
		}
	}
	if memory < 512 || memory > 65536 {
		return VMView{}, qmerr.New("invalid_argument", 400, "内存必须在 512-65536 MiB").
			WithDetail("field", "memory_mb")
	}
	cpus := req.CPUs
	if cpus == 0 {
		cpus = defaultCPUs
		if profile != nil && profile.CPUs > 0 {
			cpus = profile.CPUs
		}
	}
	if cpus < 1 || cpus > 16 {
		return VMView{}, qmerr.New("invalid_argument", 400, "CPU 数量必须在 1-16").
			WithDetail("field", "cpus")
	}
	diskGB := req.DiskGB
	if diskGB == 0 {
		diskGB = defaultDiskGB
		if profile != nil && profile.DiskGB > 0 {
			diskGB = profile.DiskGB
		}
	}
	if diskGB < 8 || diskGB > 2048 {
		return VMView{}, qmerr.New("invalid_argument", 400, "磁盘容量必须在 8-2048 GiB").
			WithDetail("field", "disk_gb")
	}
	diskBus := strings.ToLower(strings.TrimSpace(req.DiskBus))
	if diskBus == "" && profile != nil {
		diskBus = strings.ToLower(strings.TrimSpace(profile.DiskBus))
	}
	if diskBus == "" {
		diskBus = "virtio"
	}
	if diskBus != "virtio" && diskBus != "nvme" {
		return VMView{}, qmerr.New("invalid_argument", 400, "磁盘总线必须是 virtio 或 nvme").
			WithDetail("field", "disk_bus")
	}
	networkMode := strings.ToLower(strings.TrimSpace(req.NetworkMode))
	if networkMode == "" {
		networkMode = "user"
	}
	if networkMode != "user" && networkMode != "none" && networkMode != "bridged" {
		return VMView{}, qmerr.New("invalid_argument", 400, "网络模式必须是 user、bridged 或 none").
			WithDetail("field", "network_mode")
	}
	if networkMode == "bridged" && runtime.GOOS != "darwin" {
		return VMView{}, qmerr.New("invalid_argument", 400, "桥接模式仅支持 macOS（socket_vmnet）").
			WithDetail("field", "network_mode")
	}
	sshPort := req.SSHPort
	if sshPort == 0 {
		sshPort = 22
	}
	if sshPort < 1 || sshPort > 65535 {
		return VMView{}, qmerr.New("invalid_argument", 400, "SSH 客户机端口必须在 1-65535").
			WithDetail("field", "ssh_port")
	}
	mac := strings.ToUpper(strings.TrimSpace(req.MAC))
	if req.VNCPort < 0 {
		return VMView{}, qmerr.New("invalid_argument", 400, "VNC 端口必须为 0（自动）或 5910-5999").
			WithDetail("field", "vnc_port")
	}
	isoPath := strings.TrimSpace(req.ISOPath)
	var isoSize int64
	if isoPath != "" {
		st, err := os.Stat(isoPath)
		if err != nil || !st.Mode().IsRegular() {
			return VMView{}, qmerr.New("invalid_argument", 400, "ISO 文件不存在或不是普通文件").
				WithDetail("field", "iso_path").WithDetail("path", isoPath)
		}
		isoSize = st.Size()
	}
	if profile != nil {
		if !profile.Available {
			return VMView{}, qmerr.New("profile_incomplete", 409,
				"机型驱动不完整，请先运行 scripts/fetch-9000-drivers.sh").
				WithDetail("profile", profile.ID).WithDetail("missing", profile.Missing)
		}
		if profile.RequiresISO && isoPath == "" {
			return VMView{}, qmerr.New("invalid_argument", 400, "该机型安装需要选择 ISO").
				WithDetail("field", "iso_path").WithDetail("profile", profile.ID)
		}
	}
	for _, existing := range s.store.List() {
		if existing.Name == name {
			return VMView{}, qmerr.New("name_conflict", 409, fmt.Sprintf("名称 %q 已被占用", name)).
				WithDetail("field", "name")
		}
	}

	need := int64(diskGB)*diskGiB + int64(diskGB)*diskGiB/20 + diskGiB
	free, _, err := s.diskFree(s.cfg.VMsDir)
	if err != nil {
		return VMView{}, qmerr.Wrap("internal", 500, "无法读取虚拟机磁盘空间", err).
			WithDetail("path", s.cfg.VMsDir)
	}
	if free < need {
		return VMView{}, qmerr.New("disk_space", 507, "虚拟机磁盘空间不足").
			WithDetail("free_bytes", free).WithDetail("required_bytes", need)
	}

	id, err := newUUID()
	if err != nil {
		return VMView{}, qmerr.Wrap("internal", 500, "生成 VM UUID 失败", err)
	}
	generatedMAC, err := newMAC()
	if err != nil {
		return VMView{}, qmerr.Wrap("internal", 500, "生成 MAC 地址失败", err)
	}

	dir := s.cfg.VMDir(id)
	if _, err := os.Stat(dir); err == nil {
		return VMView{}, qmerr.New("internal", 500, "生成的 VM 目录已存在").
			WithDetail("path", dir)
	} else if !os.IsNotExist(err) {
		return VMView{}, qmerr.Wrap("internal", 500, "检查 VM 目录失败", err).WithDetail("path", dir)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return VMView{}, qmerr.Wrap("internal", 500, "创建 VM 目录失败", err).WithDetail("path", dir)
	}
	committed := false
	defer func() {
		if !committed {
			if err := os.RemoveAll(dir); err != nil {
				s.log.Error("create cleanup failed", "path", dir, "error", err)
			}
		}
	}()

	diskPath := filepath.Join(dir, "disk0.qcow2")
	if err := s.createDisk(ctx, diskPath, diskGB); err != nil {
		return VMView{}, err
	}

	now := s.now()
	accel := config.HostAccel()
	vm := &store.VM{
		ID:         id,
		Name:       name,
		Source:     store.SourceNew,
		MemoryMB:   memory,
		CPUs:       cpus,
		CPUModel:   config.DefaultCPUModel(accel),
		Machine:    config.HostMachine(),
		Accel:      accel,
		Firmware:   store.FirmwareUEFI,
		Input:      store.InputVirtIO,
		Display:    store.Display{XRes: 1280, YRes: 800, VNCPort: req.VNCPort, Hardware: "virtio-gpu-pci"},
		RNG:        true,
		VarsPath:   filepath.Join(dir, "efi_vars.fd"),
		VarsFormat: "raw",
		VarsSource: "fresh",
		CreatedAt:  now,
		UpdatedAt:  now,
	}
	vm.PortablePath = dir
	disk := store.Disk{
		Path:             diskPath,
		Interface:        diskBus,
		Media:            "disk",
		Format:           "qcow2",
		BootIndex:        0,
		VirtualSizeBytes: int64(diskGB) * diskGiB,
	}
	if isoPath != "" {
		disk.BootIndex = 1
		isoBus := "usb"
		if profile != nil {
			isoBus = diskBus
		}
		vm.Disks = []store.Disk{
			{
				Path:            isoPath,
				Interface:       isoBus,
				Media:           "cdrom",
				Format:          "raw",
				ReadOnly:        true,
				BootIndex:       0,
				ActualSizeBytes: isoSize,
			},
			disk,
		}
	} else {
		vm.Disks = []store.Disk{disk}
	}
	if networkMode == "none" {
		vm.Network = nil
	} else {
		if mac == "" {
			mac = generatedMAC
		}
		lanAccess := boolPtr(true)
		if req.LANAccess != nil {
			lanAccess = req.LANAccess
		}
		vm.Network = &store.Network{
			Mode:      networkMode,
			Hardware:  "virtio-net-pci",
			MAC:       mac,
			LANAccess: lanAccess,
		}
		if networkMode == "bridged" {
			vm.Network.Bridge = strings.TrimSpace(s.cfg.BridgedInterface)
		} else if req.SSHForward == nil || *req.SSHForward {
			vm.Network.HostFwd = []store.HostFwd{{
				Protocol:    "tcp",
				HostAddress: "127.0.0.1",
				GuestPort:   sshPort,
			}}
		}
	}

	if profile != nil {
		if err := s.applyProfile(vm, profile, isoPath); err != nil {
			return VMView{}, err
		}
	}

	if err := s.ensureVars(vm); err != nil {
		return VMView{}, err
	}

	s.assignMu.Lock()
	if err := s.alloc.Assign(vm, s.store.UsedPorts()); err != nil {
		s.assignMu.Unlock()
		return VMView{}, err
	}
	err = s.store.Create(vm)
	s.assignMu.Unlock()
	if err != nil {
		return VMView{}, err
	}
	committed = true
	if err := writePortableVM(vm); err != nil {
		s.log.Warn("write portable vm.json failed", "vm", id, "path", dir, "error", err)
	}
	s.log.Info("vm created", "vm", id, "name", name, "vnc", vm.Display.VNCPort,
		"disk_gb", diskGB, "iso", isoPath)
	return s.view(vm, s.mgr.Runtime(id)), nil
}

// runQEMUImgCreate is the only place that shells out for disk creation. argv
// only: paths with spaces are safe and no shell quoting is involved.
func runQEMUImgCreate(ctx context.Context, binary, path string, sizeGB int) error {
	if binary == "" {
		return qmerr.New("qemu_not_found", 503, "未配置 qemu-img 路径")
	}
	if st, err := os.Stat(binary); err != nil || st.IsDir() {
		return qmerr.New("qemu_not_found", 503, fmt.Sprintf("qemu-img 不可用：%s", binary)).
			WithDetail("path", binary)
	}
	ctx, cancel := context.WithTimeout(ctx, 120*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary, "create", "-f", "qcow2", path, fmt.Sprintf("%dG", sizeGB))
	out, err := cmd.CombinedOutput()
	if err != nil {
		detail := strings.TrimSpace(string(out))
		if len(detail) > 2000 {
			detail = detail[len(detail)-2000:]
		}
		msg := "qemu-img create 失败"
		if detail != "" {
			msg += "：" + detail
		}
		return qmerr.Wrap("internal", 500, msg, err).
			WithDetail("path", path).WithDetail("output", detail)
	}
	return nil
}

func newUUID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	b[6] = (b[6] & 0x0f) | 0x40 // version 4
	b[8] = (b[8] & 0x3f) | 0x80 // RFC 4122 variant
	hexs := fmt.Sprintf("%x", b[:])
	return strings.ToUpper(hexs[0:8] + "-" + hexs[8:12] + "-" + hexs[12:16] + "-" +
		hexs[16:20] + "-" + hexs[20:32]), nil
}

func newMAC() (string, error) {
	var b [3]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return fmt.Sprintf("52:54:00:%02X:%02X:%02X", b[0], b[1], b[2]), nil
}
