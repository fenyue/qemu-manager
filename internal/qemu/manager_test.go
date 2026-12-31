package qemu

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"qemu-manager/internal/config"
	"qemu-manager/internal/qmerr"
	"qemu-manager/internal/store"
)

func TestManagerRuntimeExternal(t *testing.T) {
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	diskPath := "/Volumes/data/utm/x.utm/Data/disk.qcow2"
	vm := &store.VM{
		ID:         "D8FF9A09-2247-4EB9-B548-00380CDBB88E",
		Name:       "2403-5902",
		Source:     store.SourceUTM,
		MemoryMB:   2048,
		CPUs:       2,
		CPUModel:   "host",
		Accel:      "hvf",
		Firmware:   store.FirmwareUEFI,
		Disks:      []store.Disk{{Path: diskPath, Interface: "virtio", Media: "disk", Format: "qcow2", BootIndex: 0}},
		Display:    store.Display{XRes: 1280, YRes: 800, VNCPort: 5910, Hardware: "virtio-gpu-pci"},
		Input:      store.InputUSB,
		VarsPath:   "/tmp/vars.fd",
		VarsFormat: "raw",
		VarsSource: "fresh",
		CreatedAt:  time.Now(),
		UpdatedAt:  time.Now(),
	}
	if err := st.Create(vm); err != nil {
		t.Fatalf("create: %v", err)
	}
	cfg := config.Config{StateDir: t.TempDir(), Lsof: "/usr/sbin/lsof", Ps: "/bin/ps"}
	m := NewManager(cfg, st)
	defer m.Shutdown()

	m.occupancy.mu.Lock()
	m.occupancy.cached = map[string][]Holder{
		diskPath: {{PID: 4242, Command: "QEMULauncher"}},
	}
	m.occupancy.at = time.Now()
	m.occupancy.mu.Unlock()

	view := m.Runtime(vm.ID)
	if view.State != StateExternal {
		t.Fatalf("state = %s, want external", view.State)
	}
	if len(view.Holders) != 1 || view.Holders[0].PID != 4242 {
		t.Fatalf("holders = %+v", view.Holders)
	}
}

// TestManagerRuntimeCollapsesHolderPerProcess pins the view contract: one entry
// per holding process even when it holds several of the VM's files. A UTM QEMU
// keeps both the disk and the EFI vars file open, and the per-path holder list
// made the UI print the identical warning twice.
func TestManagerRuntimeCollapsesHolderPerProcess(t *testing.T) {
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	diskPath := "/Volumes/data/utm/x.utm/Data/disk.qcow2"
	varsPath := "/Volumes/data/utm/x.utm/Data/efi_vars.fd"
	vm := &store.VM{
		ID:         "D8FF9A09-2247-4EB9-B548-00380CDBB88E",
		Name:       "utm-dup",
		Source:     store.SourceUTM,
		MemoryMB:   2048,
		CPUs:       2,
		CPUModel:   "host",
		Accel:      "hvf",
		Firmware:   store.FirmwareUEFI,
		Disks:      []store.Disk{{Path: diskPath, Interface: "virtio", Media: "disk", Format: "qcow2"}},
		Display:    store.Display{XRes: 1280, YRes: 800, VNCPort: 5910, Hardware: "virtio-gpu-pci"},
		Input:      store.InputUSB,
		VarsPath:   varsPath,
		VarsFormat: "raw",
		VarsSource: "utm",
		CreatedAt:  time.Now(),
		UpdatedAt:  time.Now(),
	}
	if err := st.Create(vm); err != nil {
		t.Fatalf("create: %v", err)
	}
	cfg := config.Config{StateDir: t.TempDir(), Lsof: "/usr/sbin/lsof", Ps: "/bin/ps"}
	m := NewManager(cfg, st)
	defer m.Shutdown()

	holder := Holder{PID: 4242, Command: "/Applications/UTM.app/Contents/XPCServices/QEMUHelper.xpc/Contents/MacOS/QEMULauncher.app/Contents/MacOS/QEMULauncher /Applications/UTM.app/x -S"}
	m.occupancy.mu.Lock()
	m.occupancy.cached = map[string][]Holder{
		diskPath: {holder},
		varsPath: {holder},
	}
	m.occupancy.at = time.Now()
	m.occupancy.mu.Unlock()

	view := m.Runtime(vm.ID)
	if view.State != StateExternal {
		t.Fatalf("state = %s, want external", view.State)
	}
	if len(view.Holders) != 1 || view.Holders[0].PID != 4242 {
		t.Fatalf("holders must collapse to one per process, got %+v", view.Holders)
	}
}

// TestManagerGuestIPsNoChannel pins the three-state default: no runtime, no
// QGA channel or a stopped VM all report unknown with no addresses.
func TestManagerGuestIPsNoChannel(t *testing.T) {
	cfg := config.Config{StateDir: t.TempDir()}
	m := NewManager(cfg, nil)
	defer m.Shutdown()

	ips, state := m.GuestIPs("D8FF9A09-2247-4EB9-B548-00380CDBB88E")
	if ips != nil || state != IPStateUnknown {
		t.Fatalf("GuestIPs = %v, %q; want nil, %q", ips, state, IPStateUnknown)
	}
}

// TestManagerGuestIPsRunningWithoutChannel: a VM the manager runs but launched
// without a QGA chardev must say so instead of looking "not queried yet". Once
// the cacher holds a user-network fallback answer, that answer wins over the
// channel check: the fallback is the only way such a VM can report an IP.
func TestManagerGuestIPsRunningWithoutChannel(t *testing.T) {
	cfg := config.Config{StateDir: t.TempDir()}
	m := NewManager(cfg, nil)
	defer m.Shutdown()

	const id = "D8FF9A09-2247-4EB9-B548-00380CDBB88E"
	m.mu.Lock()
	m.runtimes[id] = &Runtime{State: StateRunning}
	m.mu.Unlock()

	ips, state := m.GuestIPs(id)
	if ips != nil || state != IPStateNoChannel {
		t.Fatalf("ips = %v state = %q, want nil %q", ips, state, IPStateNoChannel)
	}

	m.guestMu.Lock()
	m.guestIPs[id] = guestIPsEntry{ips: []string{"10.0.2.15"}, state: IPStateUserNet}
	m.guestMu.Unlock()
	ips, state = m.GuestIPs(id)
	if len(ips) != 1 || ips[0] != "10.0.2.15" || state != IPStateUserNet {
		t.Fatalf("cached fallback: ips = %v state = %q, want [10.0.2.15] %q", ips, state, IPStateUserNet)
	}
}

