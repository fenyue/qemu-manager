package qemu

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"

	"qemu-manager/internal/config"
	"qemu-manager/internal/qmerr"
	"qemu-manager/internal/store"
)

// LaunchPlan is everything needed to start one QEMU process.
type LaunchPlan struct {
	Argv        []string `json:"argv"`
	QMPPath     string   `json:"qmp_path"`
	QGAPath     string   `json:"qga_path"`
	PIDPath     string   `json:"pid_path"`
	LogPath     string   `json:"log_path"`
	VNCPort     int      `json:"vnc_port"`
	SSHHostPort int      `json:"ssh_host_port"`
	SerialPorts []int    `json:"serial_ports"`
	VarsPath    string   `json:"vars_path"`
	Warnings    []string `json:"warnings,omitempty"`
}

var cpuModelPattern = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)

// BindHost is the address VNC and SSH host forwards bind to. LAN access binds
// the configured private IPv4; everything else stays on loopback.
func BindHost(cfg config.Config, vm *store.VM) string {
	if vm != nil && vm.Network != nil && vm.Network.LANAccessEnabled() {
		if ip := strings.TrimSpace(cfg.LANIP); ip != "" {
			return ip
		}
	}
	return "127.0.0.1"
}

// QMPEndpoint returns the QMP DSN passed to -qmp and Dial. Unix platforms use
// a short unix socket. Windows has no unix sockets, so QMP listens on a
// loopback TCP port derived from the VNC port (unique per running VM), keeping
// the endpoint stable across manager restarts without another allocator.
func QMPEndpoint(cfg config.Config, vm *store.VM) string {
	if runtime.GOOS == "windows" {
		return fmt.Sprintf("tcp:127.0.0.1:%d", vm.Display.VNCPort+1000)
	}
	return "unix:" + cfg.QMPSocket(vm.ID)
}

// qgaHostGOOS is a variable so tests can exercise the Windows QGA endpoint on
// one host; production always starts at runtime.GOOS.
var qgaHostGOOS = runtime.GOOS

// QGAEndpoint returns the guest-agent chardev DSN passed to -chardev and to
// DialGuestAgent. It mirrors QMPEndpoint: unix platforms use a short unix
// socket next to the QMP sockets; Windows has no unix sockets, so the agent
// channel listens on a loopback TCP port derived from the VNC port (+2000, the
// 7910-7999 band), keeping the endpoint stable across manager restarts without
// another allocator. The offset must leave the whole band disjoint from QMP's
// +1000 band (6910-6999): with the earlier +1001, VM 5910's QGA port collided
// with the adjacent VM 5911's QMP port (both 6911).
//
// Windows backend choice — loopback TCP, not a named pipe:
//   - Precedent: QMP on Windows already listens on loopback TCP derived from
//     the VNC port (this file's QMPEndpoint comment), so the port scheme and
//     lifecycle are proven for this codebase.
//   - Go's standard library net.Dialer cannot dial Windows named pipes, and
//     DialGuestAgent shares that dialer across platforms; TCP keeps one
//     net.Conn grammar instead of adding a pipe-only client path.
//   - QEMU's socket chardev accepts host=.../port=... on Windows exactly as it
//     does for the serial consoles this file already emits.
func QGAEndpoint(cfg config.Config, vm *store.VM) string {
	if qgaHostGOOS == "windows" {
		return fmt.Sprintf("tcp:127.0.0.1:%d", vm.Display.VNCPort+2000)
	}
	return "unix:" + cfg.QGASocket(vm.ID)
}

// qgaChardevSpec renders the -chardev socket value for one QGA endpoint,
// mirroring the serial-console chardev form used in this file. tcp endpoints
// carry host:port and need the two fields split for QEMU; anything else is a
// caller bug surfaced as an error.
func qgaChardevSpec(endpoint string) (string, error) {
	if strings.HasPrefix(endpoint, "tcp:") {
		host, port, err := net.SplitHostPort(strings.TrimPrefix(endpoint, "tcp:"))
		if err != nil {
			return "", fmt.Errorf("QGA tcp endpoint %q 非法: %w", endpoint, err)
		}
		return fmt.Sprintf("socket,id=qga,host=%s,port=%s,server=on,wait=off", host, port), nil
	}
	return "socket,id=qga,path=" + strings.TrimPrefix(endpoint, "unix:") + ",server=on,wait=off", nil
}

