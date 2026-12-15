package utm

import (
	"context"
	"crypto/rand"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"qemu-manager/internal/qmerr"
	"qemu-manager/internal/store"
)

// Normalizer converts a parsed UTM bundle into a store.VM. Prober is required
// for image facts; when nil the normalizer falls back to safe defaults and
// records warnings instead of failing the import.
type Normalizer struct {
	Prober       Prober
	VarsDir      string
	VarsTemplate string
}

// Normalize applies design.md §5.3-§5.7. It does not write to the bundle and
// does not allocate ports (the app does that before persisting).
func (n *Normalizer) Normalize(ctx context.Context, b *Bundle) (*store.VM, error) {
	if b == nil {
		return nil, qmerr.New("utm_parse_error", 500, "UTM bundle 为空")
	}
	c := &b.Config
	if !strings.EqualFold(strings.TrimSpace(c.Backend), "QEMU") {
		return nil, qmerr.New("unsupported_backend", 400,
			fmt.Sprintf("不支持的后端 %q，仅支持 QEMU（Apple VZ 需另做）", c.Backend)).
			WithDetail("backend", c.Backend)
	}
	arch := strings.ToLower(strings.TrimSpace(c.System.Architecture))
	target := strings.ToLower(strings.TrimSpace(c.System.Target))
	if arch != "aarch64" || target != "virt" {
		return nil, qmerr.New("unsupported_arch", 400,
			fmt.Sprintf("不支持的架构 %s/%s，仅支持 aarch64/virt", c.System.Architecture, c.System.Target)).
			WithDetail("architecture", c.System.Architecture)
	}
	id := strings.ToUpper(strings.TrimSpace(c.Information.UUID))
	if !uuidPattern.MatchString(id) {
		return nil, qmerr.New("invalid_uuid", 400,
			fmt.Sprintf("UTM UUID 非法：%q", c.Information.UUID)).WithDetail("uuid", c.Information.UUID)
	}
	if c.System.MemorySize < 512 || c.System.MemorySize > 65536 {
		return nil, qmerr.New("invalid_argument", 400,
			fmt.Sprintf("内存 %d MiB 超出 512-65536 范围", c.System.MemorySize)).WithDetail("field", "memory_mb")
	}
	cpus := c.System.CPUCount
	if cpus == 0 {
		cpus = 4
	}
	if cpus < 1 || cpus > 16 {
		return nil, qmerr.New("invalid_argument", 400,
			fmt.Sprintf("CPU 数量 %d 超出 1-16 范围", c.System.CPUCount)).WithDetail("field", "cpus")
	}

	accel := "tcg"
	if c.QEMU.Hypervisor {
		accel = "hvf"
	}
	cpuModel := strings.TrimSpace(c.System.CPU)
	if cpuModel == "" || strings.EqualFold(cpuModel, "default") {
		if accel == "hvf" {
			cpuModel = "host"
		} else {
			cpuModel = "cortex-a72"
		}
	}

	now := time.Now()
	name := sanitizeImportedName(c.Information.Name, id)
	vm := &store.VM{
		ID:              id,
		Name:            name,
		Source:          store.SourceUTM,
		UTMPath:         b.Path,
		UTMUUID:         id,
		UTMConfigSHA256: b.ConfigSHA256,
		ImportedAt:      &now,
		MemoryMB:        c.System.MemorySize,
		CPUs:            cpus,
		CPUModel:        cpuModel,
		Accel:           accel,
		RTCLocalTime:    c.QEMU.RTCLocalTime,
		RNG:             c.QEMU.RNGDevice,
		Balloon:         c.QEMU.BalloonDevice,
		Audio:           false,
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	if cpus != c.System.CPUCount {
		addNote(&vm.Notes, "UTM CPUCount=0，已归一为 4 vCPU")
	}
	if accel == "tcg" {
		vm.TCGThreadMulti = true
		vm.TCGSizeMB = 512
		if c.System.JITCacheSize > 0 {
			if c.System.JITCacheSize >= 64 && c.System.JITCacheSize <= 4096 {
				vm.TCGSizeMB = c.System.JITCacheSize
			} else {
				addNote(&vm.Notes, fmt.Sprintf("UTM JITCacheSize=%d 超出 64-4096，已使用 512 MiB", c.System.JITCacheSize))
			}
		}
	}

	kernelPath, initrdPath := "", ""
	for _, d := range c.Drive {
		switch strings.ToLower(strings.TrimSpace(d.ImageType)) {
		case "linuxkernel":
			if kernelPath == "" && strings.TrimSpace(d.ImageName) != "" {
				p, err := resolveImage(b.DataDir, d.ImageName)
				if err != nil {
					return nil, err
				}
				kernelPath = p
			}
		case "linuxinitrd":
			if initrdPath == "" && strings.TrimSpace(d.ImageName) != "" {
				p, err := resolveImage(b.DataDir, d.ImageName)
				if err != nil {
					return nil, err
				}
				initrdPath = p
			}
		}
	}

	cmdline := ""
	args := scanAdditionalArguments(c.QEMU.AdditionalArguments, b.DataDir, &kernelPath, &initrdPath, &cmdline)
	for _, note := range args.notes {
		addNote(&vm.Notes, note)
	}
	vm.ExtraArgs = args.extra
	if args.rng {
		vm.RNG = true
	}
	if args.balloon {
		vm.Balloon = true
	}
	vm.Input = chooseInput(args, c.Input)
	if args.inputVirtio && args.inputUSB {
		addNote(&vm.Notes, "UTM 同时配置了 virtio 与 USB 输入，已统一按 USB 处理")
	}

	vm.KernelPath = kernelPath
	vm.InitrdPath = initrdPath
	vm.KernelCmdline = cmdline
	if kernelPath != "" {
		vm.Firmware = store.FirmwareKernel
	} else {
		vm.Firmware = store.FirmwareUEFI
		if !c.QEMU.UEFIBoot {
			addNote(&vm.Notes, "UTM 未启用 UEFI 且无 LinuxKernel，首版按 UEFI 启动")
		}
	}

	disks, diskNotes, err := n.buildDisks(ctx, b)
	if err != nil {
		return nil, err
	}
	for _, note := range diskNotes {
		addNote(&vm.Notes, note)
	}
	vm.Disks = disks

	vm.Network = normalizeNetwork(c.Network, &vm.Notes)
	vm.Display = normalizeDisplay(c.Display, &vm.Notes)

	for _, s := range c.Serial {
		if !strings.EqualFold(strings.TrimSpace(s.Mode), "TcpServer") {
			addNote(&vm.Notes, fmt.Sprintf("串口模式 %s 首版不支持，已忽略", s.Mode))
			continue
		}
		hw := strings.TrimSpace(s.Hardware)
		if hw == "" {
			hw = "pci-serial"
		}
		vm.Serial = append(vm.Serial, store.Serial{
			Hardware:        hw,
			Port:            0, // allocated and persisted by app
			OriginalTCPPort: s.TcpPort,
		})
	}

	if len(c.Sound) > 0 {
		addNote(&vm.Notes, "UTM 配置了音频设备，首版默认关闭（可在设置中开启）")
	}
	if c.Sharing != nil {
		var shared []string
		if mode := strings.TrimSpace(c.Sharing.DirectoryShareMode); mode != "" && !strings.EqualFold(mode, "None") {
			shared = append(shared, "目录共享("+mode+")")
		}
		if c.Sharing.ClipboardSharing {
			shared = append(shared, "剪贴板共享")
		}
		if len(shared) > 0 {
			addNote(&vm.Notes, "首版不迁移 UTM 共享功能："+strings.Join(shared, "、"))
		}
	}
	if len(c.System.CPUFlagsAdd) > 0 || len(c.System.CPUFlagsRemove) > 0 {
		addNote(&vm.Notes, fmt.Sprintf("UTM CPU flags 未迁移（add %d / remove %d）",
			len(c.System.CPUFlagsAdd), len(c.System.CPUFlagsRemove)))
	}

	if c.QEMU.TPMDevice {
		vm.StartBlocked = true
		vm.StartBlockReasons = append(vm.StartBlockReasons, warnTPM)
	}
	if hw := strings.TrimSpace(vm.Display.Hardware); hw != "" && hw != "virtio-gpu-pci" {
		vm.StartBlocked = true
		vm.StartBlockReasons = append(vm.StartBlockReasons,
			fmt.Sprintf("显示设备 %s 需要 OpenGL，首版仅支持 virtio-gpu-pci", hw))
	}

	if vm.Firmware == store.FirmwareUEFI {
		n.normalizeVars(ctx, b, vm)
	}

	if err := store.ValidateVM(vm); err != nil {
		return nil, qmerr.Wrap("internal", 500, "UTM 归一化结果未通过内部校验", err).
			WithDetail("utm_path", b.Path)
	}
	return vm, nil
}

var (
	uuidPattern = regexp.MustCompile(`^[0-9A-F]{8}-[0-9A-F]{4}-[0-9A-F]{4}-[0-9A-F]{4}-[0-9A-F]{12}$`)
	macPattern  = regexp.MustCompile(`^([0-9A-Fa-f]{2}:){5}[0-9A-Fa-f]{2}$`)
)

func sanitizeImportedName(name, id string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		name = "UTM " + id[:8]
	}
	runes := []rune(name)
	if len(runes) > 64 {
		name = string(runes[:64])
	}
	return name
}

