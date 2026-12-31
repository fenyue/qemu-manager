package app

import (
	"fmt"

	"qemu-manager/internal/qemu"
	"qemu-manager/internal/qmerr"
	"qemu-manager/internal/store"
)

// reassignBusyPorts makes recorded ports startable before a start/restart.
//
// Ownership is checked first so a port held by another VM always keeps the
// existing 409: automatic reassignment must never steal it. VNC and SSH ports
// are fixed once assigned: only a manual edit in the UI moves them, so a busy
// port returns a 409 naming the holder instead of silently switching. Serial
// ports have no fixed mode and are still reassigned automatically.
//
// The new ports are persisted before the caller starts QEMU. If persistence
// fails, nothing is started.
func (s *Service) reassignBusyPorts(vm *store.VM) ([]PortChange, error) {
	if vm == nil {
		return nil, qmerr.New("invalid_argument", 400, "VM 记录为空")
	}
	s.assignMu.Lock()
	defer s.assignMu.Unlock()

	used := s.usedExcluding(vm.ID)
	// avoid also carries this VM's other ports: a replacement must not collide
	// with a port the VM keeps (used excludes self, so Next alone would pick it).
	avoid := make(map[int]string, len(used)+len(vm.Serial)+2)
	for port, owner := range used {
		avoid[port] = owner
	}
	for _, port := range ownPorts(vm) {
		avoid[port] = vm.ID
	}
	changes := make([]PortChange, 0, 1)

	if vm.Display.VNCPort > 0 {
		next, change, err := s.reassignOne(vm, qemu.PortVNC, vm.Display.VNCPort, used, avoid, true)
		if err != nil {
			return nil, err
		}
		if change != nil {
			vm.Display.VNCPort = next
			changes = append(changes, *change)
		}
	}
	if vm.Network != nil {
		for i := range vm.Network.HostFwd {
			fwd := &vm.Network.HostFwd[i]
			if fwd.HostPort <= 0 {
				continue
			}
			next, change, err := s.reassignOne(vm, qemu.PortSSH, fwd.HostPort, used, avoid, true)
			if err != nil {
				return nil, err
			}
			if change != nil {
				fwd.HostPort = next
				changes = append(changes, *change)
			}
		}
	}
	for i := range vm.Serial {
		ser := &vm.Serial[i]
		if ser.Port <= 0 {
			continue
		}
		next, change, err := s.reassignOne(vm, qemu.PortSerial, ser.Port, used, avoid, false)
		if err != nil {
			return nil, err
		}
		if change != nil {
			ser.Port = next
			changes = append(changes, *change)
		}
	}
	if len(changes) == 0 {
		return nil, nil
	}

	if _, err := s.store.Update(vm.ID, func(c *store.VM) error {
		c.Display.VNCPort = vm.Display.VNCPort
		if vm.Network != nil {
			n := *vm.Network
			n.HostFwd = append([]store.HostFwd(nil), vm.Network.HostFwd...)
			c.Network = &n
		}
		c.Serial = append([]store.Serial(nil), vm.Serial...)
		return nil
	}); err != nil {
		return nil, err
	}
	for _, change := range changes {
		s.log.Info("port reassigned", "vm", vm.ID, "kind", change.Kind,
			"old", change.Old, "new", change.New, "holder", change.Holder)
	}
	return changes, nil
}

// reassignOne returns the port to use. A free port is returned unchanged with
// a nil change; a busy automatic port is replaced with the allocator's next
// free port of the same kind and a non-nil change. avoid carries other VMs'
// ports plus every port this VM currently keeps (and replacements chosen so
// far), so a new port never collides with another port of the same VM.
func (s *Service) reassignOne(vm *store.VM, kind qemu.Kind, port int, used, avoid map[int]string, pinned bool) (int, *PortChange, error) {
	// Another VM owning this port is a hard 409: automatic reassignment must
	// not steal it, and the pinned/auto distinction does not apply.
	if err := s.alloc.Validate(kind, port, used); err != nil {
		return 0, nil, err
	}
	if err := s.probeBindablePort(vm, port); err == nil {
		return port, nil, nil
	}

	holder := s.portHolderFor(port)
	if pinned {
		return 0, nil, qmerr.New("port_in_use", 409,
			fmt.Sprintf("%s 端口 %d %s；端口分配后固定不变，请在连接地址或设置里手动改端口",
				kind, port, holderPhrase(holder))).
			WithDetail("port", port).
			WithDetail("kind", string(kind)).
			WithDetail("holder", holder).
			WithDetail("pinned", true)
	}

	alloc := qemu.NewAllocatorWithProbe(s.cfg, func(candidate int) error {
		return s.probeBindablePort(vm, candidate)
	})
	next, err := alloc.Next(kind, avoid)
	if err != nil {
		return 0, nil, err
	}
	avoid[next] = vm.ID
	return next, &PortChange{
		Kind:   string(kind),
		Old:    port,
		New:    next,
		Holder: holder,
	}, nil
}

func ownPorts(vm *store.VM) []int {
	ports := make([]int, 0, 2+len(vm.Serial))
	if vm.Display.VNCPort > 0 {
		ports = append(ports, vm.Display.VNCPort)
	}
	if vm.Network != nil {
		for _, fwd := range vm.Network.HostFwd {
			if fwd.HostPort > 0 {
				ports = append(ports, fwd.HostPort)
			}
		}
	}
	for _, ser := range vm.Serial {
		if ser.Port > 0 {
			ports = append(ports, ser.Port)
		}
	}
	return ports
}

func holderPhrase(holder string) string {
	if holder == "" {
		return "已被其他程序占用"
	}
	return "被 " + holder + " 占用"
}

func (s *Service) probeBindablePort(vm *store.VM, port int) error {
	if s.probeBindable != nil {
		return s.probeBindable(vm, port)
	}
	return qemu.ProbeBindable(s.cfg, vm, port)
}

func (s *Service) portHolderFor(port int) string {
	if s.portHolder != nil {
		return s.portHolder(port)
	}
	return qemu.PortHolder(port)
}
