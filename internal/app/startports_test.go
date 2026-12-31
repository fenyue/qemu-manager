package app

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"qemu-manager/internal/qmerr"
	"qemu-manager/internal/store"
)

// setBusyPorts installs a controllable probe: ports in busy cannot be bound,
// everything else is free. Holders are fabricated so the change text is
// deterministic.
func setBusyPorts(svc *Service, busy map[int]bool) {
	svc.probeBindable = func(_ *store.VM, port int) error {
		if busy[port] {
			return errors.New("address already in use")
		}
		return nil
	}
	svc.portHolder = func(port int) string {
		if busy[port] {
			return fmt.Sprintf("PID %d（fake-holder）", 4000+port%1000)
		}
		return ""
	}
}

func TestBusyVNCPortKeeps409(t *testing.T) {
	svc, _, st, cfg := newTestService(t)
	seedVM(t, st, cfg, func(vm *store.VM) {
		vm.Display.VNCPort = 5910
	})
	setBusyPorts(svc, map[int]bool{5910: true})

	_, err := svc.reassignBusyPorts(mustGet(t, st, testVMID))
	mustCode(t, err, "port_in_use")
	qe := qmerr.From(err)
	if qe.Details["pinned"] != true || qe.Details["kind"] != "vnc" {
		t.Fatalf("details = %+v", qe.Details)
	}
	if holder, _ := qe.Details["holder"].(string); !strings.Contains(holder, "fake-holder") {
		t.Fatalf("holder detail = %+v", qe.Details)
	}
	if !strings.Contains(qe.Message, "固定不变") {
		t.Fatalf("message = %q", qe.Message)
	}
	if got := mustGet(t, st, testVMID).Display.VNCPort; got != 5910 {
		t.Fatalf("vnc port changed to %d", got)
	}
}

func TestBusySSHPortKeeps409(t *testing.T) {
	svc, _, st, cfg := newTestService(t)
	seedVM(t, st, cfg, func(vm *store.VM) {
		vm.Display.VNCPort = 5910
		vm.Network.HostFwd[0].HostPort = 2200
	})
	setBusyPorts(svc, map[int]bool{2200: true})

	_, err := svc.reassignBusyPorts(mustGet(t, st, testVMID))
	mustCode(t, err, "port_in_use")
	qe := qmerr.From(err)
	if qe.Details["kind"] != "ssh" || qe.Details["port"] != 2200 {
		t.Fatalf("details = %+v", qe.Details)
	}
	if got := sshHostPort(mustGet(t, st, testVMID)); got != 2200 {
		t.Fatalf("ssh port changed to %d", got)
	}
}

func TestReassignBusySerialPort(t *testing.T) {
	svc, _, st, cfg := newTestService(t)
	seedVM(t, st, cfg, func(vm *store.VM) {
		vm.Display.VNCPort = 5910
		vm.Serial = []store.Serial{{Hardware: "pci-serial", Port: 4400}}
	})
	setBusyPorts(svc, map[int]bool{4400: true})

	changes, err := svc.reassignBusyPorts(mustGet(t, st, testVMID))
	if err != nil {
		t.Fatalf("reassign: %v", err)
	}
	if len(changes) != 1 || changes[0].Kind != "serial" || changes[0].New != 4401 {
		t.Fatalf("changes = %+v", changes)
	}
	stored := mustGet(t, st, testVMID)
	if stored.Serial[0].Port != 4401 {
		t.Fatalf("stored serial = %d", stored.Serial[0].Port)
	}
}

func TestBusyPinnedPortKeeps409(t *testing.T) {
	svc, _, st, cfg := newTestService(t)
	seedVM(t, st, cfg, func(vm *store.VM) {
		vm.Display.VNCPort = 5910
		vm.Overrides.VNCPort = intPtr(5910)
	})
	setBusyPorts(svc, map[int]bool{5910: true})

	_, err := svc.reassignBusyPorts(mustGet(t, st, testVMID))
	mustCode(t, err, "port_in_use")
	qe := qmerr.From(err)
	if qe.Details["pinned"] != true {
		t.Fatalf("pinned detail = %+v", qe.Details)
	}
	if holder, _ := qe.Details["holder"].(string); !strings.Contains(holder, "fake-holder") {
		t.Fatalf("holder detail = %+v", qe.Details)
	}
	if !strings.Contains(qe.Message, "固定不变") {
		t.Fatalf("message = %q", qe.Message)
	}
	if got := mustGet(t, st, testVMID).Display.VNCPort; got != 5910 {
		t.Fatalf("pinned port changed to %d", got)
	}
}