// audioHostGOOS is a variable so tests can exercise every platform's audio
// backend on one host; production always starts at runtime.GOOS.
var audioHostGOOS = runtime.GOOS

// audioBackend returns the -audiodev driver for this host. QM_AUDIO_BACKEND
// overrides the platform default and is passed through without validation: an
// unknown driver makes QEMU fail loudly at startup instead of being ignored.
func audioBackend() string {
	if v := strings.TrimSpace(os.Getenv("QM_AUDIO_BACKEND")); v != "" {
		return v
	}
	switch audioHostGOOS {
	case "darwin":
		return "coreaudio"
	case "windows":
		return "dsound"
	default:
		return "pipewire"
	}
}

// BuildPlan is a pure argv builder: no processes, no file creation, no port
// probes. Only os.Stat is used to turn missing required files into clear errors.
func BuildPlan(cfg config.Config, vm *store.VM) (LaunchPlan, error) {
	var plan LaunchPlan
	if vm == nil {
		return plan, qmerr.New("invalid_argument", 400, "VM 记录为空")
	}
	if vm.StartBlocked {
		return plan, qmerr.New("vm_blocked", 409, "该虚拟机首版禁止启动").
			WithDetail("reasons", vm.StartBlockReasons)
	}
	plan = LaunchPlan{
		QMPPath:     QMPEndpoint(cfg, vm),
		QGAPath:     QGAEndpoint(cfg, vm),
		PIDPath:     cfg.PIDFile(vm.ID),
		LogPath:     cfg.LogPath(vm.ID),
		VNCPort:     vm.Display.VNCPort,
		VarsPath:    vm.VarsPath,
		SerialPorts: nil,
	}
	if err := store.ValidateVM(vm); err != nil {
		return plan, err
	}
	if !fileExists(cfg.QEMUBin) {
		return plan, qmerr.New("qemu_not_found", 503,
			fmt.Sprintf("QEMU 不存在：%s", cfg.QEMUBin)).WithDetail("path", cfg.QEMUBin)
	}

	machine := strings.TrimSpace(vm.Machine)
	if machine == "" {
		machine = config.HostMachine()
	}
	argv := []string{cfg.QEMUBin,
		"-machine", machine,
	}
	cpuModel := strings.TrimSpace(vm.CPUModel)
	switch vm.Accel {
	case "hvf":
		argv = append(argv, "-accel", "hvf")
		if cpuModel == "" {
			cpuModel = "host"
		}
	case "kvm":
		argv = append(argv, "-accel", "kvm")
		if cpuModel == "" {
			cpuModel = "host"
		}
	case "whpx":
		argv = append(argv, "-accel", "whpx")
		if cpuModel == "" {
			cpuModel = "max"
		}
	case "tcg":
		accel := "tcg"
		if vm.TCGThreadMulti {
			accel += ",thread=multi"
		}
		tb := vm.TCGSizeMB
		if tb == 0 {
			tb = 512
		}
		accel += fmt.Sprintf(",tb-size=%d", tb)
		argv = append(argv, "-accel", accel)
		if cpuModel == "" {
			cpuModel = config.DefaultCPUModel("tcg")
		}
	default:
		return plan, qmerr.New("invalid_argument", 400, "accel 必须是 hvf/kvm/whpx/tcg").WithDetail("field", "accel")
	}
	if !cpuModelPattern.MatchString(cpuModel) {
		return plan, qmerr.New("invalid_argument", 400,
			fmt.Sprintf("CPU 型号 %q 含非法字符（不支持 features 串）", cpuModel)).WithDetail("field", "cpu_model")
	}
	argv = append(argv, "-cpu", cpuModel)
	// A portable qemu/ directory ships its own firmware/keymaps. -L keeps QEMU
	// from mixing them with a Homebrew/UTM installation; it is only emitted
	// when the sibling share/qemu exists, so system QEMU argv stays unchanged.
	if share := managedShareDir(cfg.QEMUBin); share != "" {
		argv = append(argv, "-L", share)
	}

	if vm.CPUs < 1 || vm.CPUs > 16 {
		return plan, qmerr.New("invalid_argument", 400, "CPU 数量必须在 1-16").WithDetail("field", "cpus")
	}
	argv = append(argv, "-smp", fmt.Sprintf("%d,sockets=1,cores=%d,threads=1", vm.CPUs, vm.CPUs))
	argv = append(argv, "-m", fmt.Sprintf("%d", vm.MemoryMB))
	argv = append(argv, "-name", sanitizeQEMUName(vm.Name, vm.ID))
	argv = append(argv, "-uuid", vm.ID)
	argv = append(argv, "-nodefaults", "-no-user-config", "-display", "none")

	if plan.VNCPort < cfg.Ports.VNC.Start || plan.VNCPort > cfg.Ports.VNC.End {
		return plan, qmerr.New("invalid_port", 409,
			fmt.Sprintf("VNC 端口 %d 未分配或不在 %s", plan.VNCPort, cfg.Ports.VNC)).
			WithDetail("port", plan.VNCPort)
	}
	lanIP := ""
	lanWarning := ""
	if vm.Network != nil {
		if vm.Network.LANAccessEnabled() {
			lanIP = strings.TrimSpace(cfg.LANIP)
			if lanIP == "" {
				lanWarning = "未检测到局域网 IPv4 地址，VNC/SSH 仅绑定 127.0.0.1；可用 QM_LAN_IP 指定"
			}
		} else {
			lanWarning = "已关闭局域网访问，VNC/SSH 仅绑定 127.0.0.1"
		}
	}
	if lanIP != "" && !isIPv4Literal(lanIP) {
		return plan, qmerr.New("invalid_argument", 400,
			fmt.Sprintf("局域网 IPv4 地址非法：%q", lanIP)).WithDetail("field", "lan_ip")
	}
	bindHost := "127.0.0.1"
	if lanIP != "" {
		bindHost = lanIP
	}
	// share=ignore accepts every client regardless of its shared flag. QEMU's
	// default allow-exclusive lets TigerVNC (which asks for exclusive) evict a
	// simultaneous noVNC browser, while force-shared refuses TigerVNC entirely.
	// lossy=on enables adaptive Tight/JPEG updates; without it QEMU ignores the
	// client's Quality level pseudo-encoding used by the noVNC quality slider.
	argv = append(argv, "-vnc", fmt.Sprintf("%s:%d,share=ignore,lossy=on", bindHost, plan.VNCPort-5900))
	if strings.HasPrefix(plan.QMPPath, "unix:") && len(plan.QMPPath)-len("unix:") > 103 {
		return plan, qmerr.New("invalid_argument", 400, "QMP socket 路径超过 unix socket 上限").
			WithDetail("path", plan.QMPPath)
	}
	if strings.HasPrefix(plan.QGAPath, "unix:") && len(plan.QGAPath)-len("unix:") > 103 {
		return plan, qmerr.New("invalid_argument", 400, "QGA socket 路径超过 unix socket 上限").
			WithDetail("path", plan.QGAPath)
	}
	argv = append(argv, "-qmp", plan.QMPPath+",server=on,wait=off")
	argv = append(argv, "-pidfile", plan.PIDPath)
	if vm.RTCLocalTime {
		argv = append(argv, "-rtc", "base=localtime")
	}

	switch vm.Firmware {
	case store.FirmwareUEFI:
		if vm.VarsPath == "" {
			return plan, qmerr.New("vars_missing", 409, "UEFI VM 缺少 vars 路径").WithDetail("id", vm.ID)
		}
		if vm.VarsFormat != "qcow2" && vm.VarsFormat != "raw" {
			return plan, qmerr.New("vars_missing", 409,
				fmt.Sprintf("UEFI vars 格式 %q 非法", vm.VarsFormat)).WithDetail("path", vm.VarsPath)
		}
		if !fileExists(vm.VarsPath) {
			return plan, qmerr.New("vars_missing", 409,
				fmt.Sprintf("UEFI vars 文件不存在：%s", vm.VarsPath)).WithDetail("path", vm.VarsPath)
		}
		if !fileExists(cfg.FirmwareCode) {
			return plan, qmerr.New("firmware_missing", 503,
				fmt.Sprintf("UEFI code 固件不存在：%s", cfg.FirmwareCode)).WithDetail("path", cfg.FirmwareCode)
		}
		argv = append(argv,
			"-drive", "if=pflash,format=raw,unit=0,file="+cfg.FirmwareCode+",readonly=on,file.locking=off",
			"-drive", "if=pflash,format="+vm.VarsFormat+",unit=1,file="+vm.VarsPath,
		)
	case store.FirmwareKernel:
		if vm.KernelPath == "" || !fileExists(vm.KernelPath) {
			return plan, qmerr.New("kernel_missing", 409,
				fmt.Sprintf("内核文件不存在：%s", vm.KernelPath)).WithDetail("path", vm.KernelPath)
		}
		argv = append(argv, "-kernel", vm.KernelPath)
		if vm.InitrdPath != "" {
			if !fileExists(vm.InitrdPath) {
				return plan, qmerr.New("kernel_missing", 409,
					fmt.Sprintf("initrd 文件不存在：%s", vm.InitrdPath)).WithDetail("path", vm.InitrdPath)
			}
			argv = append(argv, "-initrd", vm.InitrdPath)
		}
		if vm.KernelCmdline != "" {
			// One argv element; never split or re-quote the kernel command line.
			argv = append(argv, "-append", vm.KernelCmdline)
		}
	default:
		return plan, qmerr.New("invalid_argument", 400, "未知 firmware").WithDetail("field", "firmware")
	}

	needUSB := vm.Input == store.InputUSB
	for _, d := range vm.Disks {
		if d.Path == "" && d.Media == "cdrom" {
			continue
		}
		if d.Interface == "usb" || (d.Media == "cdrom" && d.Interface == "") {
			needUSB = true
		}
	}
	xhciEmitted := false
	if needUSB && hasUSBDisks(vm.Disks) {
		argv = append(argv, "-device", "qemu-xhci,id=usb-bus")
		xhciEmitted = true
	}

	boot := 0
	nvmeSerial := strings.ReplaceAll(vm.ID, "-", "")
	if len(nvmeSerial) > 20 {
		nvmeSerial = nvmeSerial[:20]
	}
	for _, d := range vm.Disks {
		if d.Path == "" && d.Media == "cdrom" {
			continue
		}
		if !fileExists(d.Path) {
			return plan, qmerr.New("disk_missing", 409,
				fmt.Sprintf("磁盘文件不存在：%s", d.Path)).WithDetail("path", d.Path)
		}
		driveID := fmt.Sprintf("drive%d", boot)
		switch {
		case d.Media == "cdrom" && (d.Interface == "" || d.Interface == "usb"):
			drive := fmt.Sprintf("if=none,id=%s,media=cdrom,readonly=on,file=%s,format=raw,file.locking=off", driveID, d.Path)
			argv = append(argv, "-drive", drive)
			argv = append(argv, "-device", fmt.Sprintf("usb-storage,drive=%s,removable=on,bootindex=%d", driveID, boot))
		case d.Media == "cdrom":
			drive := fmt.Sprintf("if=none,id=%s,media=cdrom,readonly=on,file=%s,format=raw,file.locking=off", driveID, d.Path)
			argv = append(argv, "-drive", drive)
			switch d.Interface {
			case "virtio":
				argv = append(argv, "-device", fmt.Sprintf("virtio-blk-pci,drive=%s,bootindex=%d", driveID, boot))
			case "nvme":
				argv = append(argv, "-device", fmt.Sprintf("nvme,drive=%s,serial=%s,bootindex=%d", driveID, nvmeSerialFor(nvmeSerial, boot), boot))
			default:
				return plan, qmerr.New("invalid_argument", 400,
					fmt.Sprintf("未知光盘接口 %q", d.Interface)).WithDetail("path", d.Path)
			}
		default:
			format := d.Format
			if format == "" {
				format = "qcow2"
			}
			drive := fmt.Sprintf("if=none,id=%s,file=%s,format=%s", driveID, d.Path, format)
			if d.ReadOnly {
				drive += ",readonly=on,file.locking=off"
			} else if format == "qcow2" {
				drive += ",discard=unmap,detect-zeroes=unmap"
			}
			argv = append(argv, "-drive", drive)
			switch d.Interface {
			case "virtio":
				argv = append(argv, "-device", fmt.Sprintf("virtio-blk-pci,drive=%s,bootindex=%d", driveID, boot))
			case "nvme":
				argv = append(argv, "-device", fmt.Sprintf("nvme,drive=%s,serial=%s,bootindex=%d", driveID, nvmeSerialFor(nvmeSerial, boot), boot))
			case "usb":
				argv = append(argv, "-device", fmt.Sprintf("usb-storage,drive=%s,removable=on,bootindex=%d", driveID, boot))
			default:
				return plan, qmerr.New("invalid_argument", 400,
					fmt.Sprintf("未知磁盘接口 %q", d.Interface)).WithDetail("path", d.Path)
			}
		}
		boot++
	}

	// Every NIC shares one argv grammar: the primary Network (when present)
	// keeps hostfwd/SSHHostPort handling, extras only get a plain user or
	// bridged netdev. netdev ids are assigned in order (net0, net1, ...).
	networks := make([]*store.Network, 0, 1+len(vm.ExtraNetworks))
	if vm.Network != nil {
		networks = append(networks, vm.Network)
	}
	for i := range vm.ExtraNetworks {
		networks = append(networks, &vm.ExtraNetworks[i])
	}
	seenMAC := make(map[string]int, len(networks))
	bridgedCount := 0
	clientPrefixed := false
	for idx, n := range networks {
		netdevID := fmt.Sprintf("net%d", idx)
		primary := idx == 0 && vm.Network != nil
		fieldPrefix := fmt.Sprintf("extra_networks[%d]", idx)
		if vm.Network != nil {
			if primary {
				fieldPrefix = "network"
			} else {
				fieldPrefix = fmt.Sprintf("extra_networks[%d]", idx-1)
			}
		}
		mac := strings.TrimSpace(n.MAC)
		if mac == "" {
			return plan, qmerr.New("invalid_argument", 400, "网卡 MAC 缺失").
				WithDetail("field", fieldPrefix+".mac")
		}
		canonical := normalizeMAC(mac)
		if canonical == "" {
			canonical = strings.ToUpper(mac)
		}
		if prev, dup := seenMAC[canonical]; dup {
			return plan, qmerr.New("invalid_argument", 400,
				fmt.Sprintf("网卡 MAC %s 与网卡 %d 重复", mac, prev)).
				WithDetail("field", fieldPrefix+".mac")
		}
		seenMAC[canonical] = idx
		hw := strings.TrimSpace(n.Hardware)
		if hw == "" {
			hw = "virtio-net-pci"
		}
		if hw != "virtio-net-pci" && hw != "virtio-net-device" && hw != "e1000e" {
			return plan, qmerr.New("invalid_argument", 400,
				fmt.Sprintf("网卡型号 %q 不受支持（virtio-net-pci/virtio-net-device/e1000e）", hw)).
				WithDetail("field", fieldPrefix+".hardware")
		}
		argv = append(argv, "-device", hw+",mac="+mac+",netdev="+netdevID)
		mode := strings.ToLower(strings.TrimSpace(n.Mode))
		if mode == "" {
			mode = "user"
		}
		switch mode {
		case "user":
			netdev := "user,id=" + netdevID
			// Only the primary NIC owns host forwards; extras never emit
			// hostfwd even if a record carries stale HostFwd entries.
			if primary {
				for _, fwd := range n.HostFwd {
					if fwd.Protocol != "tcp" {
						return plan, qmerr.New("invalid_argument", 400,
							fmt.Sprintf("首版只支持 TCP 转发，收到 %q", fwd.Protocol)).WithDetail("protocol", fwd.Protocol)
					}
					if fwd.HostPort < cfg.Ports.SSH.Start || fwd.HostPort > cfg.Ports.SSH.End {
						return plan, qmerr.New("invalid_port", 409,
							fmt.Sprintf("SSH 主机端口 %d 未分配或不在 %s", fwd.HostPort, cfg.Ports.SSH)).
							WithDetail("port", fwd.HostPort)
					}
					if fwd.GuestPort < 1 || fwd.GuestPort > 65535 {
						return plan, qmerr.New("invalid_argument", 400, "guest 端口非法").
							WithDetail("guest_port", fwd.GuestPort)
					}
					host := strings.TrimSpace(fwd.HostAddress)
					if host != "" && host != "127.0.0.1" && host != lanIP {
						return plan, qmerr.New("invalid_argument", 400,
							fmt.Sprintf("端口转发绑定地址 %q 不受支持（仅 127.0.0.1 或局域网地址）", host)).
							WithDetail("host", host)
					}
					netdev += fmt.Sprintf(",hostfwd=tcp:127.0.0.1:%d-:%d", fwd.HostPort, fwd.GuestPort)
					if lanIP != "" {
						netdev += fmt.Sprintf(",hostfwd=tcp:%s:%d-:%d", lanIP, fwd.HostPort, fwd.GuestPort)
					}
					if plan.SSHHostPort == 0 && fwd.GuestPort == 22 {
						plan.SSHHostPort = fwd.HostPort
					}
				}
			}
			argv = append(argv, "-netdev", netdev)
			if primary && strings.EqualFold(strings.TrimSpace(n.OriginalMode), "bridged") {
				plan.Warnings = append(plan.Warnings,
					"该虚拟机原为 UTM Bridged，当前仍是 user NAT；停止后可在设置里切换为桥接")
			}
		case "bridged":
			bridgedCount++
			if bridgedCount > 1 {
				return plan, qmerr.New("invalid_argument", 400,
					"同一虚拟机最多一块桥接网卡：socket_vmnet 一次只能提供一条桥接通道").
					WithDetail("field", "extra_networks")
			}
			if runtime.GOOS != "darwin" {
				return plan, qmerr.New("unsupported_network_mode", 400,
					"桥接模式仅支持 macOS（socket_vmnet）").WithDetail("field", fieldPrefix+".mode")
			}
			bridge := strings.TrimSpace(n.Bridge)
			if bridge == "" {
				bridge = strings.TrimSpace(cfg.BridgedInterface)
			}
			if bridge == "" {
				return plan, qmerr.New("network_unavailable", 503,
					"桥接模式缺少网络接口：请设置 bridge_if 或 network.bridge").
					WithDetail("field", fieldPrefix+".bridge")
			}
			client := strings.TrimSpace(cfg.SocketVMNetClient)
			if client == "" || !fileExists(client) {
				return plan, qmerr.New("network_unavailable", 503,
					fmt.Sprintf("桥接模式需要 socket_vmnet_client，未找到 %q；请先运行“启用桥接网络”脚本或 brew install socket_vmnet", client)).
					WithDetail("socket_vmnet_client", client)
			}
			socket := strings.TrimSpace(cfg.SocketVMNetSocket)
			if socket == "" {
				socket = "/var/run/socket_vmnet.bridged." + bridge
			}
			if !pathExists(socket) {
				return plan, qmerr.New("network_unavailable", 503,
					fmt.Sprintf("桥接服务未运行：%s 不存在；请先启用 socket_vmnet bridged %s", socket, bridge)).
					WithDetail("socket", socket)
			}
			argv = append(argv, "-netdev", "socket,id="+netdevID+",fd=3")
			// socket_vmnet_client connects to the root daemon and execs QEMU with
			// the socket on fd 3; PID, process group and QMP remain QEMU's. It is
			// prepended once even when other user NICs exist alongside the bridge.
			if !clientPrefixed {
				argv = append([]string{client, socket}, argv...)
				clientPrefixed = true
			}
			plan.Warnings = append(plan.Warnings,
				fmt.Sprintf("桥接模式：客户机通过 %s 获取局域网 IP，hostfwd 已禁用", bridge))
		default:
			return plan, qmerr.New("invalid_argument", 400,
				fmt.Sprintf("网络模式 %q 不受支持（user/bridged）", n.Mode)).
				WithDetail("field", fieldPrefix+".mode")
		}
		switch strings.ToLower(strings.TrimSpace(n.OriginalMode)) {
		case "shared":
			plan.Warnings = append(plan.Warnings,
				fmt.Sprintf("原网络模式 %s 已映射为 user NAT", n.OriginalMode))
		}
	}
	if lanWarning != "" {
		plan.Warnings = append(plan.Warnings, lanWarning)
	}

	hw := strings.TrimSpace(vm.Display.Hardware)
	if hw != "" && hw != "virtio-gpu-pci" {
		return plan, qmerr.New("vm_blocked", 409,
			fmt.Sprintf("显示设备 %s 需要 OpenGL，首版仅支持 virtio-gpu-pci", hw)).
			WithDetail("hardware", hw)
	}
	xres, yres := vm.Display.XRes, vm.Display.YRes
	if xres == 0 {
		xres = 1280
	}
	if yres == 0 {
		yres = 800
	}
	argv = append(argv, "-device", fmt.Sprintf("virtio-gpu-pci,xres=%d,yres=%d", xres, yres))

	switch vm.Input {
	case store.InputVirtIO:
		argv = append(argv, "-device", "virtio-keyboard-pci", "-device", "virtio-tablet-pci")
	case store.InputUSB:
		if !xhciEmitted {
			argv = append(argv, "-device", "qemu-xhci,id=usb-bus")
			xhciEmitted = true
		}
		argv = append(argv,
			"-device", "usb-tablet,bus=usb-bus.0",
			"-device", "usb-kbd,bus=usb-bus.0",
		)
	case store.InputNone:
		// No input devices.
	default:
		return plan, qmerr.New("invalid_argument", 400, "未知输入类型").WithDetail("field", "input")
	}

	// Text clipboard via SPICE agent. The guest must run spice-vdagent; file
	// transfer is deliberately not implemented.
	virtioSerialEmitted := hasExtraDevice(vm.ExtraArgs, "virtio-serial-pci")
	argv = append(argv, "-chardev", "qemu-vdagent,id=vdagent,clipboard=on")
	if !virtioSerialEmitted {
		argv = append(argv, "-device", "virtio-serial-pci")
		virtioSerialEmitted = true
	}
	argv = append(argv, "-device", "virtserialport,chardev=vdagent,name=com.redhat.spice.0")

	// Guest agent channel: qemu-guest-agent in the guest answers the
	// line-based agent JSON protocol on org.qemu.guest_agent.0, and the
	// manager dials the socket host-side to collect guest IPs.
	// server=on,wait=off accepts the host connection whether or not the guest
	// has attached an agent; a missing agent only makes the channel silent.
	qgaSpec, err := qgaChardevSpec(plan.QGAPath)
	if err != nil {
		return plan, qmerr.New("invalid_argument", 400, err.Error()).WithDetail("path", plan.QGAPath)
	}
	argv = append(argv, "-chardev", qgaSpec)
	if !virtioSerialEmitted {
		argv = append(argv, "-device", "virtio-serial-pci")
	}
	argv = append(argv, "-device", "virtserialport,chardev=qga,name=org.qemu.guest_agent.0")

	for i, ser := range vm.Serial {
		if ser.Port < cfg.Ports.Serial.Start || ser.Port > cfg.Ports.Serial.End {
			return plan, qmerr.New("invalid_port", 409,
				fmt.Sprintf("串口端口 %d 未分配或不在 %s", ser.Port, cfg.Ports.Serial)).
				WithDetail("port", ser.Port)
		}
		argv = append(argv,
			"-chardev", fmt.Sprintf("socket,id=ser%d,host=127.0.0.1,port=%d,server=on,wait=off", i, ser.Port),
			"-device", fmt.Sprintf("pci-serial,chardev=ser%d", i),
		)
		plan.SerialPorts = append(plan.SerialPorts, ser.Port)
	}

	if vm.RNG {
		argv = append(argv, "-device", "virtio-rng-pci")
	}
	if vm.Balloon {
		argv = append(argv, "-device", "virtio-balloon-pci")
	}
	if vm.Audio {
		argv = append(argv,
			"-audiodev", audioBackend()+",id=audio0",
			"-device", "intel-hda",
			"-device", "hda-duplex,audiodev=audio0",
		)
	}

	if len(vm.ExtraArgs) > 0 {
		if err := store.ValidateExtraArgs(vm.ExtraArgs); err != nil {
			return plan, err
		}
		argv = append(argv, vm.ExtraArgs...)
	}

	plan.Argv = argv
	return plan, nil
}

