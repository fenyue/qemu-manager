package qemu

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"qemu-manager/internal/config"
	"qemu-manager/internal/qmerr"
	"qemu-manager/internal/store"
)

// Kind names one port pool.
type Kind string

const (
	PortVNC    Kind = "vnc"
	PortSSH    Kind = "ssh"
	PortSerial Kind = "serial"
)

// ProbeFunc returns nil when the port can be bound on 127.0.0.1. Tests inject a
// fake so allocation never touches real sockets.
type ProbeFunc func(port int) error

// Allocator assigns and validates host ports. Allocation is persisted by the
// caller (app) immediately after Assign returns.
type Allocator struct {
	cfg   config.Config
	probe ProbeFunc
	mu    sync.Mutex
}

// NewAllocator uses the real loopback bind probe.
func NewAllocator(cfg config.Config) *Allocator {
	return &Allocator{cfg: cfg, probe: ProbePort}
}

// NewAllocatorWithProbe is the test seam.
func NewAllocatorWithProbe(cfg config.Config, probe ProbeFunc) *Allocator {
	if probe == nil {
		probe = ProbePort
	}
	return &Allocator{cfg: cfg, probe: probe}
}

// ProbePort tries to bind 127.0.0.1:port and close it immediately.
func ProbePort(port int) error {
	return ProbePortOn("127.0.0.1", port)
}

// ProbePortOn tries to bind ip:port and close it immediately. It mirrors the
// actual QEMU bind address instead of always probing loopback.
func ProbePortOn(ip string, port int) error {
	ln, err := net.Listen("tcp4", net.JoinHostPort(ip, strconv.Itoa(port)))
	if err != nil {
		return err
	}
	return ln.Close()
}

// BindAddrs returns the addresses QEMU will bind for VNC and SSH: loopback,
// plus cfg.LANIP when LAN access is enabled and the address is a valid IPv4
// literal (args.go rejects anything else before spawning QEMU).
func BindAddrs(cfg config.Config, vm *store.VM) []string {
	addrs := []string{"127.0.0.1"}
	if vm == nil || vm.Network == nil || !vm.Network.LANAccessEnabled() {
		return addrs
	}
	ip := strings.TrimSpace(cfg.LANIP)
	if ip == "" || ip == "127.0.0.1" || !isIPv4Literal(ip) {
		return addrs
	}
	return append(addrs, ip)
}

// ProbeBindable checks every address QEMU will bind. A port busy on only the
// LAN address (seen in the 5910-only-on-192.168.1.51 incident) must fail here.
func ProbeBindable(cfg config.Config, vm *store.VM, port int) error {
	for _, ip := range BindAddrs(cfg, vm) {
		if err := ProbePortOn(ip, port); err != nil {
			return fmt.Errorf("%s:%d: %w", ip, port, err)
		}
	}
	return nil
}

// PortHolder returns "PID <pid>（<command>）" for the process listening on the
// port, or an empty string when lsof is unavailable, the port is free, or the
// output cannot be parsed. It never fails: the holder is display-only.
func PortHolder(port int) string {
	if port <= 0 {
		return ""
	}
	lsof := findLsof()
	if lsof == "" {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, lsof,
		"-nP", fmt.Sprintf("-iTCP:%d", port), "-sTCP:LISTEN", "-Fpc").Output()
	if err != nil {
		var exitErr *exec.ExitError
		// lsof exits 1 when nothing matches but may still print partial output
		// (same measured behaviour as the disk checker in locks.go).
		if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 {
			return ""
		}
	}
	return parsePortHolder(string(out))
}

func findLsof() string {
	if path, err := exec.LookPath("lsof"); err == nil {
		return path
	}
	for _, path := range []string{"/usr/sbin/lsof", "/usr/bin/lsof"} {
		if st, err := os.Stat(path); err == nil && !st.IsDir() {
			return path
		}
	}
	return ""
}

func parsePortHolder(out string) string {
	pid := 0
	command := ""
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimRight(line, "\r")
		if line == "" {
			continue
		}
		switch line[0] {
		case 'p':
			if pid == 0 {
				pid, _ = strconv.Atoi(line[1:])
			}
		case 'c':
			if pid > 0 && command == "" {
				command = line[1:]
			}
		}
	}
	if pid <= 0 {
		return ""
	}
	if command == "" {
		return fmt.Sprintf("PID %d", pid)
	}
	return fmt.Sprintf("PID %d（%s）", pid, command)
}

func (a *Allocator) rangeFor(kind Kind) (config.Range, error) {
	switch kind {
	case PortVNC:
		return a.cfg.Ports.VNC, nil
	case PortSSH:
		return a.cfg.Ports.SSH, nil
	case PortSerial:
		return a.cfg.Ports.Serial, nil
	default:
		return config.Range{}, qmerr.New("invalid_argument", 400, fmt.Sprintf("未知端口类型 %q", kind))
	}
}

