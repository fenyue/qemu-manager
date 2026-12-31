package app

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"qemu-manager/internal/config"
	"qemu-manager/internal/qemu"
	"qemu-manager/internal/qmerr"
	"qemu-manager/internal/store"
	"qemu-manager/internal/utm"
)

const (
	testVMID  = "11111111-1111-4111-8111-111111111111"
	testVM2ID = "22222222-2222-4222-8222-222222222222"
	testVNC   = 5910
	testSSH   = 2200
)

type fakeController struct {
	mu       sync.Mutex
	state    qemu.State
	pid      int
	started  time.Time
	qmpOK    bool
	lastErr  string
	holders  []qemu.Holder
	stats    qemu.VMStats
	startErr error
	stopErr  error
	restErr  error

	startCalls   int
	stopCalls    int
	restartCalls int
	lastForce    bool
	lastTimeout  time.Duration
	lastStartVM  *store.VM

	agentOpen  bool
	agentKnown bool
	agentErr   error
}

func (f *fakeController) Reconcile(context.Context) error { return nil }
func (f *fakeController) Shutdown()                       {}

func (f *fakeController) BuildPlan(*store.VM) (qemu.LaunchPlan, error) {
	return qemu.LaunchPlan{}, nil
}

func (f *fakeController) Runtime(string) qemu.RuntimeView {
	f.mu.Lock()
	defer f.mu.Unlock()
	return qemu.RuntimeView{
		State: f.state, PID: f.pid, StartedAt: f.started,
		QMPOK: f.qmpOK, LastError: f.lastErr,
		Holders: append([]qemu.Holder(nil), f.holders...),
		Stats:   f.stats,
	}
}

func (f *fakeController) VNCClients(context.Context, string) ([]qemu.VNCClient, bool, error) {
	return nil, true, nil
}

func (f *fakeController) InvalidateVNCClients(string) {}

func (f *fakeController) ClipboardAgentOpen(context.Context, string) (bool, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.agentOpen, f.agentKnown, f.agentErr
}

// GuestIPs is the neutral cache answer: these tests never drive the QGA loop,
// so "unknown" is the honest state.
func (f *fakeController) GuestIPs(string) ([]string, string) { return nil, "unknown" }

func (f *fakeController) Start(_ context.Context, vm *store.VM) (qemu.RuntimeView, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	// Mirror the real manager's import gate (manager.Start rejects blocked
	// VMs with vm_blocked) so service tests exercise blocked->unblocked
	// against the same contract.
	if vm.StartBlocked {
		return qemu.RuntimeView{}, qmerr.New("vm_blocked", 409, "该虚拟机首版禁止启动").
			WithDetail("reasons", vm.StartBlockReasons)
	}
	f.startCalls++
	f.lastStartVM = vm
	if f.startErr != nil {
		return qemu.RuntimeView{}, f.startErr
	}
	f.state = "running"
	f.pid = 4242
	f.started = time.Now().Add(-30 * time.Second)
	f.qmpOK = true
	return qemu.RuntimeView{State: f.state, PID: f.pid, StartedAt: f.started, QMPOK: true}, nil
}

func (f *fakeController) Stop(_ context.Context, _ *store.VM, force bool, timeout time.Duration) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stopCalls++
	f.lastForce = force
	f.lastTimeout = timeout
	if f.stopErr != nil {
		return f.stopErr
	}
	f.state = "stopped"
	f.pid = 0
	f.qmpOK = false
	return nil
}

func (f *fakeController) Restart(_ context.Context, _ *store.VM, timeout time.Duration) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.restartCalls++
	f.lastTimeout = timeout
	if f.restErr != nil {
		return f.restErr
	}
	f.state = "running"
	f.pid = 4343
	f.started = time.Now()
	f.qmpOK = true
	return nil
}

type fakeProber struct{}

func (fakeProber) Info(context.Context, string) (utm.ImageInfo, error) {
	return utm.ImageInfo{Format: "qcow2", VirtualSize: 40 << 30, ActualSize: 2 << 30}, nil
}

func testConfig(t *testing.T) config.Config {
	t.Helper()
	root := t.TempDir()
	cfg := config.Config{
		Version:      "test",
		Addr:         "127.0.0.1:8787",
		StateDir:     filepath.Join(root, "state"),
		VMsDir:       filepath.Join(root, "vms"),
		UTMRoot:      filepath.Join(root, "utm"),
		QEMUBin:      "/bin/sh",
		QEMUImg:      "/bin/sh",
		FirmwareCode: filepath.Join(root, "code.fd"),
		FirmwareVars: filepath.Join(root, "vars.fd"),
		VNCViewer:    "/bin/sh",
		Ports: config.Ports{
			VNC:    config.Range{Start: 5910, End: 5999},
			SSH:    config.Range{Start: 2200, End: 2299},
			Serial: config.Range{Start: 4400, End: 4499},
		},
		ReservedPorts:  []int{2222, 5901, 5902, 4320},
		StopGrace:      60 * time.Second,
		StartupTimeout: 10 * time.Second,
		LogTailDefault: 200,
		LogTailMax:     2000,
		ISODirs:        []string{filepath.Join(root, "isos")},
	}
	for _, dir := range []string{cfg.StateDir, cfg.VMsDir, cfg.UTMRoot, cfg.ISODirs[0]} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
	}
	return cfg
}

func newTestService(t *testing.T) (*Service, *fakeController, *store.Store, config.Config) {
	t.Helper()
	cfg := testConfig(t)
	st, err := store.Open(cfg.StateDir)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	mgr := &fakeController{state: "stopped"}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	svc := New(cfg, st, mgr, log)
	svc.alloc = qemu.NewAllocatorWithProbe(cfg, func(int) error { return nil })
	// Port probing is covered by startports_test; the many lifecycle tests
	// below must not depend on which real ports the host has free.
	svc.probeBindable = func(*store.VM, int) error { return nil }
	svc.portHolder = func(int) string { return "" }
	svc.createDisk = func(_ context.Context, path string, _ int) error {
		return os.WriteFile(path, []byte("qcow2"), 0o600)
	}
	svc.ensureVars = func(vm *store.VM) error {
		if err := os.MkdirAll(filepath.Dir(vm.VarsPath), 0o700); err != nil {
			return err
		}
		return os.WriteFile(vm.VarsPath, []byte("vars"), 0o600)
	}
	svc.diskFree = func(string) (int64, int64, error) { return 1 << 40, 2 << 40, nil }
	svc.launchViewer = func(string, string) error { return nil }
	svc.findViewer = func(string) (int, bool) { return 0, false }
	svc.focusViewer = func(string, int) error { return nil }
	svc.openURL = func(string) error { return nil }
	svc.versionOutput = func(context.Context, string) (string, error) { return "test 1.0", nil }
	return svc, mgr, st, cfg
}

