package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"qemu-manager/internal/app"
	"qemu-manager/internal/qemu"
	"qemu-manager/internal/qmerr"
)

const testToken = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

type fakeBackend struct {
	listFn       func(context.Context) ([]app.VMView, error)
	getFn        func(context.Context, string) (app.VMView, error)
	createFn     func(context.Context, app.CreateRequest) (app.VMView, error)
	patchFn      func(context.Context, string, app.PatchRequest) (app.VMView, error)
	deleteFn     func(context.Context, string, bool) error
	startFn      func(context.Context, string) (app.VMView, error)
	stopFn       func(context.Context, string, bool, time.Duration) (app.VMView, error)
	restartFn    func(context.Context, string, time.Duration) (app.VMView, error)
	displayFn    func(context.Context, string) (app.DisplayResult, error)
	clipboardFn  func(context.Context, string) (app.ClipboardInfo, error)
	logsFn       func(context.Context, string, int) (app.LogResult, error)
	scanFn       func(context.Context, string) (app.ScanResult, error)
	importFn     func(context.Context, []string) (app.ImportResult, error)
	isosFn       func(context.Context, string) ([]app.ISO, error)
	profilesFn   func(context.Context) ([]app.ProfileInfo, error)
	systemFn     func(context.Context) (app.SystemInfo, error)
	healthFn     func(context.Context) app.Health
	vncClientsFn func(context.Context, string) ([]qemu.VNCClient, bool, error)
	// invalidateVNCClientsFn counts cache-invalidation calls; with a real
	// Manager behind the backend the next VNCClients call must miss the cache.
	invalidateVNCClientsFn func(string)

	guestIPsFn func(string) ([]string, string)

	importUUIDsFn func(context.Context, []string) app.ImportResult
}

func (f *fakeBackend) List(ctx context.Context) ([]app.VMView, error) {
	if f.listFn != nil {
		return f.listFn(ctx)
	}
	return []app.VMView{}, nil
}

func (f *fakeBackend) Get(ctx context.Context, id string) (app.VMView, error) {
	if f.getFn != nil {
		return f.getFn(ctx, id)
	}
	return app.VMView{ID: id}, nil
}

// GuestIPs mirrors the Controller contract on the backend seam: unknown until
// a test overrides guestIPsFn.
func (f *fakeBackend) GuestIPs(id string) ([]string, string) {
	if f.guestIPsFn != nil {
		return f.guestIPsFn(id)
	}
	return nil, qemu.IPStateUnknown
}

func (f *fakeBackend) Create(ctx context.Context, req app.CreateRequest) (app.VMView, error) {
	if f.createFn != nil {
		return f.createFn(ctx, req)
	}
	return app.VMView{ID: "created", Name: req.Name}, nil
}

func (f *fakeBackend) Patch(ctx context.Context, id string, req app.PatchRequest) (app.VMView, error) {
	if f.patchFn != nil {
		return f.patchFn(ctx, id, req)
	}
	return app.VMView{ID: id}, nil
}

func (f *fakeBackend) Delete(ctx context.Context, id string, deleteDisks bool) error {
	if f.deleteFn != nil {
		return f.deleteFn(ctx, id, deleteDisks)
	}
	return nil
}

func (f *fakeBackend) Start(ctx context.Context, id string) (app.VMView, error) {
	if f.startFn != nil {
		return f.startFn(ctx, id)
	}
	return app.VMView{ID: id, State: "running"}, nil
}

func (f *fakeBackend) Stop(ctx context.Context, id string, force bool, timeout time.Duration) (app.VMView, error) {
	if f.stopFn != nil {
		return f.stopFn(ctx, id, force, timeout)
	}
	return app.VMView{ID: id, State: "stopped"}, nil
}

func (f *fakeBackend) Restart(ctx context.Context, id string, timeout time.Duration) (app.VMView, error) {
	if f.restartFn != nil {
		return f.restartFn(ctx, id, timeout)
	}
	return app.VMView{ID: id, State: "running"}, nil
}

func (f *fakeBackend) Display(ctx context.Context, id string) (app.DisplayResult, error) {
	if f.displayFn != nil {
		return f.displayFn(ctx, id)
	}
	return app.DisplayResult{Launched: true, Viewer: "tigervnc"}, nil
}