func TestQueryGuestIPStateChannelDown(t *testing.T) {
	cfg := config.Config{StateDir: t.TempDir()}
	m := NewManager(cfg, nil)
	defer m.Shutdown()

	endpoint := "unix:" + filepath.Join(t.TempDir(), "absent.sock")
	// Older than the probing window: a VM first seen just now would report
	// probing instead of the channel state this test pins.
	firstSeen := time.Now().Add(-2 * userNetProbeWindow)
	ips, state := m.queryGuestIPState("D8FF9A09-2247-4EB9-B548-00380CDBB88E", endpoint, nil, firstSeen, "")
	if ips != nil || state != IPStateChannelDown {
		t.Fatalf("ips = %v state = %q, want nil %q", ips, state, IPStateChannelDown)
	}
}

// TestManagerGuestIPsCacheGating checks the cache lifecycle GuestIPs relies on:
// a running VM with a channel reads its cached answer; without an entry (loop
// has not refreshed yet) it is unknown; once the VM stops it stays unknown even
// with a stale entry left in the cache.
func TestManagerGuestIPsCacheGating(t *testing.T) {
	cfg := config.Config{StateDir: t.TempDir()}
	m := NewManager(cfg, nil)
	defer m.Shutdown()

	const id = "D8FF9A09-2247-4EB9-B548-00380CDBB88E"
	m.mu.Lock()
	m.runtimes[id] = &Runtime{State: StateRunning, QGAEndpoint: "unix:/tmp/does-not-exist.sock"}
	m.mu.Unlock()

	ips, state := m.GuestIPs(id)
	if ips != nil || state != IPStateUnknown {
		t.Fatalf("no-entry: ips = %v state = %q, want nil %q", ips, state, IPStateUnknown)
	}

	m.guestMu.Lock()
	m.guestIPs[id] = guestIPsEntry{ips: []string{"10.0.2.15"}, state: IPStateOK}
	m.guestMu.Unlock()
	ips, state = m.GuestIPs(id)
	if len(ips) != 1 || ips[0] != "10.0.2.15" || state != IPStateOK {
		t.Fatalf("cache hit: ips = %v state = %q, want ok", ips, state)
	}

	m.mu.Lock()
	m.runtimes[id].State = StateStopped
	m.mu.Unlock()
	ips, state = m.GuestIPs(id)
	if ips != nil || state != IPStateUnknown {
		t.Fatalf("stopped: ips = %v state = %q, want nil %q", ips, state, IPStateUnknown)
	}
}

// TestManagerRefreshGuestIPsConcurrent: one refresh round must query all its
// targets in parallel. Three guests that each stall before answering make a
// serial sweep cost at least 3× the stall; the concurrent round must finish
// well under that, and every answer must land in the cache as ok.
func TestManagerRefreshGuestIPsConcurrent(t *testing.T) {
	cfg := config.Config{StateDir: t.TempDir()}
	m := NewManager(cfg, nil)
	defer m.Shutdown()

	const stall = 700 * time.Millisecond
	ids := []string{
		"11111111-1111-4111-8111-111111111111",
		"22222222-2222-4222-8222-222222222222",
		"33333333-3333-4333-8333-333333333333",
	}
	for _, id := range ids {
		endpoint := fakeQGA(t, func(conn net.Conn, line string) {
			time.Sleep(stall)
			_, _ = conn.Write([]byte(qgaSampleResponse))
		})
		m.mu.Lock()
		m.runtimes[id] = &Runtime{State: StateRunning, QGAEndpoint: endpoint}
		m.mu.Unlock()
	}

	start := time.Now()
	m.refreshGuestIPs()
	elapsed := time.Since(start)
	if elapsed >= 3*stall {
		t.Fatalf("refresh took %v; a serial sweep costs ≥%v — queries did not run concurrently", elapsed, 3*stall)
	}
	for _, id := range ids {
		ips, state := m.GuestIPs(id)
		if state != IPStateOK || len(ips) == 0 || ips[0] != "10.0.2.15" {
			t.Fatalf("GuestIPs(%s) = %v, %q; want ok with 10.0.2.15 first", id, ips, state)
		}
	}
}

// TestManagerGuestAgentReusesConnection: consecutive refresh rounds must share
// one QGA connection. The fake server counts accepts, so an accidental redial
// is visible even though both rounds would otherwise answer correctly.
func TestManagerGuestAgentReusesConnection(t *testing.T) {
	cfg := config.Config{StateDir: t.TempDir()}
	m := NewManager(cfg, nil)
	defer m.Shutdown()

	srv := newFakeQGAStream(t, func(conn net.Conn, request string, requestIndex int) {
		_, _ = conn.Write([]byte(qgaSampleResponse))
	})
	const id = "44444444-4444-4444-8444-444444444444"
	m.mu.Lock()
	m.runtimes[id] = &Runtime{State: StateRunning, QGAEndpoint: srv.Endpoint}
	m.mu.Unlock()

	for round := 0; round < 2; round++ {
		m.refreshGuestIPs()
		ips, state := m.GuestIPs(id)
		if state != IPStateOK || len(ips) == 0 || ips[0] != "10.0.2.15" {
			t.Fatalf("round %d: GuestIPs = %v, %q; want ok with 10.0.2.15", round, ips, state)
		}
	}
	if got := srv.Accepts(); got != 1 {
		t.Fatalf("fake QGA accepted %d connections, want 1 (each round redialed)", got)
	}
}