func resolveImage(dataDir, name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", nil
	}
	if filepath.IsAbs(name) {
		return filepath.Clean(name), nil
	}
	cleanData := filepath.Clean(dataDir)
	p := filepath.Clean(filepath.Join(cleanData, name))
	rel, err := filepath.Rel(cleanData, p)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", qmerr.New("invalid_disk_path", 400,
			fmt.Sprintf("UTM 磁盘路径越出 Data 目录：%s", name)).WithDetail("image", name)
	}
	return p, nil
}

func (n *Normalizer) buildDisks(ctx context.Context, b *Bundle) ([]store.Disk, []string, error) {
	var (
		disks []store.Disk
		notes []string
	)
	boot := 0
	for _, d := range b.Config.Drive {
		imageType := strings.ToLower(strings.TrimSpace(d.ImageType))
		switch imageType {
		case "linuxkernel", "linuxinitrd":
			continue
		case "cd":
			if strings.TrimSpace(d.ImageName) == "" {
				// Empty CD tray: skipped without consuming a boot index.
				continue
			}
			p, err := resolveImage(b.DataDir, d.ImageName)
			if err != nil {
				return nil, notes, err
			}
			disk := store.Disk{
				Path:              p,
				Interface:         "usb",
				Media:             "cdrom",
				Format:            "raw",
				ReadOnly:          true,
				BootIndex:         boot,
				OriginalInterface: strings.ToLower(strings.TrimSpace(d.Interface)),
			}
			notes = append(notes, n.probeDisk(ctx, &disk)...)
			disks = append(disks, disk)
			boot++
		case "disk":
			if strings.EqualFold(strings.TrimSpace(d.Interface), "None") {
				notes = append(notes, "UTM 存在 Interface=None 的非内核磁盘项，已跳过")
				continue
			}
			if strings.TrimSpace(d.ImageName) == "" {
				notes = append(notes, "UTM 存在无镜像文件的磁盘项，已跳过")
				continue
			}
			p, err := resolveImage(b.DataDir, d.ImageName)
			if err != nil {
				return nil, notes, err
			}
			iface, warn := normalizeInterface(d.Interface)
			if warn != "" {
				notes = append(notes, warn)
			}
			disk := store.Disk{
				Path:              p,
				Interface:         iface,
				Media:             "disk",
				Format:            "qcow2",
				ReadOnly:          d.ReadOnly,
				BootIndex:         boot,
				OriginalInterface: strings.ToLower(strings.TrimSpace(d.Interface)),
			}
			notes = append(notes, n.probeDisk(ctx, &disk)...)
			if disk.Format != "qcow2" && disk.Format != "raw" {
				return nil, notes, qmerr.New("invalid_disk_format", 400,
					fmt.Sprintf("磁盘 %s 的格式 %q 首版不支持（仅 qcow2/raw）", disk.Path, disk.Format)).
					WithDetail("path", disk.Path)
			}
			disks = append(disks, disk)
			boot++
		default:
			if strings.TrimSpace(d.ImageType) == "" && strings.TrimSpace(d.ImageName) == "" {
				continue
			}
			notes = append(notes, fmt.Sprintf("未知 Drive 类型 %q，已跳过", d.ImageType))
		}
	}
	return disks, notes, nil
}

