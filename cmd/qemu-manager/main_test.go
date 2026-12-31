package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"qemu-manager/internal/auth"
	"qemu-manager/internal/store"
)

func configArgs(stateDir string) []string {
	return []string{
		"--data", stateDir,
		"--vms-dir", filepath.Join(stateDir, "vms"),
		"--utm-root", stateDir,
		"--qemu-bin", "/bin/sh",
		"--qemu-img", "/bin/sh",
	}
}

func seedVM(t *testing.T, stateDir string, mutate func(*store.VM)) *store.VM {
	t.Helper()
	st, err := store.Open(stateDir)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	now := time.Now()
	vm := &store.VM{
		ID:         "AAAAAAAA-BBBB-4CCC-8DDD-EEEEEEEEEEEE",
		Name:       "dry-run-test",
		Source:     store.SourceNew,
		MemoryMB:   2048,
		CPUs:       2,
		Accel:      "hvf",
		Firmware:   store.FirmwareKernel,
		KernelPath: "/bin/sh",
		Input:      store.InputNone,
		Display: store.Display{
			XRes:     1280,
			YRes:     800,
			Hardware: "virtio-gpu-pci",
		},
		CreatedAt: now,
		UpdatedAt: now,
	}
	if mutate != nil {
		mutate(vm)
	}
	if err := st.Create(vm); err != nil {
		t.Fatalf("store.Create: %v", err)
	}
	return vm
}

func TestRunNoArgsAndUnknownCommand(t *testing.T) {
	for _, args := range [][]string{nil, {"nope"}} {
		var out, errOut bytes.Buffer
		if code := run(args, &out, &errOut); code != exitError {
			t.Fatalf("run(%v) = %d, want %d", args, code, exitError)
		}
		if !strings.Contains(errOut.String(), "用法") {
			t.Fatalf("run(%v) did not print usage: %q", args, errOut.String())
		}
	}
}

func TestVersion(t *testing.T) {
	var out, errOut bytes.Buffer
	if code := run([]string{"version"}, &out, &errOut); code != exitOK {
		t.Fatalf("version exit = %d", code)
	}
	if !strings.Contains(out.String(), "qemu-manager "+version) {
		t.Fatalf("version output = %q", out.String())
	}
}

func TestServeHelpDoesNotStart(t *testing.T) {
	var out, errOut bytes.Buffer
	if code := run([]string{"serve", "--help"}, &out, &errOut); code != exitOK {
		t.Fatalf("serve --help exit = %d", code)
	}
	if !strings.Contains(out.String(), "qemu-manager serve") {
		t.Fatalf("unexpected usage: %q", out.String())
	}
	if !strings.Contains(out.String(), "已弃用") {
		t.Fatalf("serve usage must document deprecated TLS flags: %q", out.String())
	}
}

func TestServeIgnoresLegacyTLSFlagAndServesHTTP(t *testing.T) {
	stateDir := t.TempDir()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve free port: %v", err)
	}
	addr := ln.Addr().String()
	if err := ln.Close(); err != nil {
		t.Fatalf("release port: %v", err)
	}
	args := []string{
		"--listen", addr,
		"--tls",
		"--no-auto-qemu",
		"--data", stateDir,
		"--vms-dir", filepath.Join(stateDir, "vms"),
		"--utm-root", stateDir,
		"--qemu-bin", "/bin/sh",
		"--qemu-img", "/bin/sh",
	}
	cfg, err := loadConfig(args)
	if err != nil {
		t.Fatalf("loadConfig with legacy --tls: %v", err)
	}
	if !cfg.TLS {
		t.Fatal("legacy --tls should still be parsed into cfg.TLS")
	}
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelInfo}))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- serve(ctx, &cfg, logger, io.Discard)
	}()

	client := &http.Client{Timeout: 2 * time.Second}
	healthURL := "http://" + addr + "/api/health"
	deadline := time.Now().Add(10 * time.Second)
	var resp *http.Response
	var getErr error
	for time.Now().Before(deadline) {
		resp, getErr = client.Get(healthURL)
		if getErr == nil {
			break
		}
		select {
		case serveErr := <-done:
			t.Fatalf("serve exited early: %v\nlogs:\n%s", serveErr, logBuf.String())
		case <-time.After(50 * time.Millisecond):
		}
	}
	if getErr != nil {
		cancel()
		t.Fatalf("GET %s: %v\nlogs:\n%s", healthURL, getErr, logBuf.String())
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		cancel()
		t.Fatalf("health status = %d, want %d\nlogs:\n%s", resp.StatusCode, http.StatusOK, logBuf.String())
	}
	if resp.Request.URL.Scheme != "http" {
		cancel()
		t.Fatalf("scheme = %q, want http", resp.Request.URL.Scheme)
	}
	cancel()
	select {
	case serveErr := <-done:
		if serveErr != nil {
			t.Fatalf("serve: %v\nlogs:\n%s", serveErr, logBuf.String())
		}
	case <-time.After(10 * time.Second):
		t.Fatal("serve did not stop after cancel")
	}
	logs := logBuf.String()
	if !strings.Contains(logs, "忽略 TLS") {
		t.Fatalf("missing TLS-ignored warning in logs:\n%s", logs)
	}
	if strings.Contains(logs, "scheme=https") {
		t.Fatalf("logs must report http scheme only:\n%s", logs)
	}
}

