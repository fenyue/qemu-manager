package api

import (
	"context"
	"encoding/hex"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"qemu-manager/internal/app"
	"qemu-manager/internal/auth"
	"qemu-manager/internal/config"
	"qemu-manager/internal/qemu"
	"qemu-manager/internal/store"
)

// newDeleteGateHandler builds the full middleware tree with a local token but
// no auth manager, so requests with a non-loopback peer reach the handler and
// exercise the delete gate itself instead of the login gate.
func newDeleteGateHandler(t *testing.T, backend Backend, localToken string) http.Handler {
	t.Helper()
	server := New(Options{
		Backend:    backend,
		Token:      testToken,
		LocalToken: localToken,
		Addr:       "127.0.0.1:8787",
		Version:    "test",
		Logger:     slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	return server.Handler()
}

// newDeleteGateExternalHandler is the realistic external listener: LAN Host,
// real login gate, and the same local token.
func newDeleteGateExternalHandler(t *testing.T, backend Backend, localToken string) (http.Handler, *auth.Manager) {
	t.Helper()
	manager := auth.New(auth.Options{StateDir: t.TempDir()})
	if _, err := manager.EnsureInitialized(testPassword); err != nil {
		t.Fatalf("init auth: %v", err)
	}
	server := New(Options{
		Backend:    backend,
		Token:      testToken,
		LocalToken: localToken,
		Addr:       "0.0.0.0:8787",
		Auth:       manager,
		Version:    "test",
		Logger:     slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	return server.Handler(), manager
}

func TestLocalTokenFileContract(t *testing.T) {
	dir := t.TempDir()
	token, err := EnsureLocalToken(dir)
	if err != nil {
		t.Fatalf("ensure local token: %v", err)
	}
	if len(token) != localTokenHexLen {
		t.Fatalf("local token length = %d, want %d", len(token), localTokenHexLen)
	}
	if _, err := hex.DecodeString(token); err != nil {
		t.Fatalf("local token is not hex: %q", token)
	}

	path := LocalTokenPath(dir)
	st, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat local token: %v", err)
	}
	if runtime.GOOS != "windows" && st.Mode().Perm() != 0o600 {
		t.Fatalf("local token mode = %o, want 600", st.Mode().Perm())
	}

	again, err := EnsureLocalToken(dir)
	if err != nil || again != token {
		t.Fatalf("second ensure = %q, err=%v", again, err)
	}
	read, err := ReadLocalToken(dir)
	if err != nil || read != token {
		t.Fatalf("read local token = %q, err=%v", read, err)
	}

	// A corrupt file must be reported, never silently regenerated: rotating the
	// gate on state damage would hide the problem.
	corrupt := []byte("not-a-valid-token\n")
	if err := os.WriteFile(path, corrupt, 0o600); err != nil {
		t.Fatalf("corrupt token: %v", err)
	}
	if _, err := EnsureLocalToken(dir); err == nil || !strings.Contains(err.Error(), "corrupt") {
		t.Fatalf("corrupt ensure err = %v", err)
	}
	if _, err := ReadLocalToken(dir); err == nil {
		t.Fatal("corrupt ReadLocalToken must fail")
	}
	left, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("re-read corrupt token: %v", err)
	}
	if string(left) != string(corrupt) {
		t.Fatalf("corrupt token file was rewritten: %q", left)
	}
}

func TestReadLocalTokenMissing(t *testing.T) {
	if _, err := ReadLocalToken(t.TempDir()); err == nil || !strings.Contains(err.Error(), "尚未生成") {
		t.Fatalf("missing token err = %v", err)
	}
}

func TestDeleteGateLoopback(t *testing.T) {
	dir := t.TempDir()
	localToken, err := EnsureLocalToken(dir)
	if err != nil {
		t.Fatalf("ensure local token: %v", err)
	}

	var calls []bool
	backend := &fakeBackend{deleteFn: func(_ context.Context, id string, deleteDisks bool) error {
		calls = append(calls, deleteDisks)
		return nil
	}}
	handler := newDeleteGateHandler(t, backend, localToken)

	loopback := requestOptions{host: "127.0.0.1:8787", remoteAddr: "127.0.0.1:5555", token: testToken}
	withLocal := func(value string) requestOptions {
		opts := loopback
		opts.headers = map[string]string{LocalTokenHeader: value}
		return opts
	}

	rec := doRequest(t, handler, http.MethodDelete, "/api/vms/vm1?delete_disks=0", nil, loopback)
	if rec.Code != http.StatusForbidden || errorCode(t, rec) != "delete_forbidden" {
		t.Fatalf("loopback without token: %d %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "本机管理口令不正确") {
		t.Fatalf("loopback without token message: %s", rec.Body.String())
	}
	if len(calls) != 0 {
		t.Fatalf("backend called without token: %v", calls)
	}

	rec = doRequest(t, handler, http.MethodDelete, "/api/vms/vm1?delete_disks=0", nil,
		withLocal(strings.Repeat("0", localTokenHexLen)))
	if rec.Code != http.StatusForbidden || errorCode(t, rec) != "delete_forbidden" {
		t.Fatalf("loopback wrong token: %d %s", rec.Code, rec.Body.String())
	}
	if len(calls) != 0 {
		t.Fatalf("backend called with wrong token: %v", calls)
	}

	rec = doRequest(t, handler, http.MethodDelete, "/api/vms/vm1?delete_disks=1", nil, withLocal(localToken))
	if rec.Code != http.StatusNoContent {
		t.Fatalf("loopback correct token: %d %s", rec.Code, rec.Body.String())
	}
	if len(calls) != 1 || !calls[0] {
		t.Fatalf("backend calls = %v, want one delete_disks=true", calls)
	}
	if strings.Contains(rec.Body.String(), localToken) {
		t.Fatal("delete response leaked the local token")
	}
}

func TestDeleteGateNonLoopback(t *testing.T) {
	dir := t.TempDir()
	localToken, err := EnsureLocalToken(dir)
	if err != nil {
		t.Fatalf("ensure local token: %v", err)
	}

	called := false
	backend := &fakeBackend{deleteFn: func(context.Context, string, bool) error {
		called = true
		return nil
	}}
	handler := newDeleteGateHandler(t, backend, localToken)

	// Forwarded request: loopback-looking Host but a LAN TCP peer, exactly what
	// an ssh -L tunnel or a reverse proxy presents.
	rec := doRequest(t, handler, http.MethodDelete, "/api/vms/vm1?delete_disks=0", nil, requestOptions{
		host:       "127.0.0.1:8787",
		remoteAddr: "192.168.1.9:5555",
		token:      testToken,
		headers:    map[string]string{LocalTokenHeader: localToken},
	})
	if rec.Code != http.StatusForbidden || errorCode(t, rec) != "delete_forbidden" {
		t.Fatalf("non-loopback with token: %d %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "只有本机可以删除虚拟机") {
		t.Fatalf("non-loopback message: %s", rec.Body.String())
	}
	// The caller must not learn whether the token was correct.
	if strings.Contains(rec.Body.String(), "口令") {
		t.Fatalf("non-loopback response hints at the token: %s", rec.Body.String())
	}
	if called {
		t.Fatal("backend called for non-loopback delete")
	}

	// The realistic external listener: valid session, correct write token and
	// correct local token still cannot delete from the LAN.
	external, _ := newDeleteGateExternalHandler(t, backend, localToken)
	const host = "192.168.1.51:8787"
	const remote = "192.168.1.10:40000"
	const origin = "http://192.168.1.51:8787"
	login := loginRequest(t, external, host, remote, origin, "/", testPassword)
	cookie := sessionCookie(t, login)
	rec = doRequest(t, external, http.MethodDelete, "/api/vms/vm1?delete_disks=0", nil, requestOptions{
		host:       host,
		remoteAddr: remote,
		token:      testToken,
		headers: map[string]string{
			"Cookie":         cookie.Name + "=" + cookie.Value,
			LocalTokenHeader: localToken,
		},
	})
	if rec.Code != http.StatusForbidden || errorCode(t, rec) != "delete_forbidden" {
		t.Fatalf("external session delete: %d %s", rec.Code, rec.Body.String())
	}
	if called {
		t.Fatal("backend called for external session delete")
	}
	if strings.Contains(rec.Body.String(), localToken) {
		t.Fatal("external delete response leaked the local token")
	}
}

func TestDeleteGateEmptyServerToken(t *testing.T) {
	called := false
	backend := &fakeBackend{deleteFn: func(context.Context, string, bool) error {
		called = true
		return nil
	}}
	// A server without a token must forbid deletes, never wave them through.
	handler := newDeleteGateHandler(t, backend, "")
	rec := doRequest(t, handler, http.MethodDelete, "/api/vms/vm1?delete_disks=0", nil, requestOptions{
		host:       "127.0.0.1:8787",
		remoteAddr: "127.0.0.1:5555",
		token:      testToken,
		headers:    map[string]string{LocalTokenHeader: "whatever"},
	})
	if rec.Code != http.StatusForbidden || errorCode(t, rec) != "delete_forbidden" {
		t.Fatalf("empty server token: %d %s", rec.Code, rec.Body.String())
	}
	if called {
		t.Fatal("backend called without a server token")
	}
}

func TestListLocalAccess(t *testing.T) {
	dir := t.TempDir()
	localToken, err := EnsureLocalToken(dir)
	if err != nil {
		t.Fatalf("ensure local token: %v", err)
	}
	handler := newDeleteGateHandler(t, &fakeBackend{}, localToken)

	var body struct {
		LocalAccess bool `json:"local_access"`
	}
	rec := doRequest(t, handler, http.MethodGet, "/api/vms", nil, requestOptions{
		host: "127.0.0.1:8787", remoteAddr: "127.0.0.1:5555",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("loopback list: %d %s", rec.Code, rec.Body.String())
	}
	decodeBody(t, rec, &body)
	if !body.LocalAccess {
		t.Fatalf("loopback list local_access = false: %s", rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), localToken) {
		t.Fatal("list response leaked the local token")
	}

	// Forwarded request: loopback Host but LAN peer.
	rec = doRequest(t, handler, http.MethodGet, "/api/vms", nil, requestOptions{
		host: "127.0.0.1:8787", remoteAddr: "192.168.1.9:5555",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("forwarded list: %d %s", rec.Code, rec.Body.String())
	}
	decodeBody(t, rec, &body)
	if body.LocalAccess {
		t.Fatalf("forwarded list local_access = true: %s", rec.Body.String())
	}

	// External listener visited from the LAN: Host is not loopback, so even a
	// loopback TCP peer is not a local browser.
	external, _ := newDeleteGateExternalHandler(t, &fakeBackend{}, localToken)
	const host = "192.168.1.51:8787"
	const origin = "http://192.168.1.51:8787"
	cookie := sessionCookie(t, loginRequest(t, external, host, "192.168.1.10:40000", origin, "/", testPassword))
	rec = doRequest(t, external, http.MethodGet, "/api/vms", nil, requestOptions{
		host: host, remoteAddr: "127.0.0.1:5555",
		headers: map[string]string{"Cookie": cookie.Name + "=" + cookie.Value, "Origin": origin},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("external LAN list: %d %s", rec.Code, rec.Body.String())
	}
	decodeBody(t, rec, &body)
	if body.LocalAccess {
		t.Fatalf("external LAN list local_access = true: %s", rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), localToken) {
		t.Fatal("external list response leaked the local token")
	}
}

// stubController is the minimal qemu.Controller for a real app.Service when
// the test only exercises store/filesystem paths (Delete never starts a VM).
type stubController struct{}

func (stubController) Reconcile(context.Context) error { return nil }
func (stubController) Start(context.Context, *store.VM) (qemu.RuntimeView, error) {
	return qemu.RuntimeView{}, nil
}
func (stubController) Stop(context.Context, *store.VM, bool, time.Duration) error { return nil }
func (stubController) Restart(context.Context, *store.VM, time.Duration) error    { return nil }
func (stubController) Runtime(string) qemu.RuntimeView                            { return qemu.RuntimeView{} }
func (stubController) VNCClients(context.Context, string) ([]qemu.VNCClient, bool, error) {
	return nil, true, nil
}
func (stubController) InvalidateVNCClients(string) {}
func (stubController) ClipboardAgentOpen(context.Context, string) (bool, bool, error) {
	return false, false, nil
}

// GuestIPs is the neutral cache answer: this test never drives the QGA loop.
func (stubController) GuestIPs(string) ([]string, string)           { return nil, "unknown" }
func (stubController) BuildPlan(*store.VM) (qemu.LaunchPlan, error) { return qemu.LaunchPlan{}, nil }
func (stubController) Shutdown()                                    {}

func TestDeleteGateUTMBundleRemoved(t *testing.T) {
	// Real app.Service behind the gate: a loopback request with the correct
	// local token and delete_disks=1 must remove both the record and the UTM
	// bundle, not just pretend to via a fake backend.
	root := t.TempDir()
	cfg := config.Config{
		Version:        "test",
		Addr:           "127.0.0.1:8787",
		StateDir:       filepath.Join(root, "state"),
		VMsDir:         filepath.Join(root, "vms"),
		StopGrace:      15 * time.Second,
		StartupTimeout: 10 * time.Second,
		LogTailDefault: 200,
		LogTailMax:     2000,
	}
	st, err := store.Open(cfg.StateDir)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	svc := app.New(cfg, st, stubController{}, nil)

	bundle := filepath.Join(root, "gate.utm")
	if err := os.MkdirAll(filepath.Join(bundle, "Data"), 0o700); err != nil {
		t.Fatalf("mkdir bundle: %v", err)
	}
	disk := filepath.Join(bundle, "Data", "disk.qcow2")
	if err := os.WriteFile(disk, []byte("qcow2"), 0o600); err != nil {
		t.Fatalf("write disk: %v", err)
	}
	vm := &store.VM{
		ID:   "33333333-3333-4333-8333-333333333333",
		Name: "gate-utm", Source: store.SourceUTM, UTMPath: bundle,
		MemoryMB: 2048, CPUs: 2, CPUModel: "host", Accel: "tcg",
		Firmware: store.FirmwareUEFI, Input: store.InputVirtIO,
		Disks:   []store.Disk{{Path: disk, Interface: "virtio", Media: "disk", Format: "qcow2", BootIndex: 0}},
		Display: store.Display{XRes: 1280, YRes: 800, Hardware: "virtio-gpu-pci"},
		Network: &store.Network{Mode: "user", Hardware: "virtio-net-pci", MAC: "52:54:00:AA:BB:CC"},
	}
	if err := st.Create(vm); err != nil {
		t.Fatalf("seed utm vm: %v", err)
	}

	localToken, err := EnsureLocalToken(t.TempDir())
	if err != nil {
		t.Fatalf("ensure local token: %v", err)
	}
	handler := newDeleteGateHandler(t, svc, localToken)
	rec := doRequest(t, handler, http.MethodDelete, "/api/vms/"+vm.ID+"?delete_disks=1", nil, requestOptions{
		host:       "127.0.0.1:8787",
		remoteAddr: "127.0.0.1:5555",
		token:      testToken,
		headers:    map[string]string{LocalTokenHeader: localToken},
	})
	if rec.Code != http.StatusNoContent {
		t.Fatalf("utm gate delete: %d %s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(bundle); !os.IsNotExist(err) {
		t.Fatalf("utm bundle must be removed, stat err=%v", err)
	}
	if _, err := os.Stat(disk); !os.IsNotExist(err) {
		t.Fatalf("utm disk must be removed, stat err=%v", err)
	}
	if _, ok := st.Get(vm.ID); ok {
		t.Fatal("record must be removed")
	}
}
