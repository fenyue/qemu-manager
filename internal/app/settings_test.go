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
	"qemu-manager/internal/qmerr"
)

func newSettingsTestService(t *testing.T) (*Service, string) {
	t.Helper()
	dir := t.TempDir()
	s := &Service{
		cfg:      config.Config{StateDir: dir},
		settings: newSettingsStore(dir, nil),
		log:      slog.New(slog.NewTextHandler(io.Discard, nil)),
		started:  time.Now(),
		now:      time.Now,
	}
	return s, dir
}

func pwPtr(s string) *string { return &s }

func assertNoPasswordField(t *testing.T, payload []byte) {
	t.Helper()
	if strings.Contains(string(payload), `"password":`) {
		t.Fatalf("payload must never contain a password field: %s", payload)
	}
}

func TestSettingsDefaultsOnMissingFile(t *testing.T) {
	s, dir := newSettingsTestService(t)

	view := s.Settings()
	if view.ScanEnabled {
		t.Fatal("scan must default to disabled")
	}
	if view.ScanCIDRs == nil || len(view.ScanCIDRs) != 0 {
		t.Fatalf("scan CIDRs must default to an empty list, got %v", view.ScanCIDRs)
	}
	if view.SSH.Port != 22 {
		t.Fatalf("SSH port must default to 22, got %d", view.SSH.Port)
	}
	if view.SSH.PasswordSet {
		t.Fatal("password_set must default to false")
	}
	if _, err := os.Stat(filepath.Join(dir, "settings.json")); !os.IsNotExist(err) {
		t.Fatalf("no settings file must be written by a plain read, stat err=%v", err)
	}
	payload, err := json.Marshal(view)
	if err != nil {
		t.Fatalf("marshal view: %v", err)
	}
	assertNoPasswordField(t, payload)
}

func TestSettingsSaveIsAtomic0600AndPersistsPassword(t *testing.T) {
	s, dir := newSettingsTestService(t)

	view, err := s.SetSettings(SettingsRequest{
		ScanEnabled: true,
		ScanCIDRs:   []string{"192.168.1.0/24"},
		SSH:         SSHRequest{Port: 2222, User: "root", Password: pwPtr("v3ryS3cret-pw")},
	})
	if err != nil {
		t.Fatalf("SetSettings: %v", err)
	}
	if !view.SSH.PasswordSet {
		t.Fatal("view must report password_set=true after setting one")
	}

	// The file itself keeps the credential (write-only storage), with 0600.
	path := filepath.Join(dir, settingsFileName)
	st, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat settings.json: %v", err)
	}
	if st.Mode().Perm() != 0o600 {
		t.Fatalf("settings.json mode must be 0600, got %o", st.Mode().Perm())
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read settings.json: %v", err)
	}
	if !strings.Contains(string(data), "v3ryS3cret-pw") {
		t.Fatal("the password must persist in the 0600 file")
	}

	// No temp files may survive the atomic write.
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read dir: %v", err)
	}
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".tmp") {
			t.Fatalf("temp file left behind: %s", e.Name())
		}
	}

	// The API view carries neither the value nor any password field.
	payload, err := json.Marshal(s.Settings())
	if err != nil {
		t.Fatalf("marshal view: %v", err)
	}
	if strings.Contains(string(payload), "v3ryS3cret-pw") {
		t.Fatalf("GET /api/settings leaked the password value: %s", payload)
	}
	assertNoPasswordField(t, payload)
}

func TestSettingsPasswordPutSemantics(t *testing.T) {
	s, _ := newSettingsTestService(t)
	base := func() SettingsRequest {
		return SettingsRequest{
			ScanEnabled: true,
			ScanCIDRs:   []string{"192.168.1.0/24"},
			SSH:         SSHRequest{Port: 2222, User: "root"},
		}
	}

	// Non-empty = set.
	view, err := s.SetSettings(base())
	if err != nil {
		t.Fatalf("SetSettings: %v", err)
	}
	req := base()
	req.SSH.Password = pwPtr("first-secret")
	if view, err = s.SetSettings(req); err != nil {
		t.Fatalf("set password: %v", err)
	}
	if !view.SSH.PasswordSet {
		t.Fatal("non-empty password must set password_set=true")
	}

	// Absent (nil) = keep.
	if view, err = s.SetSettings(base()); err != nil {
		t.Fatalf("keep password: %v", err)
	}
	if !view.SSH.PasswordSet {
		t.Fatal("absent password field must keep the stored password")
	}

	// Empty string = clear.
	req = base()
	req.SSH.Password = pwPtr("")
	if view, err = s.SetSettings(req); err != nil {
		t.Fatalf("clear password: %v", err)
	}
	if view.SSH.PasswordSet {
		t.Fatal("empty password must clear password_set")
	}
}