func normalizeInterface(v string) (string, string) {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "virtio":
		return "virtio", ""
	case "nvme":
		return "nvme", ""
	case "usb":
		return "usb", ""
	default:
		return "virtio", fmt.Sprintf("未知磁盘接口 %q，已按 virtio 处理", v)
	}
}

func (n *Normalizer) probeDisk(ctx context.Context, disk *store.Disk) []string {
	var notes []string
	st, err := os.Stat(disk.Path)
	if err != nil {
		disk.Missing = true
		return append(notes, fmt.Sprintf("磁盘文件缺失：%s", disk.Path))
	}
	if st.IsDir() {
		disk.Missing = true
		return append(notes, fmt.Sprintf("磁盘路径是目录：%s", disk.Path))
	}
	if n.Prober == nil {
		if disk.Media == "cdrom" {
			disk.Format = "raw"
		} else {
			disk.Format = "qcow2"
		}
		return append(notes, fmt.Sprintf("未配置 qemu-img 探测，磁盘格式按默认处理：%s", filepath.Base(disk.Path)))
	}
	info, err := n.Prober.Info(ctx, disk.Path)
	if err != nil {
		if disk.Media == "cdrom" {
			disk.Format = "raw"
		}
		return append(notes, fmt.Sprintf("无法探测磁盘格式（按默认处理）：%s", filepath.Base(disk.Path)))
	}
	disk.VirtualSizeBytes = info.VirtualSize
	disk.ActualSizeBytes = info.ActualSize
	if disk.ActualSizeBytes == 0 {
		disk.ActualSizeBytes = st.Size()
	}
	if disk.VirtualSizeBytes > 0 && disk.ActualSizeBytes > disk.VirtualSizeBytes {
		notes = append(notes, fmt.Sprintf("磁盘 %s 实际大小 %d 大于虚拟容量 %d，可能为预分配/异常",
			filepath.Base(disk.Path), disk.ActualSizeBytes, disk.VirtualSizeBytes))
	}
	if disk.Media == "cdrom" {
		disk.Format = "raw"
		return notes
	}
	if f := strings.ToLower(strings.TrimSpace(info.Format)); f != "" {
		disk.Format = f
	}
	return notes
}

