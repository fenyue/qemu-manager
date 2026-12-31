package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"qemu-manager/internal/config"
	"qemu-manager/internal/qemu"
	"qemu-manager/internal/store"
	"qemu-manager/internal/utm"
)

// driftTestParser is a thread-safe fake parseBundle seam. It records every
// call (total, per bundle path and peak concurrency), can delay to widen the
// in-flight window, and serves the fixture registered for each bundle so
// ConfigSHA256 stays realistic without spawning plutil.
type driftTestParser struct {
	mu         sync.Mutex
	fixtures   map[string]string
	byPath     map[string]int
	total      int
	inFlight   int
	maxRunning int
	delay      time.Duration
}

func newDriftTestParser(delay time.Duration) *driftTestParser {
	return &driftTestParser{
		fixtures: make(map[string]string),
		byPath:   make(map[string]int),
		delay:    delay,
	}
}

func (p *driftTestParser) setFixture(bundlePath, fixture string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.fixtures[bundlePath] = fixture
}

func (p *driftTestParser) parse(ctx context.Context, bundlePath string) (*utm.Bundle, error) {
	p.mu.Lock()
	p.total++
	p.byPath[bundlePath]++
	p.inFlight++
	if p.inFlight > p.maxRunning {
		p.maxRunning = p.inFlight
	}
	fixture, ok := p.fixtures[bundlePath]
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		p.inFlight--
		p.mu.Unlock()
	}()
	if p.delay > 0 {
		select {
		case <-time.After(p.delay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if !ok {
		return nil, errors.New("drift test parser: no fixture for bundle " + bundlePath)
	}
	return utm.ParseConfigJSON([]byte(fixture), bundlePath)
}

func (p *driftTestParser) count(bundlePath string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.byPath[bundlePath]
}

func (p *driftTestParser) totalCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.total
}

func (p *driftTestParser) maxConcurrent() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.maxRunning
}