func TestSplitCustomFlags(t *testing.T) {
	var vm, utm string
	var asJSON bool
	rest, err := splitCustomFlags(
		[]string{"--vm=abc", "--utm", "/tmp/x.utm", "--json", "--data", "/tmp/state", "--json=false"},
		map[string]*string{"--vm": &vm, "--utm": &utm},
		map[string]*bool{"--json": &asJSON},
	)
	if err != nil {
		t.Fatal(err)
	}
	if vm != "abc" || utm != "/tmp/x.utm" || asJSON {
		t.Fatalf("parsed vm=%q utm=%q json=%v", vm, utm, asJSON)
	}
	if strings.Join(rest, " ") != "--data /tmp/state" {
		t.Fatalf("rest = %v", rest)
	}

	if _, err := splitCustomFlags([]string{"--vm"}, map[string]*string{"--vm": &vm}, nil); err == nil {
		t.Fatal("missing value must fail")
	}
	if _, err := splitCustomFlags([]string{"--json=maybe"}, nil, map[string]*bool{"--json": &asJSON}); err == nil {
		t.Fatal("bad bool must fail")
	}
}

func TestLoadConfigManagerPort(t *testing.T) {
	stateDir := t.TempDir()
	base := []string{
		"--data", stateDir,
		"--vms-dir", filepath.Join(stateDir, "vms"),
		"--utm-root", stateDir,
	}
	cfg, err := loadConfig(append(append([]string{}, base...), "--manager-port", "8899"))
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	if cfg.Addr != "127.0.0.1:8899" || cfg.ManagerPort() != 8899 {
		t.Fatalf("addr = %q port = %d", cfg.Addr, cfg.ManagerPort())
	}
	if _, err := loadConfig(append(append([]string{}, base...), "--manager-port", "8899", "--addr", "127.0.0.1:8787")); err == nil {
		t.Fatal("--manager-port with --addr must fail")
	}
	if _, err := loadConfig(append(append([]string{}, base...), "--manager-port", "not-a-port")); err == nil {
		t.Fatal("non-numeric port must fail")
	}
}

func TestDryRunVMJSON(t *testing.T) {
	stateDir := t.TempDir()
	vm := seedVM(t, stateDir, nil)

	args := append([]string{"dry-run", "--vm", vm.ID, "--json"}, configArgs(stateDir)...)
	var out, errOut bytes.Buffer
	if code := run(args, &out, &errOut); code != exitOK {
		t.Fatalf("dry-run exit = %d stderr=%s", code, errOut.String())
	}
	var report dryRunReport
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatalf("invalid JSON: %v\n%s", err, out.String())
	}
	if report.VMID != vm.ID || report.Name != vm.Name {
		t.Fatalf("report identity = %+v", report)
	}
	if report.Ports.VNC != 5910 {
		t.Fatalf("assigned VNC port = %d, want 5910", report.Ports.VNC)
	}
	joined := strings.Join(report.Argv, " ")
	for _, want := range []string{"-kernel /bin/sh", "-vnc 127.0.0.1:10", "-qmp unix:"} {
		if !strings.Contains(joined, want) {
			t.Errorf("argv missing %q: %v", want, report.Argv)
		}
	}
	for _, arg := range report.Argv {
		if arg == "-S" || arg == "-daemonize" || arg == "-monitor" {
			t.Errorf("forbidden arg %q in %v", arg, report.Argv)
		}
	}
	if report.Warnings == nil {
		t.Error("warnings must be an array, not null")
	}
	if report.Blocked {
		t.Errorf("unexpected blocked report: %+v", report)
	}
}