func TestSettingsValidationErrors(t *testing.T) {
	s, _ := newSettingsTestService(t)
	cases := []struct {
		name    string
		cidr    string
		wantMsg string
	}{
		{"malformed", "not-a-cidr", "合法"},
		{"out-of-range-ip", "300.1.2.3/24", "合法"},
		{"ipv6", "fe80::/64", "IPv4"},
		{"oversized", "10.0.0.0/19", "上限"},
		{"blank", "   ", "不能为空"},
	}
	for _, tc := range cases {
		req := SettingsRequest{ScanCIDRs: []string{tc.cidr}}
		_, err := s.SetSettings(req)
		if err == nil {
			t.Fatalf("%s: CIDR %q must be rejected", tc.name, tc.cidr)
		}
		if !qmerr.IsCode(err, qmerr.CodeInvalidArgument) {
			t.Fatalf("%s: must map to invalid_argument, got %v", tc.name, err)
		}
		if !strings.Contains(err.Error(), tc.wantMsg) {
			t.Fatalf("%s: error %q must contain %q", tc.name, err.Error(), tc.wantMsg)
		}
	}

	// Port range: 0 keeps the default, 1-65535 is valid, 70000 is rejected.
	if _, err := s.SetSettings(SettingsRequest{SSH: SSHRequest{Port: 70000}}); err == nil ||
		!strings.Contains(err.Error(), "端口") {
		t.Fatalf("port 70000 must be rejected with a port message, got %v", err)
	}
	view, err := s.SetSettings(SettingsRequest{ScanCIDRs: []string{}, SSH: SSHRequest{Port: 1}})
	if err != nil || view.SSH.Port != 1 {
		t.Fatalf("port 1 must be accepted, got view=%v err=%v", view, err)
	}
}

func TestSettingsNegativePortRejected(t *testing.T) {
	s, _ := newSettingsTestService(t)
	_, err := s.SetSettings(SettingsRequest{SSH: SSHRequest{Port: -1}})
	if err == nil || !qmerr.IsCode(err, qmerr.CodeInvalidArgument) || !strings.Contains(err.Error(), "端口") {
		t.Fatalf("port -1 must be rejected with a Chinese port error, got %v", err)
	}
	// 0 仍是保留语义：不报错，回落默认 22。
	view, err := s.SetSettings(SettingsRequest{SSH: SSHRequest{Port: 0}})
	if err != nil || view.SSH.Port != 22 {
		t.Fatalf("port 0 must keep the stored/default port, got view=%v err=%v", view, err)
	}
	// 已存 port=2222 时，再 PUT port=0 或缺省 port 都必须保留 2222，
	// 而不是回落默认 22（区分「保留」与「回落默认」）。
	if _, err := s.SetSettings(SettingsRequest{SSH: SSHRequest{Port: 2222, User: "root"}}); err != nil {
		t.Fatalf("store port 2222: %v", err)
	}
	view, err = s.SetSettings(SettingsRequest{SSH: SSHRequest{Port: 0, User: "root"}})
	if err != nil || view.SSH.Port != 2222 {
		t.Fatalf("port 0 must keep the stored 2222, got view=%v err=%v", view, err)
	}
	view, err = s.SetSettings(SettingsRequest{SSH: SSHRequest{User: "root"}})
	if err != nil || view.SSH.Port != 2222 {
		t.Fatalf("absent port must keep the stored 2222, got view=%v err=%v", view, err)
	}
	if got := s.settings.Load().SSH.Port; got != 2222 {
		t.Fatalf("persisted port = %d, want 2222", got)
	}
}