// driftNewService builds a Service on cfg.StateDir with the same seams
// newTestService installs so tests never touch real QEMU or plutil.
func driftNewService(t *testing.T, cfg config.Config, log *slog.Logger, parser *driftTestParser) (*Service, *store.Store) {
	t.Helper()
	st, err := store.Open(cfg.StateDir)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	if log == nil {
		log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	svc := New(cfg, st, &fakeController{state: "stopped"}, log)
	svc.alloc = qemu.NewAllocatorWithProbe(cfg, func(int) error { return nil })
	svc.probeBindable = func(*store.VM, int) error { return nil }
	svc.portHolder = func(int) string { return "" }
	svc.diskFree = func(string) (int64, int64, error) { return 1 << 40, 2 << 40, nil }
	svc.createDisk = func(_ context.Context, path string, _ int) error {
		return os.WriteFile(path, []byte("qcow2"), 0o600)
	}
	svc.ensureVars = func(vm *store.VM) error {
		if err := os.MkdirAll(filepath.Dir(vm.VarsPath), 0o700); err != nil {
			return err
		}
		return os.WriteFile(vm.VarsPath, []byte("vars"), 0o600)
	}
	svc.launchViewer = func(string, string) error { return nil }
	svc.findViewer = func(string) (int, bool) { return 0, false }
	svc.focusViewer = func(string, int) error { return nil }
	svc.openURL = func(string) error { return nil }
	svc.versionOutput = func(context.Context, string) (string, error) { return "test 1.0", nil }
	if parser != nil {
		svc.parseBundle = parser.parse
	}
	return svc, st
}

func driftWriteBundle(t *testing.T, root, name, fixture string) string {
	t.Helper()
	dir := filepath.Join(root, name+".utm")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("mkdir bundle: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "config.plist"), []byte(fixture), 0o600); err != nil {
		t.Fatalf("write config.plist: %v", err)
	}
	return dir
}

// driftSeedVM persists a UTM VM whose UTMConfigSHA256 matches the fixture the
// fake parser returns, so a fresh check is "unchanged" until a test perturbs it.
func driftSeedVM(t *testing.T, st *store.Store, cfg config.Config, id, name, bundle, fixture string) *store.VM {
	t.Helper()
	if err := os.MkdirAll(cfg.VMDir(id), 0o700); err != nil {
		t.Fatalf("mkdir vm dir: %v", err)
	}
	parsed, err := utm.ParseConfigJSON([]byte(fixture), bundle)
	if err != nil {
		t.Fatalf("parse fixture: %v", err)
	}
	vm := &store.VM{
		ID:         id,
		Name:       name,
		Source:     store.SourceUTM,
		MemoryMB:   2048,
		CPUs:       2,
		CPUModel:   "host",
		Accel:      "hvf",
		Firmware:   store.FirmwareUEFI,
		Input:      store.InputVirtIO,
		Display:    store.Display{XRes: 1280, YRes: 800, Hardware: "virtio-gpu-pci"},
		VarsPath:   filepath.Join(cfg.VMDir(id), "efi_vars.fd"),
		VarsFormat: "raw",
		VarsSource: "fresh",
		Network: &store.Network{
			Mode: "user", Hardware: "virtio-net-pci", MAC: "52:54:00:AA:BB:CC",
			HostFwd: []store.HostFwd{{Protocol: "tcp", HostAddress: "127.0.0.1", GuestPort: 22}},
		},
		UTMPath:         bundle,
		UTMUUID:         id,
		UTMConfigSHA256: parsed.ConfigSHA256,
		CreatedAt:       time.Now().Add(-time.Hour),
		UpdatedAt:       time.Now().Add(-time.Hour),
	}
	if err := st.Create(vm); err != nil {
		t.Fatalf("create UTM vm: %v", err)
	}
	return vm
}

func driftReadDiskFile(t *testing.T, cfg config.Config) driftCacheDiskFile {
	t.Helper()
	data, err := os.ReadFile(driftCachePath(cfg.StateDir))
	if err != nil {
		t.Fatalf("read drift cache file: %v", err)
	}
	var disk driftCacheDiskFile
	if err := json.Unmarshal(data, &disk); err != nil {
		t.Fatalf("unmarshal drift cache file: %v (raw=%s)", err, data)
	}
	return disk
}

func TestDriftCachePersistsAcrossServiceInstances(t *testing.T) {
	cfg := testConfig(t)
	parserA := newDriftTestParser(0)
	svcA, stA := driftNewService(t, cfg, nil, parserA)
	fixture := testFixtureJSON(testVMID, "persist")
	bundle := driftWriteBundle(t, cfg.UTMRoot, "persist", fixture)
	parserA.setFixture(bundle, fixture)
	vmA := driftSeedVM(t, stA, cfg, testVMID, "persist", bundle, fixture)

	changed, ok := svcA.utmConfigDrifted(vmA)
	if changed || !ok {
		t.Fatalf("service A utmConfigDrifted = (%v, %v), want (false, true)", changed, ok)
	}
	if got := parserA.count(bundle); got != 1 {
		t.Fatalf("service A parse count = %d, want 1", got)
	}

	disk := driftReadDiskFile(t, cfg)
	if disk.Version != driftCacheSchemaVersion {
		t.Fatalf("persisted version = %d, want %d", disk.Version, driftCacheSchemaVersion)
	}
	entry, exists := disk.Entries[testVMID]
	if !exists {
		t.Fatalf("persisted entries missing %s: %+v", testVMID, disk.Entries)
	}
	info, err := os.Stat(filepath.Join(bundle, "config.plist"))
	if err != nil {
		t.Fatalf("stat config.plist: %v", err)
	}
	if entry.MtimeUnixNano != info.ModTime().UnixNano() || entry.Size != info.Size() ||
		entry.Changed || entry.BaseSHA != vmA.UTMConfigSHA256 {
		t.Fatalf("persisted entry = %+v, want mtime=%d size=%d changed=false base_sha=%s",
			entry, info.ModTime().UnixNano(), info.Size(), vmA.UTMConfigSHA256)
	}

	// A second Service over the same StateDir must reload the persisted
	// verdict and answer without invoking parseBundle at all.
	parserB := newDriftTestParser(0)
	svcB, stB := driftNewService(t, cfg, nil, parserB)
	vmB, found := stB.Get(testVMID)
	if !found {
		t.Fatalf("vm %s missing in second store", testVMID)
	}
	changed, ok = svcB.utmConfigDrifted(vmB)
	if changed || !ok {
		t.Fatalf("service B utmConfigDrifted = (%v, %v), want (false, true)", changed, ok)
	}
	if got := parserB.totalCount(); got != 0 {
		t.Fatalf("service B parse count = %d, want 0", got)
	}

	views, err := svcB.List(context.Background())
	if err != nil {
		t.Fatalf("service B List: %v", err)
	}
	if got := parserB.totalCount(); got != 0 {
		t.Fatalf("service B List parse count = %d, want 0", got)
	}
	if len(views) != 1 {
		t.Fatalf("service B List returned %d views, want 1", len(views))
	}
	for _, warning := range views[0].Warnings {
		if strings.Contains(warning, "UTM 配置已变更") {
			t.Fatalf("unexpected drift warning after cache reload: %v", views[0].Warnings)
		}
	}
}

func TestDriftCacheInvalidatesOnStatOrBaseChange(t *testing.T) {
	type driftEnv struct {
		svc        *Service
		st         *store.Store
		cfg        config.Config
		parser     *driftTestParser
		vm         *store.VM
		bundle     string
		fixture    string
		configPath string
	}
	newEnv := func(t *testing.T) driftEnv {
		t.Helper()
		cfg := testConfig(t)
		parser := newDriftTestParser(0)
		svc, st := driftNewService(t, cfg, nil, parser)
		fixtureJSON := testFixtureJSON(testVMID, "invalidate")
		bundle := driftWriteBundle(t, cfg.UTMRoot, "invalidate", fixtureJSON)
		parser.setFixture(bundle, fixtureJSON)
		vm := driftSeedVM(t, st, cfg, testVMID, "invalidate", bundle, fixtureJSON)
		changed, ok := svc.utmConfigDrifted(vm)
		if changed || !ok {
			t.Fatalf("baseline utmConfigDrifted = (%v, %v), want (false, true)", changed, ok)
		}
		if got := parser.count(bundle); got != 1 {
			t.Fatalf("baseline parse count = %d, want 1", got)
		}
		return driftEnv{
			svc: svc, st: st, cfg: cfg, parser: parser, vm: vm, bundle: bundle,
			fixture: fixtureJSON, configPath: filepath.Join(bundle, "config.plist"),
		}
	}

	t.Run("mtime change", func(t *testing.T) {
		env := newEnv(t)
		future := time.Now().Add(2 * time.Minute)
		if err := os.Chtimes(env.configPath, future, future); err != nil {
			t.Fatalf("chtimes: %v", err)
		}
		changed, ok := env.svc.utmConfigDrifted(env.vm)
		if changed || !ok {
			t.Fatalf("after mtime change = (%v, %v), want (false, true)", changed, ok)
		}
		if got := env.parser.count(env.bundle); got != 2 {
			t.Fatalf("parse count after mtime change = %d, want 2", got)
		}
		// The new mtime is cached again.
		if _, ok := env.svc.utmConfigDrifted(env.vm); !ok {
			t.Fatal("second check after mtime change: ok = false, want true")
		}
		if got := env.parser.count(env.bundle); got != 2 {
			t.Fatalf("parse count after re-cache = %d, want 2", got)
		}
	})

	t.Run("size change", func(t *testing.T) {
		env := newEnv(t)
		before, err := os.Stat(env.configPath)
		if err != nil {
			t.Fatalf("stat before: %v", err)
		}
		grown := env.fixture + " "
		if err := os.WriteFile(env.configPath, []byte(grown), 0o600); err != nil {
			t.Fatalf("rewrite config.plist: %v", err)
		}
		// Restore the original mtime so only size differs from the cached verdict.
		orig := before.ModTime()
		if err := os.Chtimes(env.configPath, orig, orig); err != nil {
			t.Fatalf("chtimes restore: %v", err)
		}
		env.parser.setFixture(env.bundle, grown)
		changed, ok := env.svc.utmConfigDrifted(env.vm)
		if !changed || !ok {
			t.Fatalf("after size change = (%v, %v), want (true, true)", changed, ok)
		}
		if got := env.parser.count(env.bundle); got != 2 {
			t.Fatalf("parse count after size change = %d, want 2", got)
		}
	})

	t.Run("base sha change", func(t *testing.T) {
		env := newEnv(t)
		newBase := strings.Repeat("0", 64)
		if _, err := env.st.Update(testVMID, func(v *store.VM) error {
			v.UTMConfigSHA256 = newBase
			return nil
		}); err != nil {
			t.Fatalf("update vm: %v", err)
		}
		updated, found := env.st.Get(testVMID)
		if !found {
			t.Fatalf("vm %s missing after update", testVMID)
		}
		changed, ok := env.svc.utmConfigDrifted(updated)
		if !changed || !ok {
			t.Fatalf("after base sha change = (%v, %v), want (true, true)", changed, ok)
		}
		if got := env.parser.count(env.bundle); got != 2 {
			t.Fatalf("parse count after base sha change = %d, want 2", got)
		}
		// The verdict is cached against the new base sha.
		changed, ok = env.svc.utmConfigDrifted(updated)
		if !changed || !ok {
			t.Fatalf("second check after base sha change = (%v, %v), want (true, true)", changed, ok)
		}
		if got := env.parser.count(env.bundle); got != 2 {
			t.Fatalf("parse count after re-cache = %d, want 2", got)
		}
		disk := driftReadDiskFile(t, env.cfg)
		if got := disk.Entries[testVMID].BaseSHA; got != newBase {
			t.Fatalf("persisted base_sha = %q, want %q", got, newBase)
		}
	})
}

func TestDriftCacheCorruptFileIgnored(t *testing.T) {
	cases := []struct {
		name    string
		content string
	}{
		{"corrupt json", "{this is not json"},
		{"stale version 1 without ok", `{"version": 1, "entries": {"` + testVMID +
			`": {"mtime_unix_nano": 1, "size": 99, "changed": true, "base_sha": "deadbeef"}}}`},
		{"unknown version", `{"version": 99, "entries": {"` + testVMID +
			`": {"mtime_unix_nano": 1, "size": 99, "changed": true, "base_sha": "deadbeef"}}}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := testConfig(t)
			if err := os.WriteFile(driftCachePath(cfg.StateDir), []byte(tc.content), 0o600); err != nil {
				t.Fatalf("write invalid cache file: %v", err)
			}
			var buf bytes.Buffer
			log := slog.New(slog.NewTextHandler(&buf, nil))
			parser := newDriftTestParser(0)
			svc, st := driftNewService(t, cfg, log, parser)
			if n := strings.Count(buf.String(), "level=WARN"); n != 1 {
				t.Fatalf("New with invalid cache logged %d warnings, want 1: %s", n, buf.String())
			}

			fixture := testFixtureJSON(testVMID, "recovered")
			bundle := driftWriteBundle(t, cfg.UTMRoot, "recovered", fixture)
			parser.setFixture(bundle, fixture)
			vm := driftSeedVM(t, st, cfg, testVMID, "recovered", bundle, fixture)
			changed, ok := svc.utmConfigDrifted(vm)
			if changed || !ok {
				t.Fatalf("utmConfigDrifted after invalid cache = (%v, %v), want (false, true)", changed, ok)
			}
			if got := parser.count(bundle); got != 1 {
				t.Fatalf("parse count = %d, want 1", got)
			}
			disk := driftReadDiskFile(t, cfg)
			if disk.Version != driftCacheSchemaVersion {
				t.Fatalf("rewritten cache version = %d, want %d", disk.Version, driftCacheSchemaVersion)
			}
			if _, exists := disk.Entries[testVMID]; !exists {
				t.Fatalf("rewritten cache missing %s: %+v", testVMID, disk.Entries)
			}
		})
	}
}

func TestDriftCacheConcurrentDedup(t *testing.T) {
	cfg := testConfig(t)
	parser := newDriftTestParser(60 * time.Millisecond)
	svc, st := driftNewService(t, cfg, nil, parser)
	fixture := testFixtureJSON(testVMID, "dedup")
	bundle := driftWriteBundle(t, cfg.UTMRoot, "dedup", fixture)
	parser.setFixture(bundle, fixture)
	vm := driftSeedVM(t, st, cfg, testVMID, "dedup", bundle, fixture)

	const workers = 8
	results := make([]struct{ changed, ok bool }, workers)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			results[i].changed, results[i].ok = svc.utmConfigDrifted(vm)
		}(i)
	}
	close(start)
	wg.Wait()

	if got := parser.count(bundle); got != 1 {
		t.Fatalf("concurrent parse count = %d, want exactly 1", got)
	}
	for i, r := range results {
		if r.ok != true || r.changed != false {
			t.Fatalf("worker %d result = (changed=%v, ok=%v), want (false, true)", i, r.changed, r.ok)
		}
	}
}

func TestListUTMDriftParallelOnce(t *testing.T) {
	cfg := testConfig(t)
	parser := newDriftTestParser(50 * time.Millisecond)
	svc, st := driftNewService(t, cfg, nil, parser)

	const utmCount = 6
	bundles := make([]string, 0, utmCount)
	for i := 0; i < utmCount; i++ {
		id := fmt.Sprintf("33333333-3333-4333-8333-%012X", i+1)
		name := fmt.Sprintf("utm-list-%d", i)
		fixture := testFixtureJSON(id, name)
		bundle := driftWriteBundle(t, cfg.UTMRoot, name, fixture)
		parser.setFixture(bundle, fixture)
		driftSeedVM(t, st, cfg, id, name, bundle, fixture)
		bundles = append(bundles, bundle)
	}
	// A non-UTM VM must be skipped by the prewarm.
	seedVM(t, st, cfg, nil)

	views, err := svc.List(context.Background())
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(views) != utmCount+1 {
		t.Fatalf("List returned %d views, want %d", len(views), utmCount+1)
	}
	for _, bundle := range bundles {
		if got := parser.count(bundle); got != 1 {
			t.Fatalf("parse count for %s = %d, want 1", bundle, got)
		}
	}
	if got := parser.totalCount(); got != utmCount {
		t.Fatalf("parse total after first List = %d, want %d", got, utmCount)
	}
	if got := parser.maxConcurrent(); got > utmDriftWarmConcurrency {
		t.Fatalf("max concurrent parses = %d, want <= %d", got, utmDriftWarmConcurrency)
	}
	if got := parser.maxConcurrent(); got < 2 {
		t.Fatalf("List prewarm ran serially (max concurrent parses = %d), want >= 2", got)
	}
	for _, view := range views {
		for _, warning := range view.Warnings {
			if strings.Contains(warning, "UTM 配置已变更") {
				t.Fatalf("vm %s unexpected drift warning: %v", view.ID, view.Warnings)
			}
		}
	}

	// A second List hits the warm cache: no new parses at all.
	if _, err := svc.List(context.Background()); err != nil {
		t.Fatalf("second List: %v", err)
	}
	if got := parser.totalCount(); got != utmCount {
		t.Fatalf("parse total after second List = %d, want %d", got, utmCount)
	}
	for _, bundle := range bundles {
		if got := parser.count(bundle); got != 1 {
			t.Fatalf("parse count for %s after second List = %d, want 1", bundle, got)
		}
	}
}

func TestDriftCacheClearRemovesPersisted(t *testing.T) {
	cfg := testConfig(t)
	parser := newDriftTestParser(0)
	svc, st := driftNewService(t, cfg, nil, parser)
	fixture := testFixtureJSON(testVMID, "clear")
	bundle := driftWriteBundle(t, cfg.UTMRoot, "clear", fixture)
	parser.setFixture(bundle, fixture)
	vm := driftSeedVM(t, st, cfg, testVMID, "clear", bundle, fixture)

	if _, ok := svc.utmConfigDrifted(vm); !ok {
		t.Fatal("initial utmConfigDrifted: ok = false, want true")
	}
	disk := driftReadDiskFile(t, cfg)
	if _, exists := disk.Entries[testVMID]; !exists {
		t.Fatalf("persisted cache missing %s before clear: %+v", testVMID, disk.Entries)
	}

	svc.clearDriftCache(testVMID)

	disk = driftReadDiskFile(t, cfg)
	if _, exists := disk.Entries[testVMID]; exists {
		t.Fatalf("persisted cache still contains %s after clear: %+v", testVMID, disk.Entries)
	}
	if disk.Version != driftCacheSchemaVersion {
		t.Fatalf("persisted version after clear = %d, want %d", disk.Version, driftCacheSchemaVersion)
	}
	// The memory entry is gone too: the next check must parse again.
	if _, ok := svc.utmConfigDrifted(vm); !ok {
		t.Fatal("utmConfigDrifted after clear: ok = false, want true")
	}
	if got := parser.count(bundle); got != 2 {
		t.Fatalf("parse count after clear = %d, want 2", got)
	}
	disk = driftReadDiskFile(t, cfg)
	if _, exists := disk.Entries[testVMID]; !exists {
		t.Fatalf("persisted cache missing %s after re-parse: %+v", testVMID, disk.Entries)
	}
}

func TestDriftCacheWarmUTMDrift(t *testing.T) {
	cfg := testConfig(t)
	parser := newDriftTestParser(0)
	svc, st := driftNewService(t, cfg, nil, parser)

	const utmCount = 3
	bundles := make([]string, 0, utmCount)
	vmIDs := make([]string, 0, utmCount)
	for i := 0; i < utmCount; i++ {
		id := fmt.Sprintf("44444444-4444-4444-8444-%012X", i+1)
		name := fmt.Sprintf("utm-warm-%d", i)
		fixture := testFixtureJSON(id, name)
		bundle := driftWriteBundle(t, cfg.UTMRoot, name, fixture)
		parser.setFixture(bundle, fixture)
		driftSeedVM(t, st, cfg, id, name, bundle, fixture)
		bundles = append(bundles, bundle)
		vmIDs = append(vmIDs, id)
	}

	svc.WarmUTMDrift(context.Background())
	for _, bundle := range bundles {
		if got := parser.count(bundle); got != 1 {
			t.Fatalf("parse count for %s after WarmUTMDrift = %d, want 1", bundle, got)
		}
	}
	// A direct check after warmup hits the cache.
	vm, found := st.Get(vmIDs[0])
	if !found {
		t.Fatalf("vm %s missing", vmIDs[0])
	}
	changed, ok := svc.utmConfigDrifted(vm)
	if changed || !ok {
		t.Fatalf("utmConfigDrifted after warmup = (%v, %v), want (false, true)", changed, ok)
	}
	if got := parser.count(bundles[0]); got != 1 {
		t.Fatalf("parse count after warmup cache hit = %d, want 1", got)
	}

	// A cancelled context aborts warmup before spawning any parse.
	cfg2 := testConfig(t)
	parser2 := newDriftTestParser(0)
	svc2, st2 := driftNewService(t, cfg2, nil, parser2)
	fixture2 := testFixtureJSON(testVMID, "warm-cancel")
	bundle2 := driftWriteBundle(t, cfg2.UTMRoot, "warm-cancel", fixture2)
	parser2.setFixture(bundle2, fixture2)
	driftSeedVM(t, st2, cfg2, testVMID, "warm-cancel", bundle2, fixture2)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	svc2.WarmUTMDrift(ctx)
	if got := parser2.totalCount(); got != 0 {
		t.Fatalf("WarmUTMDrift with cancelled ctx parsed %d times, want 0", got)
	}
}

func TestDriftCacheParseFailureSemantics(t *testing.T) {
	cfg := testConfig(t)
	parser := newDriftTestParser(20 * time.Millisecond)
	svc, st := driftNewService(t, cfg, nil, parser)
	fixture := testFixtureJSON(testVMID, "parse-fail")
	bundle := driftWriteBundle(t, cfg.UTMRoot, "parse-fail", fixture)
	// Deliberately no parser.setFixture: parseBundle fails for this bundle.
	vm := driftSeedVM(t, st, cfg, testVMID, "parse-fail", bundle, fixture)

	changed, ok := svc.utmConfigDrifted(vm)
	if changed || ok {
		t.Fatalf("first failing utmConfigDrifted = (%v, %v), want (false, false)", changed, ok)
	}
	if got := parser.count(bundle); got != 1 {
		t.Fatalf("parse count after first failure = %d, want 1", got)
	}

	// The failure is cached under the same stat/base key: a second check does
	// not parse again and still reports (false, false).
	changed, ok = svc.utmConfigDrifted(vm)
	if changed || ok {
		t.Fatalf("second failing utmConfigDrifted = (%v, %v), want (false, false)", changed, ok)
	}
	if got := parser.count(bundle); got != 1 {
		t.Fatalf("parse count after cached failure = %d, want 1", got)
	}

	// Concurrent callers on a fresh failing bundle share one parse and every
	// caller sees ok=false (waiters re-check the cached failed verdict).
	const failID = testVM2ID
	failFixture := testFixtureJSON(failID, "parse-fail-concurrent")
	failBundle := driftWriteBundle(t, cfg.UTMRoot, "parse-fail-concurrent", failFixture)
	failVM := driftSeedVM(t, st, cfg, failID, "parse-fail-concurrent", failBundle, failFixture)
	const workers = 4
	results := make([]struct{ changed, ok bool }, workers)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			results[i].changed, results[i].ok = svc.utmConfigDrifted(failVM)
		}(i)
	}
	close(start)
	wg.Wait()
	for i, r := range results {
		if r.changed || r.ok {
			t.Fatalf("concurrent failure worker %d = (%v, %v), want (false, false)", i, r.changed, r.ok)
		}
	}
	if got := parser.count(failBundle); got != 1 {
		t.Fatalf("concurrent failure parse count = %d, want 1", got)
	}

	// The failed verdict is persisted with ok=false and a fresh Service over
	// the same StateDir reuses it without parsing.
	disk := driftReadDiskFile(t, cfg)
	entry, exists := disk.Entries[testVMID]
	if !exists {
		t.Fatalf("persisted cache missing failed entry %s: %+v", testVMID, disk.Entries)
	}
	if entry.OK || entry.Changed {
		t.Fatalf("persisted failed entry = %+v, want ok=false changed=false", entry)
	}
	parserB := newDriftTestParser(0)
	svcB, stB := driftNewService(t, cfg, nil, parserB)
	vmB, found := stB.Get(testVMID)
	if !found {
		t.Fatalf("vm %s missing in second store", testVMID)
	}
	changed, ok = svcB.utmConfigDrifted(vmB)
	if changed || ok {
		t.Fatalf("loaded failing utmConfigDrifted = (%v, %v), want (false, false)", changed, ok)
	}
	if got := parserB.totalCount(); got != 0 {
		t.Fatalf("parse count after loading failed cache = %d, want 0", got)
	}

	// Changing the stat and letting the parse succeed flips the verdict to
	// ok=true (unchanged when the fixture hash matches the imported base).
	future := time.Now().Add(2 * time.Minute)
	if err := os.Chtimes(filepath.Join(bundle, "config.plist"), future, future); err != nil {
		t.Fatalf("chtimes: %v", err)
	}
	parserB.setFixture(bundle, fixture)
	changed, ok = svcB.utmConfigDrifted(vmB)
	if changed || !ok {
		t.Fatalf("after stat change + successful parse = (%v, %v), want (false, true)", changed, ok)
	}
	if got := parserB.count(bundle); got != 1 {
		t.Fatalf("parse count after recovery = %d, want 1", got)
	}
	disk = driftReadDiskFile(t, cfg)
	if entry = disk.Entries[testVMID]; !entry.OK || entry.Changed {
		t.Fatalf("persisted entry after recovery = %+v, want ok=true changed=false", entry)
	}
}

func TestDriftCacheSaveFailureStillWorks(t *testing.T) {
	cfg := testConfig(t)
	var logBuf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logBuf, nil))
	parser := newDriftTestParser(0)
	svc, st := driftNewService(t, cfg, log, parser)
	fixture := testFixtureJSON(testVMID, "save-fail")
	bundle := driftWriteBundle(t, cfg.UTMRoot, "save-fail", fixture)
	parser.setFixture(bundle, fixture)
	vm := driftSeedVM(t, st, cfg, testVMID, "save-fail", bundle, fixture)

	// Force the persist step to fail: writeFileAtomic creates its temp file in
	// StateDir, so chmod 0500 denies it for non-root users. Running as root
	// ignores permissions, so block the cache path with a directory instead
	// (rename onto a directory fails even with full privileges).
	allowedNonRoot := os.Geteuid() != 0
	if allowedNonRoot {
		if err := os.Chmod(cfg.StateDir, 0o500); err != nil {
			t.Fatalf("chmod state dir: %v", err)
		}
		t.Cleanup(func() { _ = os.Chmod(cfg.StateDir, 0o700) })
	} else {
		if err := os.Mkdir(driftCachePath(cfg.StateDir), 0o700); err != nil {
			t.Fatalf("mkdir cache path: %v", err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(driftCachePath(cfg.StateDir)) })
	}

	changed, ok := svc.utmConfigDrifted(vm)
	if changed || !ok {
		t.Fatalf("utmConfigDrifted with failing save = (%v, %v), want (false, true)", changed, ok)
	}
	if got := parser.count(bundle); got != 1 {
		t.Fatalf("parse count = %d, want 1", got)
	}
	logs := logBuf.String()
	if !strings.Contains(logs, "level=WARN") || !strings.Contains(logs, "save utm drift cache failed") {
		t.Fatalf("expected save failure warning in logs, got: %s", logs)
	}
	if allowedNonRoot {
		if _, err := os.Stat(driftCachePath(cfg.StateDir)); !os.IsNotExist(err) {
			t.Fatalf("cache file should not exist after failed save, stat err=%v", err)
		}
	}
}

func TestDriftCacheFileMode0600(t *testing.T) {
	cfg := testConfig(t)
	parser := newDriftTestParser(0)
	svc, st := driftNewService(t, cfg, nil, parser)
	fixture := testFixtureJSON(testVMID, "mode")
	bundle := driftWriteBundle(t, cfg.UTMRoot, "mode", fixture)
	parser.setFixture(bundle, fixture)
	vm := driftSeedVM(t, st, cfg, testVMID, "mode", bundle, fixture)

	if _, ok := svc.utmConfigDrifted(vm); !ok {
		t.Fatal("utmConfigDrifted: ok = false, want true")
	}
	info, err := os.Stat(driftCachePath(cfg.StateDir))
	if err != nil {
		t.Fatalf("stat drift cache: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("drift cache permissions = %04o, want 0600", perm)
	}
}

func TestDeleteClearsDriftCache(t *testing.T) {
	cfg := testConfig(t)
	parser := newDriftTestParser(0)
	svc, st := driftNewService(t, cfg, nil, parser)
	fixture := testFixtureJSON(testVMID, "delete-clear")
	bundle := driftWriteBundle(t, cfg.UTMRoot, "delete-clear", fixture)
	parser.setFixture(bundle, fixture)
	vm := driftSeedVM(t, st, cfg, testVMID, "delete-clear", bundle, fixture)

	if _, ok := svc.utmConfigDrifted(vm); !ok {
		t.Fatal("utmConfigDrifted: ok = false, want true")
	}
	disk := driftReadDiskFile(t, cfg)
	if _, exists := disk.Entries[testVMID]; !exists {
		t.Fatalf("persisted cache missing %s before delete: %+v", testVMID, disk.Entries)
	}

	// deleteDisks=false only removes the catalogue record; the fake controller
	// reports stopped and the UTM bundle directory on disk must stay untouched.
	if err := svc.Delete(context.Background(), testVMID, false); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, ok := st.Get(testVMID); ok {
		t.Fatal("record still present after Delete")
	}
	disk = driftReadDiskFile(t, cfg)
	if _, exists := disk.Entries[testVMID]; exists {
		t.Fatalf("persisted cache still contains %s after Delete: %+v", testVMID, disk.Entries)
	}
	svc.driftMu.Lock()
	_, inMemory := svc.driftCache[testVMID]
	svc.driftMu.Unlock()
	if inMemory {
		t.Fatal("in-memory drift cache still contains deleted vm")
	}
	if _, err := os.Stat(filepath.Join(bundle, "config.plist")); err != nil {
		t.Fatalf("Delete(deleteDisks=false) must keep the UTM bundle: %v", err)
	}
}