func seedVM(t *testing.T, st *store.Store, cfg config.Config, mutate func(*store.VM)) *store.VM {
	t.Helper()
	if err := os.MkdirAll(cfg.VMDir(testVMID), 0o700); err != nil {
		t.Fatalf("mkdir vm dir: %v", err)
	}
	vm := &store.VM{
		ID:         testVMID,
		Name:       "vm-one",
		Source:     store.SourceNew,
		MemoryMB:   2048,
		CPUs:       2,
		CPUModel:   "host",
		Accel:      "hvf",
		Firmware:   store.FirmwareUEFI,
		Input:      store.InputVirtIO,
		Display:    store.Display{XRes: 1280, YRes: 800, Hardware: "virtio-gpu-pci"},
		VarsPath:   filepath.Join(cfg.VMDir(testVMID), "efi_vars.fd"),
		VarsFormat: "raw",
		VarsSource: "fresh",
		Network: &store.Network{
			Mode: "user", Hardware: "virtio-net-pci", MAC: "52:54:00:AA:BB:CC",
			HostFwd: []store.HostFwd{{Protocol: "tcp", HostAddress: "127.0.0.1", GuestPort: 22}},
		},
		CreatedAt: time.Now().Add(-time.Hour),
		UpdatedAt: time.Now().Add(-time.Hour),
	}
	if mutate != nil {
		mutate(vm)
	}
	if err := st.Create(vm); err != nil {
		t.Fatalf("seedVM: %v", err)
	}
	return vm
}

func mustCode(t *testing.T, err error, code string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected error code %q, got nil", code)
	}
	if got := qmerr.From(err).Code; got != code {
		t.Fatalf("expected code %q, got %q (%v)", code, got, err)
	}
}

func TestListStatsView(t *testing.T) {
	svc, mgr, st, cfg := newTestService(t)
	seedVM(t, st, cfg, nil)
	mgr.state = "running"
	mgr.pid = 999
	mgr.started = time.Now().Add(-30 * time.Second)
	mgr.qmpOK = true
	sampledAt := time.Now().Truncate(time.Second)
	mgr.stats = qemu.VMStats{
		CPUPct: 12.5, CPUKnown: true,
		DiskReadBPS: 2048, DiskWriteBPS: 0, DiskKnown: true,
		SampledAt: sampledAt,
	}

	views, err := svc.List(context.Background())
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	stats := views[0].Stats
	if stats == nil || stats.CPUPct == nil || *stats.CPUPct != 12.5 {
		t.Fatalf("cpu stats not mapped: %+v", stats)
	}
	if stats.DiskReadBps == nil || *stats.DiskReadBps != 2048 {
		t.Fatalf("disk read not mapped: %+v", stats)
	}
	if stats.DiskWriteBps == nil || *stats.DiskWriteBps != 0 {
		t.Fatalf("zero write rate must be known, not omitted: %+v", stats)
	}
	if !stats.SampledAt.Equal(sampledAt) {
		t.Fatalf("sampled_at = %s, want %s", stats.SampledAt, sampledAt)
	}

	mgr.stats = qemu.VMStats{}
	views, err = svc.List(context.Background())
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if views[0].Stats != nil {
		t.Fatalf("unknown stats must be nil, got %+v", views[0].Stats)
	}
}

func TestListAndGet(t *testing.T) {
	svc, mgr, st, cfg := newTestService(t)
	seedVM(t, st, cfg, nil)
	mgr.state = "running"
	mgr.pid = 999
	mgr.started = time.Now().Add(-90 * time.Second)
	mgr.qmpOK = true

	views, err := svc.List(context.Background())
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(views) != 1 {
		t.Fatalf("want 1 view, got %d", len(views))
	}
	view := views[0]
	if view.State != "running" || view.PID != 999 || !view.QMPOK {
		t.Fatalf("unexpected runtime fields: %+v", view)
	}
	if view.UptimeS < 89 {
		t.Fatalf("uptime too small: %d", view.UptimeS)
	}
	if view.Network == nil || len(view.Network.HostFwd) != 1 {
		t.Fatalf("network not mapped: %+v", view.Network)
	}
	if view.Disks == nil || view.Warnings == nil || view.Notes == nil {
		t.Fatalf("slices must marshal as [], got %#v", view)
	}

	got, err := svc.Get(context.Background(), testVMID)
	if err != nil || got.ID != testVMID {
		t.Fatalf("Get: %v %+v", err, got)
	}
	if _, err := svc.Get(context.Background(), "missing"); err == nil {
		t.Fatal("Get missing should fail")
	} else {
		mustCode(t, err, "not_found")
	}
}

// TestWarningsOneLinePerUTMHolder pins the user-visible contract: a UTM-run VM
// produces exactly one friendly line, not one scary "disk occupied" line per
// file the QEMU process holds open (disk + EFI vars yielded duplicates before).
func TestWarningsOneLinePerUTMHolder(t *testing.T) {
	svc, mgr, st, cfg := newTestService(t)
	seedVM(t, st, cfg, func(vm *store.VM) { vm.Source = store.SourceUTM })
	mgr.state = qemu.StateExternal
	command := "/Applications/UTM.app/Contents/XPCServices/QEMUHelper.xpc/Contents/MacOS/QEMULauncher.app/Contents/MacOS/QEMULauncher /Applications/UTM.app/Contents/Frameworks/qemu-aarch64-softmmu.framework/Versions/A/qemu-aarch64-softmmu -S -vnc :2"
	mgr.holders = []qemu.Holder{{PID: 4242, Command: command}, {PID: 4242, Command: command}}

	views, err := svc.List(context.Background())
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	var utmLines, busyLines int
	for _, warning := range views[0].Warnings {
		switch {
		case strings.Contains(warning, "正在 UTM 中运行"):
			utmLines++
			if warning != "该虚拟机正在 UTM 中运行（PID 4242）" {
				t.Fatalf("unexpected UTM warning: %q", warning)
			}
		case strings.Contains(warning, "磁盘被外部进程占用"):
			busyLines++
		}
	}
	if utmLines != 1 || busyLines != 0 {
		t.Fatalf("warnings = %v (utm=%d busy=%d)", views[0].Warnings, utmLines, busyLines)
	}
}

