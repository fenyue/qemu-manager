package app

import (
	"context"

	"qemu-manager/internal/qemu"
	"qemu-manager/internal/qmerr"
	"qemu-manager/internal/store"
)

// usedExcluding returns store port ownership without the VM being edited, so
// its own current ports can be revalidated or replaced.
func (s *Service) usedExcluding(id string) map[int]string {
	used := s.store.UsedPorts()
	for port, owner := range used {
		if owner == id {
			delete(used, port)
		}
	}
	return used
}

// ensureAssigned materialises every zero port and persists it. Starting must not
// depend on a later allocation step: QEMU needs concrete -vnc/-netdev/-chardev
// ports, and a manager restart reconstructs argv from the store.
func (s *Service) ensureAssigned(ctx context.Context, id string) (*store.VM, error) {
	if err := ctx.Err(); err != nil {
		return nil, qmerr.Wrap("internal", 500, "请求已取消", err)
	}
	s.assignMu.Lock()
	defer s.assignMu.Unlock()

	vm, err := s.get(id)
	if err != nil {
		return nil, err
	}
	if allPortsAssigned(vm) {
		return vm, nil
	}
	if err := s.alloc.Assign(vm, s.usedExcluding(id)); err != nil {
		return nil, err
	}
	updated, err := s.store.Update(id, func(c *store.VM) error {
		c.Display.VNCPort = vm.Display.VNCPort
		if vm.Network != nil {
			n := *vm.Network
			n.HostFwd = append([]store.HostFwd(nil), vm.Network.HostFwd...)
			c.Network = &n
		}
		c.Serial = append([]store.Serial(nil), vm.Serial...)
		return nil
	})
	if err != nil {
		return nil, err
	}
	s.log.Info("ports assigned", "vm", id,
		"vnc", updated.Display.VNCPort, "ssh", sshHostPort(updated))
	return updated, nil
}

func allPortsAssigned(vm *store.VM) bool {
	if vm.Display.VNCPort <= 0 {
		return false
	}
	if vm.Network != nil {
		for _, fwd := range vm.Network.HostFwd {
			if fwd.HostPort <= 0 {
				return false
			}
		}
	}
	for _, serial := range vm.Serial {
		if serial.Port <= 0 {
			return false
		}
	}
	return true
}

func sshHostPort(vm *store.VM) int {
	if vm == nil || vm.Network == nil {
		return 0
	}
	for _, fwd := range vm.Network.HostFwd {
		if fwd.GuestPort == 22 && fwd.Protocol == "tcp" {
			return fwd.HostPort
		}
	}
	return 0
}

// setSSHForward enables or disables the guest-22 forward. hostPort <= 0 tells
// the allocator to pick one when enabling.
func setSSHForward(vm *store.VM, enabled bool, hostPort int) {
	if vm.Network == nil {
		if !enabled {
			return
		}
		vm.Network = &store.Network{Mode: "user", Hardware: "virtio-net-pci"}
	}
	out := make([]store.HostFwd, 0, len(vm.Network.HostFwd)+1)
	existingPort := 0
	for _, fwd := range vm.Network.HostFwd {
		if fwd.GuestPort == 22 && fwd.Protocol == "tcp" {
			if existingPort == 0 {
				existingPort = fwd.HostPort
			}
			continue
		}
		out = append(out, fwd)
	}
	if enabled {
		port := hostPort
		if port <= 0 {
			port = existingPort
		}
		out = append(out, store.HostFwd{
			Protocol:    "tcp",
			HostAddress: "127.0.0.1",
			HostPort:    port,
			GuestPort:   22,
		})
	}
	vm.Network.HostFwd = out
}

