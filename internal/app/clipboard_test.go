package app

import (
	"context"
	"errors"
	"testing"

	"qemu-manager/internal/qemu"
)

func TestClipboardStatus(t *testing.T) {
	queryErr := errors.New("qmp timeout")
	cases := []struct {
		name   string
		state  qemu.State
		open   bool
		known  bool
		err    error
		status string
	}{
		{name: "agent port open", state: qemu.StateRunning, open: true, known: true, status: ClipboardStatusOpen},
		{name: "agent missing", state: qemu.StateRunning, open: false, known: true, status: ClipboardStatusAgentMissing},
		{name: "unknown without qmp", state: qemu.StateRunning, open: false, known: false, status: ClipboardStatusUnknown},
		{name: "unknown on query error", state: qemu.StateRunning, open: false, known: false, err: queryErr, status: ClipboardStatusUnknown},
		{name: "stopped", state: qemu.StateStopped, open: false, known: true, status: ClipboardStatusStopped},
		{name: "external", state: qemu.StateExternal, open: false, known: false, status: ClipboardStatusUnknown},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc, mgr, st, cfg := newTestService(t)
			seedVM(t, st, cfg, nil)
			mgr.mu.Lock()
			mgr.state = tc.state
			mgr.agentOpen = tc.open
			mgr.agentKnown = tc.known
			mgr.agentErr = tc.err
			mgr.mu.Unlock()

			info, err := svc.Clipboard(context.Background(), testVMID)
			if err != nil {
				t.Fatalf("Clipboard: %v", err)
			}
			if info.Status != tc.status {
				t.Fatalf("status = %q, want %q", info.Status, tc.status)
			}
			if !info.Enabled {
				t.Fatal("enabled = false, want true: the chardev is always configured")
			}
			if info.GuestAgent != "spice-vdagent" {
				t.Fatalf("guest_agent = %q", info.GuestAgent)
			}
			if len(info.Commands) == 0 || info.Note == "" {
				t.Fatalf("install commands or note missing: %+v", info)
			}
			if info.ConsoleURL == "" {
				t.Fatal("console_url missing")
			}
		})
	}
}

func TestClipboardUnknownVM(t *testing.T) {
	svc, _, _, _ := newTestService(t)
	if _, err := svc.Clipboard(context.Background(), "nope"); err == nil {
		t.Fatal("expected not_found for an unknown VM")
	}
}