// TestNetworkViewGuestIPStates pins which IP states cross the API boundary.
// ok/unavailable/no_channel/channel_down/user_net/probing all describe a
// running VM and must reach the UI so it can explain itself; unknown (stopped,
// external) stays silent instead of pretending the guest has no address.
func TestNetworkViewGuestIPStates(t *testing.T) {
	n := &store.Network{Mode: "user", MAC: "52:54:00:AA:BB:CC"}
	cases := []struct {
		state     string
		wantState string
		wantIPs   int
	}{
		{qemu.IPStateOK, qemu.IPStateOK, 1},
		{qemu.IPStateUnavailable, qemu.IPStateUnavailable, 0},
		{qemu.IPStateNoChannel, qemu.IPStateNoChannel, 0},
		{qemu.IPStateChannelDown, qemu.IPStateChannelDown, 0},
		{qemu.IPStateUserNet, qemu.IPStateUserNet, 1},
		{qemu.IPStateProbing, qemu.IPStateProbing, 0},
		{qemu.IPStateUnknown, "", 0},
	}
	for _, c := range cases {
		ips := []string(nil)
		if c.state == qemu.IPStateOK || c.state == qemu.IPStateUserNet {
			ips = []string{"10.0.2.15"}
		}
		view := networkView(n, "192.168.1.51", ips, c.state, true)
		if view.IPState != c.wantState {
			t.Fatalf("state %q: ip_state = %q, want %q", c.state, view.IPState, c.wantState)
		}
		if len(view.GuestIPs) != c.wantIPs {
			t.Fatalf("state %q: guest_ips = %v", c.state, view.GuestIPs)
		}
	}
}