func TestDryRunVMHumanOutput(t *testing.T) {
	stateDir := t.TempDir()
	vm := seedVM(t, stateDir, nil)
	args := append([]string{"dry-run", "--id", vm.ID}, configArgs(stateDir)...)
	var out, errOut bytes.Buffer
	if code := run(args, &out, &errOut); code != exitOK {
		t.Fatalf("dry-run exit = %d stderr=%s", code, errOut.String())
	}
	text := out.String()
	for _, want := range []string{"argv:", "127.0.0.1:10", "-kernel", "ports: vnc=5910"} {
		if !strings.Contains(text, want) {
			t.Errorf("human dry-run missing %q\n%s", want, text)
		}
	}
}

func TestDryRunVMNotFound(t *testing.T) {
	stateDir := t.TempDir()
	args := append([]string{"dry-run", "--vm", "FFFFFFFF-FFFF-4FFF-8FFF-FFFFFFFFFFFF"}, configArgs(stateDir)...)
	var out, errOut bytes.Buffer
	if code := run(args, &out, &errOut); code != exitMissing {
		t.Fatalf("exit = %d, want %d; stderr=%s", code, exitMissing, errOut.String())
	}
}

func TestDryRunBlockedExitsThree(t *testing.T) {
	stateDir := t.TempDir()
	vm := seedVM(t, stateDir, func(v *store.VM) {
		v.StartBlocked = true
		v.StartBlockReasons = []string{"需要 TPM (swtpm)，首版 Windows11 不可启动"}
	})
	args := append([]string{"dry-run", "--vm", vm.ID, "--json"}, configArgs(stateDir)...)
	var out, errOut bytes.Buffer
	if code := run(args, &out, &errOut); code != exitBlocked {
		t.Fatalf("exit = %d, want %d; stderr=%s", code, exitBlocked, errOut.String())
	}
	var report dryRunReport
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatalf("invalid JSON: %v\n%s", err, out.String())
	}
	if !report.Blocked || report.Error == nil || report.Error.Code != "vm_blocked" {
		t.Fatalf("blocked report = %+v", report)
	}
	if len(report.BlockedReasons) == 0 {
		t.Fatalf("blocked reasons missing: %+v", report)
	}
}

func TestDryRunSelectorValidation(t *testing.T) {
	stateDir := t.TempDir()
	for _, extra := range [][]string{
		{},
		{"--vm", "AAAAAAAA-BBBB-4CCC-8DDD-EEEEEEEEEEEE", "--utm", "/tmp/x.utm"},
	} {
		args := append(append([]string{"dry-run"}, extra...), configArgs(stateDir)...)
		var out, errOut bytes.Buffer
		if code := run(args, &out, &errOut); code != exitError {
			t.Fatalf("args %v exit = %d, want %d", extra, code, exitError)
		}
	}
}

func TestDryRunUTMFlagSplit(t *testing.T) {
	var opts dryRunOptions
	rest, err := splitCustomFlags(
		[]string{"--utm", "/Volumes/data/utm/2403-5902.utm", "--json", "--data", "/tmp/state"},
		map[string]*string{"--vm": &opts.vmID, "--id": &opts.idAlias, "--utm": &opts.utmPath},
		map[string]*bool{"--json": &opts.json},
	)
	if err != nil {
		t.Fatal(err)
	}
	if opts.utmPath != "/Volumes/data/utm/2403-5902.utm" || !opts.json || opts.vmID != "" {
		t.Fatalf("opts = %+v", opts)
	}
	if len(rest) != 2 || rest[0] != "--data" {
		t.Fatalf("rest = %v", rest)
	}
}

func TestInstallServiceDryRun(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("install-service 的 LaunchAgent/launchctl 路径仅 macOS 实现（service.go:54）")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	stateDir := t.TempDir()
	args := append([]string{"install-service", "--dry-run", "--bin", "/bin/sh"}, configArgs(stateDir)...)
	args = append(args, "--manager-port", "8899")
	var out, errOut bytes.Buffer
	if code := run(args, &out, &errOut); code != exitOK {
		t.Fatalf("install-service --dry-run exit = %d stderr=%s", code, errOut.String())
	}
	plist := filepath.Join(home, "Library", "LaunchAgents", "com.qemumanager.app.plist")
	text := out.String()
	for _, want := range []string{
		"plist: " + plist,
		"<string>/bin/sh</string>",
		"<string>127.0.0.1:8899</string>",
		"<string>" + stateDir + "</string>",
		"launchctl bootstrap gui/",
		"launchctl kickstart -k gui/",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("dry-run output missing %q\n%s", want, text)
		}
	}
	if _, err := os.Stat(plist); !os.IsNotExist(err) {
		t.Fatalf("dry-run wrote plist: %v", err)
	}
	if errOut.Len() != 0 {
		t.Fatalf("unexpected stderr: %s", errOut.String())
	}
}