// replaceOrInsertCD replaces the first CD-ROM tray, or inserts a bootable CD at
// the front. Boot indexes are always contiguous from zero.
func replaceOrInsertCD(disks []store.Disk, isoPath string) []store.Disk {
	for i := range disks {
		if disks[i].Media == "cdrom" {
			disks[i].Path = isoPath
			disks[i].Format = "raw"
			disks[i].ReadOnly = true
			disks[i].Missing = false
			return disks
		}
	}
	cd := store.Disk{
		Path:      isoPath,
		Interface: "usb",
		Media:     "cdrom",
		Format:    "raw",
		ReadOnly:  true,
		BootIndex: 0,
	}
	disks = append([]store.Disk{cd}, disks...)
	for i := range disks {
		disks[i].BootIndex = i
	}
	return disks
}

func removeCDs(disks []store.Disk) []store.Disk {
	out := make([]store.Disk, 0, len(disks))
	for _, d := range disks {
		if d.Media == "cdrom" {
			continue
		}
		d.BootIndex = len(out)
		out = append(out, d)
	}
	return out
}

func validateExplicitPort(s *Service, kind qemu.Kind, port int, owner string) error {
	return s.alloc.Validate(kind, port, s.usedExcluding(owner))
}

// cloneVM is the app-side deep copy used before running allocator validation on
// a candidate record. The store itself always clones on read/write.
func cloneVM(v *store.VM) *store.VM {
	if v == nil {
		return nil
	}
	c := *v
	c.Disks = append([]store.Disk(nil), v.Disks...)
	c.Serial = append([]store.Serial(nil), v.Serial...)
	c.ExtraArgs = append([]string(nil), v.ExtraArgs...)
	c.Notes = append([]string(nil), v.Notes...)
	c.StartBlockReasons = append([]string(nil), v.StartBlockReasons...)
	if v.Network != nil {
		n := *v.Network
		n.HostFwd = append([]store.HostFwd(nil), v.Network.HostFwd...)
		if v.Network.LANAccess != nil {
			flag := *v.Network.LANAccess
			n.LANAccess = &flag
		}
		c.Network = &n
	}
	if len(v.ExtraNetworks) > 0 {
		c.ExtraNetworks = make([]store.Network, len(v.ExtraNetworks))
		for i := range v.ExtraNetworks {
			n := v.ExtraNetworks[i]
			n.HostFwd = append([]store.HostFwd(nil), n.HostFwd...)
			if n.LANAccess != nil {
				flag := *n.LANAccess
				n.LANAccess = &flag
			}
			c.ExtraNetworks[i] = n
		}
	}
	if v.ImportedAt != nil {
		t := *v.ImportedAt
		c.ImportedAt = &t
	}
	c.Overrides = cloneOverrides(v.Overrides)
	return &c
}

func cloneOverrides(o store.Overrides) store.Overrides {
	r := o
	cloneStr := func(p *string) *string {
		if p == nil {
			return nil
		}
		v := *p
		return &v
	}
	cloneInt := func(p *int) *int {
		if p == nil {
			return nil
		}
		v := *p
		return &v
	}
	cloneBool := func(p *bool) *bool {
		if p == nil {
			return nil
		}
		v := *p
		return &v
	}
	r.Name = cloneStr(o.Name)
	r.MemoryMB = cloneInt(o.MemoryMB)
	r.CPUs = cloneInt(o.CPUs)
	r.CPUModel = cloneStr(o.CPUModel)
	r.Accel = cloneStr(o.Accel)
	r.VNCPort = cloneInt(o.VNCPort)
	r.SSHForward = cloneBool(o.SSHForward)
	r.SSHHostPort = cloneInt(o.SSHHostPort)
	r.LANAccess = cloneBool(o.LANAccess)
	r.XRes = cloneInt(o.XRes)
	r.YRes = cloneInt(o.YRes)
	if o.Input != nil {
		v := *o.Input
		r.Input = &v
	}
	r.Audio = cloneBool(o.Audio)
	r.CDISO = cloneStr(o.CDISO)
	if o.ExtraArgs != nil {
		v := append([]string(nil), (*o.ExtraArgs)...)
		r.ExtraArgs = &v
	}
	return r
}