// TestPatchNotesGetEcho verifies the PATCH notes -> store -> Get/VMView echo
// chain, including the non-nil empty slice normalization in view().
func TestPatchNotesGetEcho(t *testing.T) {
	svc, _, st, cfg := newTestService(t)
	seedVM(t, st, cfg, func(vm *store.VM) { vm.Notes = []string{"导入迁移说明"} })

	view, err := svc.Patch(context.Background(), testVMID, PatchRequest{
		Notes: &[]string{"替换后的备注", "第二行"},
	})
	if err != nil {
		t.Fatalf("Patch notes: %v", err)
	}
	got, err := svc.Get(context.Background(), testVMID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	want := []string{"替换后的备注", "第二行"}
	if !reflect.DeepEqual(view.Notes, want) || !reflect.DeepEqual(got.Notes, want) {
		t.Fatalf("notes echo: PATCH=%#v GET=%#v, want %#v", view.Notes, got.Notes, want)
	}
	if stored := mustGet(t, st, testVMID); !reflect.DeepEqual(stored.Notes, want) {
		t.Fatalf("stored notes = %#v, want %#v", stored.Notes, want)
	}
}

func TestStartAssignsAndPersistsPorts(t *testing.T) {
	svc, mgr, st, cfg := newTestService(t)
	seedVM(t, st, cfg, nil)
	var launched string
	svc.launchViewer = func(_, address string) error {
		launched = address
		return nil
	}

	view, err := svc.Start(context.Background(), testVMID)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if view.State != "running" || view.PID != 4242 {
		t.Fatalf("unexpected view: %+v", view)
	}
	// Starting must not auto-open a viewer; consoles are opened explicitly
	// via the manual display/noVNC entries.
	if launched != "" {
		t.Fatalf("start must not auto-launch the viewer, address = %q", launched)
	}
	if mgr.lastStartVM == nil || mgr.lastStartVM.Display.VNCPort != testVNC {
		t.Fatalf("controller did not receive assigned VNC port: %+v", mgr.lastStartVM)
	}
	ssh := sshHostPort(mgr.lastStartVM)
	if ssh != testSSH {
		t.Fatalf("want SSH port %d, got %d", testSSH, ssh)
	}
	stored, _ := st.Get(testVMID)
	if stored.Display.VNCPort != testVNC || sshHostPort(stored) != testSSH {
		t.Fatalf("ports not persisted: %+v", stored)
	}
	if _, err := os.Stat(cfg.VMDir(testVMID)); err != nil {
		t.Fatalf("vm dir missing: %v", err)
	}
}

func TestStartPropagatesControllerError(t *testing.T) {
	svc, mgr, st, cfg := newTestService(t)
	seedVM(t, st, cfg, nil)
	mgr.startErr = qmerr.New("vm_blocked", 409, "blocked")
	_, err := svc.Start(context.Background(), testVMID)
	mustCode(t, err, "vm_blocked")
}

func TestStartBusyFixedPortFails409(t *testing.T) {
	svc, mgr, st, cfg := newTestService(t)
	seedVM(t, st, cfg, func(vm *store.VM) {
		vm.Display.VNCPort = 5910
	})
	svc.probeBindable = func(_ *store.VM, port int) error {
		if port == 5910 {
			return errors.New("busy")
		}
		return nil
	}
	svc.portHolder = func(port int) string {
		if port == 5910 {
			return "PID 4242（fake）"
		}
		return ""
	}

	_, err := svc.Start(context.Background(), testVMID)
	mustCode(t, err, "port_in_use")
	if mgr.lastStartVM != nil {
		t.Fatalf("manager started despite busy fixed port: %+v", mgr.lastStartVM)
	}
	if got := mustGet(t, st, testVMID).Display.VNCPort; got != 5910 {
		t.Fatalf("fixed vnc port changed to %d", got)
	}
}

func TestRestartProbesFixedPortsAfterStop(t *testing.T) {
	svc, mgr, st, cfg := newTestService(t)
	seedVM(t, st, cfg, func(vm *store.VM) {
		vm.Display.VNCPort = 5910
	})
	mgr.state = "running"
	mgr.pid = 10
	sawStopped := false
	svc.probeBindable = func(_ *store.VM, port int) error {
		sawStopped = mgr.stopCalls > 0
		if port == 5910 {
			return errors.New("busy")
		}
		return nil
	}

	_, err := svc.Restart(context.Background(), testVMID, 30*time.Second)
	mustCode(t, err, "port_in_use")
	if !sawStopped {
		t.Fatal("ports were probed before the VM stopped")
	}
	if got := mustGet(t, st, testVMID).Display.VNCPort; got != 5910 {
		t.Fatalf("fixed vnc port changed to %d", got)
	}
}

func TestStopAndRestart(t *testing.T) {
	svc, mgr, st, cfg := newTestService(t)
	seedVM(t, st, cfg, nil)
	mgr.state = "running"
	mgr.pid = 10

	view, err := svc.Stop(context.Background(), testVMID, false, 30*time.Second)
	if err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if view.State != "stopped" {
		t.Fatalf("want stopped, got %s", view.State)
	}
	if mgr.lastForce || mgr.lastTimeout != 30*time.Second {
		t.Fatalf("unexpected stop args force=%v timeout=%v", mgr.lastForce, mgr.lastTimeout)
	}

	view, err = svc.Restart(context.Background(), testVMID, 45*time.Second)
	if err != nil || view.State != "running" {
		t.Fatalf("Restart: %v %+v", err, view)
	}
	// Restart is stop+reassign+start at the app layer (ports must be probed
	// after the old QEMU released them), so it uses Stop+Start, not
	// Controller.Restart.
	if mgr.stopCalls != 2 || mgr.startCalls != 1 || mgr.lastTimeout != 45*time.Second {
		t.Fatalf("unexpected restart sequence: stop=%d start=%d timeout=%v",
			mgr.stopCalls, mgr.startCalls, mgr.lastTimeout)
	}
	if mgr.restartCalls != 0 {
		t.Fatalf("app Restart must not call Controller.Restart, got %d", mgr.restartCalls)
	}

	if _, err := svc.Stop(context.Background(), testVMID, true, 0); err != nil {
		t.Fatalf("force Stop: %v", err)
	}
	if !mgr.lastForce {
		t.Fatal("force flag not forwarded")
	}
	if mgr.lastTimeout != cfg.StopGrace {
		t.Fatalf("default timeout should be %v, got %v", cfg.StopGrace, mgr.lastTimeout)
	}

	_, err = svc.Stop(context.Background(), testVMID, false, 3*time.Minute)
	mustCode(t, err, "invalid_argument")
}

func TestDeleteGuardsAndDiskCleanup(t *testing.T) {
	svc, mgr, st, cfg := newTestService(t)
	seedVM(t, st, cfg, func(vm *store.VM) {
		vm.Source = store.SourceUTM
		vm.UTMPath = filepath.Join(t.TempDir(), "x.utm")
	})
	// The recorded bundle does not exist on disk, so delete_disks=1 fails
	// closed with the path guard instead of deleting anything.
	mustCode(t, svc.Delete(context.Background(), testVMID, true), "disk_path_guard")
	if err := svc.Delete(context.Background(), testVMID, false); err != nil {
		t.Fatalf("Delete imported record: %v", err)
	}
	if _, ok := st.Get(testVMID); ok {
		t.Fatal("record still present")
	}

	seedVM(t, st, cfg, nil)
	mgr.state = "running"
	mustCode(t, svc.Delete(context.Background(), testVMID, false), "vm_running")

	mgr.state = "stopped"
	if err := svc.Delete(context.Background(), testVMID, true); err != nil {
		t.Fatalf("Delete new VM: %v", err)
	}
	if _, err := os.Stat(cfg.VMDir(testVMID)); !os.IsNotExist(err) {
		t.Fatalf("vm dir should be removed, stat err=%v", err)
	}
	if _, ok := st.Get(testVMID); ok {
		t.Fatal("record still present after disk delete")
	}
}

func TestIsDirectChild(t *testing.T) {
	if !isDirectChild("/tmp/vms", "/tmp/vms/abc") {
		t.Fatal("direct child not recognised")
	}
	if isDirectChild("/tmp/vms", "/tmp/vms/a/b") {
		t.Fatal("nested path must be rejected")
	}
	if isDirectChild("/tmp/vms", "/tmp/vms") {
		t.Fatal("base itself must be rejected")
	}
	if isDirectChild("/tmp/vms", "/tmp/other/abc") {
		t.Fatal("sibling path must be rejected")
	}
}

func TestIsInsideDir(t *testing.T) {
	if !isInsideDir("/tmp/b.utm", "/tmp/b.utm/Data/disk.qcow2") {
		t.Fatal("nested file must be inside")
	}
	if isInsideDir("/tmp/b.utm", "/tmp/b.utm") {
		t.Fatal("base itself must not count as inside")
	}
	if isInsideDir("/tmp/b.utm", "/tmp/other.qcow2") {
		t.Fatal("sibling path must be rejected")
	}
	if isInsideDir("/tmp/b.utm", "/tmp/b.utm-sibling/disk.qcow2") {
		t.Fatal("prefix-sharing sibling directory must be rejected")
	}
	if isInsideDir("/tmp/b.utm", "../escape.qcow2") {
		t.Fatal("relative escape must be rejected")
	}
}

func testDisk(path string, boot int) store.Disk {
	return store.Disk{Path: path, Interface: "virtio", Media: "disk", Format: "qcow2", BootIndex: boot}
}

func TestDeleteDisksSourceMatrix(t *testing.T) {
	svc, mgr, st, cfg := newTestService(t)
	ctx := context.Background()

	// new: delete_disks=0 keeps the manager dir, delete_disks=1 removes it.
	seedVM(t, st, cfg, nil)
	if err := svc.Delete(ctx, testVMID, false); err != nil {
		t.Fatalf("new delete_disks=0: %v", err)
	}
	if _, ok := st.Get(testVMID); ok {
		t.Fatal("record still present")
	}
	if _, err := os.Stat(cfg.VMDir(testVMID)); err != nil {
		t.Fatalf("new delete_disks=0 must keep the dir: %v", err)
	}

	seedVM(t, st, cfg, nil)
	mgr.state = "stopped"
	if err := svc.Delete(ctx, testVMID, true); err != nil {
		t.Fatalf("new delete_disks=1: %v", err)
	}
	if _, err := os.Stat(cfg.VMDir(testVMID)); !os.IsNotExist(err) {
		t.Fatalf("new delete_disks=1 must remove the dir, stat err=%v", err)
	}
	if _, ok := st.Get(testVMID); ok {
		t.Fatal("record still present after disk delete")
	}

	// utm: delete_disks=0 keeps the bundle, delete_disks=1 removes it whole.
	bundle := filepath.Join(t.TempDir(), "app.utm")
	if err := os.MkdirAll(filepath.Join(bundle, "Data"), 0o700); err != nil {
		t.Fatalf("mkdir bundle: %v", err)
	}
	disk := filepath.Join(bundle, "Data", "disk.qcow2")
	if err := os.WriteFile(disk, []byte("qcow2"), 0o600); err != nil {
		t.Fatalf("write disk: %v", err)
	}
	seedUTM := func(utmPath string, disks ...store.Disk) *store.VM {
		return seedVM(t, st, cfg, func(vm *store.VM) {
			vm.Source = store.SourceUTM
			vm.UTMPath = utmPath
			vm.Disks = disks
		})
	}
	seedUTM(bundle, testDisk(disk, 0))
	if err := svc.Delete(ctx, testVMID, false); err != nil {
		t.Fatalf("utm delete_disks=0: %v", err)
	}
	if _, ok := st.Get(testVMID); ok {
		t.Fatal("record still present")
	}
	if _, err := os.Stat(disk); err != nil {
		t.Fatalf("utm delete_disks=0 must keep the bundle: %v", err)
	}

	seedUTM(bundle, testDisk(disk, 0))
	if err := svc.Delete(ctx, testVMID, true); err != nil {
		t.Fatalf("utm delete_disks=1: %v", err)
	}
	if _, err := os.Stat(bundle); !os.IsNotExist(err) {
		t.Fatalf("utm delete_disks=1 must remove the bundle, stat err=%v", err)
	}
	if _, ok := st.Get(testVMID); ok {
		t.Fatal("record still present")
	}

	// portable: delete_disks=0 keeps the files, delete_disks=1 removes exactly
	// the referenced files and leaves directories alone.
	pdir := t.TempDir()
	fileA := filepath.Join(pdir, "a.qcow2")
	fileB := filepath.Join(pdir, "b.qcow2")
	for _, p := range []string{fileA, fileB} {
		if err := os.WriteFile(p, []byte("qcow2"), 0o600); err != nil {
			t.Fatalf("write %s: %v", p, err)
		}
	}
	seedPortable := func(disks ...store.Disk) *store.VM {
		return seedVM(t, st, cfg, func(vm *store.VM) {
			vm.Source = store.SourcePortable
			vm.PortablePath = pdir
			vm.Disks = disks
		})
	}
	seedPortable(testDisk(fileA, 0), testDisk(fileB, 1))
	if err := svc.Delete(ctx, testVMID, false); err != nil {
		t.Fatalf("portable delete_disks=0: %v", err)
	}
	if _, ok := st.Get(testVMID); ok {
		t.Fatal("record still present")
	}
	for _, p := range []string{fileA, fileB} {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("portable delete_disks=0 must keep %s: %v", p, err)
		}
	}

	seedPortable(testDisk(fileA, 0), testDisk(fileB, 1))
	if err := svc.Delete(ctx, testVMID, true); err != nil {
		t.Fatalf("portable delete_disks=1: %v", err)
	}
	for _, p := range []string{fileA, fileB} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatalf("portable delete_disks=1 must remove %s, stat err=%v", p, err)
		}
	}
	if _, err := os.Stat(pdir); err != nil {
		t.Fatalf("portable delete_disks=1 must keep the directory: %v", err)
	}
	if _, ok := st.Get(testVMID); ok {
		t.Fatal("record still present")
	}
}