type argScan struct {
	inputVirtio bool
	inputUSB    bool
	extra       []string
	rng         bool
	balloon     bool
	skipped     int
	notes       []string
}

// scanAdditionalArguments strips everything the manager owns, keeps unknown
// "-device model" pairs subject to the whitelist, and extracts kernel data.
func scanAdditionalArguments(tokens []string, dataDir string, kernelPath, initrdPath, cmdline *string) argScan {
	var out argScan
	for i := 0; i < len(tokens); i++ {
		t := tokens[i]
		switch {
		case t == "-vnc":
			out.skipped++
			if i+1 < len(tokens) {
				i++
			}
		case strings.HasPrefix(t, "-vnc="):
			out.skipped++
		case t == "-append":
			out.skipped++
			if i+1 < len(tokens) {
				*cmdline = stripOneQuote(tokens[i+1])
				i++
			}
		case strings.HasPrefix(t, "-append="):
			out.skipped++
			*cmdline = stripOneQuote(strings.TrimPrefix(t, "-append="))
		case t == "-kernel":
			out.skipped++
			if i+1 < len(tokens) {
				if *kernelPath == "" {
					if p, err := resolveImage(dataDir, tokens[i+1]); err == nil {
						*kernelPath = p
					} else {
						out.notes = append(out.notes, "已忽略非法 -kernel 参数："+tokens[i+1])
					}
				}
				i++
			}
		case strings.HasPrefix(t, "-kernel="):
			out.skipped++
			if *kernelPath == "" {
				if p, err := resolveImage(dataDir, strings.TrimPrefix(t, "-kernel=")); err == nil {
					*kernelPath = p
				}
			}
		case t == "-initrd":
			out.skipped++
			if i+1 < len(tokens) {
				if *initrdPath == "" {
					if p, err := resolveImage(dataDir, tokens[i+1]); err == nil {
						*initrdPath = p
					}
				}
				i++
			}
		case strings.HasPrefix(t, "-initrd="):
			out.skipped++
			if *initrdPath == "" {
				if p, err := resolveImage(dataDir, strings.TrimPrefix(t, "-initrd=")); err == nil {
					*initrdPath = p
				}
			}
		case t == "-device":
			if i+1 >= len(tokens) {
				out.skipped++
				out.notes = append(out.notes, "已忽略不完整的 UTM -device 参数")
				continue
			}
			model := tokens[i+1]
			i++
			base := strings.ToLower(deviceBase(model))
			switch base {
			case "virtio-keyboard-pci", "virtio-tablet-pci":
				out.skipped++
				out.inputVirtio = true
			case "usb-kbd", "usb-mouse", "usb-tablet":
				out.skipped++
				out.inputUSB = true
			case "virtio-gpu-pci", "virtio-ramfb-gl", "virtio-net-pci",
				"intel-hda", "hda-duplex":
				// Managed by the builder.
				out.skipped++
			case "virtio-rng-pci":
				out.skipped++
				out.rng = true
			case "virtio-balloon-pci":
				out.skipped++
				out.balloon = true
			default:
				if err := store.ValidateDeviceModel(model); err != nil {
					out.skipped++
					out.notes = append(out.notes, "已忽略不安全的 UTM 设备："+model)
				} else {
					out.extra = append(out.extra, "-device", model)
				}
			}
		case isManagedFlag(t):
			out.skipped++
			if flagTakesValue(t) && i+1 < len(tokens) && !strings.HasPrefix(tokens[i+1], "-") {
				i++
			}
		case strings.HasPrefix(t, "-"):
			out.notes = append(out.notes, "已忽略 UTM 参数："+t)
		default:
			out.notes = append(out.notes, "已忽略 UTM 参数："+t)
		}
	}
	if out.skipped > 0 {
		out.notes = append(out.notes, fmt.Sprintf("已忽略 %d 个由管理器接管的 UTM QEMU 参数", out.skipped))
	}
	return out
}

