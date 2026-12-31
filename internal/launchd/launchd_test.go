package launchd

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func testConfig(t *testing.T) Config {
	t.Helper()
	return Config{
		BinPath:  "/Users/example/apps/tools/qemu-manager/bin/qemu-manager",
		Addr:     "127.0.0.1:8787",
		StateDir: "/Users/example/Library/Application Support/QemuManager",
		UTMRoot:  "/Volumes/data/utm",
		WorkDir:  DefaultWorkDir,
		Home:     t.TempDir(),
		UID:      501,
	}
}

func TestRenderContainsRequiredKeys(t *testing.T) {
	cfg := testConfig(t)
	data, err := Render(cfg)
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	text := string(data)
	for _, want := range []string{
		"<string>com.qemumanager.app</string>",
		"<string>serve</string>",
		"<string>--listen</string>",
		"<string>127.0.0.1:8787</string>",
		"<string>--data</string>",
		"<string>" + cfg.StateDir + "</string>",
		"<string>--utm-root</string>",
		"<string>" + cfg.UTMRoot + "</string>",
		"<key>RunAtLoad</key>\n  <true/>",
		"<key>KeepAlive</key>\n  <true/>",
		"<key>ThrottleInterval</key>\n  <integer>10</integer>",
		"<key>AbandonProcessGroup</key>\n  <true/>",
		"<string>" + PathEnv + "</string>",
		"<string>" + DefaultWorkDir + "</string>",
		"<string>" + cfg.OutLogPath() + "</string>",
		"<string>" + cfg.ErrLogPath() + "</string>",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("rendered plist missing %q\n%s", want, text)
		}
	}
	if strings.Contains(text, "/Volumes/data/log") {
		t.Errorf("logs must not live on /Volumes:\n%s", text)
	}
}

func TestRenderEscapesXML(t *testing.T) {
	cfg := testConfig(t)
	cfg.StateDir = `/tmp/qm & <state> "quoted" 'single'`
	data, err := Render(cfg)
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	text := string(data)
	want := `<string>/tmp/qm &amp; &lt;state&gt; &#34;quoted&#34; &#39;single&#39;</string>`
	if !strings.Contains(text, want) {
		t.Fatalf("escaped state dir missing %q\n%s", want, text)
	}
	if strings.Contains(text, `<state>`) || strings.Contains(text, "& <") {
		t.Fatalf("unescaped XML leaked:\n%s", text)
	}
	if err := xmlWellFormed(data); err != nil {
		t.Fatalf("rendered plist is not well-formed XML: %v\n%s", err, text)
	}
}

func xmlWellFormed(data []byte) error {
	dec := xml.NewDecoder(bytes.NewReader(data))
	for {
		_, err := dec.Token()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
	}
}

func TestRenderPlutilLint(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("plutil is macOS-only")
	}
	cfg := testConfig(t)
	data, err := Render(cfg)
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	path := filepath.Join(t.TempDir(), Label+".plist")
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("/usr/bin/plutil", "-lint", path).CombinedOutput()
	if err != nil {
		t.Fatalf("plutil -lint failed: %v\n%s", err, out)
	}
}

func TestTemplateMatchesRender(t *testing.T) {
	cfg := Config{
		BinPath:  "/Users/example/apps/tools/qemu-manager/bin/qemu-manager",
		Addr:     "0.0.0.0:8787",
		StateDir: "/Users/example/Library/Application Support/QemuManager",
		UTMRoot:  "/Volumes/data/utm",
		WorkDir:  DefaultWorkDir,
		Home:     "/Users/example",
		UID:      501,
	}
	rendered, err := Render(cfg)
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	tmpl, err := os.ReadFile(filepath.Join("..", "..", "deploy", "com.qemumanager.app.plist"))
	if err != nil {
		t.Fatalf("read deploy template: %v", err)
	}
	replaced := strings.NewReplacer(
		"{{BIN_PATH}}", cfg.BinPath,
		"{{ADDR}}", cfg.Addr,
		"{{STATE_DIR}}", cfg.StateDir,
		"{{UTM_ROOT}}", cfg.UTMRoot,
		"{{WORKDIR}}", cfg.WorkDir,
		"{{LOG_OUT}}", cfg.OutLogPath(),
		"{{LOG_ERR}}", cfg.ErrLogPath(),
	).Replace(string(tmpl))
	if replaced != string(rendered) {
		t.Fatalf("deploy template drifted from Render\n--- template ---\n%s\n--- render ---\n%s", replaced, rendered)
	}
}

func TestValidateForInstallRejectsVolumes(t *testing.T) {
	cfg := testConfig(t)
	cfg.BinPath = "/Volumes/data/code/ai/qemumanager/bin/qemu-manager"
	err := ValidateForInstall(cfg)
	if err == nil || !strings.Contains(err.Error(), "/Volumes") {
		t.Fatalf("want /Volumes rejection, got %v", err)
	}
}