func TestDeleteUTMDiskPathGuard(t *testing.T) {
	svc, _, st, cfg := newTestService(t)
	ctx := context.Background()

	// One disk outside the bundle must reject the whole delete: nothing is
	// removed and the record stays.
	root := t.TempDir()
	bundle := filepath.Join(root, "app.utm")
	if err := os.MkdirAll(filepath.Join(bundle, "Data"), 0o700); err != nil {
		t.Fatalf("mkdir bundle: %v", err)
	}
	inside := filepath.Join(bundle, "Data", "disk.qcow2")
	if err := os.WriteFile(inside, []byte("qcow2"), 0o600); err != nil {
		t.Fatalf("write disk: %v", err)
	}
	outside := filepath.Join(root, "shared.qcow2")
	if err := os.WriteFile(outside, []byte("qcow2"), 0o600); err != nil {
		t.Fatalf("write shared disk: %v", err)
	}
	seedVM(t, st, cfg, func(vm *store.VM) {
		vm.Source = store.SourceUTM
		vm.UTMPath = bundle
		vm.Disks = []store.Disk{testDisk(inside, 0), testDisk(outside, 1)}
	})
	mustCode(t, svc.Delete(ctx, testVMID, true), "disk_path_guard")
	if _, ok := st.Get(testVMID); !ok {
		t.Fatal("guard rejection must keep the record")
	}
	if _, err := os.Stat(inside); err != nil {
		t.Fatalf("guard rejection must keep the bundle: %v", err)
	}
	if _, err := os.Stat(outside); err != nil {
		t.Fatalf("guard rejection must keep outside files: %v", err)
	}
	if err := svc.Delete(ctx, testVMID, false); err != nil {
		t.Fatalf("cleanup record: %v", err)
	}

	// An unrecorded bundle path fails closed as well.
	seedVM(t, st, cfg, func(vm *store.VM) {
		vm.Source = store.SourceUTM
		vm.UTMPath = ""
	})
	mustCode(t, svc.Delete(ctx, testVMID, true), "disk_path_guard")
	if _, ok := st.Get(testVMID); !ok {
		t.Fatal("empty UTMPath must keep the record")
	}
	if err := svc.Delete(ctx, testVMID, false); err != nil {
		t.Fatalf("cleanup record: %v", err)
	}

	// A UTMPath that exists but is a file is not a bundle.
	fileBundle := filepath.Join(root, "notadir.utm")
	if err := os.WriteFile(fileBundle, []byte("x"), 0o600); err != nil {
		t.Fatalf("write file bundle: %v", err)
	}
	seedVM(t, st, cfg, func(vm *store.VM) {
		vm.Source = store.SourceUTM
		vm.UTMPath = fileBundle
	})
	mustCode(t, svc.Delete(ctx, testVMID, true), "disk_path_guard")
	if _, ok := st.Get(testVMID); !ok {
		t.Fatal("non-directory UTMPath must keep the record")
	}
	if _, err := os.Stat(fileBundle); err != nil {
		t.Fatalf("non-directory UTMPath must keep the file: %v", err)
	}
}

