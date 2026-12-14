package app

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"qemu-manager/internal/config"
	"qemu-manager/internal/qmerr"
	"qemu-manager/internal/store"
	"qemu-manager/internal/utm"
)

func testFixtureJSON(uuid, name string) string {
	return fmt.Sprintf(`{
  "ConfigurationVersion": 4,
  "Backend": "QEMU",
  "Information": {"Name": %q, "UUID": %q},
  "System": {"CPU": "default", "CPUCount": 2, "MemorySize": 2048,
             "Architecture": "aarch64", "Target": "virt"},
  "QEMU": {"Hypervisor": true, "UEFIBoot": true, "TPMDevice": false,
           "RTCLocalTime": false, "RNGDevice": true, "BalloonDevice": false},
  "Drive": [{"Interface": "VirtIO", "ImageName": "disk.qcow2", "ImageType": "Disk"}],
  "Network": [{"Mode": "Emulated", "MacAddress": "52:54:00:AA:BB:CC",
               "Hardware": "virtio-net-pci", "PortForward": []}]
}`, name, uuid)
}

func makeBundle(t *testing.T, root, name string) string {
	t.Helper()
	dir := filepath.Join(root, name+".utm")
	if err := os.MkdirAll(filepath.Join(dir, "Data"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "config.plist"), []byte("fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "Data", "disk.qcow2"), []byte("disk"), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

func setupScanImport(t *testing.T) (*Service, *store.Store, config.Config, string) {
	t.Helper()
	svc, _, st, cfg := newTestService(t)
	uuid := testVM2ID
	fixture := testFixtureJSON(uuid, "imported")
	svc.parseBundle = func(ctx context.Context, path string) (*utm.Bundle, error) {
		if filepath.Base(path) == "Bad.utm" {
			return nil, qmerr.New("utm_parse_error", 500, "plutil 解析失败")
		}
		return utm.ParseConfigJSON([]byte(fixture), path)
	}
	svc.newNormalizer = func() *utm.Normalizer {
		return &utm.Normalizer{
			Prober:       fakeProber{},
			VarsDir:      cfg.VarsDir(),
			VarsTemplate: cfg.FirmwareVars,
		}
	}
	bundle := makeBundle(t, cfg.UTMRoot, "imported")
	return svc, st, cfg, bundle
}

func TestScanCandidates(t *testing.T) {
	svc, _, cfg, bundle := setupScanImport(t)
	root := cfg.UTMRoot
	makeBundle(t, root, "Bad")

	result, err := svc.Scan(context.Background(), root)
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	if result.Scanned != 2 || result.Unique != 2 {
		t.Fatalf("scanned/unique = %d/%d", result.Scanned, result.Unique)
	}
	var good, bad *ScanCandidate
	for i := range result.Candidates {
		switch result.Candidates[i].Path {
		case bundle:
			good = &result.Candidates[i]
		default:
			bad = &result.Candidates[i]
		}
	}
	if good == nil || bad == nil {
		t.Fatalf("candidates missing: %+v", result.Candidates)
	}
	if good.Name != "imported" || good.UUID != testVM2ID || good.MemoryMB != 2048 ||
		good.CPUs != 2 || good.NetworkMode != "Emulated" || good.DiskCount != 1 {
		t.Fatalf("bad candidate row: %+v", *good)
	}
	if good.AlreadyImported || good.DuplicateOf != "" || good.Error != "" {
		t.Fatalf("unexpected status: %+v", *good)
	}
	if bad.Error == "" {
		t.Fatalf("parse error row missing: %+v", *bad)
	}

	external, err := svc.Scan(context.Background(), t.TempDir())
	if err != nil {
		t.Fatalf("scan arbitrary empty directory: %v", err)
	}
	if external.Scanned != 0 || len(external.Candidates) != 0 {
		t.Fatalf("external scan = %+v", external)
	}
	_, err = svc.Scan(context.Background(), filepath.Join(t.TempDir(), "missing"))
	mustCode(t, err, "invalid_argument")
}

func TestScanAndImportUTMOutsideConfiguredRoot(t *testing.T) {
	svc, _, _, _ := setupScanImport(t)
	external := t.TempDir()
	bundle := makeBundle(t, external, "outside")

	result, err := svc.Scan(context.Background(), external)
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	if result.Scanned != 1 || len(result.Candidates) != 1 || result.Candidates[0].Path != bundle {
		t.Fatalf("external scan = %+v", result)
	}
	imported, err := svc.Import(context.Background(), []string{bundle})
	if err != nil {
		t.Fatalf("Import: %v", err)
	}
	if len(imported.Imported) != 1 || imported.Imported[0].ID != testVM2ID {
		t.Fatalf("external import = %+v", imported)
	}
}

func TestImportAndDuplicate(t *testing.T) {
	svc, st, _, bundle := setupScanImport(t)

	result, err := svc.Import(context.Background(), []string{bundle})
	if err != nil {
		t.Fatalf("Import: %v", err)
	}
	if len(result.Imported) != 1 || len(result.Skipped) != 0 || len(result.Failed) != 0 {
		t.Fatalf("first import result: %+v", result)
	}
	view := result.Imported[0]
	if view.ID != testVM2ID || view.Name != "imported" || view.Source != store.SourceUTM {
		t.Fatalf("unexpected imported view: %+v", view)
	}
	if view.Display.VNCPort != testVNC || view.Network.HostFwd[0].HostPort != testSSH {
		t.Fatalf("ports not assigned: %+v", view)
	}
	stored := mustGet(t, st, testVM2ID)
	if stored.UTMPath != bundle || stored.UTMUUID != testVM2ID {
		t.Fatalf("UTM metadata missing: %+v", stored)
	}
	if stored.VarsSource != "fresh" || stored.VarsPath == "" {
		t.Fatalf("vars not prepared: %+v", stored)
	}

	result, err = svc.Import(context.Background(), []string{bundle})
	if err != nil {
		t.Fatalf("second import: %v", err)
	}
	if len(result.Imported) != 0 || len(result.Skipped) != 1 {
		t.Fatalf("duplicate import result: %+v", result)
	}
	if result.Skipped[0].Code != "duplicate_uuid" || result.Skipped[0].UUID != testVM2ID {
		t.Fatalf("duplicate skip row: %+v", result.Skipped[0])
	}

	scan, err := svc.Scan(context.Background(), filepath.Dir(bundle))
	if err != nil {
		t.Fatalf("Scan after import: %v", err)
	}
	if len(scan.Candidates) != 1 || !scan.Candidates[0].AlreadyImported {
		t.Fatalf("already_imported not set: %+v", scan.Candidates)
	}
}

func TestImportNameConflictAppendsSuffix(t *testing.T) {
	svc, st, cfg, bundle := setupScanImport(t)
	seedVM(t, st, cfg, func(vm *store.VM) {
		vm.Name = "imported"
	})
	result, err := svc.Import(context.Background(), []string{bundle})
	if err != nil || len(result.Imported) != 1 {
		t.Fatalf("Import: %v %+v", err, result)
	}
	if result.Imported[0].Name != "imported (2)" {
		t.Fatalf("name = %q", result.Imported[0].Name)
	}
}

func TestImportFailuresArePartial(t *testing.T) {
	svc, st, cfg, bundle := setupScanImport(t)
	svc.ensureVars = func(*store.VM) error {
		return qmerr.New("firmware_missing", 503, "模板缺失")
	}
	result, err := svc.Import(context.Background(), []string{bundle})
	if err != nil {
		t.Fatalf("Import returned transport error: %v", err)
	}
	if len(result.Imported) != 0 || len(result.Failed) != 1 {
		t.Fatalf("result: %+v", result)
	}
	if result.Failed[0].Code != "firmware_missing" {
		t.Fatalf("failure code = %q", result.Failed[0].Code)
	}
	if _, ok := st.Get(testVM2ID); ok {
		t.Fatal("failed import must not persist a record")
	}
	if len(cfg.UTMRoot) == 0 {
		t.Fatal("config lost")
	}
}

func TestImportUUIDs(t *testing.T) {
	svc, st, _, bundle := setupScanImport(t)
	result := svc.ImportUUIDs(context.Background(), []string{testVM2ID, "33333333-3333-4333-8333-333333333333"})
	if len(result.Imported) != 1 || len(result.Failed) != 1 {
		t.Fatalf("uuid import result: %+v", result)
	}
	if result.Imported[0].ID != testVM2ID {
		t.Fatalf("imported wrong VM: %+v", result.Imported)
	}
	if result.Failed[0].Code != "not_found" {
		t.Fatalf("missing uuid code = %q", result.Failed[0].Code)
	}
	if _, ok := st.Get(testVM2ID); !ok {
		t.Fatal("record missing")
	}
	if bundle == "" {
		t.Fatal("bundle path empty")
	}
}

func TestImportEmptyPathsDoesNotpanic(t *testing.T) {
	svc, _, _, _ := setupScanImport(t)
	result, err := svc.Import(context.Background(), nil)
	if err != nil {
		t.Fatalf("Import nil: %v", err)
	}
	if result.Imported == nil || result.Skipped == nil || result.Failed == nil {
		t.Fatalf("slices must be non-nil: %+v", result)
	}
}

func TestScanAndImportExpandHomeDirectory(t *testing.T) {
	svc, _, _, _ := setupScanImport(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	bundle := makeBundle(t, home, "homevm")

	scan, err := svc.Scan(context.Background(), "~")
	if err != nil {
		t.Fatalf("Scan(~): %v", err)
	}
	if scan.Root != home {
		t.Fatalf("scan root = %q, want %q", scan.Root, home)
	}
	if len(scan.Candidates) != 1 || scan.Candidates[0].Path != bundle {
		t.Fatalf("scan candidates = %+v", scan.Candidates)
	}

	imported, err := svc.Import(context.Background(), []string{"~/homevm.utm"})
	if err != nil {
		t.Fatalf("Import(~/homevm.utm): %v", err)
	}
	if len(imported.Imported) != 1 || imported.Imported[0].ID != testVM2ID {
		t.Fatalf("import result = %+v", imported)
	}
}

func TestScanDefaultRootMissingReturnsWarning(t *testing.T) {
	svc, _, _, _ := setupScanImport(t)
	missing := filepath.Join(t.TempDir(), "missing-utm")
	svc.cfg.UTMRoot = missing

	result, err := svc.Scan(context.Background(), "")
	if err != nil {
		t.Fatalf("missing default root must not fail the scan: %v", err)
	}
	if len(result.Warnings) != 1 || !strings.Contains(result.Warnings[0], "默认 UTM 目录不存在") {
		t.Fatalf("warnings = %v", result.Warnings)
	}
	if !strings.Contains(result.Warnings[0], missing) {
		t.Fatalf("warning should name the missing root: %v", result.Warnings)
	}
	if result.Scanned != 0 || len(result.Candidates) != 0 {
		t.Fatalf("missing default root should yield no candidates: %+v", result)
	}
	if result.Root != missing {
		t.Fatalf("root = %q, want %q", result.Root, missing)
	}
}

func TestScanFindsBundleAtDepthSix(t *testing.T) {
	svc, _, _, _ := setupScanImport(t)
	base := t.TempDir()
	bundle := makeBundle(t, filepath.Join(base, "d1", "d2", "d3", "d4", "d5"), "deep")
	// Seven levels below the root must stay out of the scan.
	makeBundle(t, filepath.Join(base, "x1", "x2", "x3", "x4", "x5", "x6"), "toodeep")

	result, err := svc.Scan(context.Background(), base)
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	if len(result.Candidates) != 1 || result.Candidates[0].Path != bundle {
		t.Fatalf("candidates = %+v, want only %s", result.Candidates, bundle)
	}
}