func (f *fakeBackend) Clipboard(ctx context.Context, id string) (app.ClipboardInfo, error) {
	if f.clipboardFn != nil {
		return f.clipboardFn(ctx, id)
	}
	return app.ClipboardInfo{Enabled: true, GuestAgent: "spice-vdagent"}, nil
}

func (f *fakeBackend) Logs(ctx context.Context, id string, tail int) (app.LogResult, error) {
	if f.logsFn != nil {
		return f.logsFn(ctx, id, tail)
	}
	return app.LogResult{Path: "/tmp/qemu.log", Lines: []string{}}, nil
}

func (f *fakeBackend) Scan(ctx context.Context, root string) (app.ScanResult, error) {
	if f.scanFn != nil {
		return f.scanFn(ctx, root)
	}
	return app.ScanResult{Root: root, Candidates: []app.ScanCandidate{}}, nil
}

func (f *fakeBackend) Import(ctx context.Context, paths []string) (app.ImportResult, error) {
	if f.importFn != nil {
		return f.importFn(ctx, paths)
	}
	return app.ImportResult{Imported: []app.VMView{}, Skipped: []app.ImportSkip{}, Failed: []app.ImportFailure{}}, nil
}

func (f *fakeBackend) ISOs(ctx context.Context, root string) ([]app.ISO, error) {
	if f.isosFn != nil {
		return f.isosFn(ctx, root)
	}
	return []app.ISO{}, nil
}

func (f *fakeBackend) Profiles(ctx context.Context) ([]app.ProfileInfo, error) {
	if f.profilesFn != nil {
		return f.profilesFn(ctx)
	}
	return []app.ProfileInfo{}, nil
}

func (f *fakeBackend) System(ctx context.Context) (app.SystemInfo, error) {
	if f.systemFn != nil {
		return f.systemFn(ctx)
	}
	return app.SystemInfo{Version: "test"}, nil
}

func (f *fakeBackend) Health(context.Context) app.Health {
	if f.healthFn != nil {
		return f.healthFn(context.Background())
	}
	return app.Health{OK: true, Version: "test", PID: 1}
}

func (f *fakeBackend) VNCClients(ctx context.Context, id string) ([]qemu.VNCClient, bool, error) {
	if f.vncClientsFn != nil {
		return f.vncClientsFn(ctx, id)
	}
	return nil, true, nil
}

func (f *fakeBackend) InvalidateVNCClients(id string) {
	if f.invalidateVNCClientsFn != nil {
		f.invalidateVNCClientsFn(id)
	}
}

func (f *fakeBackend) ImportUUIDs(ctx context.Context, uuids []string) app.ImportResult {
	if f.importUUIDsFn != nil {
		return f.importUUIDsFn(ctx, uuids)
	}
	return app.ImportResult{Imported: []app.VMView{}, Skipped: []app.ImportSkip{}, Failed: []app.ImportFailure{}}
}

func newTestHandler(t *testing.T, backend Backend) http.Handler {
	t.Helper()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	server := New(Options{
		Backend:    backend,
		Token:      testToken,
		LocalToken: testToken,
		Addr:       "127.0.0.1:8787",
		Version:    "test",
		Logger:     logger,
	})
	return server.Handler()
}

type requestOptions struct {
	host       string
	origin     string
	token      string
	remoteAddr string
	headers    map[string]string
}

