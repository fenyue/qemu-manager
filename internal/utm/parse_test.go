package utm

import (
	"context"
	"encoding/hex"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func writeTestPlist(t *testing.T, dir string) string {
	t.Helper()
	bundle := filepath.Join(dir, "demo.utm")
	if err := os.MkdirAll(bundle, 0o755); err != nil {
		t.Fatalf("mkdir bundle: %v", err)
	}
	plist := `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>ConfigurationVersion</key>
  <integer>4</integer>
  <key>Backend</key>
  <string>QEMU</string>
  <key>Information</key>
  <dict>
    <key>Name</key>
    <string>demo</string>
    <key>UUID</key>
    <string>11111111-2222-3333-4444-555555555555</string>
  </dict>
  <key>System</key>
  <dict>
    <key>Architecture</key>
    <string>aarch64</string>
    <key>Target</key>
    <string>virt</string>
    <key>CPUCount</key>
    <integer>2</integer>
    <key>MemorySize</key>
    <integer>4096</integer>
  </dict>
  <key>QEMU</key>
  <dict>
    <key>AdditionalArguments</key>
    <array>
      <string>-vnc</string>
      <string>:1</string>
    </array>
  </dict>
</dict>
</plist>
`
	if err := os.WriteFile(filepath.Join(bundle, "config.plist"), []byte(plist), 0o600); err != nil {
		t.Fatalf("write config.plist: %v", err)
	}
	return bundle
}

// plutil must receive the plist bytes on stdin instead of opening the bundle
// path itself: under LaunchAgent the child's open of an external volume blocks
// on TCC until the parse timeout, which silently disabled drift detection.
func TestParseBundleFeedsPlistOnStdin(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("plutil is only available on macOS")
	}
	bundle := writeTestPlist(t, t.TempDir())
	got, err := ParseBundle(context.Background(), bundle)
	if err != nil {
		t.Fatalf("ParseBundle: %v", err)
	}
	if got.Config.Backend != "QEMU" || got.Config.System.Architecture != "aarch64" ||
		got.Config.System.Target != "virt" || got.Config.System.CPUCount != 2 ||
		got.Config.System.MemorySize != 4096 {
		t.Fatalf("unexpected parsed config: %+v", got.Config)
	}
	if len(got.ConfigSHA256) != 64 {
		t.Fatalf("ConfigSHA256 len = %d, want 64 hex chars", len(got.ConfigSHA256))
	}
	if _, err := hex.DecodeString(got.ConfigSHA256); err != nil {
		t.Fatalf("ConfigSHA256 is not hex: %v", err)
	}

	// Same input must produce the same config hash on every call.
	again, err := ParseBundle(context.Background(), bundle)
	if err != nil {
		t.Fatalf("second ParseBundle: %v", err)
	}
	if got.ConfigSHA256 != again.ConfigSHA256 {
		t.Fatalf("ConfigSHA256 not stable: %s vs %s", got.ConfigSHA256, again.ConfigSHA256)
	}
}

func TestParseBundleMissingConfig(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("plutil is only available on macOS")
	}
	bundle := filepath.Join(t.TempDir(), "missing.utm")
	if err := os.MkdirAll(bundle, 0o755); err != nil {
		t.Fatalf("mkdir bundle: %v", err)
	}
	_, err := ParseBundle(context.Background(), bundle)
	if err == nil {
		t.Fatal("ParseBundle on a bundle without config.plist succeeded, want error")
	}
	if !strings.Contains(err.Error(), "UTM 配置不存在") {
		t.Fatalf("error = %v, want 中文 missing-config message", err)
	}
}