// nvmeSerialFor keeps each namespace's serial unique and within QEMU's 20-byte
// limit. A duplicate serial makes the guest see ambiguous namespaces.
func nvmeSerialFor(base string, boot int) string {
	if len(base) > 18 {
		base = base[:18]
	}
	return fmt.Sprintf("%s%02d", base, boot)
}

func hasUSBDisks(disks []store.Disk) bool {
	for _, d := range disks {
		if d.Path == "" {
			continue
		}
		if d.Interface == "usb" || (d.Media == "cdrom" && d.Interface == "") {
			return true
		}
	}
	return false
}

// hasExtraDevice reports whether ExtraArgs already adds this -device model.
func hasExtraDevice(args []string, model string) bool {
	for i := 0; i+1 < len(args); i += 2 {
		if args[i] != "-device" {
			continue
		}
		value := args[i+1]
		if idx := strings.IndexByte(value, ','); idx >= 0 {
			value = value[:idx]
		}
		if strings.EqualFold(strings.TrimSpace(value), model) {
			return true
		}
	}
	return false
}

func isIPv4Literal(s string) bool {
	if strings.Contains(s, ":") {
		return false
	}
	ip := net.ParseIP(s)
	return ip != nil && ip.To4() != nil
}

// managedShareDir returns the share/qemu directory that belongs to a portable
// qemu/ tree (qemu/bin/qemu-system-* or qemu/qemu-system-*), or "" for a system
// install. A Homebrew binary also has <prefix>/share/qemu, but that tree is
// already found by QEMU itself; passing -L there would override the system
// firmware search path for no reason.
func managedShareDir(qemuBin string) string {
	if strings.TrimSpace(qemuBin) == "" {
		return ""
	}
	binDir := filepath.Dir(qemuBin)
	var dir string
	switch {
	case filepath.Base(binDir) == "qemu":
		dir = filepath.Join(binDir, "share", "qemu")
	case filepath.Base(binDir) == "bin" && filepath.Base(filepath.Dir(binDir)) == "qemu":
		dir = filepath.Join(binDir, "..", "share", "qemu")
	default:
		return ""
	}
	st, err := os.Stat(dir)
	if err != nil || !st.IsDir() {
		return ""
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return filepath.Clean(dir)
	}
	return abs
}

func fileExists(path string) bool {
	if path == "" {
		return false
	}
	st, err := os.Stat(path)
	return err == nil && st.Mode().IsRegular()
}

// pathExists accepts any filesystem object: the socket_vmnet daemon endpoint
// is a unix socket, not a regular file.
func pathExists(path string) bool {
	if path == "" {
		return false
	}
	_, err := os.Stat(path)
	return err == nil
}

func sanitizeQEMUName(name, id string) string {
	var b strings.Builder
	for _, r := range name {
		switch {
		case r >= 'A' && r <= 'Z', r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '.', r == '_', r == '-':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	out := b.String()
	if out == "" {
		out = id
		if len(out) > 8 {
			out = out[:8]
		}
	}
	if len(out) > 64 {
		out = out[:64]
	}
	return out
}
