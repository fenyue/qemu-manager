package store

import (
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"qemu-manager/internal/qmerr"
)

var (
	idPattern  = regexp.MustCompile(`^[0-9A-F]{8}-[0-9A-F]{4}-[0-9A-F]{4}-[0-9A-F]{4}-[0-9A-F]{12}$`)
	macPattern = regexp.MustCompile(`^([0-9A-Fa-f]{2}:){5}[0-9A-Fa-f]{2}$`)
	// remoteIDPattern matches the derived remote VM ID: "RM-" plus the first
	// 12 uppercase hex chars of SHA-256 over the vmx path (see app.SyncRemote).
	remoteIDPattern = regexp.MustCompile(`^RM-[0-9A-F]{12}$`)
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

// MaxGroupRunes bounds the user-assigned group label after trimming.
const MaxGroupRunes = 40

// ValidateGroup enforces the group label invariant shared by ValidateVM and
// PATCH: at most 40 runes after trimming and no Unicode control characters
// (C0/C1 and DEL). An empty (or whitespace-only) group means "ungrouped".
func ValidateGroup(group string) error {
	trimmed := strings.TrimSpace(group)
	if utf8.RuneCountInString(trimmed) > MaxGroupRunes {
		return qmerr.New("invalid_argument", 400,
			fmt.Sprintf("分组不能超过 %d 个字", MaxGroupRunes)).
			WithDetail("field", "group")
	}
	for _, r := range trimmed {
		if unicode.IsControl(r) {
			return qmerr.New("invalid_argument", 400, "分组不能包含控制字符").
				WithDetail("field", "group")
		}
	}
	return nil
}

// ValidateVM enforces the persisted model invariants from design.md §4.2.
func ValidateVM(vm *VM) error {
	if vm == nil {
		return qmerr.New("invalid_argument", 400, "VM 记录为空")
	}
	if !idPattern.MatchString(vm.ID) && !remoteIDPattern.MatchString(vm.ID) {
		return qmerr.New("invalid_argument", 400,
			fmt.Sprintf("VM ID 必须是大写 UUID 或 RM- 前缀的远程 ID：%q", vm.ID)).WithDetail("field", "id")
	}
	name := strings.TrimSpace(vm.Name)
	if name == "" || len(name) > 64 || name != vm.Name {
		return qmerr.New("invalid_argument", 400, "名称必须为 1-64 个字符且无首尾空白").
			WithDetail("field", "name")
	}
	if err := ValidateGroup(vm.Group); err != nil {
		return err
	}
	switch vm.Source {
	case SourceUTM, SourceNew, SourcePortable, SourceVMwareRemote:
	default:
		return qmerr.New("invalid_argument", 400,
			"source 必须是 utm/new/portable/vmware-remote").WithDetail("field", "source")
	}
	// Remote 链接与 vmware-remote 来源必须成对出现：远程记录缺 Remote 无法
	// 定位虚拟机，本地记录带 Remote 会在视图里冒充远程 VM。
	if (vm.Remote != nil) != (vm.Source == SourceVMwareRemote) {
		return qmerr.New("invalid_argument", 400,
			"Remote 链接与来源 vmware-remote 必须同时存在或同时缺失").
			WithDetail("field", "remote")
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

	// Remote VMs own no local disk: their files live on the remote host, so the
	// local path/format checks are meaningless for them. An empty Disks list is
	// the normal shape for vmware-remote records.
	if vm.Remote == nil {
		if err := validateLocalDisks(vm); err != nil {
			return err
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
	if err := validateExtraNetworks(vm); err != nil {
		return err
	}

	if vm.Remote != nil {
		// Remote VNC ports are the remote host's own listeners (measured set
		// includes 9999 and 49877), so the local 5910-5999 window does not apply.
		if vm.Display.VNCPort != 0 && (vm.Display.VNCPort < 1024 || vm.Display.VNCPort > 65535) {
			return qmerr.New("invalid_argument", 400, "远程 VM 的 VNC 端口必须在 1024-65535 或 0（未开启）").
				WithDetail("field", "display.vnc_port")
		}
	} else if vm.Display.VNCPort != 0 && (vm.Display.VNCPort < 5910 || vm.Display.VNCPort > 5999) {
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

// validateExtraNetworks enforces the multi-NIC invariants: each extra NIC has
// a valid mode (empty means user) and hardware model, a non-empty MAC that
// does not collide with the primary NIC or another extra after canonical
// upper-casing, and the whole VM carries at most one bridged NIC because
// socket_vmnet_client only passes one bridge channel (fd 3).
func validateExtraNetworks(vm *VM) error {
	usedMACs := make(map[string]string, len(vm.ExtraNetworks)+1)
	bridged := 0
	if vm.Network != nil {
		if mac := strings.ToUpper(strings.TrimSpace(vm.Network.MAC)); mac != "" {
			usedMACs[mac] = "network.mac"
		}
		if strings.EqualFold(strings.TrimSpace(vm.Network.Mode), "bridged") {
			bridged++
		}
	}
	for i := range vm.ExtraNetworks {
		n := &vm.ExtraNetworks[i]
		field := func(name string) string { return fmt.Sprintf("extra_networks[%d].%s", i, name) }
		mode := strings.ToLower(strings.TrimSpace(n.Mode))
		if mode == "" {
			mode = "user"
		}
		switch mode {
		case "user", "bridged":
		default:
			return qmerr.New("invalid_argument", 400,
				fmt.Sprintf("额外网卡模式 %q 不受支持（user/bridged）", n.Mode)).
				WithDetail("field", field("mode"))
		}
		if mode == "bridged" {
			bridged++
		}
		hw := strings.TrimSpace(n.Hardware)
		if hw != "" && hw != "virtio-net-pci" && hw != "virtio-net-device" && hw != "e1000e" {
			return qmerr.New("invalid_argument", 400,
				fmt.Sprintf("网卡型号 %q 不受支持（virtio-net-pci/virtio-net-device/e1000e）", hw)).
				WithDetail("field", field("hardware"))
		}
		mac := strings.TrimSpace(n.MAC)
		if mac == "" {
			return qmerr.New("invalid_argument", 400, "额外网卡 MAC 缺失").
				WithDetail("field", field("mac"))
		}
		if !macPattern.MatchString(mac) {
			return qmerr.New("invalid_argument", 400, "MAC 地址格式非法").
				WithDetail("field", field("mac"))
		}
		canonical := strings.ToUpper(mac)
		if prev, dup := usedMACs[canonical]; dup {
			return qmerr.New("invalid_argument", 400,
				fmt.Sprintf("MAC 地址 %s 重复（已用于 %s）", canonical, prev)).
				WithDetail("field", field("mac"))
		}
		usedMACs[canonical] = field("mac")
		if n.Bridge != "" && (len(n.Bridge) > 32 || strings.ContainsAny(n.Bridge, " \t/\\")) {
			return qmerr.New("invalid_argument", 400, "桥接接口名非法").
				WithDetail("field", field("bridge"))
		}
	}
	if bridged > 1 {
		return qmerr.New("invalid_argument", 400,
			"同一虚拟机最多一块桥接网卡：socket_vmnet 一次只能提供一条桥接通道").
			WithDetail("field", "extra_networks")
	}
	return nil
}

// validateLocalDisks checks the per-disk invariants that only apply to VMs
// with locally owned storage (utm/new/portable): contiguous boot indexes,
// absolute local paths and the format whitelist.
func validateLocalDisks(vm *VM) error {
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
	return nil
}