func TestSettingsCIDRCountCap(t *testing.T) {
	s, _ := newSettingsTestService(t)
	uniqueCIDRs := func(n int) []string {
		cidrs := make([]string, 0, n)
		for i := 0; i < n; i++ {
			cidrs = append(cidrs, fmt.Sprintf("10.0.%d.0/24", i))
		}
		return cidrs
	}

	// 33 条唯一网段（超上限 1）必须拒绝。
	_, err := s.SetSettings(SettingsRequest{ScanCIDRs: uniqueCIDRs(maxScanCIDRs + 1)})
	if err == nil || !strings.Contains(err.Error(), "网段数量超过上限") {
		t.Fatalf("%d unique CIDRs must be rejected with the cap message, got %v", maxScanCIDRs+1, err)
	}

	// 40 条原始输入（含 8 条带主机位/空白的重复项）去重后恰为 32 条唯一，
	// 必须通过并落盘为 32 条规范值。
	dupInput := uniqueCIDRs(maxScanCIDRs)
	for i := 0; i < 8; i++ {
		dupInput = append(dupInput, fmt.Sprintf(" 10.0.%d.42/24 ", i))
	}
	if len(dupInput) != 40 {
		t.Fatalf("test input must have 40 raw entries, got %d", len(dupInput))
	}
	view, err := s.SetSettings(SettingsRequest{ScanCIDRs: dupInput})
	if err != nil {
		t.Fatalf("40 raw CIDRs deduping to %d unique must be accepted: %v", maxScanCIDRs, err)
	}
	if len(view.ScanCIDRs) != maxScanCIDRs {
		t.Fatalf("deduped CIDR count = %d, want %d", len(view.ScanCIDRs), maxScanCIDRs)
	}
	for i, want := range uniqueCIDRs(maxScanCIDRs) {
		if view.ScanCIDRs[i] != want {
			t.Fatalf("CIDR[%d] = %q, want %q", i, view.ScanCIDRs[i], want)
		}
	}
}

// Load must reject invalid stored content (oversized CIDR list or malformed
// CIDR, e.g. a hand-edited settings.json) and fall back to defaults with a
// warning instead of letting startup expand an unbounded scan list or fail.
func TestSettingsLoadFallsBackToDefaultsOnInvalidStoredFile(t *testing.T) {
	oversized := make([]string, 0, maxScanCIDRs+1)
	for i := 0; i <= maxScanCIDRs; i++ {
		oversized = append(oversized, fmt.Sprintf("10.1.%d.0/24", i))
	}
	cases := []struct {
		name string
		cfg  Settings
	}{
		{
			name: "oversized-cidrs",
			cfg: Settings{
				Scan: ScanSettings{Enabled: true, CIDRs: oversized},
				SSH:  SSHSettings{Port: 2222, User: "root", Password: "secret"},
			},
		},
		{
			name: "malformed-cidr",
			cfg: Settings{
				Scan: ScanSettings{Enabled: true, CIDRs: []string{"not-a-cidr"}},
				SSH:  SSHSettings{Port: 2222, User: "root", Password: "secret"},
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			data, err := json.Marshal(tc.cfg)
			if err != nil {
				t.Fatalf("marshal stored settings: %v", err)
			}
			if err := os.WriteFile(filepath.Join(dir, settingsFileName), data, 0o600); err != nil {
				t.Fatalf("write settings.json: %v", err)
			}
			var logs bytes.Buffer
			store := newSettingsStore(dir, slog.New(slog.NewTextHandler(&logs, nil)))
			got := store.Load()
			if got.Scan.Enabled || len(got.Scan.CIDRs) != 0 || got.SSH.Port != defaultSSHPort || got.SSH.Password != "" {
				t.Fatalf("invalid settings must fall back to defaults, got %+v", got)
			}
			if !strings.Contains(logs.String(), "settings.json") {
				t.Fatalf("fallback must log a warning about settings.json, got %q", logs.String())
			}
			// service.New applies the loaded settings at startup; a nil
			// controller must tolerate the defaults (no panic).
			svc := &Service{settings: store, log: slog.New(slog.NewTextHandler(io.Discard, nil))}
			svc.applyScanConfig(store.Load())
		})
	}
}