func TestBusyPortOwnedByOtherVMKeeps409(t *testing.T) {
	svc, _, st, cfg := newTestService(t)
	seedVM(t, st, cfg, func(vm *store.VM) {
		vm.Display.VNCPort = 5920
	})
	seedVM(t, st, cfg, func(vm *store.VM) {
		vm.ID = testVM2ID
		vm.Name = "vm-two"
		vm.Display.VNCPort = 5920
	})

	_, err := svc.reassignBusyPorts(mustGet(t, st, testVMID))
	mustCode(t, err, "port_in_use")
	if !strings.Contains(err.Error(), "已被 VM") {
		t.Fatalf("message = %q", err.Error())
	}
	if got := mustGet(t, st, testVMID).Display.VNCPort; got != 5920 {
		t.Fatalf("owned port changed to %d", got)
	}
}

func TestAllVNCPortsBusyKeeps409(t *testing.T) {
	svc, _, st, cfg := newTestService(t)
	seedVM(t, st, cfg, func(vm *store.VM) {
		vm.Display.VNCPort = 5910
	})
	busy := make(map[int]bool)
	for port := cfg.Ports.VNC.Start; port <= cfg.Ports.VNC.End; port++ {
		busy[port] = true
	}
	setBusyPorts(svc, busy)

	_, err := svc.reassignBusyPorts(mustGet(t, st, testVMID))
	mustCode(t, err, "port_in_use")
	if !strings.Contains(err.Error(), "固定不变") {
		t.Fatalf("message = %q", err.Error())
	}
	if got := mustGet(t, st, testVMID).Display.VNCPort; got != 5910 {
		t.Fatalf("record changed despite busy port: %d", got)
	}
}

func TestReassignSkipsOwnOtherPorts(t *testing.T) {
	svc, _, st, cfg := newTestService(t)
	seedVM(t, st, cfg, func(vm *store.VM) {
		vm.Display.VNCPort = 5910
		vm.Serial = []store.Serial{
			{Hardware: "pci-serial", Port: 4400},
			{Hardware: "pci-serial", Port: 4401},
		}
	})
	setBusyPorts(svc, map[int]bool{4400: true})

	changes, err := svc.reassignBusyPorts(mustGet(t, st, testVMID))
	if err != nil {
		t.Fatalf("reassign: %v", err)
	}
	if len(changes) != 1 || changes[0].New != 4402 {
		t.Fatalf("changes = %+v, want serial 4400 -> 4402 (4401 is this VM's other serial)", changes)
	}
	stored := mustGet(t, st, testVMID)
	if stored.Serial[0].Port != 4402 || stored.Serial[1].Port != 4401 {
		t.Fatalf("serial = %+v", stored.Serial)
	}
}

func TestFreePortsAreLeftAlone(t *testing.T) {
	svc, _, st, cfg := newTestService(t)
	seedVM(t, st, cfg, func(vm *store.VM) {
		vm.Display.VNCPort = 5910
		vm.Network.HostFwd[0].HostPort = 2200
		vm.Serial = []store.Serial{{Hardware: "pci-serial", Port: 4400}}
	})
	setBusyPorts(svc, nil)

	changes, err := svc.reassignBusyPorts(mustGet(t, st, testVMID))
	if err != nil {
		t.Fatalf("reassign: %v", err)
	}
	if changes != nil {
		t.Fatalf("changes = %+v, want nil", changes)
	}
	stored := mustGet(t, st, testVMID)
	if stored.Display.VNCPort != 5910 || sshHostPort(stored) != 2200 || stored.Serial[0].Port != 4400 {
		t.Fatalf("ports changed: %+v", stored)
	}
}