// TestManagerGuestAgentKeepsConnectionAfterTimeout: a silent guest costs the 2 s
// request timeout and reports unavailable, but the connection must survive; the
// next round answers on the same socket instead of dialing a new one.
func TestManagerGuestAgentKeepsConnectionAfterTimeout(t *testing.T) {
	cfg := config.Config{StateDir: t.TempDir()}
	m := NewManager(cfg, nil)
	defer m.Shutdown()

	srv := newFakeQGAStream(t, func(conn net.Conn, request string, requestIndex int) {
		if requestIndex == 0 {
			return // silent: no agent on the far side yet
		}
		_, _ = conn.Write([]byte(qgaSampleResponse))
	})
	const id = "55555555-5555-4555-8555-555555555555"
	m.mu.Lock()
	m.runtimes[id] = &Runtime{State: StateRunning, QGAEndpoint: srv.Endpoint}
	m.mu.Unlock()

	start := time.Now()
	m.refreshGuestIPs()
	if elapsed := time.Since(start); elapsed < qgaRequestTimeout {
		t.Fatalf("first refresh returned in %v; want the %v request timeout", elapsed, qgaRequestTimeout)
	}
	// The silent round is still inside the 90 s probing window, so the state is
	// probing rather than unavailable: the UI must not conclude "no agent" yet.
	if ips, state := m.GuestIPs(id); ips != nil || state != IPStateProbing {
		t.Fatalf("timed-out round: GuestIPs = %v, %q; want nil probing", ips, state)
	}
	if got := srv.Accepts(); got != 1 {
		t.Fatalf("after timeout: accepted %d connections, want 1", got)
	}

	m.refreshGuestIPs()
	if ips, state := m.GuestIPs(id); state != IPStateOK || len(ips) == 0 || ips[0] != "10.0.2.15" {
		t.Fatalf("round after timeout: GuestIPs = %v, %q; want ok with 10.0.2.15", ips, state)
	}
	if got := srv.Accepts(); got != 1 {
		t.Fatalf("accepted %d connections, want 1 (timeout closed the connection)", got)
	}
}

