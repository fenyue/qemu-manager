package store

import (
	"fmt"
	"path/filepath"
	"regexp"
	"strings"

	"qemu-manager/internal/qmerr"
)

var (
	idPattern  = regexp.MustCompile(`^[0-9A-F]{8}-[0-9A-F]{4}-[0-9A-F]{4}-[0-9A-F]{4}-[0-9A-F]{12}$`)
	macPattern = regexp.MustCompile(`^([0-9A-Fa-f]{2}:){5}[0-9A-Fa-f]{2}$`)
)

// Device models the builder manages itself; UTM/user ExtraArgs may not add
// them (design.md §6.7). Entries ending in '*' are prefix matches.
var managedDeviceModels = []string{
	"usb-redir", "usb-host",
	"virtio-9p-", "virtiofs", "vfio-", "ivshmem",
	"vhost-user-", "vhost-vsock", "vhost-scsi",
	"scsi-generic", "nvme",
	"virtio-blk-pci", "virtio-net-pci", "virtio-net-device", "virtio-gpu-pci",
	"virtio-keyboard-pci", "virtio-tablet-pci",
	"usb-storage", "qemu-xhci",
	"intel-hda", "hda-duplex",
	"virtio-rng-pci", "virtio-balloon-pci", "pci-serial",
}

// ValidateDeviceModel rejects device models the manager must own. model may
// carry properties after the first comma.
func ValidateDeviceModel(model string) error {
	base := model
	if idx := strings.IndexByte(model, ','); idx >= 0 {
		base = model[:idx]
	}
	base = strings.ToLower(strings.TrimSpace(base))
	if base == "" {
		return qmerr.New("unsupported_extra_arg", 400, "额外设备缺少型号")
	}
	for _, deny := range managedDeviceModels {
		if strings.HasSuffix(deny, "-") {
			if strings.HasPrefix(base, deny) {
				return qmerr.New("unsupported_extra_arg", 400,
					fmt.Sprintf("设备 %s 由管理器管理，禁止通过 ExtraArgs 添加", base)).
					WithDetail("device", base)
			}
			continue
		}
		if base == deny {
			return qmerr.New("unsupported_extra_arg", 400,
				fmt.Sprintf("设备 %s 由管理器管理，禁止通过 ExtraArgs 添加", base)).
				WithDetail("device", base)
		}
	}
	return nil
}

// ValidateExtraArgs accepts only even-length "-device <model[,props]>" pairs.
func ValidateExtraArgs(args []string) error {
	if len(args)%2 != 0 {
		return qmerr.New("unsupported_extra_arg", 400, "额外参数必须是 -device 与其值的成对列表")
	}
	for i := 0; i < len(args); i += 2 {
		if args[i] != "-device" {
			return qmerr.New("unsupported_extra_arg", 400,
				fmt.Sprintf("额外参数只允许 -device，收到 %q", args[i])).
				WithDetail("token", args[i])
		}
		if err := ValidateDeviceModel(args[i+1]); err != nil {
			return err
		}
	}
	return nil
}