// TestDeleteUTMBundleShallowPathGuard: a corrupted record pointing the bundle
// at a volume root or a single-component path must fail closed before any IO —
// the containment check alone cannot catch these, since every absolute path
// sits "inside" a root. The guard runs before os.Stat, so the paths need not
// exist for this test.
func TestDeleteUTMBundleShallowPathGuard(t *testing.T) {
	svc, _, st, cfg := newTestService(t)
	ctx := context.Background()
	for _, path := range []string{"/", "/foo"} {
		seedVM(t, st, cfg, func(vm *store.VM) {
			vm.Source = store.SourceUTM
			vm.UTMPath = path
		})
		mustCode(t, svc.Delete(ctx, testVMID, true), "disk_path_guard")
		if _, ok := st.Get(testVMID); !ok {
			t.Fatalf("shallow UTMPath %q must keep the record", path)
		}
		if err := svc.Delete(ctx, testVMID, false); err != nil {
			t.Fatalf("cleanup record after %q guard: %v", path, err)
		}
	}
}

func TestDeletePortablePathGuardAndMissing(t *testing.T) {
	svc, _, st, cfg := newTestService(t)
	ctx := context.Background()
	pdir := t.TempDir()
	keep := filepath.Join(pdir, "keep.qcow2")
	gone := filepath.Join(pdir, "gone.qcow2")
	subdir := filepath.Join(pdir, "data")
	if err := os.WriteFile(keep, []byte("qcow2"), 0o600); err != nil {
		t.Fatalf("write keep: %v", err)
	}
	if err := os.MkdirAll(subdir, 0o700); err != nil {
		t.Fatalf("mkdir subdir: %v", err)
	}
	seedPortable := func(disks ...store.Disk) *store.VM {
		return seedVM(t, st, cfg, func(vm *store.VM) {
			vm.Source = store.SourcePortable
			vm.PortablePath = pdir
			vm.Disks = disks
		})
	}

	// A missing file is tolerated; the referenced files that exist are removed.
	seedPortable(testDisk(keep, 0), testDisk(gone, 1))
	if err := svc.Delete(ctx, testVMID, true); err != nil {
		t.Fatalf("portable delete with missing file: %v", err)
	}
	if _, err := os.Stat(keep); !os.IsNotExist(err) {
		t.Fatalf("existing disk must be removed, stat err=%v", err)
	}
	if _, ok := st.Get(testVMID); ok {
		t.Fatal("record still present")
	}

	// A directory on the list must reject the whole delete (files only).
	if err := os.WriteFile(keep, []byte("qcow2"), 0o600); err != nil {
		t.Fatalf("rewrite keep: %v", err)
	}
	seedPortable(testDisk(keep, 0), testDisk(subdir, 1))
	mustCode(t, svc.Delete(ctx, testVMID, true), "disk_path_guard")
	if _, ok := st.Get(testVMID); !ok {
		t.Fatal("directory path must keep the record")
	}
	if _, err := os.Stat(keep); err != nil {
		t.Fatalf("directory path must not delete anything: %v", err)
	}
	if _, err := os.Stat(subdir); err != nil {
		t.Fatalf("directory must survive: %v", err)
	}
}

func TestDisplay(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("Display 的 TigerVNC 置前与 open 回退仅 macOS 实现（internal/app/display_mac.go）")
	}
	svc, mgr, st, cfg := newTestService(t)
	seedVM(t, st, cfg, func(vm *store.VM) { vm.Display.VNCPort = 5912 })
	mgr.state = "running"

	var viewerAddr string
	svc.launchViewer = func(binary, address string) error {
		viewerAddr = address
		return nil
	}
	var focusedName string
	var focusedPID int
	svc.findViewer = func(string) (int, bool) { return 987, true }
	svc.focusViewer = func(name string, pid int) error {
		focusedName = name
		focusedPID = pid
		return nil
	}
	result, err := svc.Display(context.Background(), testVMID)
	if err != nil {
		t.Fatalf("Display focus: %v", err)
	}
	if !result.Focused || result.Launched || result.Viewer != "tigervnc" {
		t.Fatalf("unexpected focus result: %+v", result)
	}
	if focusedName != "vm-one" || focusedPID != 987 {
		t.Fatalf("focus args = %q/%d", focusedName, focusedPID)
	}
	if viewerAddr != "" {
		t.Fatalf("existing viewer must not launch another: %q", viewerAddr)
	}

	svc.findViewer = func(string) (int, bool) { return 0, false }
	result, err = svc.Display(context.Background(), testVMID)
	if err != nil {
		t.Fatalf("Display: %v", err)
	}
	if !result.Launched || result.Focused || result.Viewer != "tigervnc" || result.Fallback {
		t.Fatalf("unexpected result: %+v", result)
	}
	if viewerAddr != "127.0.0.1:5912" {
		t.Fatalf("viewer address = %q", viewerAddr)
	}

	svc.cfg.LANIP = "192.168.1.51"
	viewerAddr = ""
	result, err = svc.Display(context.Background(), testVMID)
	if err != nil {
		t.Fatalf("Display LAN: %v", err)
	}
	if viewerAddr != "192.168.1.51:5912" || result.VNCURL != "vnc://192.168.1.51:5912" {
		t.Fatalf("LAN viewer address = %q url = %q", viewerAddr, result.VNCURL)
	}
	svc.cfg.LANIP = ""

	mgr.state = "stopped"
	mustCode(t, func() error { _, err := svc.Display(context.Background(), testVMID); return err }(), "vm_not_running")

	mgr.state = "running"
	svc.launchViewer = func(string, string) error { return errors.New("no viewer") }
	var opened string
	svc.openURL = func(url string) error { opened = url; return nil }
	result, err = svc.Display(context.Background(), testVMID)
	if err != nil || !result.Fallback || result.Viewer != "open" {
		t.Fatalf("fallback result: %v %+v", err, result)
	}
	if opened != "vnc://127.0.0.1:5912" {
		t.Fatalf("open url = %q", opened)
	}

	svc.openURL = func(string) error { return errors.New("no handler") }
	_, err = svc.Display(context.Background(), testVMID)
	mustCode(t, err, "display_failed")
}