func TestRenderExternalWithoutTLS(t *testing.T) {
	cfg := testConfig(t)
	cfg.Addr = "0.0.0.0:8787"
	data, err := Render(cfg)
	if err != nil {
		t.Fatalf("external render without TLS: %v", err)
	}
	text := string(data)
	for _, want := range []string{
		"<string>--listen</string>",
		"<string>0.0.0.0:8787</string>",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("rendered plist missing %q\n%s", want, text)
		}
	}
	if strings.Contains(text, "<string>--tls") {
		t.Fatalf("rendered plist must not contain deprecated --tls args\n%s", text)
	}
	// Empty Addr defaults to the external address over plain HTTP.
	def := testConfig(t)
	def.Addr = ""
	data, err = Render(def)
	if err != nil {
		t.Fatalf("default render: %v", err)
	}
	if !strings.Contains(string(data), "<string>"+DefaultAddr+"</string>") ||
		strings.Contains(string(data), "<string>--tls") {
		t.Fatalf("default render must use %s without --tls\n%s", DefaultAddr, data)
	}
	// 127.0.0.2 is still loopback and renders as before.
	loop := testConfig(t)
	loop.Addr = "127.0.0.2:8787"
	if _, err := Render(loop); err != nil {
		t.Fatalf("loopback render: %v", err)
	}
}

type fakeRunner struct {
	calls      [][]string
	bootoutErr error
}

func (f *fakeRunner) Run(_ context.Context, name string, args ...string) error {
	call := append([]string{name}, args...)
	f.calls = append(f.calls, call)
	if len(args) > 0 && args[0] == "bootout" && f.bootoutErr != nil {
		return f.bootoutErr
	}
	return nil
}

func TestInstallDryRunWritesNothing(t *testing.T) {
	cfg := testConfig(t)
	var out strings.Builder
	if err := Install(context.Background(), cfg, InstallOptions{DryRun: true, Out: &out}); err != nil {
		t.Fatalf("Install dry-run: %v", err)
	}
	text := out.String()
	for _, want := range []string{
		"plist: " + cfg.PlistPath(),
		"--- plist begin ---",
		"<string>com.qemumanager.app</string>",
		"--- plist end ---",
		"launchctl bootout gui/501/com.qemumanager.app",
		"launchctl bootstrap gui/501 " + cfg.PlistPath(),
		"launchctl enable gui/501/com.qemumanager.app",
		"launchctl kickstart -k gui/501/com.qemumanager.app",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("dry-run output missing %q\n%s", want, text)
		}
	}
	if _, err := os.Stat(filepath.Join(cfg.Home, "Library")); !os.IsNotExist(err) {
		t.Fatalf("dry-run created files under home: err=%v", err)
	}
}

func TestInstallWithFakeRunnerIsIdempotent(t *testing.T) {
	cfg := testConfig(t)
	cfg.BinPath = "/bin/sh"
	runner := &fakeRunner{bootoutErr: errors.New("No such process")}
	var out strings.Builder
	for i := 0; i < 2; i++ {
		if err := Install(context.Background(), cfg, InstallOptions{Out: &out, Runner: runner}); err != nil {
			t.Fatalf("Install pass %d: %v", i+1, err)
		}
	}
	if len(runner.calls) != 8 {
		t.Fatalf("want 8 launchctl calls, got %d: %v", len(runner.calls), runner.calls)
	}
	wantVerbs := []string{"bootout", "bootstrap", "enable", "kickstart"}
	for i, call := range runner.calls {
		if call[0] != "launchctl" || call[1] != wantVerbs[i%4] {
			t.Errorf("call %d = %v, want launchctl %s", i, call, wantVerbs[i%4])
		}
	}
	data, err := os.ReadFile(cfg.PlistPath())
	if err != nil {
		t.Fatalf("plist not written: %v", err)
	}
	rendered, err := Render(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != string(rendered) {
		t.Fatalf("plist on disk differs from Render")
	}
	info, err := os.Stat(cfg.PlistPath())
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o644 {
		t.Fatalf("plist mode = %o, want 644", info.Mode().Perm())
	}
}

func TestUninstallRemovesPlistOnly(t *testing.T) {
	cfg := testConfig(t)
	cfg.BinPath = "/bin/sh"
	stateMarker := filepath.Join(t.TempDir(), "keep-me")
	if err := os.WriteFile(stateMarker, []byte("state"), 0o600); err != nil {
		t.Fatal(err)
	}
	runner := &fakeRunner{}
	if err := Install(context.Background(), cfg, InstallOptions{Out: &strings.Builder{}, Runner: runner}); err != nil {
		t.Fatalf("Install: %v", err)
	}
	if err := Uninstall(context.Background(), cfg, InstallOptions{Out: &strings.Builder{}, Runner: runner}); err != nil {
		t.Fatalf("Uninstall: %v", err)
	}
	if _, err := os.Stat(cfg.PlistPath()); !os.IsNotExist(err) {
		t.Fatalf("plist still exists: %v", err)
	}
	if _, err := os.Stat(stateMarker); err != nil {
		t.Fatalf("uninstall touched state: %v", err)
	}
	last := runner.calls[len(runner.calls)-1]
	if last[1] != "bootout" {
		t.Fatalf("last command = %v, want bootout", last)
	}
}

func TestUninstallDryRunKeepsPlist(t *testing.T) {
	cfg := testConfig(t)
	cfg.BinPath = "/bin/sh"
	if err := Install(context.Background(), cfg, InstallOptions{Out: &strings.Builder{}, Runner: &fakeRunner{}}); err != nil {
		t.Fatalf("Install: %v", err)
	}
	var out strings.Builder
	if err := Uninstall(context.Background(), cfg, InstallOptions{DryRun: true, Out: &out}); err != nil {
		t.Fatalf("Uninstall dry-run: %v", err)
	}
	if _, err := os.Stat(cfg.PlistPath()); err != nil {
		t.Fatalf("dry-run removed plist: %v", err)
	}
	if !strings.Contains(out.String(), "launchctl bootout gui/501/com.qemumanager.app") {
		t.Fatalf("unexpected dry-run output:\n%s", out.String())
	}
}
