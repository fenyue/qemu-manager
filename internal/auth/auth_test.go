package auth

import (
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestPBKDF2KnownVector(t *testing.T) {
	// PBKDF2-HMAC-SHA256 vectors generated with Python hashlib for the same
	// password/salt; the second case exercises the iteration XOR loop.
	cases := []struct {
		iter int
		want string
	}{
		{1, "120fb6cffcf8b32c43e7225256c4f837a86548c92ccc35480805987cb70be17b"},
		{2, "ae4d0c95af6b46d32d0adff928f06dd02a303f8ef3c251dfd6e2d85a95474c43"},
		{4096, "c5e478d59288c841aa530db6845c4c8d962893a001ce4e11a4963873aa98134a"},
	}
	for _, tc := range cases {
		got := hex.EncodeToString(pbkdf2SHA256([]byte("password"), []byte("salt"), tc.iter, 32))
		if got != tc.want {
			t.Fatalf("pbkdf2(%d) = %s, want %s", tc.iter, got, tc.want)
		}
	}
}

func TestEnsureDefaultCredentials(t *testing.T) {
	dir := t.TempDir()
	m := New(Options{StateDir: dir})
	res, err := m.EnsureInitialized("")
	if err != nil {
		t.Fatalf("ensure: %v", err)
	}
	if !res.Created || res.FromEnv || res.Username != DefaultUsername || res.InitialPasswordPath == "" {
		t.Fatalf("result = %+v", res)
	}
	data, err := os.ReadFile(res.InitialPasswordPath)
	if err != nil {
		t.Fatalf("read initial credentials: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != 2 || lines[0] != DefaultUsername || lines[1] != DefaultPassword {
		t.Fatalf("initial credentials = %q", string(data))
	}
	if !m.Verify(DefaultUsername, DefaultPassword) {
		t.Fatal("default credentials must verify")
	}
	if m.Verify(DefaultUsername, DefaultPassword+"x") {
		t.Fatal("wrong password verified")
	}
	if m.Verify("other", DefaultPassword) {
		t.Fatal("wrong username verified")
	}
	for _, path := range []string{m.PasswordPath(), res.InitialPasswordPath} {
		st, err := os.Stat(path)
		if err != nil {
			t.Fatalf("stat %s: %v", path, err)
		}
		if st.Mode().Perm() != 0o600 {
			t.Fatalf("%s mode = %o, want 600", path, st.Mode().Perm())
		}
	}
	// A second startup must load the existing file and not regenerate.
	again := New(Options{StateDir: dir})
	res2, err := again.EnsureInitialized("")
	if err != nil {
		t.Fatalf("ensure again: %v", err)
	}
	if res2.Created || res2.Username != DefaultUsername {
		t.Fatalf("existing auth file must not be recreated: %+v", res2)
	}
	if !again.Verify(DefaultUsername, DefaultPassword) {
		t.Fatal("loaded password must verify")
	}
}

func TestEnsureFromEnvRemovesInitialFile(t *testing.T) {
	dir := t.TempDir()
	initial := filepath.Join(dir, initialPasswordFile)
	if err := os.WriteFile(initial, []byte("stale\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	m := New(Options{StateDir: dir})
	res, err := m.EnsureInitialized("env-password-1")
	if err != nil {
		t.Fatalf("ensure: %v", err)
	}
	if !res.Created || !res.FromEnv || res.InitialPasswordPath != "" || res.Username != DefaultUsername {
		t.Fatalf("result = %+v", res)
	}
	if _, err := os.Stat(initial); !os.IsNotExist(err) {
		t.Fatalf("initial password file should be removed, err=%v", err)
	}
	if !m.Verify(DefaultUsername, "env-password-1") {
		t.Fatal("env password must verify")
	}
}

func TestSetPasswordAndSessionInvalidation(t *testing.T) {
	dir := t.TempDir()
	m := New(Options{StateDir: dir})
	if _, err := m.EnsureInitialized("old-password-1"); err != nil {
		t.Fatalf("ensure: %v", err)
	}
	// Multiple browsers log in independently; none must evict the others.
	tokenA, _ := m.NewSession()
	tokenB, _ := m.NewSession()
	if !m.Valid(tokenA) || !m.Valid(tokenB) {
		t.Fatal("both simultaneous sessions should be valid")
	}
	if err := m.SetPassword("new-password-2"); err != nil {
		t.Fatalf("set password: %v", err)
	}
	if m.Verify(DefaultUsername, "old-password-1") || !m.Verify(DefaultUsername, "new-password-2") {
		t.Fatal("password verification mismatch after SetPassword")
	}
	if m.Verify("other", "new-password-2") {
		t.Fatal("SetPassword must keep the username bound to the account")
	}
	if m.Valid(tokenA) || m.Valid(tokenB) {
		t.Fatal("SetPassword must invalidate every session")
	}
	if err := m.SetPassword(""); err == nil {
		t.Fatal("empty password must be rejected")
	}
	if err := m.SetPassword("x"); err != nil {
		t.Fatalf("single-character password should be accepted: %v", err)
	}
}

func TestLoadLegacyRecordDefaultsUsername(t *testing.T) {
	dir := t.TempDir()
	m := New(Options{StateDir: dir})
	if _, err := m.EnsureInitialized("legacy-password-1"); err != nil {
		t.Fatalf("ensure: %v", err)
	}
	path := filepath.Join(dir, authFileName)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	legacy := strings.Replace(string(data), `"username":"`+DefaultUsername+`",`, "", 1)
	if legacy == string(data) {
		t.Fatalf("username field missing from %s", data)
	}
	if err := os.WriteFile(path, []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	again := New(Options{StateDir: dir})
	if _, err := again.EnsureInitialized(""); err != nil {
		t.Fatalf("load legacy record: %v", err)
	}
	if !again.Verify(DefaultUsername, "legacy-password-1") {
		t.Fatal("legacy record must keep working under the default username")
	}
}

func TestSessionExpiry(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	m := New(Options{
		StateDir:   t.TempDir(),
		SessionTTL: 10 * time.Minute,
		Now:        func() time.Time { return now },
	})
	if _, err := m.EnsureInitialized("password-123"); err != nil {
		t.Fatalf("ensure: %v", err)
	}
	token, expiry := m.NewSession()
	if !expiry.Equal(now.Add(10 * time.Minute)) {
		t.Fatalf("expiry = %v", expiry)
	}
	if !m.Valid(token) {
		t.Fatal("fresh session must be valid")
	}
	now = now.Add(10*time.Minute + time.Second)
	if m.Valid(token) {
		t.Fatal("expired session must be invalid")
	}
	m.Delete(token)
	if m.Valid(token) {
		t.Fatal("deleted session must be invalid")
	}
}

func TestRateLimit(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	m := New(Options{StateDir: t.TempDir(), Now: func() time.Time { return now }})
	const ip = "192.168.1.9"
	for i := 0; i < maxFailures-1; i++ {
		m.Failure(ip)
		if _, locked := m.Locked(ip); locked {
			t.Fatalf("locked after %d failures", i+1)
		}
	}
	m.Failure(ip)
	retry, locked := m.Locked(ip)
	if !locked || retry <= 0 || retry > lockDuration {
		t.Fatalf("locked=%v retry=%v", locked, retry)
	}
	now = now.Add(lockDuration + time.Second)
	if _, locked := m.Locked(ip); locked {
		t.Fatal("lock should expire")
	}
	m.Failure(ip)
	m.Success(ip)
	m.Failure(ip)
	if retry, locked := m.Locked(ip); locked {
		t.Fatalf("success must reset the counter, locked=%v retry=%v", locked, retry)
	}
}

func TestLoadRejectsCorruptFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, authFileName)
	cases := []string{
		`{`,
		`{"version":2,"iterations":1,"salt":"","hash":""}`,
		`{"version":1,"iterations":1,"salt":"AAAA","hash":"AAAA"}`,
	}
	for _, body := range cases {
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		m := New(Options{StateDir: dir})
		if _, err := m.EnsureInitialized(""); err == nil {
			t.Fatalf("corrupt auth file %q must be rejected", body)
		}
	}
}