func isManagedFlag(t string) bool {
	switch t {
	case "-S", "-daemonize", "-display", "-machine", "-accel", "-cpu", "-smp", "-m",
		"-name", "-uuid", "-rtc", "-monitor", "-serial", "-qmp", "-pidfile",
		"-drive", "-netdev", "-net", "-chardev", "-blockdev", "-bios", "-M",
		"-object", "-audio", "-audiodev", "-tpmdev", "-runas", "-sandbox",
		"-virtfs", "-fsdev", "-add-fd", "-fdset", "-iscsi", "-vga", "-parallel":
		return true
	}
	return false
}

func flagTakesValue(t string) bool {
	switch t {
	case "-S", "-daemonize":
		return false
	}
	return true
}

func deviceBase(model string) string {
	if idx := strings.IndexByte(model, ','); idx >= 0 {
		return model[:idx]
	}
	return model
}

func stripOneQuote(s string) string {
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		return s[1 : len(s)-1]
	}
	return s
}

func chooseInput(args argScan, in *plistInput) store.InputMode {
	switch {
	case args.inputUSB:
		return store.InputUSB
	case args.inputVirtio:
		return store.InputVirtIO
	}
	if in != nil && strings.EqualFold(strings.TrimSpace(in.UsbBusSupport), "Disabled") {
		return store.InputVirtIO
	}
	return store.InputUSB
}

