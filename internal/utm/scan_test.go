package utm

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// writeBundle creates a minimal .utm directory with a config.plist marker.
func writeBundle(t *testing.T, root, name string) string {
	t.Helper()
	dir := filepath.Join(root, name+".utm")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("mkdir %s: %v", dir, err)
	}
	if err := os.WriteFile(filepath.Join(dir, "config.plist"), []byte("x"), 0o600); err != nil {
		t.Fatalf("write config.plist: %v", err)
	}
	return dir
}

func TestScanBundlesSkipsUnreadableSubdir(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("chmod 000 does not block directory reads on Windows")
	}
	if os.Geteuid() == 0 {
		t.Skip("root can read mode 000 directories")
	}
	root := t.TempDir()
	good := writeBundle(t, root, "good")
	deep := writeBundle(t, filepath.Join(root, "sub"), "deep")
	blocked := filepath.Join(root, "blocked")
	if err := os.Mkdir(blocked, 0o700); err != nil {
		t.Fatalf("mkdir blocked: %v", err)
	}
	if err := os.Chmod(blocked, 0o000); err != nil {
		t.Fatalf("chmod blocked: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(blocked, 0o700) })

	bundles, err := ScanBundles(context.Background(), root, 6)
	if err != nil {
		t.Fatalf("scan must not fail on an unreadable subdir: %v", err)
	}
	if len(bundles) != 2 {
		t.Fatalf("bundles = %d, want 2: %v", len(bundles), bundlePaths(bundles))
	}
	if bundles[0].Path != good || bundles[1].Path != deep {
		t.Fatalf("bundles = %v, want [%s %s]", bundlePaths(bundles), good, deep)
	}
}