// Concurrent PUTs must serialise the Load→Save read-modify-write. Each round
// writer A sets a fresh ssh.password (with the full CIDR list) while writer B
// omits the password (keep semantics) and rewrites scan_cidrs. Without the
// mutex B can Load the previous password before A's Save and then overwrite
// A's write afterwards, reverting the password (a lost update). With the mutex
// every round must end with A's new password stored, the full CIDR list
// intact, and password_set=true; the final stored password must also be the
// one SSHTest falls back to.
func TestSettingsConcurrentPutNoLostUpdate(t *testing.T) {
	s, _ := newSettingsTestService(t)
	if _, err := s.SetSettings(SettingsRequest{
		ScanCIDRs: []string{},
		SSH:       SSHRequest{Port: 2222, User: "root", Password: pwPtr("old-secret")},
	}); err != nil {
		t.Fatalf("preset credentials: %v", err)
	}
	cidrs := make([]string, 0, maxScanCIDRs)
	for i := 0; i < maxScanCIDRs; i++ {
		cidrs = append(cidrs, fmt.Sprintf("10.0.%d.0/24", i))
	}
	const rounds = 40
	var lastSecret string
	for round := 1; round <= rounds; round++ {
		secret := fmt.Sprintf("round-secret-%d", round)
		lastSecret = secret
		pwd := secret
		cidrCopy := append([]string(nil), cidrs...)
		errCh := make(chan error, 2)
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := s.SetSettings(SettingsRequest{
				ScanEnabled: true,
				ScanCIDRs:   cidrCopy,
				SSH:         SSHRequest{Port: 2222, User: "root", Password: &pwd},
			})
			if err != nil {
				errCh <- fmt.Errorf("password writer: %w", err)
			}
		}()
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := s.SetSettings(SettingsRequest{
				ScanEnabled: true,
				ScanCIDRs:   cidrCopy,
				SSH:         SSHRequest{Port: 2222, User: "root"},
			})
			if err != nil {
				errCh <- fmt.Errorf("scan writer: %w", err)
			}
		}()
		wg.Wait()
		close(errCh)
		for err := range errCh {
			t.Fatalf("round %d: %v", round, err)
		}
		final := s.settings.Load()
		if final.SSH.Password != secret {
			t.Fatalf("round %d: lost password update: stored %q, want %q", round, final.SSH.Password, secret)
		}
		if !final.Scan.Enabled || len(final.Scan.CIDRs) != len(cidrs) {
			t.Fatalf("round %d: scan state lost: enabled=%v cidrs=%v", round, final.Scan.Enabled, final.Scan.CIDRs)
		}
		for i := range cidrs {
			if final.Scan.CIDRs[i] != cidrs[i] {
				t.Fatalf("round %d: CIDR[%d]=%q, want %q", round, i, final.Scan.CIDRs[i], cidrs[i])
			}
		}
	}
	view := s.Settings()
	if !view.SSH.PasswordSet {
		t.Fatal("final view must report password_set=true")
	}
	origDial := sshDial
	defer func() { sshDial = origDial }()
	var dialed string
	sshDial = func(user, password, addr string, timeout time.Duration) (sshClient, error) {
		dialed = password
		return fakeSSHClient{}, nil
	}
	res, err := s.SSHTest(context.Background(), SSHTestRequest{IP: "192.168.1.9"})
	if err != nil || !res.OK {
		t.Fatalf("SSHTest with final stored password failed: res=%+v err=%v", res, err)
	}
	if dialed != lastSecret {
		t.Fatalf("stored SSH password = %q, want final %q", dialed, lastSecret)
	}
}

func TestSettingsCIDRNormalizationAndDedupe(t *testing.T) {
	s, _ := newSettingsTestService(t)

	view, err := s.SetSettings(SettingsRequest{
		ScanEnabled: true,
		ScanCIDRs:   []string{"192.168.1.51/24", "10.0.0.9/24", " 10.0.0.7/24 "},
	})
	if err != nil {
		t.Fatalf("SetSettings: %v", err)
	}
	want := []string{"192.168.1.0/24", "10.0.0.0/24"}
	if len(view.ScanCIDRs) != len(want) {
		t.Fatalf("CIDRs must normalize+dedupe to %v, got %v", want, view.ScanCIDRs)
	}
	for i := range want {
		if view.ScanCIDRs[i] != want[i] {
			t.Fatalf("CIDR[%d]=%s, want %s", i, view.ScanCIDRs[i], want[i])
		}
	}
}