// ValidateVM enforces the persisted model invariants from design.md §4.2.
func ValidateVM(vm *VM) error {
	if vm == nil {
		return qmerr.New("invalid_argument", 400, "VM 记录为空")
	}
	if !idPattern.MatchString(vm.ID) {
		return qmerr.New("invalid_argument", 400,
			fmt.Sprintf("VM ID 必须是大写 UUID：%q", vm.ID)).WithDetail("field", "id")
	}
	name := strings.TrimSpace(vm.Name)
	if name == "" || len(name) > 64 || name != vm.Name {
		return qmerr.New("invalid_argument", 400, "名称必须为 1-64 个字符且无首尾空白").
			WithDetail("field", "name")
	}
	switch vm.Source {
	case SourceUTM, SourceNew, SourcePortable:
	default:
		return qmerr.New("invalid_argument", 400, "source 必须是 utm/new/portable").WithDetail("field", "source")
	}
	if vm.MemoryMB < 512 || vm.MemoryMB > 65536 {
		return qmerr.New("invalid_argument", 400, "内存必须在 512-65536 MiB").WithDetail("field", "memory_mb")
	}
	if vm.CPUs < 1 || vm.CPUs > 16 {
		return qmerr.New("invalid_argument", 400, "CPU 数量必须在 1-16").WithDetail("field", "cpus")
	}
	switch vm.Accel {
	case "hvf", "kvm", "whpx", "tcg":
	default:
		return qmerr.New("invalid_argument", 400, "accel 必须是 hvf/kvm/whpx/tcg").WithDetail("field", "accel")
	}
	if vm.Machine != "" {
		for _, c := range vm.Machine {
			if !(c >= 'a' && c <= 'z') && !(c >= 'A' && c <= 'Z') &&
				!(c >= '0' && c <= '9') && !strings.ContainsRune("_.=,-", c) {
				return qmerr.New("invalid_argument", 400, "machine 含非法字符").WithDetail("field", "machine")
			}
		}
	}
	if vm.TCGSizeMB != 0 && (vm.TCGSizeMB < 64 || vm.TCGSizeMB > 4096) {
		return qmerr.New("invalid_argument", 400, "TCG tb-size 必须在 64-4096 MiB").WithDetail("field", "tcg_size_mb")
	}
	switch vm.Firmware {
	case FirmwareUEFI, FirmwareKernel:
	default:
		return qmerr.New("invalid_argument", 400, "firmware 必须是 uefi 或 kernel").WithDetail("field", "firmware")
	}
	switch vm.Input {
	case InputNone, InputVirtIO, InputUSB:
	default:
		return qmerr.New("invalid_argument", 400, "input 必须是 none/virtio/usb").WithDetail("field", "input")
	}

	for i, d := range vm.Disks {
		if d.BootIndex != i {
			return qmerr.New("invalid_argument", 400, "磁盘 boot_index 必须从 0 连续编号").
				WithDetail("field", fmt.Sprintf("disks[%d].boot_index", i))
		}
		if d.Path == "" {
			if d.Media != "cdrom" {
				return qmerr.New("invalid_argument", 400, "磁盘路径为空").
					WithDetail("field", fmt.Sprintf("disks[%d].path", i))
			}
			continue
		}
		if !filepath.IsAbs(d.Path) {
			return qmerr.New("invalid_argument", 400, "磁盘路径必须是绝对路径").
				WithDetail("field", fmt.Sprintf("disks[%d].path", i))
		}
		switch d.Interface {
		case "virtio", "nvme", "usb":
		default:
			return qmerr.New("invalid_argument", 400, "磁盘接口必须是 virtio/nvme/usb").
				WithDetail("field", fmt.Sprintf("disks[%d].interface", i))
		}
		switch d.Media {
		case "disk", "cdrom":
		default:
			return qmerr.New("invalid_argument", 400, "磁盘 media 必须是 disk 或 cdrom").
				WithDetail("field", fmt.Sprintf("disks[%d].media", i))
		}
		switch d.Format {
		case "qcow2", "raw":
		default:
			return qmerr.New("invalid_argument", 400, "磁盘格式必须是 qcow2 或 raw").
				WithDetail("field", fmt.Sprintf("disks[%d].format", i))
		}
	}

	if n := vm.Network; n != nil {
		switch n.Mode {
		case "user", "bridged":
		default:
			return qmerr.New("unsupported_network_mode", 400,
				"网络模式只支持 user 或 bridged").
				WithDetail("field", "network.mode")
		}
		if n.Bridge != "" && (len(n.Bridge) > 32 ||
			strings.ContainsAny(n.Bridge, " \t/\\")) {
			return qmerr.New("invalid_argument", 400, "桥接接口名非法").
				WithDetail("field", "network.bridge")
		}
		if n.MAC != "" && !macPattern.MatchString(n.MAC) {
			return qmerr.New("invalid_argument", 400, "MAC 地址格式非法").WithDetail("field", "network.mac")
		}
		for i, fwd := range n.HostFwd {
			if fwd.Protocol != "tcp" {
				return qmerr.New("invalid_argument", 400, "首版只支持 TCP 端口转发").
					WithDetail("field", fmt.Sprintf("network.hostfwd[%d].protocol", i))
			}
			if fwd.HostAddress != "" && fwd.HostAddress != "127.0.0.1" {
				return qmerr.New("invalid_argument", 400, "端口转发必须绑定 127.0.0.1").
					WithDetail("field", fmt.Sprintf("network.hostfwd[%d].host", i))
			}
			if fwd.HostPort < 0 || fwd.HostPort > 65535 || fwd.GuestPort < 1 || fwd.GuestPort > 65535 {
				return qmerr.New("invalid_argument", 400, "端口转发端口非法").
					WithDetail("field", fmt.Sprintf("network.hostfwd[%d]", i))
			}
		}
	}

	if vm.Display.VNCPort != 0 && (vm.Display.VNCPort < 5910 || vm.Display.VNCPort > 5999) {
		return qmerr.New("invalid_argument", 400, "VNC 端口必须在 5910-5999 或 0（未分配）").
			WithDetail("field", "display.vnc_port")
	}
	if vm.Display.XRes != 0 && (vm.Display.XRes < 640 || vm.Display.XRes > 3840) {
		return qmerr.New("invalid_argument", 400, "xres 必须在 640-3840").WithDetail("field", "display.xres")
	}
	if vm.Display.YRes != 0 && (vm.Display.YRes < 480 || vm.Display.YRes > 2160) {
		return qmerr.New("invalid_argument", 400, "yres 必须在 480-2160").WithDetail("field", "display.yres")
	}
	for i, s := range vm.Serial {
		if s.Port != 0 && (s.Port < 4400 || s.Port > 4499) {
			return qmerr.New("invalid_argument", 400, "串口端口必须在 4400-4499 或 0（未分配）").
				WithDetail("field", fmt.Sprintf("serial[%d].port", i))
		}
	}
	if vm.VarsFormat != "" && vm.VarsFormat != "qcow2" && vm.VarsFormat != "raw" {
		return qmerr.New("invalid_argument", 400, "vars_format 必须是 qcow2 或 raw").
			WithDetail("field", "vars_format")
	}
	if vm.VarsSource != "" && vm.VarsSource != "utm" && vm.VarsSource != "fresh" {
		return qmerr.New("invalid_argument", 400, "vars_source 必须是 utm 或 fresh").
			WithDetail("field", "vars_source")
	}
	if err := ValidateExtraArgs(vm.ExtraArgs); err != nil {
		return err
	}
	return nil
}