func normalizeNetwork(nets []plistNetwork, notes *[]string) *store.Network {
	if len(nets) == 0 {
		return nil
	}
	if len(nets) > 1 {
		addNote(notes, "UTM 存在多块网卡，仅迁移第一块")
	}
	src := nets[0]
	originalMode := strings.TrimSpace(src.Mode)
	mode := "user"
	if strings.EqualFold(originalMode, "bridged") {
		mode = "bridged"
	}
	lanAccess := true
	bridge := strings.TrimSpace(src.BridgeInterface)
	switch strings.ToLower(bridge) {
	case "", "default", "automatic":
		// UTM's "Default" means let the hypervisor pick; use the manager's
		// configured bridge_if instead of passing a non-interface name.
		bridge = ""
	}
	network := &store.Network{
		Mode:         mode,
		OriginalMode: originalMode,
		Hardware:     strings.TrimSpace(src.Hardware),
		MAC:          strings.TrimSpace(src.MacAddress),
		Bridge:       bridge,
		LANAccess:    &lanAccess,
	}
	if network.Hardware == "" {
		network.Hardware = "virtio-net-pci"
	}
	if !macPattern.MatchString(network.MAC) {
		mac, err := randomMAC()
		if err == nil {
			network.MAC = mac
		} else {
			network.MAC = "52:54:00:00:00:01"
		}
		addNote(notes, "UTM MAC 非法或缺失，已生成 52:54:00 前缀的 MAC")
	}

	if mode == "bridged" {
		if len(src.PortForward) > 0 {
			addNote(notes, fmt.Sprintf("桥接模式不使用端口转发，已忽略 %d 条", len(src.PortForward)))
		}
	} else {
		sshAdded := false
		for _, pf := range src.PortForward {
			if !strings.EqualFold(strings.TrimSpace(pf.Protocol), "TCP") && pf.Protocol != "" {
				addNote(notes, fmt.Sprintf("未迁移 %s 端口转发 %d->%d", pf.Protocol, pf.HostPort, pf.GuestPort))
				continue
			}
			if pf.GuestPort == 22 {
				if sshAdded {
					continue
				}
				if pf.HostAddress != "" && pf.HostAddress != "127.0.0.1" {
					addNote(notes, fmt.Sprintf("原 SSH 转发绑定 %s，已统一改为 127.0.0.1", pf.HostAddress))
				}
				network.HostFwd = append(network.HostFwd, store.HostFwd{
					Protocol:    "tcp",
					HostAddress: "127.0.0.1",
					HostPort:    0, // app allocates from the SSH range
					GuestPort:   22,
				})
				sshAdded = true
				continue
			}
			addNote(notes, fmt.Sprintf("未迁移端口转发 %d->%d（首版只迁移 SSH/22）", pf.HostPort, pf.GuestPort))
		}
		if !sshAdded {
			network.HostFwd = append(network.HostFwd, store.HostFwd{
				Protocol:    "tcp",
				HostAddress: "127.0.0.1",
				HostPort:    0,
				GuestPort:   22,
			})
			addNote(notes, "已自动添加 SSH 转发（NAT 模式需要）")
		}
	}
	switch strings.ToLower(originalMode) {
	case "bridged":
		addNote(notes, "原网络模式 Bridged 已启用桥接；启动前需安装并运行 socket_vmnet")
	case "shared":
		addNote(notes, fmt.Sprintf("原网络模式 %s 已映射为 user NAT", originalMode))
	case "emulated":
		// Already user-mode NAT semantics.
	default:
		if mode != "bridged" {
			addNote(notes, fmt.Sprintf("未知网络模式 %q，已映射为 user NAT", originalMode))
		}
	}
	return network
}

