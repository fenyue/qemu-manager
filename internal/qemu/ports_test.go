package qemu

import (
	"errors"
	"net"
	"testing"

	"qemu-manager/internal/config"
	"qemu-manager/internal/qmerr"
	"qemu-manager/internal/store"
)

func portsConfig() config.Config {
	return config.Config{
		Addr: "127.0.0.1:8787",
		Ports: config.Ports{
			VNC:    config.Range{Start: 5910, End: 5999},
			SSH:    config.Range{Start: 2200, End: 2299},
			Serial: config.Range{Start: 4400, End: 4499},
		},
		ReservedPorts: []int{2222, 5901, 5902},
	}
}

func TestPortAllocator(t *testing.T) {
	cfg := portsConfig()
	a := NewAllocatorWithProbe(cfg, func(int) error { return nil })

	used := map[int]string{5910: "other"}
	vnc, err := a.Next(PortVNC, used)
	if err != nil {
		t.Fatalf("next vnc: %v", err)
	}
	if vnc != 5911 {
		t.Fatalf("vnc = %d, want 5911", vnc)
	}

	// 2222 is inside the SSH range but reserved; allocation must skip it.
	busy := make(map[int]string)
	for p := 2200; p <= 2221; p++ {
		busy[p] = "other"
	}
	ssh, err := a.Next(PortSSH, busy)
	if err != nil {
		t.Fatalf("next ssh: %v", err)
	}
	if ssh != 2223 {
		t.Fatalf("ssh = %d, want 2223 (skip reserved 2222)", ssh)
	}

	if err := a.Validate(PortSSH, 2222, nil); !qmerr.IsCode(err, "port_reserved") {
		t.Fatalf("reserved validation err = %v", err)
	}
	if err := a.Validate(PortVNC, 6000, nil); !qmerr.IsCode(err, "invalid_port") {
		t.Fatalf("range validation err = %v", err)
	}
	if err := a.Validate(PortSSH, 2200, map[int]string{2200: "vm-x"}); !qmerr.IsCode(err, "port_in_use") {
		t.Fatalf("used validation err = %v", err)
	}

	failing := NewAllocatorWithProbe(cfg, func(port int) error {
		if port == 5910 {
			return errors.New("busy")
		}
		return nil
	})
	next, err := failing.Next(PortVNC, nil)
	if err != nil {
		t.Fatalf("probe next: %v", err)
	}
	if next != 5911 {
		t.Fatalf("probe skip = %d, want 5911", next)
	}
}

func TestPortAllocatorAssign(t *testing.T) {
	cfg := portsConfig()
	a := NewAllocatorWithProbe(cfg, func(int) error { return nil })
	vm := &store.VM{
		ID:      "D8FF9A09-2247-4EB9-B548-00380CDBB88E",
		Display: store.Display{VNCPort: 0},
		Network: &store.Network{HostFwd: []store.HostFwd{{Protocol: "tcp", HostAddress: "127.0.0.1", GuestPort: 22}}},
		Serial:  []store.Serial{{Hardware: "pci-serial"}},
	}
	used := map[int]string{5910: "other", 2200: "other2"}
	if err := a.Assign(vm, used); err != nil {
		t.Fatalf("assign: %v", err)
	}
	if vm.Display.VNCPort != 5911 {
		t.Fatalf("vnc = %d", vm.Display.VNCPort)
	}
	if vm.Network.HostFwd[0].HostPort != 2201 {
		t.Fatalf("ssh = %d", vm.Network.HostFwd[0].HostPort)
	}
	if vm.Serial[0].Port != 4400 {
		t.Fatalf("serial = %d", vm.Serial[0].Port)
	}
	if used[5911] != vm.ID || used[2201] != vm.ID || used[4400] != vm.ID {
		t.Fatalf("used map not updated: %v", used)
	}
}

func TestPortAllocatorNoFree(t *testing.T) {
	cfg := portsConfig()
	cfg.Ports.VNC = config.Range{Start: 5910, End: 5910}
	a := NewAllocatorWithProbe(cfg, func(int) error { return nil })
	if _, err := a.Next(PortVNC, map[int]string{5910: "x"}); !qmerr.IsCode(err, "port_in_use") {
		t.Fatalf("no free err = %v", err)
	}
}

func TestProbePortOn(t *testing.T) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	if err := ProbePortOn("127.0.0.1", port); err == nil {
		ln.Close()
		t.Fatalf("probe accepted busy port %d", port)
	}
	if err := ln.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	if err := ProbePortOn("127.0.0.1", port); err != nil {
		t.Fatalf("probe rejected free port %d: %v", port, err)
	}
}

func TestBindAddrs(t *testing.T) {
	cfg := portsConfig()
	cfg.LANIP = "192.168.1.51"
	lanOn := true
	lanOff := false
	cases := []struct {
		name string
		vm   *store.VM
		want []string
	}{
		{"lan enabled", &store.VM{Network: &store.Network{LANAccess: &lanOn}},
			[]string{"127.0.0.1", "192.168.1.51"}},
		{"lan disabled", &store.VM{Network: &store.Network{LANAccess: &lanOff}},
			[]string{"127.0.0.1"}},
		{"no network", &store.VM{}, []string{"127.0.0.1"}},
	}
	for _, tc := range cases {
		if got := BindAddrs(cfg, tc.vm); !equalStrings(got, tc.want) {
			t.Fatalf("%s: BindAddrs = %v, want %v", tc.name, got, tc.want)
		}
	}

	cfg.LANIP = ""
	if got := BindAddrs(cfg, &store.VM{Network: &store.Network{LANAccess: &lanOn}}); !equalStrings(got, []string{"127.0.0.1"}) {
		t.Fatalf("empty LANIP: %v", got)
	}
	cfg.LANIP = "not-an-ip"
	if got := BindAddrs(cfg, &store.VM{Network: &store.Network{LANAccess: &lanOn}}); !equalStrings(got, []string{"127.0.0.1"}) {
		t.Fatalf("invalid LANIP: %v", got)
	}
}

func TestProbeBindable(t *testing.T) {
	cfg := portsConfig()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	defer ln.Close()
	if err := ProbeBindable(cfg, &store.VM{}, port); err == nil {
		t.Fatalf("ProbeBindable accepted busy port %d", port)
	}
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