// TestManagerGuestAgentRedialsAfterServerClose: when the chardev drops the
// connection, the next refresh must drop the cached socket, dial a fresh one
// and still answer in that same round.
func TestManagerGuestAgentRedialsAfterServerClose(t *testing.T) {
	cfg := config.Config{StateDir: t.TempDir()}
	m := NewManager(cfg, nil)
	defer m.Shutdown()

	srv := newFakeQGAStream(t, func(conn net.Conn, request string, requestIndex int) {
		_, _ = conn.Write([]byte(qgaSampleResponse))
		if requestIndex == 0 {
			_ = conn.Close() // chardev went away right after answering
		}
	})
	const id = "66666666-6666-4666-8666-666666666666"
	m.mu.Lock()
	m.runtimes[id] = &Runtime{State: StateRunning, QGAEndpoint: srv.Endpoint}
	m.mu.Unlock()

	m.refreshGuestIPs()
	if ips, state := m.GuestIPs(id); state != IPStateOK || len(ips) == 0 {
		t.Fatalf("first round: GuestIPs = %v, %q; want ok", ips, state)
	}
	select {
	case index := <-srv.Closed():
		if index != 1 {
			t.Fatalf("closed connection = %d, want 1", index)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("server never saw its first connection close")
	}

	m.refreshGuestIPs()
	if ips, state := m.GuestIPs(id); state != IPStateOK || len(ips) == 0 || ips[0] != "10.0.2.15" {
		t.Fatalf("round after server close: GuestIPs = %v, %q; want ok on a fresh connection", ips, state)
	}
	if got := srv.Accepts(); got != 2 {
		t.Fatalf("accepted %d connections, want 2 (one original + one redial)", got)
	}
}

// TestManagerShutdownClosesGuestAgent: Shutdown must close the cached
// connection (server sees EOF), leave no entry behind and refuse to dial again.
func TestManagerShutdownClosesGuestAgent(t *testing.T) {
	cfg := config.Config{StateDir: t.TempDir()}
	m := NewManager(cfg, nil)
	defer m.Shutdown()

	srv := newFakeQGAStream(t, func(conn net.Conn, request string, requestIndex int) {
		_, _ = conn.Write([]byte(qgaSampleResponse))
	})
	const id = "77777777-7777-4777-8777-777777777777"
	m.mu.Lock()
	m.runtimes[id] = &Runtime{State: StateRunning, QGAEndpoint: srv.Endpoint}
	m.mu.Unlock()

	m.refreshGuestIPs()
	if got := srv.Accepts(); got != 1 {
		t.Fatalf("accepted %d connections, want 1", got)
	}

	m.Shutdown()

	select {
	case index := <-srv.Closed():
		if index != 1 {
			t.Fatalf("closed connection = %d, want 1", index)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("server did not see the QGA connection close after Shutdown")
	}
	m.agentMu.Lock()
	left := len(m.agents)
	m.agentMu.Unlock()
	if left != 0 {
		t.Fatalf("%d guest-agent connections left after Shutdown", left)
	}
	m.refreshGuestIPs()
	if got := srv.Accepts(); got != 1 {
		t.Fatalf("refresh after Shutdown dialed again (accepts = %d)", got)
	}
}

func TestManagerStateGuards(t *testing.T) {
	cfg := config.Config{StateDir: t.TempDir()}
	m := NewManager(cfg, nil)
	defer m.Shutdown()
	vm := &store.VM{ID: testVMID, Name: "x"}

	if err := m.Stop(context.Background(), vm, false, time.Second); !qmerr.IsCode(err, "vm_not_running") {
		t.Fatalf("stop stopped VM err = %v", err)
	}

	m.mu.Lock()
	m.runtimes[vm.ID] = &Runtime{State: StateRunning, PID: 999999}
	m.mu.Unlock()
	if _, err := m.Start(context.Background(), vm); !qmerr.IsCode(err, "vm_running") {
		t.Fatalf("start running VM err = %v", err)
	}

	m.mu.Lock()
	m.runtimes[vm.ID] = &Runtime{State: StateError, PID: os.Getpid()}
	m.mu.Unlock()
	if _, err := m.Start(context.Background(), vm); !qmerr.IsCode(err, "vm_running") {
		t.Fatalf("start with live error PID err = %v", err)
	}
}

// startUserNetStub returns a QMP client whose human-monitor-command answers
// with the given `info usernet` text.
func startUserNetStub(t *testing.T, usernet string) *Client {
	t.Helper()
	sock := startQMPStubWithHandler(t, func(conn net.Conn, cmd string, id int) bool {
		if cmd != "human-monitor-command" {
			return false
		}
		fmt.Fprintf(conn, `{"return":%q,"id":%d}`+"\n", usernet, id)
		return true
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	client, err := Dial(ctx, sock, 2*time.Second)
	if err != nil {
		t.Fatalf("dial user-net stub: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return client
}

// startSSHBannerListener binds one loopback port and answers the first
// connection with an SSH identification line. stop is idempotent and also runs
// at cleanup; it waits for the accept goroutine so a test never leaks it.
func startSSHBannerListener(t *testing.T) (port int, stop func()) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen banner: %v", err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = conn.Write([]byte("SSH-2.0-test\r\n"))
	}()
	var once sync.Once
	stop = func() {
		once.Do(func() {
			_ = ln.Close()
			<-done
		})
	}
	t.Cleanup(stop)
	return ln.Addr().(*net.TCPAddr).Port, stop
}

func TestParseUserNet(t *testing.T) {
	positive := `Hub 0 (net0):
  Protocol[State]    FD  Source Address  Port   Dest. Address  Port RecvQ SendQ
  TCP[HOST_FORWARD]      12  127.0.0.1  2200  10.0.2.15  22  0  0
  TCP[ESTABLISHED]        1  10.0.2.15  52000  93.184.216.34  80  0  0
  TCP[ESTABLISHED]        2  127.0.0.1  54321  10.0.2.15  22  0  0`
	observed, forwards := parseUserNet(positive)
	if len(observed) != 1 || observed[0] != "10.0.2.15" {
		t.Fatalf("observed = %v, want [10.0.2.15]", observed)
	}
	if len(forwards) != 1 {
		t.Fatalf("forwards = %+v, want exactly one SSH forward", forwards)
	}
	fwd := forwards[0]
	if fwd.host != "127.0.0.1" || fwd.port != 2200 || fwd.guestIP != "10.0.2.15" {
		t.Fatalf("forward = %+v, want 127.0.0.1:2200 -> 10.0.2.15", fwd)
	}

	negative := []struct {
		name   string
		output string
	}{
		{"host source only", "Hub 0 (net0):\n  TCP[ESTABLISHED]  1  127.0.0.1  5000  10.0.2.15  22  0  0\n"},
		{"host source inside user-net", "Hub 0 (net0):\n  TCP[ESTABLISHED]  1  10.0.2.77  5000  10.0.2.15  22  0  0\n"},
		{"other subnet", "Hub 0 (net0):\n  TCP[ESTABLISHED]  1  192.168.8.15  5000  93.184.216.34  80  0  0\n"},
		{"forward to non-guest address", "Hub 0 (net0):\n  TCP[HOST_FORWARD]  1  127.0.0.1  2200  127.0.0.1  22  0  0\n"},
		{"reserved user-net addresses", "Hub 0 (net0):\n" +
			"  TCP[ESTABLISHED]  1  10.0.2.0  5000  127.0.0.1  22  0  0\n" +
			"  TCP[ESTABLISHED]  2  10.0.2.2  5001  127.0.0.1  22  0  0\n" +
			"  TCP[ESTABLISHED]  3  10.0.2.3  5002  127.0.0.1  22  0  0\n" +
			"  TCP[ESTABLISHED]  4  10.0.2.255  5003  127.0.0.1  22  0  0\n"},
		{"forward to non-SSH guest port", "Hub 0 (net0):\n  TCP[HOST_FORWARD]  1  127.0.0.1  2200  10.0.2.15  80  0  0\n"},
	}
	for _, c := range negative {
		ips, fwds := parseUserNet(c.output)
		if len(ips) != 0 || len(fwds) != 0 {
			t.Fatalf("%s: ips = %v forwards = %+v, want empty", c.name, ips, fwds)
		}
	}
}

// TestManagerGuestIPFallbackUserNet: no QGA endpoint, but QMP's user-net table
// already shows the guest source address -> user_net without any SSH probe.
func TestManagerGuestIPFallbackUserNet(t *testing.T) {
	cfg := config.Config{StateDir: t.TempDir()}
	m := NewManager(cfg, nil)
	defer m.Shutdown()

	client := startUserNetStub(t, `Hub 0 (net0):
  TCP[ESTABLISHED]        1  10.0.2.15  52000  93.184.216.34  80  0  0`)
	const id = "88888888-8888-4888-8888-888888888888"
	m.mu.Lock()
	m.runtimes[id] = &Runtime{State: StateRunning}
	m.qmps[id] = client
	m.mu.Unlock()

	m.refreshGuestIPs()
	ips, state := m.GuestIPs(id)
	if state != IPStateUserNet || len(ips) != 1 || ips[0] != "10.0.2.15" {
		t.Fatalf("GuestIPs = %v, %q; want [10.0.2.15] %q", ips, state, IPStateUserNet)
	}
}

// TestManagerGuestIPQGAWinsOverUserNet: an agent answer is final. Even when
// the user-net table names a different guest address, the QGA list must win.
func TestManagerGuestIPQGAWinsOverUserNet(t *testing.T) {
	endpoint := fakeQGA(t, func(conn net.Conn, line string) {
		_, _ = conn.Write([]byte(qgaSampleResponse))
	})
	client := startUserNetStub(t, `Hub 0 (net0):
  TCP[ESTABLISHED]        1  10.0.2.99  52000  93.184.216.34  80  0  0`)
	cfg := config.Config{StateDir: t.TempDir()}
	m := NewManager(cfg, nil)
	defer m.Shutdown()
	const id = "FFFFFFFF-6666-4666-8666-666666666666"
	m.mu.Lock()
	m.runtimes[id] = &Runtime{State: StateRunning, QGAEndpoint: endpoint}
	m.qmps[id] = client
	m.mu.Unlock()

	m.refreshGuestIPs()
	ips, state := m.GuestIPs(id)
	if state != IPStateOK || len(ips) == 0 || ips[0] != "10.0.2.15" {
		t.Fatalf("GuestIPs = %v, %q; want ok with the agent's 10.0.2.15 first", ips, state)
	}
	for _, ip := range ips {
		if ip == "10.0.2.99" {
			t.Fatalf("GuestIPs = %v leaked the user-net address over the QGA answer", ips)
		}
	}
}

// TestManagerGuestIPSSHBannerFallback: the user-net table only knows a host
// forward; the guest address is accepted because the forward answers with an
// SSH banner.
func TestManagerGuestIPSSHBannerFallback(t *testing.T) {
	port, _ := startSSHBannerListener(t)
	client := startUserNetStub(t, fmt.Sprintf("Hub 0 (net0):\n  TCP[HOST_FORWARD]  12  127.0.0.1  %d  10.0.2.15  22  0  0\n", port))

	cfg := config.Config{StateDir: t.TempDir()}
	m := NewManager(cfg, nil)
	defer m.Shutdown()
	const id = "99999999-9999-4999-8999-999999999999"
	m.mu.Lock()
	m.runtimes[id] = &Runtime{State: StateRunning}
	m.qmps[id] = client
	m.mu.Unlock()

	m.refreshGuestIPs()
	ips, state := m.GuestIPs(id)
	if state != IPStateUserNet || len(ips) != 1 || ips[0] != "10.0.2.15" {
		t.Fatalf("GuestIPs = %v, %q; want [10.0.2.15] %q", ips, state, IPStateUserNet)
	}
}

// TestManagerGuestIPAdoptedUserNet covers the adopted QEMU case: qmp_ok=false
// leaves m.qmps empty, so only the stored host forward and its SSH banner can
// prove the guest address.
func TestManagerGuestIPAdoptedUserNet(t *testing.T) {
	port, _ := startSSHBannerListener(t)
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	const id = "AAAAAAAA-1111-4111-8111-111111111111"
	vm := &store.VM{
		ID:       id,
		Name:     "adopted",
		Source:   store.SourceNew,
		MemoryMB: 1024,
		CPUs:     1,
		Accel:    "hvf",
		Firmware: store.FirmwareUEFI,
		Input:    store.InputNone,
		Network: &store.Network{
			Mode: "user",
			HostFwd: []store.HostFwd{{
				Protocol:    "tcp",
				HostAddress: "127.0.0.1",
				HostPort:    port,
				GuestPort:   22,
			}},
		},
	}
	if err := st.Create(vm); err != nil {
		t.Fatalf("create: %v", err)
	}
	m := NewManager(config.Config{StateDir: t.TempDir()}, st)
	defer m.Shutdown()
	m.mu.Lock()
	m.runtimes[id] = &Runtime{State: StateRunning}
	m.mu.Unlock()

	m.refreshGuestIPs()
	ips, state := m.GuestIPs(id)
	if state != IPStateUserNet || len(ips) != 1 || ips[0] != "10.0.2.15" {
		t.Fatalf("GuestIPs = %v, %q; want [10.0.2.15] %q", ips, state, IPStateUserNet)
	}
}

// TestManagerGuestIPSSHBannerRejectsNonSSH is the negative side of the stored
// forward path: a listener that answers, but not with an SSH banner, must not
// manufacture the DHCP default address.
func TestManagerGuestIPSSHBannerRejectsNonSSH(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = conn.Write([]byte("HTTP/1.1 200 OK\r\n"))
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		<-done
	})

	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	const id = "ABABABAB-1111-4111-8111-ABABABABABAB"
	vm := &store.VM{
		ID:       id,
		Name:     "not-ssh",
		Source:   store.SourceNew,
		MemoryMB: 1024,
		CPUs:     1,
		Accel:    "hvf",
		Firmware: store.FirmwareUEFI,
		Input:    store.InputNone,
		Network: &store.Network{
			Mode: "user",
			HostFwd: []store.HostFwd{{
				Protocol:    "tcp",
				HostAddress: "127.0.0.1",
				HostPort:    ln.Addr().(*net.TCPAddr).Port,
				GuestPort:   22,
			}},
		},
	}
	if err := st.Create(vm); err != nil {
		t.Fatalf("create: %v", err)
	}
	m := NewManager(config.Config{StateDir: t.TempDir()}, st)
	defer m.Shutdown()
	m.mu.Lock()
	m.runtimes[id] = &Runtime{State: StateRunning}
	m.mu.Unlock()

	m.refreshGuestIPs()
	ips, state := m.GuestIPs(id)
	if len(ips) != 0 || state == IPStateUserNet {
		t.Fatalf("GuestIPs = %v, %q; a non-SSH banner must not produce an IP", ips, state)
	}
	if state != IPStateProbing {
		t.Fatalf("state = %q, want probing inside the window", state)
	}
}

// TestManagerGuestIPUnavailableAfterProbeWindow pins the manager-level
// unavailable mapping: a silent agent after the 90 s window must report
// unavailable, not probing.
func TestManagerGuestIPUnavailableAfterProbeWindow(t *testing.T) {
	srv := newFakeQGAStream(t, func(conn net.Conn, request string, requestIndex int) {})
	cfg := config.Config{StateDir: t.TempDir()}
	m := NewManager(cfg, nil)
	defer m.Shutdown()
	const id = "ACACACAC-2222-4222-8222-ACACACACACAC"
	m.mu.Lock()
	m.runtimes[id] = &Runtime{State: StateRunning, QGAEndpoint: srv.Endpoint}
	m.mu.Unlock()
	m.userNetMu.Lock()
	m.userNetFirstSeen[id] = time.Now().Add(-2 * userNetProbeWindow)
	m.userNetMu.Unlock()

	m.refreshGuestIPs()
	if ips, state := m.GuestIPs(id); ips != nil || state != IPStateUnavailable {
		t.Fatalf("GuestIPs = %v, %q; want nil unavailable after the window", ips, state)
	}
}

// TestManagerGuestIPSSHForwardsWithoutStore: the fallback must tolerate a
// manager without a store (unit tests, degraded startup) instead of panicking.
func TestManagerGuestIPSSHForwardsWithoutStore(t *testing.T) {
	m := NewManager(config.Config{StateDir: t.TempDir()}, nil)
	defer m.Shutdown()
	if got := m.sshForwardsForVM("D8FF9A09-2247-4EB9-B548-00380CDBB88E"); len(got) != 0 {
		t.Fatalf("sshForwardsForVM without store = %+v, want empty", got)
	}
}

// TestManagerGuestIPProbingWindow: an empty user-net table inside the first
// 90 s reports probing; after the window the QGA state (no_channel here) wins.
func TestManagerGuestIPProbingWindow(t *testing.T) {
	client := startUserNetStub(t, "Hub 0 (net0):\n")
	cfg := config.Config{StateDir: t.TempDir()}
	m := NewManager(cfg, nil)
	defer m.Shutdown()
	const id = "BBBBBBBB-2222-4222-8222-222222222222"
	m.mu.Lock()
	m.runtimes[id] = &Runtime{State: StateRunning}
	m.qmps[id] = client
	m.mu.Unlock()

	m.refreshGuestIPs()
	if ips, state := m.GuestIPs(id); ips != nil || state != IPStateProbing {
		t.Fatalf("inside window: GuestIPs = %v, %q; want nil probing", ips, state)
	}

	m.userNetMu.Lock()
	m.userNetFirstSeen[id] = time.Now().Add(-2 * userNetProbeWindow)
	m.userNetMu.Unlock()
	m.refreshGuestIPs()
	if ips, state := m.GuestIPs(id); ips != nil || state != IPStateNoChannel {
		t.Fatalf("after window: GuestIPs = %v, %q; want nil no_channel", ips, state)
	}
}

// TestManagerGuestIPUserNetStickyAcrossRateLimit: refreshes run every 5 s but
// banner probes are rate-limited to 10 s/60 s, so the round after a successful
// probe reports probing. That must not overwrite the known user_net answer.
func TestManagerGuestIPUserNetStickyAcrossRateLimit(t *testing.T) {
	port, stopListener := startSSHBannerListener(t)
	client := startUserNetStub(t, fmt.Sprintf("Hub 0 (net0):\n  TCP[HOST_FORWARD]  12  127.0.0.1  %d  10.0.2.15  22  0  0\n", port))
	cfg := config.Config{StateDir: t.TempDir()}
	m := NewManager(cfg, nil)
	defer m.Shutdown()
	const id = "CCCCCCCC-3333-4333-8333-333333333333"
	m.mu.Lock()
	m.runtimes[id] = &Runtime{State: StateRunning}
	m.qmps[id] = client
	m.mu.Unlock()

	m.refreshGuestIPs()
	if ips, state := m.GuestIPs(id); state != IPStateUserNet || len(ips) != 1 || ips[0] != "10.0.2.15" {
		t.Fatalf("first round: GuestIPs = %v, %q; want [10.0.2.15] %q", ips, state, IPStateUserNet)
	}

	// Even with the listener gone, the rate limit skips probing; the cached
	// user_net answer must survive the probing answer of this round.
	stopListener()
	m.refreshGuestIPs()
	if ips, state := m.GuestIPs(id); state != IPStateUserNet || len(ips) != 1 || ips[0] != "10.0.2.15" {
		t.Fatalf("rate-limited round: GuestIPs = %v, %q; want cached [10.0.2.15] %q", ips, state, IPStateUserNet)
	}

	m.mu.Lock()
	m.runtimes[id].State = StateStopped
	m.mu.Unlock()
	m.refreshGuestIPs()
	if ips, state := m.GuestIPs(id); ips != nil || state != IPStateUnknown {
		t.Fatalf("stopped: GuestIPs = %v, %q; want nil unknown", ips, state)
	}
}

// TestManagerGuestIPProbeStopsWhenStopped: a stopped VM must lose the probing
// answer and both fallback bookkeeping entries on the next refresh.
func TestManagerGuestIPProbeStopsWhenStopped(t *testing.T) {
	client := startUserNetStub(t, "Hub 0 (net0):\n")
	cfg := config.Config{StateDir: t.TempDir()}
	m := NewManager(cfg, nil)
	defer m.Shutdown()
	const id = "DDDDDDDD-4444-4444-8444-444444444444"
	m.mu.Lock()
	m.runtimes[id] = &Runtime{State: StateRunning}
	m.qmps[id] = client
	m.mu.Unlock()

	m.refreshGuestIPs()
	if ips, state := m.GuestIPs(id); state != IPStateProbing {
		t.Fatalf("running: GuestIPs = %v, %q; want probing", ips, state)
	}

	m.mu.Lock()
	m.runtimes[id].State = StateStopped
	m.mu.Unlock()
	m.refreshGuestIPs()
	if ips, state := m.GuestIPs(id); ips != nil || state != IPStateUnknown {
		t.Fatalf("stopped: GuestIPs = %v, %q; want nil unknown", ips, state)
	}
	m.userNetMu.Lock()
	_, hasFirstSeen := m.userNetFirstSeen[id]
	_, hasLastProbe := m.userNetLastSSHProbe[id]
	m.userNetMu.Unlock()
	if hasFirstSeen || hasLastProbe {
		t.Fatalf("stopped VM left fallback state: firstSeen=%v lastProbe=%v", hasFirstSeen, hasLastProbe)
	}
}

// TestManagerStopClearsGuestIPProbeState: the stop path itself (not just the
// refresh sweep) must drop the cached answer and fallback bookkeeping.
func TestManagerStopClearsGuestIPProbeState(t *testing.T) {
	cfg := config.Config{StateDir: t.TempDir()}
	m := NewManager(cfg, nil)
	defer m.Shutdown()
	const id = "EEEEEEEE-5555-4555-8555-555555555555"
	m.mu.Lock()
	m.runtimes[id] = &Runtime{State: StateRunning}
	m.mu.Unlock()
	m.guestMu.Lock()
	m.guestIPs[id] = guestIPsEntry{ips: []string{"10.0.2.15"}, state: IPStateUserNet}
	m.guestMu.Unlock()
	m.userNetMu.Lock()
	m.userNetFirstSeen[id] = time.Now()
	m.userNetLastSSHProbe[id] = time.Now()
	m.userNetMu.Unlock()

	if err := m.finishStop(id, nil); err != nil {
		t.Fatalf("finishStop: %v", err)
	}
	if ips, state := m.GuestIPs(id); ips != nil || state != IPStateUnknown {
		t.Fatalf("after stop: GuestIPs = %v, %q; want nil unknown", ips, state)
	}
	m.guestMu.Lock()
	_, hasIPs := m.guestIPs[id]
	m.guestMu.Unlock()
	m.userNetMu.Lock()
	_, hasFirstSeen := m.userNetFirstSeen[id]
	_, hasLastProbe := m.userNetLastSSHProbe[id]
	m.userNetMu.Unlock()
	if hasIPs || hasFirstSeen || hasLastProbe {
		t.Fatalf("stop left state: guestIPs=%v firstSeen=%v lastProbe=%v", hasIPs, hasFirstSeen, hasLastProbe)
	}
}

// TestGuestIPBridgedARP pins the bridged ARP fallback: when QGA has no usable
// address, a bridged VM is located through the host ARP table by MAC, while a
// user-NAT VM never consults ARP even when an injected lookup would answer.
func TestGuestIPBridgedARP(t *testing.T) {
	origLookup := arpLookup
	t.Cleanup(func() { arpLookup = origLookup })

	var queried []string
	arpLookup = func(mac string) string {
		queried = append(queried, mac)
		if mac == "52:54:00:AA:BB:CC" {
			return "192.168.1.77"
		}
		return ""
	}

	if got := bridgeMAC(&store.VM{Network: &store.Network{Mode: "bridged", MAC: "0:c:29:4e:4e:f0"}}); got != "00:0C:29:4E:4E:F0" {
		t.Fatalf("bridgeMAC bridged = %q, want normalized 00:0C:29:4E:4E:F0", got)
	}
	if got := bridgeMAC(&store.VM{Network: &store.Network{Mode: "user", MAC: "52:54:00:AA:BB:CC"}}); got != "" {
		t.Fatalf("bridgeMAC user = %q, want empty", got)
	}

	cfg := config.Config{StateDir: t.TempDir()}
	m := NewManager(cfg, nil)
	defer m.Shutdown()

	const bridgedID = "12121212-1212-4212-8212-121212121212"
	m.mu.Lock()
	m.runtimes[bridgedID] = &Runtime{State: StateRunning, BridgeMAC: "52:54:00:AA:BB:CC"}
	m.mu.Unlock()
	m.refreshGuestIPs()
	ips, state := m.GuestIPs(bridgedID)
	if state != IPStateARP || len(ips) != 1 || ips[0] != "192.168.1.77" {
		t.Fatalf("bridged GuestIPs = %v, %q; want [192.168.1.77] %q", ips, state, IPStateARP)
	}

	// User NAT (no BridgeMAC) must not consult ARP.
	queried = nil
	m.mu.Lock()
	delete(m.runtimes, bridgedID)
	m.mu.Unlock()
	const natID = "34343434-3434-4434-8434-343434343434"
	m.mu.Lock()
	m.runtimes[natID] = &Runtime{State: StateRunning}
	m.mu.Unlock()
	m.refreshGuestIPs()
	if len(queried) != 0 {
		t.Fatalf("user-NAT refresh queried ARP: %v", queried)
	}
	if ips, state := m.GuestIPs(natID); state == IPStateARP || len(ips) != 0 {
		t.Fatalf("user-NAT GuestIPs = %v, %q; want non-arp empty", ips, state)
	}

	// QGA wins over ARP: when the agent reports an address, the ARP table is
	// never consulted.
	queried = nil
	endpoint := fakeQGA(t, func(conn net.Conn, line string) {
		_, _ = conn.Write([]byte(qgaSampleResponse))
	})
	const qgaID = "56565656-5656-4656-8656-565656565656"
	m.mu.Lock()
	delete(m.runtimes, natID)
	m.runtimes[qgaID] = &Runtime{
		State:       StateRunning,
		QGAEndpoint: endpoint,
		BridgeMAC:   "52:54:00:AA:BB:CC",
	}
	m.mu.Unlock()
	m.refreshGuestIPs()
	ips, state = m.GuestIPs(qgaID)
	if state != IPStateOK || len(ips) == 0 || ips[0] != "10.0.2.15" {
		t.Fatalf("QGA bridged GuestIPs = %v, %q; want ok with 10.0.2.15 first", ips, state)
	}
	if len(queried) != 0 {
		t.Fatalf("QGA answer must win over ARP, arpLookup called: %v", queried)
	}
}

// TestGuestIPBridgedARPSkipsUserNet pins the latency contract: a bridged VM
// whose ARP lookup misses must not fall back to queryUserNet (slirp usernet +
// SSH banner probing), even when a QMP usernet table would answer.
func TestGuestIPBridgedARPSkipsUserNet(t *testing.T) {
	origLookup := arpLookup
	t.Cleanup(func() { arpLookup = origLookup })
	arpLookup = func(string) string { return "" }

	client := startUserNetStub(t, `Hub 0 (net0):
  TCP[ESTABLISHED]        1  10.0.2.15  52000  93.184.216.34  80  0  0`)
	cfg := config.Config{StateDir: t.TempDir()}
	m := NewManager(cfg, nil)
	defer m.Shutdown()
	const id = "9A9A9A9A-1212-4212-8212-9A9A9A9A9A9A"
	m.mu.Lock()
	m.runtimes[id] = &Runtime{State: StateRunning, BridgeMAC: "52:54:00:AA:BB:CC"}
	m.qmps[id] = client
	m.mu.Unlock()

	m.refreshGuestIPs()
	if ips, state := m.GuestIPs(id); state == IPStateUserNet || len(ips) != 0 {
		t.Fatalf("bridged ARP miss fell back to userNet: %v, %q", ips, state)
	}
}

// TestGuestIPBridgedARPSticky pins the no-flicker contract: an ARP answer
// survives a refresh round whose ARP lookup comes back empty instead of
// dropping to probing/unavailable/no_channel.
func TestGuestIPBridgedARPSticky(t *testing.T) {
	origLookup := arpLookup
	t.Cleanup(func() { arpLookup = origLookup })

	var answer string
	arpLookup = func(mac string) string {
		if mac == "52:54:00:AA:BB:CC" {
			return answer
		}
		return ""
	}
	answer = "192.168.1.77"

	cfg := config.Config{StateDir: t.TempDir()}
	m := NewManager(cfg, nil)
	defer m.Shutdown()
	const id = "78787878-7878-4878-8878-787878787878"
	m.mu.Lock()
	m.runtimes[id] = &Runtime{State: StateRunning, BridgeMAC: "52:54:00:AA:BB:CC"}
	m.mu.Unlock()

	m.refreshGuestIPs()
	if ips, state := m.GuestIPs(id); state != IPStateARP || len(ips) != 1 || ips[0] != "192.168.1.77" {
		t.Fatalf("round 1: GuestIPs = %v, %q; want [192.168.1.77] %q", ips, state, IPStateARP)
	}

	// Round 2: the ARP entry is temporarily missing; the previous ARP answer
	// must stay cached.
	answer = ""
	m.refreshGuestIPs()
	if ips, state := m.GuestIPs(id); state != IPStateARP || len(ips) != 1 || ips[0] != "192.168.1.77" {
		t.Fatalf("round 2: GuestIPs = %v, %q; want previous [192.168.1.77] %q", ips, state, IPStateARP)
	}
}

// TestBridgeMACExtraNetwork pins that the ARP lookup MAC follows the bridged
// NIC even when it lives in ExtraNetworks rather than the primary slot.
func TestBridgeMACExtraNetwork(t *testing.T) {
	vm := &store.VM{
		Network: &store.Network{Mode: "user", MAC: "52:54:00:AA:BB:CC"},
		ExtraNetworks: []store.Network{
			{Mode: "user", MAC: "52:54:00:11:22:33"},
			{Mode: "bridged", MAC: "52:54:00:44:55:66"},
		},
	}
	if got := bridgeMAC(vm); got != "52:54:00:44:55:66" {
		t.Fatalf("bridgeMAC = %q, want extra bridged MAC", got)
	}
	if got := bridgeMAC(&store.VM{Network: &store.Network{Mode: "bridged", MAC: "52:54:00:aa:bb:cc"}}); got != "52:54:00:AA:BB:CC" {
		t.Fatalf("bridgeMAC primary = %q", got)
	}
	if got := bridgeMAC(&store.VM{Network: &store.Network{Mode: "user", MAC: "52:54:00:AA:BB:CC"}}); got != "" {
		t.Fatalf("bridgeMAC user-only = %q, want empty", got)
	}
}

// TestWaitForQMPReady: an accepted QMP peer yields a live client right away.
func TestWaitForQMPReady(t *testing.T) {
	cfg := config.Config{StateDir: t.TempDir(), StartupTimeout: 2 * time.Second}
	m := NewManager(cfg, nil)
	defer m.Shutdown()
	sock := startQMPStub(t)
	proc := &Process{PID: os.Getpid(), WaitCh: make(chan Exit, 1)}
	client, exited, err := m.waitForQMP(context.Background(), proc, sock)
	if err != nil || exited != nil || client == nil {
		t.Fatalf("waitForQMP = client %v exited %+v err %v; want client, nil exit, nil err", client, exited, err)
	}
	defer func() { _ = client.Close() }()
	if status, err := client.Status(context.Background()); err != nil || status != "running" {
		t.Fatalf("client status = %q err=%v, want running", status, err)
	}
}

// TestWaitForQMPImmediateExit: a child that dies during startup surfaces its
// exit result instead of the last dial error.
func TestWaitForQMPImmediateExit(t *testing.T) {
	cfg := config.Config{StateDir: t.TempDir(), StartupTimeout: 2 * time.Second}
	m := NewManager(cfg, nil)
	defer m.Shutdown()
	waitCh := make(chan Exit, 1)
	waitCh <- Exit{Code: 7}
	proc := &Process{PID: os.Getpid(), WaitCh: waitCh}
	client, exited, err := m.waitForQMP(context.Background(), proc, filepath.Join(t.TempDir(), "absent.sock"))
	if err != nil || client != nil || exited == nil || exited.Code != 7 {
		t.Fatalf("waitForQMP = client %v exited %+v err %v; want exit code 7", client, exited, err)
	}
}

// TestWaitForQMPClosedWaitChUnknownExit: a closed WaitCh means the process
// exited but its exit code is unknown; it must not read the zero value as a
// clean exit.
func TestWaitForQMPClosedWaitChUnknownExit(t *testing.T) {
	cfg := config.Config{StateDir: t.TempDir(), StartupTimeout: 2 * time.Second}
	m := NewManager(cfg, nil)
	defer m.Shutdown()
	waitCh := make(chan Exit)
	close(waitCh)
	proc := &Process{PID: os.Getpid(), WaitCh: waitCh}
	client, exited, err := m.waitForQMP(context.Background(), proc, filepath.Join(t.TempDir(), "absent.sock"))
	if err != nil || client != nil || exited == nil {
		t.Fatalf("waitForQMP = client %v exited %+v err %v; want unknown exit", client, exited, err)
	}
	if exited.Code != -1 {
		t.Fatalf("closed WaitCh exit code = %d, want -1 (unknown, not zero-value clean exit)", exited.Code)
	}
}

// TestWaitForQMPContextCanceled: a canceled context returns context.Canceled
// immediately.
func TestWaitForQMPContextCanceled(t *testing.T) {
	cfg := config.Config{StateDir: t.TempDir(), StartupTimeout: 2 * time.Second}
	m := NewManager(cfg, nil)
	defer m.Shutdown()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	proc := &Process{PID: os.Getpid(), WaitCh: make(chan Exit, 1)}
	client, exited, err := m.waitForQMP(ctx, proc, filepath.Join(t.TempDir(), "absent.sock"))
	if !errors.Is(err, context.Canceled) || client != nil || exited != nil {
		t.Fatalf("waitForQMP canceled = client %v exited %+v err %v, want context.Canceled", client, exited, err)
	}
}

// TestWaitForQMPTimeoutNotCanceled: a peer that accepts the QMP socket but
// never greets makes the Dial attempt hit its own deadline. When the startup
// window expires the result must be a QMP-not-ready error, never a
// cancellation error, so Start does not misreport "启动被取消".
func TestWaitForQMPTimeoutNotCanceled(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "qmt-silent-")
	if err != nil {
		t.Fatalf("mkdtemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "q.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	done := make(chan struct{})
	t.Cleanup(func() {
		close(done)
		_ = ln.Close()
	})
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer func() { _ = c.Close() }()
				select {
				case <-done:
				case <-time.After(4 * time.Second):
				}
			}(conn)
		}
	}()

	cfg := config.Config{StateDir: t.TempDir(), StartupTimeout: 60 * time.Millisecond}
	m := NewManager(cfg, nil)
	defer m.Shutdown()
	proc := &Process{PID: os.Getpid(), WaitCh: make(chan Exit, 1)}
	start := time.Now()
	client, exited, err := m.waitForQMP(context.Background(), proc, sock)
	if client != nil || exited != nil || err == nil {
		t.Fatalf("waitForQMP silent QMP = client %v exited %+v err %v; want error", client, exited, err)
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("startup timeout misreported as cancellation: %v", err)
	}
	if !strings.Contains(err.Error(), "QMP") {
		t.Fatalf("timeout error must mention QMP readiness, got %v", err)
	}
	if elapsed := time.Since(start); elapsed > 4*time.Second {
		t.Fatalf("waitForQMP took %v, too long", elapsed)
	}
}