func TestServerInfoFieldsAndVersionCache(t *testing.T) {
	s, dir := newSettingsTestService(t)
	s.cfg = config.Config{
		Version:    "smoke-1",
		StateDir:   dir,
		VMsDir:     filepath.Join(dir, "vms"),
		QEMUImg:    "/usr/bin/false",
		ListenAddr: "127.0.0.1:18787",
	}
	s.started = time.Now().Add(-90 * time.Second)
	calls := 0
	s.versionOutput = func(ctx context.Context, path string) (string, error) {
		calls++
		return "qemu-img version 9.2.0", nil
	}

	info := s.ServerInfo(context.Background())
	if info.Version != "smoke-1" || info.Platform == "" || info.GoVersion == "" {
		t.Fatalf("server info basics missing: %+v", info)
	}
	if info.DataDir != dir || info.VMsDir != filepath.Join(dir, "vms") {
		t.Fatalf("server info dirs wrong: %+v", info)
	}
	if info.QEMUPath != "/usr/bin/false" || info.QEMUVersion != "qemu-img version 9.2.0" {
		t.Fatalf("qemu fields wrong: %+v", info)
	}
	if info.Listen != "127.0.0.1:18787" {
		t.Fatalf("listen wrong: %+v", info)
	}
	if info.UptimeS < 89 || info.UptimeS > 95 {
		t.Fatalf("uptime wrong: %d", info.UptimeS)
	}

	// The version is cached: a later failing probe must not change the answer.
	s.versionOutput = func(ctx context.Context, path string) (string, error) {
		return "", errors.New("probe disabled")
	}
	again := s.ServerInfo(context.Background())
	if again.QEMUVersion != "qemu-img version 9.2.0" {
		t.Fatalf("cached qemu version must survive, got %q", again.QEMUVersion)
	}
	if calls != 1 {
		t.Fatalf("qemu-img --version must run once, ran %d times", calls)
	}
}

func TestSSHTestFallsBackToStoredCredentials(t *testing.T) {
	s, _ := newSettingsTestService(t)
	if _, err := s.SetSettings(SettingsRequest{
		ScanCIDRs: []string{},
		SSH:       SSHRequest{Port: 2222, User: "root", Password: pwPtr("stored-pw")},
	}); err != nil {
		t.Fatalf("store credentials: %v", err)
	}

	origDial := sshDial
	defer func() { sshDial = origDial }()
	type dialCall struct {
		user, password, addr string
		timeout              time.Duration
	}
	var last dialCall
	sshDial = func(user, password, addr string, timeout time.Duration) (sshClient, error) {
		last = dialCall{user, password, addr, timeout}
		return fakeSSHClient{}, nil
	}

	// Omitted fields fall back to the stored credentials.
	res, err := s.SSHTest(context.Background(), SSHTestRequest{IP: "192.168.1.9"})
	if err != nil {
		t.Fatalf("SSHTest: %v", err)
	}
	if !res.OK {
		t.Fatalf("dial with stored credentials must succeed: %+v", res)
	}
	if last.user != "root" || last.password != "stored-pw" {
		t.Fatalf("stored credentials must be used, got %+v", last)
	}
	if last.addr != "192.168.1.9:2222" {
		t.Fatalf("stored port must be used, got %s", last.addr)
	}
	if last.timeout != sshTestTimeout {
		t.Fatalf("dial timeout must be %s, got %s", sshTestTimeout, last.timeout)
	}

	// Explicit fields override the stored ones.
	if _, err = s.SSHTest(context.Background(),
		SSHTestRequest{IP: "10.0.0.2", Port: 2200, User: "admin", Password: "explicit"}); err != nil {
		t.Fatalf("SSHTest override: %v", err)
	}
	if last.user != "admin" || last.password != "explicit" || last.addr != "10.0.0.2:2200" {
		t.Fatalf("explicit credentials must override, got %+v", last)
	}

	// Auth failure is a business result: ok=false with a Chinese message.
	sshDial = func(user, password, addr string, timeout time.Duration) (sshClient, error) {
		return nil, fmt.Errorf("ssh: unable to authenticate, no supported methods remain")
	}
	res, err = s.SSHTest(context.Background(), SSHTestRequest{IP: "192.168.1.9"})
	if err != nil {
		t.Fatalf("auth failure must not take the error channel: %v", err)
	}
	if res.OK || !strings.Contains(res.Message, "认证失败") {
		t.Fatalf("auth failure message wrong: %+v", res)
	}
}

func TestSSHTestRequestValidation(t *testing.T) {
	s, _ := newSettingsTestService(t)

	if _, err := s.SSHTest(context.Background(), SSHTestRequest{IP: "  "}); !qmerr.IsCode(err, qmerr.CodeInvalidArgument) {
		t.Fatalf("empty ip must be invalid_argument, got %v", err)
	}

	// No stored credentials: a business failure, not an error.
	res, err := s.SSHTest(context.Background(), SSHTestRequest{IP: "1.2.3.4"})
	if err != nil {
		t.Fatalf("SSHTest without credentials: %v", err)
	}
	if res.OK || !strings.Contains(res.Message, "未配置") {
		t.Fatalf("missing credentials must answer ok=false 未配置, got %+v", res)
	}
}

type fakeSSHClient struct{}

func (fakeSSHClient) Close() error { return nil }