func (a *Allocator) isReserved(port int) bool {
	if port == a.cfg.ManagerPort() {
		return true
	}
	for _, rp := range a.cfg.ReservedPorts {
		if rp == port {
			return true
		}
	}
	return false
}

// Next returns the first free port of kind. Ports that are reserved, already
// used by another VM, or cannot be bound are skipped.
func (a *Allocator) Next(kind Kind, used map[int]string) (int, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.nextLocked(kind, used)
}

func (a *Allocator) nextLocked(kind Kind, used map[int]string) (int, error) {
	r, err := a.rangeFor(kind)
	if err != nil {
		return 0, err
	}
	for p := r.Start; p <= r.End; p++ {
		if a.isReserved(p) {
			continue
		}
		if _, exists := used[p]; exists {
			continue
		}
		if a.probe != nil {
			if err := a.probe(p); err != nil {
				continue
			}
		}
		return p, nil
	}
	return 0, qmerr.New("port_in_use", 409,
		fmt.Sprintf("%s 端口范围 %s 已无可用端口", kind, r)).WithDetail("kind", string(kind))
}

// Validate checks one explicitly requested port.
func (a *Allocator) Validate(kind Kind, port int, used map[int]string) error {
	r, err := a.rangeFor(kind)
	if err != nil {
		return err
	}
	if !r.Contains(port) {
		return qmerr.New("invalid_port", 400,
			fmt.Sprintf("%s 端口 %d 不在范围 %s", kind, port, r)).
			WithDetail("port", port).WithDetail("kind", string(kind))
	}
	if a.isReserved(port) {
		return qmerr.New("port_reserved", 409,
			fmt.Sprintf("%s 端口 %d 为保留端口", kind, port)).
			WithDetail("port", port).WithDetail("kind", string(kind))
	}
	if owner, exists := used[port]; exists && owner != "" {
		return qmerr.New("port_in_use", 409,
			fmt.Sprintf("%s 端口 %d 已被 VM %s 占用", kind, port, owner)).
			WithDetail("port", port).WithDetail("kind", string(kind)).WithDetail("owner", owner)
	}
	return nil
}

// Assign fills every zero port and validates every explicit one. used must not
// contain the VM's own ports; newly assigned ports are added to it.
func (a *Allocator) Assign(vm *store.VM, used map[int]string) error {
	if vm == nil {
		return qmerr.New("invalid_argument", 400, "VM 记录为空")
	}
	if used == nil {
		used = make(map[int]string)
	}
	a.mu.Lock()
	defer a.mu.Unlock()

	if vm.Display.VNCPort == 0 {
		p, err := a.nextLocked(PortVNC, used)
		if err != nil {
			return err
		}
		vm.Display.VNCPort = p
		used[p] = vm.ID
	} else if err := a.validateLocked(PortVNC, vm.Display.VNCPort, used); err != nil {
		return err
	}

	if vm.Network != nil {
		for i := range vm.Network.HostFwd {
			fwd := &vm.Network.HostFwd[i]
			if fwd.HostPort == 0 {
				p, err := a.nextLocked(PortSSH, used)
				if err != nil {
					return err
				}
				fwd.HostPort = p
				used[p] = vm.ID
				continue
			}
			if err := a.validateLocked(PortSSH, fwd.HostPort, used); err != nil {
				return err
			}
		}
	}

	for i := range vm.Serial {
		if vm.Serial[i].Port == 0 {
			p, err := a.nextLocked(PortSerial, used)
			if err != nil {
				return err
			}
			vm.Serial[i].Port = p
			used[p] = vm.ID
			continue
		}
		if err := a.validateLocked(PortSerial, vm.Serial[i].Port, used); err != nil {
			return err
		}
	}
	return nil
}

func (a *Allocator) validateLocked(kind Kind, port int, used map[int]string) error {
	// Caller holds a.mu; share the same checks as Validate.
	r, err := a.rangeFor(kind)
	if err != nil {
		return err
	}
	if !r.Contains(port) {
		return qmerr.New("invalid_port", 400,
			fmt.Sprintf("%s 端口 %d 不在范围 %s", kind, port, r)).
			WithDetail("port", port).WithDetail("kind", string(kind))
	}
	if a.isReserved(port) {
		return qmerr.New("port_reserved", 409,
			fmt.Sprintf("%s 端口 %d 为保留端口", kind, port)).
			WithDetail("port", port).WithDetail("kind", string(kind))
	}
	if owner, exists := used[port]; exists && owner != "" {
		return qmerr.New("port_in_use", 409,
			fmt.Sprintf("%s 端口 %d 已被 VM %s 占用", kind, port, owner)).
			WithDetail("port", port).WithDetail("kind", string(kind)).WithDetail("owner", owner)
	}
	return nil
}