// TestManagerGuestIPsKickRefreshesImmediately: a kick wakes the guestIPsLoop
// right away instead of waiting for the 5 s ticker.
func TestManagerGuestIPsKickRefreshesImmediately(t *testing.T) {
	cfg := config.Config{StateDir: t.TempDir()}
	m := NewManager(cfg, nil)
	defer m.Shutdown()

	endpoint := fakeQGA(t, func(conn net.Conn, line string) {
		_, _ = conn.Write([]byte(qgaSampleResponse))
	})
	const id = "99999999-9999-4999-8999-999999999999"
	m.mu.Lock()
	m.runtimes[id] = &Runtime{State: StateRunning, QGAEndpoint: endpoint}
	m.mu.Unlock()

	start := time.Now()
	m.kickGuestIPs()
	deadline := time.Now().Add(2 * time.Second)
	for {
		ips, state := m.GuestIPs(id)
		if state == IPStateOK && len(ips) > 0 && ips[0] == "10.0.2.15" {
			if elapsed := time.Since(start); elapsed >= guestIPsRefreshInterval {
				t.Fatalf("kick refresh took %v; must be well under the %v ticker", elapsed, guestIPsRefreshInterval)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("kick did not refresh guest IPs within 2s: ips=%v state=%q", ips, state)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