func normalizeDisplay(displays []plistDisplay, notes *[]string) store.Display {
	disp := store.Display{XRes: 1280, YRes: 800, Hardware: "virtio-gpu-pci"}
	if len(displays) == 0 {
		return disp
	}
	hw := strings.TrimSpace(displays[0].Hardware)
	if hw == "" {
		return disp
	}
	disp.Hardware = hw
	disp.OriginalHardware = hw
	if hw != "virtio-gpu-pci" {
		addNote(notes, fmt.Sprintf("显示设备 %s 首版不启动（需要 OpenGL）", hw))
	}
	return disp
}

func randomMAC() (string, error) {
	var b [3]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return fmt.Sprintf("52:54:00:%02X:%02X:%02X", b[0], b[1], b[2]), nil
}

func (n *Normalizer) normalizeVars(ctx context.Context, b *Bundle, vm *store.VM) {
	p := filepath.Join(b.DataDir, "efi_vars.fd")
	fresh := func(reason string) {
		vm.VarsSource = "fresh"
		vm.VarsFormat = "raw"
		if n.VarsDir != "" {
			vm.VarsPath = filepath.Join(n.VarsDir, vm.ID+".fd")
		}
		if reason != "" {
			addNote(&vm.Notes, reason)
		}
	}
	if _, err := os.Stat(p); err != nil {
		fresh("UTM 未提供 efi_vars.fd，将新建 NVRAM；UEFI 启动项可能丢失")
		return
	}
	if n.Prober == nil {
		fresh("未配置 qemu-img 探测，efi_vars.fd 按新建 NVRAM 处理")
		return
	}
	info, err := n.Prober.Info(ctx, p)
	if err != nil {
		fresh(fmt.Sprintf("efi_vars.fd 探测失败（%v），将新建 NVRAM；UEFI 启动项可能丢失", err))
		return
	}
	switch strings.ToLower(strings.TrimSpace(info.Format)) {
	case "qcow2":
		if info.VirtualSize == EFIVarsSize {
			vm.VarsPath = p
			vm.VarsFormat = "qcow2"
			vm.VarsSource = "utm"
			if info.ActualSize > EFIVarsSize || len(info.Snapshots) > 0 {
				addNote(&vm.Notes, "efi_vars.fd 含 UTM 挂起快照，首版不加载挂起状态；首次启动可能 fsck")
			}
			return
		}
		fresh(fmt.Sprintf("efi_vars.fd 为 qcow2 但虚拟大小 %d 不是 64 MiB，已新建 NVRAM；UEFI 启动项可能丢失", info.VirtualSize))
	case "raw":
		if info.VirtualSize == EFIVarsSize {
			vm.VarsPath = p
			vm.VarsFormat = "raw"
			vm.VarsSource = "utm"
			return
		}
		fresh(fmt.Sprintf("efi_vars.fd 为 raw 但大小 %d 不是 64 MiB，已新建 NVRAM；UEFI 启动项可能丢失", info.VirtualSize))
	default:
		fresh(fmt.Sprintf("efi_vars.fd 格式 %q 异常，已新建 NVRAM；UEFI 启动项可能丢失", info.Format))
	}
}

func addNote(notes *[]string, note string) {
	if notes == nil || note == "" {
		return
	}
	for _, existing := range *notes {
		if existing == note {
			return
		}
	}
	*notes = append(*notes, note)
}