func doRequest(t *testing.T, handler http.Handler, method, path string, body []byte, opts requestOptions) *httptest.ResponseRecorder {
	t.Helper()
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req := httptest.NewRequest(method, path, reader)
	req.Host = "127.0.0.1:8787"
	if opts.host != "" {
		req.Host = opts.host
	}
	if opts.remoteAddr != "" {
		req.RemoteAddr = opts.remoteAddr
	}
	if opts.origin != "" {
		req.Header.Set("Origin", opts.origin)
	}
	if opts.token != "" {
		req.Header.Set("X-QM-Token", opts.token)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for key, value := range opts.headers {
		req.Header.Set(key, value)
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

func decodeBody(t *testing.T, rec *httptest.ResponseRecorder, dst any) {
	t.Helper()
	if err := json.Unmarshal(rec.Body.Bytes(), dst); err != nil {
		t.Fatalf("decode %s: %v", rec.Body.String(), err)
	}
}

func errorCode(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var body struct {
		Code string `json:"code"`
	}
	decodeBody(t, rec, &body)
	return body.Code
}

func TestHealthListAndSystem(t *testing.T) {
	backend := &fakeBackend{
		listFn: func(context.Context) ([]app.VMView, error) {
			return []app.VMView{
				{ID: "a", State: "running"},
				{ID: "b", State: "stopped", Blocked: true},
			}, nil
		},
		systemFn: func(context.Context) (app.SystemInfo, error) {
			return app.SystemInfo{Version: "0.2.0", QEMU: app.SystemTool{OK: true}}, nil
		},
	}
	handler := newTestHandler(t, backend)

	rec := doRequest(t, handler, http.MethodGet, "/api/health", nil, requestOptions{})
	if rec.Code != http.StatusOK {
		t.Fatalf("health status = %d", rec.Code)
	}
	var health app.Health
	decodeBody(t, rec, &health)
	if !health.OK {
		t.Fatalf("health body: %+v", health)
	}

	rec = doRequest(t, handler, http.MethodGet, "/api/vms", nil, requestOptions{})
	if rec.Code != http.StatusOK {
		t.Fatalf("list status = %d", rec.Code)
	}
	var list struct {
		VMs    []app.VMView `json:"vms"`
		Counts struct {
			Total   int `json:"total"`
			Running int `json:"running"`
			Blocked int `json:"blocked"`
		} `json:"counts"`
		ServerTime string `json:"server_time"`
	}
	decodeBody(t, rec, &list)
	if len(list.VMs) != 2 || list.Counts.Total != 2 || list.Counts.Running != 1 || list.Counts.Blocked != 1 {
		t.Fatalf("list body: %+v", list)
	}
	if list.ServerTime == "" {
		t.Fatal("server_time missing")
	}

	rec = doRequest(t, handler, http.MethodGet, "/api/system", nil, requestOptions{})
	if rec.Code != http.StatusOK {
		t.Fatalf("system status = %d", rec.Code)
	}
}

func TestWriteToken(t *testing.T) {
	createCalls := 0
	backend := &fakeBackend{
		createFn: func(_ context.Context, req app.CreateRequest) (app.VMView, error) {
			createCalls++
			return app.VMView{ID: "new-id", Name: req.Name}, nil
		},
	}
	handler := newTestHandler(t, backend)
	body := []byte(`{"name":"demo","memory_mb":2048}`)

	rec := doRequest(t, handler, http.MethodPost, "/api/vms", body, requestOptions{})
	if rec.Code != http.StatusUnauthorized || errorCode(t, rec) != "token_missing" {
		t.Fatalf("missing token: %d %s", rec.Code, rec.Body.String())
	}
	if createCalls != 0 {
		t.Fatal("backend must not be called without a token")
	}

	rec = doRequest(t, handler, http.MethodPost, "/api/vms", body, requestOptions{token: strings.Repeat("b", 64)})
	if rec.Code != http.StatusUnauthorized || errorCode(t, rec) != "token_invalid" {
		t.Fatalf("wrong token: %d %s", rec.Code, rec.Body.String())
	}

	rec = doRequest(t, handler, http.MethodPost, "/api/vms", body, requestOptions{token: testToken})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create status = %d %s", rec.Code, rec.Body.String())
	}
	if createCalls != 1 {
		t.Fatalf("create calls = %d", createCalls)
	}
	if rec.Header().Get("Content-Type") != "application/json; charset=utf-8" {
		t.Fatalf("content type = %q", rec.Header().Get("Content-Type"))
	}

	// GET endpoints must not require the token.
	rec = doRequest(t, handler, http.MethodGet, "/api/vms", nil, requestOptions{})
	if rec.Code != http.StatusOK {
		t.Fatalf("GET without token = %d", rec.Code)
	}
}

func TestHostAndOrigin(t *testing.T) {
	handler := newTestHandler(t, &fakeBackend{})

	if rec := doRequest(t, handler, http.MethodGet, "/api/vms", nil, requestOptions{host: "evil.example:8787"}); rec.Code != http.StatusForbidden || errorCode(t, rec) != "host_forbidden" {
		t.Fatalf("evil host: %d %s", rec.Code, rec.Body.String())
	}
	if rec := doRequest(t, handler, http.MethodGet, "/api/vms", nil, requestOptions{host: "127.0.0.1:9999"}); rec.Code != http.StatusForbidden {
		t.Fatalf("wrong port host: %d", rec.Code)
	}
	if rec := doRequest(t, handler, http.MethodGet, "/api/vms", nil, requestOptions{origin: "http://evil.example"}); rec.Code != http.StatusForbidden || errorCode(t, rec) != "origin_forbidden" {
		t.Fatalf("evil origin: %d %s", rec.Code, rec.Body.String())
	}
	if rec := doRequest(t, handler, http.MethodGet, "/api/vms", nil, requestOptions{origin: "http://127.0.0.1:8787"}); rec.Code != http.StatusOK {
		t.Fatalf("allowed origin: %d", rec.Code)
	}
	if rec := doRequest(t, handler, http.MethodGet, "/api/vms", nil, requestOptions{origin: "http://localhost:8787"}); rec.Code != http.StatusOK {
		t.Fatalf("localhost origin: %d", rec.Code)
	}
	if rec := doRequest(t, handler, http.MethodGet, "/api/vms", nil, requestOptions{origin: "https://127.0.0.1:8787"}); rec.Code != http.StatusForbidden {
		t.Fatalf("https origin should be rejected: %d", rec.Code)
	}
	if rec := doRequest(t, handler, http.MethodGet, "/api/vms", nil, requestOptions{host: "localhost:8787"}); rec.Code != http.StatusOK {
		t.Fatalf("localhost host: %d", rec.Code)
	}
}

func TestErrorMapping(t *testing.T) {
	backend := &fakeBackend{
		patchFn: func(context.Context, string, app.PatchRequest) (app.VMView, error) {
			return app.VMView{}, qmerr.New("vm_running", 409, "运行中")
		},
		deleteFn: func(context.Context, string, bool) error {
			return qmerr.New("imported_disks_protected", 400, "导入保护")
		},
		getFn: func(context.Context, string) (app.VMView, error) {
			return app.VMView{}, qmerr.New("not_found", 404, "不存在")
		},
	}
	handler := newTestHandler(t, backend)

	rec := doRequest(t, handler, http.MethodPatch, "/api/vms/x", []byte(`{}`), requestOptions{token: testToken})
	if rec.Code != http.StatusConflict || errorCode(t, rec) != "vm_running" {
		t.Fatalf("patch running: %d %s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, handler, http.MethodDelete, "/api/vms/x", nil, requestOptions{token: testToken, remoteAddr: "127.0.0.1:5555", headers: map[string]string{LocalTokenHeader: testToken}})
	if rec.Code != http.StatusBadRequest || errorCode(t, rec) != "imported_disks_protected" {
		t.Fatalf("delete protected: %d %s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, handler, http.MethodGet, "/api/vms/x", nil, requestOptions{})
	if rec.Code != http.StatusNotFound || errorCode(t, rec) != "not_found" {
		t.Fatalf("get missing: %d %s", rec.Code, rec.Body.String())
	}

	unknown := &fakeBackend{
		listFn: func(context.Context) ([]app.VMView, error) {
			return nil, errors.New("boom")
		},
	}
	rec = doRequest(t, newTestHandler(t, unknown), http.MethodGet, "/api/vms", nil, requestOptions{})
	if rec.Code != http.StatusInternalServerError || errorCode(t, rec) != "internal" {
		t.Fatalf("unknown error: %d %s", rec.Code, rec.Body.String())
	}

	panicking := &fakeBackend{
		listFn: func(context.Context) ([]app.VMView, error) { panic("boom") },
	}
	rec = doRequest(t, newTestHandler(t, panicking), http.MethodGet, "/api/vms", nil, requestOptions{})
	if rec.Code != http.StatusInternalServerError || errorCode(t, rec) != "internal" {
		t.Fatalf("panic recovery: %d %s", rec.Code, rec.Body.String())
	}
}

func TestLogsAndQueryValidation(t *testing.T) {
	var gotTail int
	backend := &fakeBackend{
		logsFn: func(_ context.Context, _ string, tail int) (app.LogResult, error) {
			gotTail = tail
			return app.LogResult{Path: "/tmp/qemu.log", Lines: []string{"a"}}, nil
		},
	}
	handler := newTestHandler(t, backend)

	rec := doRequest(t, handler, http.MethodGet, "/api/vms/x/logs?tail=5000", nil, requestOptions{})
	if rec.Code != http.StatusBadRequest || errorCode(t, rec) != "log_tail_too_large" {
		t.Fatalf("tail too large: %d %s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, handler, http.MethodGet, "/api/vms/x/logs?tail=abc", nil, requestOptions{})
	if rec.Code != http.StatusBadRequest || errorCode(t, rec) != "invalid_argument" {
		t.Fatalf("bad tail: %d %s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, handler, http.MethodGet, "/api/vms/x/logs?tail=50", nil, requestOptions{})
	if rec.Code != http.StatusOK || gotTail != 50 {
		t.Fatalf("tail=50: %d tail=%d", rec.Code, gotTail)
	}
	rec = doRequest(t, handler, http.MethodGet, "/api/vms/x/logs", nil, requestOptions{})
	if rec.Code != http.StatusOK || gotTail != 200 {
		t.Fatalf("default tail: %d tail=%d", rec.Code, gotTail)
	}

	rec = doRequest(t, handler, http.MethodDelete, "/api/vms/x?delete_disks=2", nil, requestOptions{token: testToken, remoteAddr: "127.0.0.1:5555", headers: map[string]string{LocalTokenHeader: testToken}})
	if rec.Code != http.StatusBadRequest || errorCode(t, rec) != "invalid_argument" {
		t.Fatalf("bad delete_disks: %d %s", rec.Code, rec.Body.String())
	}
}

func TestDeleteDisksFlag(t *testing.T) {
	var got bool
	backend := &fakeBackend{
		deleteFn: func(_ context.Context, _ string, deleteDisks bool) error {
			got = deleteDisks
			return nil
		},
	}
	handler := newTestHandler(t, backend)

	rec := doRequest(t, handler, http.MethodDelete, "/api/vms/x?delete_disks=1", nil, requestOptions{token: testToken, remoteAddr: "127.0.0.1:5555", headers: map[string]string{LocalTokenHeader: testToken}})
	if rec.Code != http.StatusNoContent || !got {
		t.Fatalf("delete=1: %d got=%v body=%s", rec.Code, got, rec.Body.String())
	}
	rec = doRequest(t, handler, http.MethodDelete, "/api/vms/x?delete_disks=0", nil, requestOptions{token: testToken, remoteAddr: "127.0.0.1:5555", headers: map[string]string{LocalTokenHeader: testToken}})
	if rec.Code != http.StatusNoContent || got {
		t.Fatalf("delete=0: %d got=%v", rec.Code, got)
	}
	rec = doRequest(t, handler, http.MethodDelete, "/api/vms/x", nil, requestOptions{token: testToken, remoteAddr: "127.0.0.1:5555", headers: map[string]string{LocalTokenHeader: testToken}})
	if rec.Code != http.StatusNoContent || got {
		t.Fatalf("default delete: %d got=%v", rec.Code, got)
	}
}

func TestProfilesISORootClipboard(t *testing.T) {
	var isoRoot string
	backend := &fakeBackend{
		profilesFn: func(context.Context) ([]app.ProfileInfo, error) {
			return []app.ProfileInfo{{Profile: app.Profile{ID: "9000c-2403", Name: "9000C"}, Available: true}}, nil
		},
		isosFn: func(_ context.Context, root string) ([]app.ISO, error) {
			isoRoot = root
			return []app.ISO{}, nil
		},
		clipboardFn: func(_ context.Context, id string) (app.ClipboardInfo, error) {
			return app.ClipboardInfo{Enabled: true, Status: app.ClipboardStatusAgentMissing, GuestAgent: "spice-vdagent", ConsoleURL: "/console/" + id}, nil
		},
	}
	handler := newTestHandler(t, backend)
	rec := doRequest(t, handler, http.MethodGet, "/api/profiles", nil, requestOptions{token: testToken})
	if rec.Code != http.StatusOK {
		t.Fatalf("profiles: %d %s", rec.Code, rec.Body.String())
	}
	var profiles struct {
		Profiles []map[string]any `json:"profiles"`
	}
	decodeBody(t, rec, &profiles)
	if len(profiles.Profiles) != 1 || profiles.Profiles[0]["id"] != "9000c-2403" {
		t.Fatalf("profiles body: %+v", profiles)
	}

	rec = doRequest(t, handler, http.MethodGet, "/api/isos?root=/tmp/isos", nil, requestOptions{token: testToken})
	if rec.Code != http.StatusOK || isoRoot != "/tmp/isos" {
		t.Fatalf("isos root: %d root=%q %s", rec.Code, isoRoot, rec.Body.String())
	}

	rec = doRequest(t, handler, http.MethodGet, "/api/vms/vm1/clipboard", nil, requestOptions{token: testToken})
	if rec.Code != http.StatusOK {
		t.Fatalf("clipboard: %d %s", rec.Code, rec.Body.String())
	}
	var clip map[string]any
	decodeBody(t, rec, &clip)
	if clip["guest_agent"] != "spice-vdagent" || clip["console_url"] != "/console/vm1" {
		t.Fatalf("clipboard body: %+v", clip)
	}
	if clip["status"] != app.ClipboardStatusAgentMissing {
		t.Fatalf("clipboard status: %+v", clip)
	}
}

func TestScanImportISOs(t *testing.T) {
	var scannedRoot string
	var importedPaths []string
	backend := &fakeBackend{
		scanFn: func(_ context.Context, root string) (app.ScanResult, error) {
			scannedRoot = root
			return app.ScanResult{
				Root: root, Scanned: 1, Unique: 1,
				Candidates: []app.ScanCandidate{{
					Path: root + "/a.utm", Name: "a", UUID: "U", Backend: "QEMU",
					Architecture: "aarch64", MemoryMB: 2048, CPUs: 2,
					NetworkMode: "Emulated", DiskCount: 1, Warnings: []string{},
				}},
			}, nil
		},
		importFn: func(_ context.Context, paths []string) (app.ImportResult, error) {
			importedPaths = paths
			return app.ImportResult{
				Imported: []app.VMView{{ID: "id", Name: "a"}},
				Skipped:  []app.ImportSkip{},
				Failed:   []app.ImportFailure{},
			}, nil
		},
		isosFn: func(context.Context, string) ([]app.ISO, error) {
			return []app.ISO{}, nil
		},
	}
	handler := newTestHandler(t, backend)

	rec := doRequest(t, handler, http.MethodPost, "/api/import/scan", []byte(`{"root":"/tmp/utm"}`), requestOptions{token: testToken})
	if rec.Code != http.StatusOK || scannedRoot != "/tmp/utm" {
		t.Fatalf("scan: %d root=%q body=%s", rec.Code, scannedRoot, rec.Body.String())
	}
	var scanBody struct {
		Candidates []map[string]any `json:"candidates"`
	}
	decodeBody(t, rec, &scanBody)
	if _, ok := scanBody.Candidates[0]["already_imported"]; !ok {
		t.Fatalf("already_imported must be present: %+v", scanBody.Candidates[0])
	}
	if _, ok := scanBody.Candidates[0]["duplicate_of"]; !ok {
		t.Fatalf("duplicate_of must be present: %+v", scanBody.Candidates[0])
	}

	rec = doRequest(t, handler, http.MethodPost, "/api/import", []byte(`{"paths":["/tmp/utm/a.utm"]}`), requestOptions{token: testToken})
	if rec.Code != http.StatusOK || len(importedPaths) != 1 {
		t.Fatalf("import: %d paths=%v body=%s", rec.Code, importedPaths, rec.Body.String())
	}
	rec = doRequest(t, handler, http.MethodPost, "/api/import", []byte(`{}`), requestOptions{token: testToken})
	if rec.Code != http.StatusBadRequest || errorCode(t, rec) != "invalid_argument" {
		t.Fatalf("empty import: %d %s", rec.Code, rec.Body.String())
	}

	rec = doRequest(t, handler, http.MethodPost, "/api/import", []byte(`{"uuids":["abc"]}`), requestOptions{token: testToken})
	if rec.Code != http.StatusOK {
		t.Fatalf("uuid import: %d %s", rec.Code, rec.Body.String())
	}

	rec = doRequest(t, handler, http.MethodGet, "/api/isos", nil, requestOptions{})
	if rec.Code != http.StatusOK {
		t.Fatalf("isos: %d", rec.Code)
	}
	var isos struct {
		ISOs []app.ISO `json:"isos"`
	}
	decodeBody(t, rec, &isos)
	if isos.ISOs == nil {
		t.Fatal("isos must be [] not null")
	}
}

func TestStaticAndSecurityHeaders(t *testing.T) {
	handler := newTestHandler(t, &fakeBackend{})

	rec := doRequest(t, handler, http.MethodGet, "/", nil, requestOptions{})
	if rec.Code != http.StatusOK {
		t.Fatalf("index status = %d", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, `<meta name="qm-token" content="`+testToken+`">`) {
		t.Fatalf("token meta missing: %s", body[:min(len(body), 300)])
	}
	if strings.Contains(body, "__QM_TOKEN__") {
		t.Fatal("token placeholder not replaced")
	}
	if rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("index cache-control = %q", rec.Header().Get("Cache-Control"))
	}
	if !strings.Contains(rec.Header().Get("Content-Security-Policy"), "default-src 'self'") {
		t.Fatalf("CSP = %q", rec.Header().Get("Content-Security-Policy"))
	}
	if rec.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatal("nosniff missing")
	}
	if rec.Header().Get("X-Frame-Options") != "DENY" {
		t.Fatal("frame deny missing")
	}

	rec = doRequest(t, handler, http.MethodGet, "/app.js", nil, requestOptions{})
	if rec.Code != http.StatusOK || !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/javascript") {
		t.Fatalf("app.js: %d %q", rec.Code, rec.Header().Get("Content-Type"))
	}
	if rec.Header().Get("Cache-Control") != "no-cache" {
		t.Fatalf("app.js cache = %q", rec.Header().Get("Cache-Control"))
	}
	rec = doRequest(t, handler, http.MethodGet, "/style.css", nil, requestOptions{})
	if rec.Code != http.StatusOK || !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/css") {
		t.Fatalf("style.css: %d %q", rec.Code, rec.Header().Get("Content-Type"))
	}
	rec = doRequest(t, handler, http.MethodGet, "/nope", nil, requestOptions{})
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unknown path = %d", rec.Code)
	}
}

func TestBadJSON(t *testing.T) {
	handler := newTestHandler(t, &fakeBackend{})
	rec := doRequest(t, handler, http.MethodPost, "/api/vms", []byte(`{`), requestOptions{token: testToken})
	if rec.Code != http.StatusBadRequest || errorCode(t, rec) != "invalid_json" {
		t.Fatalf("bad json: %d %s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, handler, http.MethodPost, "/api/vms", []byte(`{} {}`), requestOptions{token: testToken})
	if rec.Code != http.StatusBadRequest || errorCode(t, rec) != "invalid_json" {
		t.Fatalf("trailing json: %d %s", rec.Code, rec.Body.String())
	}
	big := []byte(`{"name":"` + strings.Repeat("a", maxBodyBytes+10) + `"}`)
	rec = doRequest(t, handler, http.MethodPost, "/api/vms", big, requestOptions{token: testToken})
	if rec.Code != http.StatusBadRequest || errorCode(t, rec) != "invalid_json" {
		t.Fatalf("oversized body: %d %s", rec.Code, rec.Body.String())
	}
}

func TestStopAndRestartTimeout(t *testing.T) {
	var gotForce bool
	var gotTimeout time.Duration
	backend := &fakeBackend{
		stopFn: func(_ context.Context, id string, force bool, timeout time.Duration) (app.VMView, error) {
			gotForce = force
			gotTimeout = timeout
			return app.VMView{ID: id, State: "stopped"}, nil
		},
		restartFn: func(_ context.Context, id string, timeout time.Duration) (app.VMView, error) {
			gotTimeout = timeout
			return app.VMView{ID: id, State: "running"}, nil
		},
	}
	handler := newTestHandler(t, backend)

	rec := doRequest(t, handler, http.MethodPost, "/api/vms/x/stop", []byte(`{"timeout_s":30}`), requestOptions{token: testToken})
	if rec.Code != http.StatusOK || gotForce || gotTimeout != 30*time.Second {
		t.Fatalf("stop: %d force=%v timeout=%v", rec.Code, gotForce, gotTimeout)
	}
	rec = doRequest(t, handler, http.MethodPost, "/api/vms/x/stop", nil, requestOptions{token: testToken})
	if rec.Code != http.StatusOK || gotTimeout != 0 {
		t.Fatalf("default stop: %d timeout=%v", rec.Code, gotTimeout)
	}
	rec = doRequest(t, handler, http.MethodPost, "/api/vms/x/stop", []byte(`{"timeout_s":2}`), requestOptions{token: testToken})
	if rec.Code != http.StatusBadRequest || errorCode(t, rec) != "invalid_argument" {
		t.Fatalf("short timeout: %d %s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, handler, http.MethodPost, "/api/vms/x/force-stop", nil, requestOptions{token: testToken})
	if rec.Code != http.StatusOK || !gotForce {
		t.Fatalf("force stop: %d force=%v", rec.Code, gotForce)
	}
	rec = doRequest(t, handler, http.MethodPost, "/api/vms/x/restart", []byte(`{"timeout_s":40}`), requestOptions{token: testToken})
	if rec.Code != http.StatusOK || gotTimeout != 40*time.Second {
		t.Fatalf("restart: %d timeout=%v", rec.Code, gotTimeout)
	}
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// Compile-time wiring check: the orchestration service must satisfy the HTTP
// Backend interface exactly (design.md §2.1).
var _ Backend = (*app.Service)(nil)

func TestStartAndDisplay(t *testing.T) {
	var started, displayed string
	backend := &fakeBackend{
		startFn: func(_ context.Context, id string) (app.VMView, error) {
			started = id
			return app.VMView{ID: id, State: "running", PID: 77}, nil
		},
		displayFn: func(_ context.Context, id string) (app.DisplayResult, error) {
			displayed = id
			return app.DisplayResult{
				Launched: true, Viewer: "tigervnc", VNCURL: "vnc://127.0.0.1:5910",
			}, nil
		},
	}
	handler := newTestHandler(t, backend)

	rec := doRequest(t, handler, http.MethodPost, "/api/vms/abc/start", nil, requestOptions{token: testToken})
	if rec.Code != http.StatusOK || started != "abc" {
		t.Fatalf("start: %d started=%q body=%s", rec.Code, started, rec.Body.String())
	}
	rec = doRequest(t, handler, http.MethodPost, "/api/vms/abc/display", nil, requestOptions{token: testToken})
	if rec.Code != http.StatusOK || displayed != "abc" {
		t.Fatalf("display: %d displayed=%q body=%s", rec.Code, displayed, rec.Body.String())
	}
	var result app.DisplayResult
	decodeBody(t, rec, &result)
	if !result.Launched || result.Viewer != "tigervnc" || result.VNCURL == "" {
		t.Fatalf("display body: %+v", result)
	}
}

func TestPatchClearStartBlockContract(t *testing.T) {
	var got app.PatchRequest
	backend := &fakeBackend{
		patchFn: func(_ context.Context, _ string, req app.PatchRequest) (app.VMView, error) {
			got = req
			return app.VMView{ID: "x"}, nil
		},
	}
	handler := newTestHandler(t, backend)

	rec := doRequest(t, handler, http.MethodPatch, "/api/vms/x",
		[]byte(`{"clear_start_block":true}`), requestOptions{token: testToken})
	if rec.Code != http.StatusOK {
		t.Fatalf("patch clear: %d %s", rec.Code, rec.Body.String())
	}
	if !got.ClearStartBlock {
		t.Fatalf("clear_start_block not decoded into PatchRequest: %+v", got)
	}
}