func TestLANViewAndPatch(t *testing.T) {
	svc, _, st, cfg := newTestService(t)
	svc.cfg.LANIP = "192.168.1.51"
	seedVM(t, st, cfg, func(vm *store.VM) {
		vm.Display.VNCPort = testVNC
		vm.Network.HostFwd[0].HostPort = testSSH
	})

	view, err := svc.Get(context.Background(), testVMID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if view.LANIP != "192.168.1.51" {
		t.Fatalf("lan_ip = %q", view.LANIP)
	}
	if view.Display.BindHost != "192.168.1.51" {
		t.Fatalf("bind_host = %q", view.Display.BindHost)
	}
	if view.Network == nil || !view.Network.LANAccess || view.Network.SSHHost != "192.168.1.51" {
		t.Fatalf("network view = %+v", view.Network)
	}

	view, err = svc.Patch(context.Background(), testVMID, PatchRequest{LANAccess: boolPtr(false)})
	if err != nil {
		t.Fatalf("Patch lan_access: %v", err)
	}
	if view.Network.LANAccess || view.Network.SSHHost != "127.0.0.1" ||
		view.Display.BindHost != "127.0.0.1" {
		t.Fatalf("view after disabling LAN: network=%+v display=%+v", view.Network, view.Display)
	}
}

func TestLogs(t *testing.T) {
	svc, _, st, cfg := newTestService(t)
	seedVM(t, st, cfg, nil)
	if err := os.MkdirAll(cfg.RunDir(testVMID), 0o700); err != nil {
		t.Fatal(err)
	}
	content := "line1\nline2\nline3\n"
	if err := os.WriteFile(cfg.LogPath(testVMID), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	result, err := svc.Logs(context.Background(), testVMID, 2)
	if err != nil {
		t.Fatalf("Logs: %v", err)
	}
	if strings.Join(result.Lines, ",") != "line2,line3" {
		t.Fatalf("unexpected lines: %#v", result.Lines)
	}
	if !result.Truncated {
		t.Fatal("expected truncated=true when dropping lines")
	}
	if result.SizeBytes != int64(len(content)) {
		t.Fatalf("size = %d", result.SizeBytes)
	}

	_, err = svc.Logs(context.Background(), testVMID, 2001)
	mustCode(t, err, "log_tail_too_large")

	os.Remove(cfg.LogPath(testVMID))
	empty, err := svc.Logs(context.Background(), testVMID, 10)
	if err != nil || len(empty.Lines) != 0 {
		t.Fatalf("missing log: %v %+v", err, empty)
	}
}

func TestHealth(t *testing.T) {
	svc, _, _, _ := newTestService(t)
	health := svc.Health(context.Background())
	if !health.OK || health.PID != os.Getpid() || health.Version != "test" {
		t.Fatalf("unexpected health: %+v", health)
	}
}

func TestUTMConfigDriftWarning(t *testing.T) {
	svc, _, st, cfg := newTestService(t)
	bundle := filepath.Join(cfg.UTMRoot, "drift.utm")
	if err := os.MkdirAll(bundle, 0o700); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(bundle, "config.plist")
	if err := os.WriteFile(configPath, []byte("v1"), 0o600); err != nil {
		t.Fatal(err)
	}
	fixture := testFixtureJSON(testVMID, "drift")
	parsed, err := utm.ParseConfigJSON([]byte(fixture), bundle)
	if err != nil {
		t.Fatal(err)
	}
	seedVM(t, st, cfg, func(vm *store.VM) {
		vm.Source = store.SourceUTM
		vm.UTMPath = bundle
		vm.UTMUUID = testVMID
		vm.UTMConfigSHA256 = parsed.ConfigSHA256
	})
	svc.parseBundle = func(ctx context.Context, path string) (*utm.Bundle, error) {
		return utm.ParseConfigJSON([]byte(fixture), path)
	}

	views, err := svc.List(context.Background())
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	for _, warning := range views[0].Warnings {
		if strings.Contains(warning, "UTM 配置已变更") {
			t.Fatalf("false-positive drift warning: %v", views[0].Warnings)
		}
	}

	changedFixture := testFixtureJSON(testVMID, "drift-changed")
	svc.parseBundle = func(ctx context.Context, path string) (*utm.Bundle, error) {
		return utm.ParseConfigJSON([]byte(changedFixture), path)
	}
	future := time.Now().Add(time.Minute)
	if err := os.Chtimes(configPath, future, future); err != nil {
		t.Fatal(err)
	}
	views, err = svc.List(context.Background())
	if err != nil {
		t.Fatalf("List after change: %v", err)
	}
	found := false
	for _, warning := range views[0].Warnings {
		if strings.Contains(warning, "UTM 配置已变更") {
			found = true
		}
	}
	if !found {
		t.Fatalf("drift warning missing: %v", views[0].Warnings)
	}
}

func TestNetworkViewARPState(t *testing.T) {
	n := &store.Network{Mode: "bridged", Hardware: "virtio-net-pci", MAC: "52:54:00:AA:BB:CC", Bridge: "en0"}
	view := networkView(n, "", []string{"192.168.1.90"}, qemu.IPStateARP, true)
	if view == nil || view.IPState != qemu.IPStateARP || len(view.GuestIPs) != 1 || view.GuestIPs[0] != "192.168.1.90" {
		t.Fatalf("bridged arp view = %+v", view)
	}
	if view.SSHHost != "192.168.1.90" {
		t.Fatalf("bridged ssh_host = %q, want guest IP", view.SSHHost)
	}
	// Unknown states are still dropped so the API never exposes a non-running state.
	unknown := networkView(n, "", []string{"192.168.1.90"}, "unknown", true)
	if unknown.IPState != "" || len(unknown.GuestIPs) != 0 {
		t.Fatalf("unknown state leaked: %+v", unknown)
	}
}

// TestDeleteUTMWithAddedDisk pins that disks added through AddDisk (living in
// VMsDir/<id>/data-N.qcow2) no longer block deleting a UTM VM with delete_disks,
// while a path in another VM's manager directory still fails closed.
func TestDeleteUTMWithAddedDisk(t *testing.T) {
	svc, _, st, cfg := newTestService(t)
	ctx := context.Background()
	root := t.TempDir()

	bundle := filepath.Join(root, "app.utm")
	if err := os.MkdirAll(filepath.Join(bundle, "Data"), 0o700); err != nil {
		t.Fatalf("mkdir bundle: %v", err)
	}
	inside := filepath.Join(bundle, "Data", "disk.qcow2")
	if err := os.WriteFile(inside, []byte("qcow2"), 0o600); err != nil {
		t.Fatalf("write inside disk: %v", err)
	}
	extraDir := cfg.VMDir(testVMID)
	if err := os.MkdirAll(extraDir, 0o755); err != nil {
		t.Fatalf("mkdir extra dir: %v", err)
	}
	added := filepath.Join(extraDir, "data-1.qcow2")
	if err := os.WriteFile(added, []byte("qcow2"), 0o600); err != nil {
		t.Fatalf("write added disk: %v", err)
	}
	seedVM(t, st, cfg, func(vm *store.VM) {
		vm.Source = store.SourceUTM
		vm.UTMPath = bundle
		vm.Disks = []store.Disk{testDisk(inside, 0), testDisk(added, 1)}
	})
	if err := svc.Delete(ctx, testVMID, true); err != nil {
		t.Fatalf("Delete UTM with added disk: %v", err)
	}
	if _, err := os.Stat(bundle); !os.IsNotExist(err) {
		t.Fatalf("bundle should be removed, stat err=%v", err)
	}
	if _, err := os.Stat(extraDir); !os.IsNotExist(err) {
		t.Fatalf("added disk dir should be removed, stat err=%v", err)
	}
	if _, ok := st.Get(testVMID); ok {
		t.Fatal("record still present after delete")
	}

	// A disk path inside another VM's manager directory is still rejected.
	siblingDir := cfg.VMDir(testVM2ID)
	if err := os.MkdirAll(siblingDir, 0o755); err != nil {
		t.Fatalf("mkdir sibling dir: %v", err)
	}
	siblingDisk := filepath.Join(siblingDir, "data-1.qcow2")
	if err := os.WriteFile(siblingDisk, []byte("qcow2"), 0o600); err != nil {
		t.Fatalf("write sibling disk: %v", err)
	}
	bundle2 := filepath.Join(root, "app2.utm")
	if err := os.MkdirAll(filepath.Join(bundle2, "Data"), 0o700); err != nil {
		t.Fatalf("mkdir bundle2: %v", err)
	}
	inside2 := filepath.Join(bundle2, "Data", "disk.qcow2")
	if err := os.WriteFile(inside2, []byte("qcow2"), 0o600); err != nil {
		t.Fatalf("write inside2 disk: %v", err)
	}
	seedVM(t, st, cfg, func(vm *store.VM) {
		vm.Source = store.SourceUTM
		vm.UTMPath = bundle2
		vm.Disks = []store.Disk{testDisk(inside2, 0), testDisk(siblingDisk, 1)}
	})
	mustCode(t, svc.Delete(ctx, testVMID, true), "disk_path_guard")
	if _, err := os.Stat(bundle2); err != nil {
		t.Fatalf("guard rejection must keep bundle2: %v", err)
	}
	if _, err := os.Stat(siblingDisk); err != nil {
		t.Fatalf("guard rejection must keep sibling disk: %v", err)
	}
	if _, ok := st.Get(testVMID); !ok {
		t.Fatal("guard rejection must keep the record")
	}
	if err := svc.Delete(ctx, testVMID, false); err != nil {
		t.Fatalf("cleanup record: %v", err)
	}
}

// TestDeletePortableWithAddedDisk pins that portable delete also removes the
// VMsDir/<id> directory holding added disks while leaving the portable dir.
func TestDeletePortableWithAddedDisk(t *testing.T) {
	svc, _, st, cfg := newTestService(t)
	ctx := context.Background()
	pdir := t.TempDir()
	fileA := filepath.Join(pdir, "a.qcow2")
	if err := os.WriteFile(fileA, []byte("qcow2"), 0o600); err != nil {
		t.Fatalf("write a: %v", err)
	}
	extraDir := cfg.VMDir(testVMID)
	if err := os.MkdirAll(extraDir, 0o755); err != nil {
		t.Fatalf("mkdir extra dir: %v", err)
	}
	added := filepath.Join(extraDir, "data-1.qcow2")
	if err := os.WriteFile(added, []byte("qcow2"), 0o600); err != nil {
		t.Fatalf("write added disk: %v", err)
	}
	seedVM(t, st, cfg, func(vm *store.VM) {
		vm.Source = store.SourcePortable
		vm.PortablePath = pdir
		vm.Disks = []store.Disk{testDisk(fileA, 0), testDisk(added, 1)}
	})
	if err := svc.Delete(ctx, testVMID, true); err != nil {
		t.Fatalf("Delete portable with added disk: %v", err)
	}
	if _, err := os.Stat(fileA); !os.IsNotExist(err) {
		t.Fatalf("portable disk should be removed, stat err=%v", err)
	}
	if _, err := os.Stat(extraDir); !os.IsNotExist(err) {
		t.Fatalf("added disk dir should be removed, stat err=%v", err)
	}
	if _, err := os.Stat(pdir); err != nil {
		t.Fatalf("portable dir must remain: %v", err)
	}
	if _, ok := st.Get(testVMID); ok {
		t.Fatal("record still present after delete")
	}
}