func TestInstallServiceDefaultsToExternalHTTP(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("install-service 的 LaunchAgent plist 默认值仅 macOS 实现（service.go:54）")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	stateDir := t.TempDir()
	args := append([]string{"install-service", "--dry-run", "--bin", "/bin/sh"}, configArgs(stateDir)...)
	var out, errOut bytes.Buffer
	if code := run(args, &out, &errOut); code != exitOK {
		t.Fatalf("exit = %d stderr=%s", code, errOut.String())
	}
	text := out.String()
	for _, want := range []string{
		"<string>--listen</string>",
		"<string>0.0.0.0:8787</string>",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("external default plist missing %q\n%s", want, text)
		}
	}
	if strings.Contains(text, "<string>--tls") {
		t.Fatalf("external default plist must not contain --tls\n%s", text)
	}
	// Legacy --tls passed to install-service must still be accepted, ignored,
	// and never written into ProgramArguments.
	var legacyOut, legacyErr bytes.Buffer
	legacyArgs := append(append([]string{}, args...), "--tls")
	if code := run(legacyArgs, &legacyOut, &legacyErr); code != exitOK {
		t.Fatalf("legacy --tls exit = %d stderr=%s", code, legacyErr.String())
	}
	legacyText := legacyOut.String()
	for _, want := range []string{
		"<string>--listen</string>",
		"<string>0.0.0.0:8787</string>",
	} {
		if !strings.Contains(legacyText, want) {
			t.Fatalf("legacy --tls default plist missing %q\n%s", want, legacyText)
		}
	}
	if strings.Contains(legacyText, "<string>--tls") {
		t.Fatalf("legacy --tls must not be written into plist\n%s", legacyText)
	}
}

func TestSetPasswordFromStdin(t *testing.T) {
	stateDir := t.TempDir()
	var out, errOut bytes.Buffer
	code := runSetPassword([]string{"--data", stateDir}, strings.NewReader("new-password-9\n"), &out, &errOut)
	if code != exitOK {
		t.Fatalf("set-password exit = %d stderr=%s", code, errOut.String())
	}
	if strings.Contains(out.String(), "new-password-9") || strings.Contains(errOut.String(), "new-password-9") {
		t.Fatal("set-password must not echo the password")
	}
	manager := auth.New(auth.Options{StateDir: stateDir})
	if _, err := manager.EnsureInitialized(""); err != nil {
		t.Fatalf("load auth: %v", err)
	}
	if !manager.Verify(auth.DefaultUsername, "new-password-9") {
		t.Fatal("new password does not verify")
	}
	var emptyOut, emptyErr bytes.Buffer
	if code := runSetPassword([]string{"--data", stateDir}, strings.NewReader("\n"), &emptyOut, &emptyErr); code != exitError {
		t.Fatalf("empty password exit = %d", code)
	}
}

func TestInstallServiceRealValidationRejectsVolumes(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("launchd.ValidateForInstall 的 /Volumes 拒绝仅在 macOS 安装路径生效（service.go:54）")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	stateDir := t.TempDir()
	// --dry-run omitted: only validation runs; /Volumes must be rejected before
	// any launchctl invocation.
	args := append([]string{"install-service", "--bin", "/Volumes/data/qemu-manager"}, configArgs(stateDir)...)
	var out, errOut bytes.Buffer
	if code := run(args, &out, &errOut); code != exitError {
		t.Fatalf("exit = %d, want %d", code, exitError)
	}
	if !strings.Contains(errOut.String(), "/Volumes") {
		t.Fatalf("stderr = %q", errOut.String())
	}
	if _, err := os.Stat(filepath.Join(home, "Library")); !os.IsNotExist(err) {
		t.Fatalf("rejected install created files: %v", err)
	}
}

func TestUninstallServiceDryRun(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("uninstall-service 的 launchctl bootout 输出仅 macOS 实现（service.go:119）")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	var out, errOut bytes.Buffer
	if code := run([]string{"uninstall-service", "--dry-run"}, &out, &errOut); code != exitOK {
		t.Fatalf("uninstall-service --dry-run exit = %d stderr=%s", code, errOut.String())
	}
	plist := filepath.Join(home, "Library", "LaunchAgents", "com.qemumanager.app.plist")
	if !strings.Contains(out.String(), "launchctl bootout gui/") ||
		!strings.Contains(out.String(), plist) {
		t.Fatalf("unexpected output:\n%s", out.String())
	}
	if _, err := os.Stat(plist); !os.IsNotExist(err) {
		t.Fatalf("dry-run created plist: %v", err)
	}
}
