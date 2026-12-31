package app

import (
	"bytes"
	"context"
	"crypto/ed25519"
	cryptorand "crypto/rand"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"qemu-manager/internal/config"
	"qemu-manager/internal/qmerr"
)

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func newSettingsTestService(t *testing.T) (*Service, string) {
	t.Helper()
	dir := t.TempDir()
	log := discardLogger()
	s := &Service{
		cfg:      config.Config{StateDir: dir},
		settings: newSettingsStore(dir, log),
		log:      log,
		started:  time.Now(),
		now:      time.Now,
	}
	return s, dir
}

func strPtr(s string) *string { return &s }

func containsChinese(s string) bool {
	for _, r := range s {
		if r >= 0x4e00 && r <= 0x9fff {
			return true
		}
	}
	return false
}

func assertNoCredentialKeys(t *testing.T, payload []byte) {
	t.Helper()
	for _, forbidden := range []string{`"password":`, `"private_key":`, `"passphrase":`} {
		if strings.Contains(string(payload), forbidden) {
			t.Fatalf("payload must never contain %s: %s", forbidden, payload)
		}
	}
}

func isHex16(s string) bool {
	if len(s) != 2*sshHostIDBytes {
		return false
	}
	for _, r := range s {
		if !strings.ContainsRune("0123456789abcdef", r) {
			return false
		}
	}
	return true
}

func generateTestPrivateKey(t *testing.T, passphrase string) string {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(cryptorand.Reader)
	if err != nil {
		t.Fatalf("generate ed25519 key: %v", err)
	}
	var block *pem.Block
	if passphrase == "" {
		block, err = ssh.MarshalPrivateKey(priv, "test-key")
	} else {
		block, err = ssh.MarshalPrivateKeyWithPassphrase(priv, "test-key", []byte(passphrase))
	}
	if err != nil {
		t.Fatalf("marshal private key: %v", err)
	}
	return string(pem.EncodeToMemory(block))
}

func TestSettingsDefaultsOnMissingFile(t *testing.T) {
	s, dir := newSettingsTestService(t)

	view := s.Settings()
	if view.SSHHosts == nil || len(view.SSHHosts) != 0 {
		t.Fatalf("ssh_hosts must default to an empty list, got %v", view.SSHHosts)
	}
	payload, err := json.Marshal(view)
	if err != nil {
		t.Fatalf("marshal view: %v", err)
	}
	if string(payload) != `{"ssh_hosts":[]}` {
		t.Fatalf("empty view JSON = %s, want {\"ssh_hosts\":[]}", payload)
	}
	assertNoCredentialKeys(t, payload)
	for _, name := range []string{settingsFileName, settingsKeyFileName} {
		if _, err := os.Stat(filepath.Join(dir, name)); !os.IsNotExist(err) {
			t.Fatalf("a plain read must not create %s (stat err=%v)", name, err)
		}
	}
}

func TestSettingsSchemaV2PersistsEncryptedCredentials0600(t *testing.T) {
	s, dir := newSettingsTestService(t)
	keyPEM := generateTestPrivateKey(t, "")

	view, err := s.SetSettings(SettingsRequest{SSHHosts: []SSHHostRequest{
		{IP: "192.168.1.9", Port: 2222, User: "root", Auth: "password", Password: strPtr("v3ryS3cret-pw")},
		{IP: "192.168.1.10", User: "admin", Auth: "key", PrivateKey: strPtr(keyPEM), Passphrase: strPtr("pp-secret")},
	}})
	if err != nil {
		t.Fatalf("SetSettings: %v", err)
	}
	if len(view.SSHHosts) != 2 {
		t.Fatalf("view hosts = %d, want 2", len(view.SSHHosts))
	}
	first, second := view.SSHHosts[0], view.SSHHosts[1]
	if !isHex16(first.ID) || !isHex16(second.ID) || first.ID == second.ID {
		t.Fatalf("generated ids must be distinct 16-char hex, got %q %q", first.ID, second.ID)
	}
	if first.IP != "192.168.1.9" || first.Port != 2222 || first.User != "root" || first.Auth != "password" {
		t.Fatalf("first host view mismatch: %+v", first)
	}
	if !first.PasswordSet || first.PrivateKeySet || first.PassphraseSet {
		t.Fatalf("first host credential flags wrong: %+v", first)
	}
	if second.IP != "192.168.1.10" || second.Port != defaultSSHPort || second.User != "admin" || second.Auth != "key" {
		t.Fatalf("second host view mismatch: %+v", second)
	}
	if second.PasswordSet || !second.PrivateKeySet || !second.PassphraseSet {
		t.Fatalf("second host credential flags wrong: %+v", second)
	}

	// The API view carries no plaintext and no raw credential keys.
	payload, err := json.Marshal(view)
	if err != nil {
		t.Fatalf("marshal view: %v", err)
	}
	assertNoCredentialKeys(t, payload)
	for _, leaked := range []string{"v3ryS3cret-pw", "BEGIN OPENSSH PRIVATE KEY", "pp-secret"} {
		if strings.Contains(string(payload), leaked) {
			t.Fatalf("view leaked %q: %s", leaked, payload)
		}
	}

	// settings.json is schema v2, 0600, and holds only *_enc ciphertexts.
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
	text := string(data)
	for _, want := range []string{`"version": 2`, `"ssh_hosts"`, `"password_enc"`, `"private_key_enc"`, `"passphrase_enc"`} {
		if !strings.Contains(text, want) {
			t.Fatalf("settings.json missing %s: %s", want, text)
		}
	}
	for _, leaked := range []string{"v3ryS3cret-pw", "BEGIN OPENSSH PRIVATE KEY", "pp-secret"} {
		if strings.Contains(text, leaked) {
			t.Fatalf("settings.json leaked plaintext %q: %s", leaked, text)
		}
	}

	// The key file is a 32-byte 0600 file next to settings.json.
	keyPath := filepath.Join(dir, settingsKeyFileName)
	keyInfo, err := os.Stat(keyPath)
	if err != nil {
		t.Fatalf("stat settings.key: %v", err)
	}
	if keyInfo.Mode().Perm() != 0o600 {
		t.Fatalf("settings.key mode must be 0600, got %o", keyInfo.Mode().Perm())
	}
	keyData, err := os.ReadFile(keyPath)
	if err != nil {
		t.Fatalf("read settings.key: %v", err)
	}
	if len(keyData) != settingsKeySize {
		t.Fatalf("settings.key size = %d, want %d", len(keyData), settingsKeySize)
	}

	// Stored ciphertexts decrypt back to the original values.
	loaded := s.settings.Load()
	if loaded.Version != settingsSchemaVersion || len(loaded.SSHHosts) != 2 {
		t.Fatalf("loaded settings wrong: %+v", loaded)
	}
	if pw, err := s.settings.box.Decrypt(loaded.SSHHosts[0].PasswordEnc); err != nil || pw != "v3ryS3cret-pw" {
		t.Fatalf("stored password decrypt = %q err=%v", pw, err)
	}
	if pk, err := s.settings.box.Decrypt(loaded.SSHHosts[1].PrivateKeyEnc); err != nil || pk != keyPEM {
		t.Fatalf("stored private key decrypt mismatch (err=%v)", err)
	}
	if pp, err := s.settings.box.Decrypt(loaded.SSHHosts[1].PassphraseEnc); err != nil || pp != "pp-secret" {
		t.Fatalf("stored passphrase decrypt = %q err=%v", pp, err)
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
}

func TestSSHHostCRUDThreeState(t *testing.T) {
	s, _ := newSettingsTestService(t)
	putOne := func(id string, password *string, user, auth string) (SettingsView, error) {
		return s.SetSettings(SettingsRequest{SSHHosts: []SSHHostRequest{{
			ID:       id,
			IP:       "192.168.1.9",
			Port:     2222,
			User:     user,
			Auth:     auth,
			Password: password,
		}}})
	}

	view, err := putOne("", strPtr("first-secret"), "root", "password")
	if err != nil {
		t.Fatalf("create host: %v", err)
	}
	id := view.SSHHosts[0].ID
	if !isHex16(id) {
		t.Fatalf("new host id = %q, want 16-char hex", id)
	}
	if !view.SSHHosts[0].PasswordSet {
		t.Fatal("non-empty password must set password_set=true")
	}
	decryptStored := func() string {
		t.Helper()
		loaded := s.settings.Load()
		if len(loaded.SSHHosts) != 1 {
			t.Fatalf("stored host count = %d, want 1", len(loaded.SSHHosts))
		}
		plain, err := s.settings.box.Decrypt(loaded.SSHHosts[0].PasswordEnc)
		if err != nil {
			t.Fatalf("decrypt stored password: %v", err)
		}
		return plain
	}

	// Absent credential = keep the stored ciphertext/value.
	view, err = putOne(id, nil, "root", "password")
	if err != nil {
		t.Fatalf("keep password: %v", err)
	}
	if !view.SSHHosts[0].PasswordSet {
		t.Fatal("absent password field must keep password_set=true")
	}
	if got := decryptStored(); got != "first-secret" {
		t.Fatalf("kept password = %q, want first-secret", got)
	}

	// Empty string = clear.
	view, err = putOne(id, strPtr(""), "root", "password")
	if err != nil {
		t.Fatalf("clear password: %v", err)
	}
	if view.SSHHosts[0].PasswordSet {
		t.Fatal("empty password must clear password_set")
	}
	if got := s.settings.Load().SSHHosts[0].PasswordEnc; got != "" {
		t.Fatalf("cleared password ciphertext must be empty, got %q", got)
	}

	// Non-empty = set (new value replaces the cleared one).
	view, err = putOne(id, strPtr("second-secret"), "root", "password")
	if err != nil {
		t.Fatalf("set password again: %v", err)
	}
	if !view.SSHHosts[0].PasswordSet {
		t.Fatal("non-empty password must set password_set=true again")
	}
	if got := decryptStored(); got != "second-secret" {
		t.Fatalf("re-set password = %q, want second-secret", got)
	}

	// Adding a second host keeps the first (order preserved).
	view, err = s.SetSettings(SettingsRequest{SSHHosts: []SSHHostRequest{
		{ID: id, IP: "192.168.1.9", Port: 2222, User: "root", Auth: "password"},
		{IP: "192.168.1.10", Port: 22, User: "admin", Auth: "key"},
	}})
	if err != nil {
		t.Fatalf("add second host: %v", err)
	}
	if len(view.SSHHosts) != 2 || view.SSHHosts[0].ID != id {
		t.Fatalf("expected 2 hosts with first id %q, got %+v", id, view.SSHHosts)
	}
	secondID := view.SSHHosts[1].ID
	if !isHex16(secondID) || secondID == id {
		t.Fatalf("second host id = %q, want distinct 16-char hex", secondID)
	}

	// Omitting a stored host from the PUT list deletes it (full replacement).
	view, err = s.SetSettings(SettingsRequest{SSHHosts: []SSHHostRequest{
		{ID: secondID, IP: "192.168.1.10", Port: 0, User: "admin", Auth: "key"},
	}})
	if err != nil {
		t.Fatalf("replace with second only: %v", err)
	}
	if len(view.SSHHosts) != 1 || view.SSHHosts[0].ID != secondID {
		t.Fatalf("deleted host must be gone, got %+v", view.SSHHosts)
	}
	if got := s.settings.Load(); len(got.SSHHosts) != 1 || got.SSHHosts[0].ID != secondID {
		t.Fatalf("stored list must contain only %q: %+v", secondID, got.SSHHosts)
	}

	// Unknown id = new host with a server-generated id (not the unknown one).
	view, err = putOne("unknown-id", nil, "root", "password")
	if err != nil {
		t.Fatalf("unknown id as new: %v", err)
	}
	if got := view.SSHHosts[0].ID; got == "unknown-id" || !isHex16(got) {
		t.Fatalf("unknown id must be replaced by a generated id, got %q", got)
	}
	newID := view.SSHHosts[0].ID

	// Duplicate ids in one PUT are rejected.
	_, err = s.SetSettings(SettingsRequest{SSHHosts: []SSHHostRequest{
		{ID: newID, IP: "192.168.1.9", Auth: "password"},
		{ID: newID, IP: "192.168.1.10", Auth: "password"},
	}})
	if err == nil || !qmerr.IsCode(err, qmerr.CodeInvalidArgument) || !strings.Contains(err.Error(), "重复") {
		t.Fatalf("duplicate id must be invalid_argument with Chinese message, got %v", err)
	}

	// Empty list clears every host; the view keeps an empty (non-nil) array.
	view, err = s.SetSettings(SettingsRequest{SSHHosts: []SSHHostRequest{}})
	if err != nil {
		t.Fatalf("clear hosts: %v", err)
	}
	if view.SSHHosts == nil || len(view.SSHHosts) != 0 {
		t.Fatalf("cleared view must have empty ssh_hosts, got %#v", view.SSHHosts)
	}
	payload, err := json.Marshal(s.Settings())
	if err != nil {
		t.Fatalf("marshal cleared view: %v", err)
	}
	if string(payload) != `{"ssh_hosts":[]}` {
		t.Fatalf("cleared view JSON = %s", payload)
	}
}

func TestSSHHostValidation(t *testing.T) {
	s, _ := newSettingsTestService(t)
	cases := []struct {
		name string
		req  SSHHostRequest
		want string
	}{
		{"empty-ip", SSHHostRequest{IP: "", Auth: "password"}, "IP"},
		{"blank-ip", SSHHostRequest{IP: "   ", Auth: "password"}, "IP"},
		{"bad-ip", SSHHostRequest{IP: "999.1.1.1", Auth: "password"}, "IP"},
		{"hostname-ip", SSHHostRequest{IP: "host.local", Auth: "password"}, "IP"},
		{"negative-port", SSHHostRequest{IP: "192.168.1.9", Port: -1, Auth: "password"}, "端口"},
		{"large-port", SSHHostRequest{IP: "192.168.1.9", Port: 70000, Auth: "password"}, "端口"},
		{"empty-auth", SSHHostRequest{IP: "192.168.1.9"}, "认证方式"},
		{"bad-auth", SSHHostRequest{IP: "192.168.1.9", Auth: "token"}, "认证方式"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := s.SetSettings(SettingsRequest{SSHHosts: []SSHHostRequest{tc.req}})
			if err == nil {
				t.Fatalf("%s must be rejected", tc.name)
			}
			if !qmerr.IsCode(err, qmerr.CodeInvalidArgument) {
				t.Fatalf("%s must map to invalid_argument, got %v", tc.name, err)
			}
			qe := qmerr.From(err)
			if qe.HTTPStatus != 400 {
				t.Fatalf("%s HTTP status = %d, want 400", tc.name, qe.HTTPStatus)
			}
			if !containsChinese(qe.Message) || !strings.Contains(qe.Message, tc.want) {
				t.Fatalf("%s message %q must be Chinese and contain %q", tc.name, qe.Message, tc.want)
			}
		})
	}

	// A rejected validation must not create the encryption key as a side effect.
	fresh, freshDir := newSettingsTestService(t)
	if _, err := fresh.SetSettings(SettingsRequest{SSHHosts: []SSHHostRequest{{IP: "bad", Auth: "password"}}}); err == nil {
		t.Fatal("invalid IP must be rejected")
	}
	if _, err := os.Stat(filepath.Join(freshDir, settingsKeyFileName)); !os.IsNotExist(err) {
		t.Fatalf("rejected request must not create settings.key (stat err=%v)", err)
	}

	// Accepted forms: port 0 -> 22, port 1, port 65535, IPv6, empty user/credentials.
	valid := []struct {
		name     string
		req      SSHHostRequest
		wantIP   string
		wantPort int
		wantAuth string
		wantPass bool
	}{
		{"default-port", SSHHostRequest{IP: "192.168.1.9", Port: 0, Auth: "password"}, "192.168.1.9", 22, "password", false},
		{"port-1", SSHHostRequest{IP: "192.168.1.9", Port: 1, Auth: "password", Password: strPtr("x")}, "192.168.1.9", 1, "password", true},
		{"port-65535", SSHHostRequest{IP: "192.168.1.9", Port: 65535, Auth: "key"}, "192.168.1.9", 65535, "key", false},
		{"ipv6", SSHHostRequest{IP: "::1", Port: 22, User: "root", Auth: "password"}, "::1", 22, "password", false},
	}
	for _, tc := range valid {
		t.Run(tc.name, func(t *testing.T) {
			view, err := s.SetSettings(SettingsRequest{SSHHosts: []SSHHostRequest{tc.req}})
			if err != nil {
				t.Fatalf("%s must be accepted: %v", tc.name, err)
			}
			if len(view.SSHHosts) != 1 {
				t.Fatalf("%s host count = %d", tc.name, len(view.SSHHosts))
			}
			got := view.SSHHosts[0]
			if got.IP != tc.wantIP || got.Port != tc.wantPort || got.Auth != tc.wantAuth || got.PasswordSet != tc.wantPass {
				t.Fatalf("%s host = %+v", tc.name, got)
			}
		})
	}
}

func TestSSHHostV1Migration(t *testing.T) {
	dir := t.TempDir()
	v1 := `{"scan":{"enabled":true,"cidrs":["192.168.1.0/24"]},"ssh":{"port":2222,"user":"root","password":"old-plain-password"}}`
	path := filepath.Join(dir, settingsFileName)
	if err := os.WriteFile(path, []byte(v1), 0o600); err != nil {
		t.Fatalf("write v1 settings.json: %v", err)
	}
	var logs bytes.Buffer
	store := newSettingsStore(dir, slog.New(slog.NewTextHandler(&logs, nil)))

	got := store.Load()
	if got.Version != settingsSchemaVersion || got.SSHHosts == nil || len(got.SSHHosts) != 0 {
		t.Fatalf("v1 migration must yield empty v2 settings, got %+v", got)
	}
	if !strings.Contains(logs.String(), "settings.json") || !strings.Contains(logs.String(), "v1") {
		t.Fatalf("v1 migration must log a warning mentioning settings.json/v1, got %q", logs.String())
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read settings.json after load: %v", err)
	}
	if string(after) != v1 {
		t.Fatalf("Load must not rewrite the v1 file before the next save: %s", after)
	}
	st, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat settings.json: %v", err)
	}
	if st.Mode().Perm() != 0o600 {
		t.Fatalf("v1 settings.json mode changed to %o", st.Mode().Perm())
	}

	// The next save writes schema v2 and drops every legacy field/credential.
	svc := &Service{cfg: config.Config{StateDir: dir}, settings: store, log: discardLogger()}
	if _, err := svc.SetSettings(SettingsRequest{SSHHosts: []SSHHostRequest{{
		IP: "192.168.1.9", Port: 22, User: "root", Auth: "password", Password: strPtr("brand-new-password"),
	}}}); err != nil {
		t.Fatalf("save after v1 migration: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read migrated settings.json: %v", err)
	}
	text := string(data)
	if !strings.Contains(text, `"version": 2`) || !strings.Contains(text, `"password_enc"`) {
		t.Fatalf("migrated file must be v2 with encrypted credential: %s", text)
	}
	for _, legacy := range []string{"old-plain-password", "brand-new-password", `"scan"`, `"ssh":`} {
		if strings.Contains(text, legacy) {
			t.Fatalf("migrated file still contains legacy/plaintext %q: %s", legacy, text)
		}
	}
}

func TestSSHHostCorruptFileDefaults(t *testing.T) {
	cases := []struct {
		name    string
		content string
		wantLog string
	}{
		{"corrupt-json", `{"version":2,"ssh_hosts":[`, "损坏"},
		{"invalid-host", `{"version":2,"ssh_hosts":[{"id":"h1","ip":"not-an-ip","port":22,"auth":"password"}]}`, "无效"},
		{"unsupported-version", `{"version":99,"ssh_hosts":[]}`, "版本"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, settingsFileName)
			if err := os.WriteFile(path, []byte(tc.content), 0o600); err != nil {
				t.Fatalf("write settings.json: %v", err)
			}
			var logs bytes.Buffer
			store := newSettingsStore(dir, slog.New(slog.NewTextHandler(&logs, nil)))
			got := store.Load()
			if got.Version != settingsSchemaVersion || got.SSHHosts == nil || len(got.SSHHosts) != 0 {
				t.Fatalf("broken file must fall back to defaults, got %+v", got)
			}
			if !strings.Contains(logs.String(), "settings.json") || !strings.Contains(logs.String(), tc.wantLog) {
				t.Fatalf("fallback warning missing %q: %q", tc.wantLog, logs.String())
			}
			after, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("read settings.json: %v", err)
			}
			if string(after) != tc.content {
				t.Fatalf("Load must not overwrite the broken file: %s", after)
			}
			// The next save overwrites it with a valid v2 file (0600).
			if err := store.Save(Settings{SSHHosts: []SSHHost{{ID: "h1", IP: "192.168.1.9", Port: 22, Auth: "password"}}}); err != nil {
				t.Fatalf("Save after fallback: %v", err)
			}
			st, err := os.Stat(path)
			if err != nil {
				t.Fatalf("stat settings.json: %v", err)
			}
			if st.Mode().Perm() != 0o600 {
				t.Fatalf("rewritten settings.json mode = %o", st.Mode().Perm())
			}
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("read rewritten settings.json: %v", err)
			}
			if !strings.Contains(string(data), `"version": 2`) || !strings.Contains(string(data), `"id": "h1"`) {
				t.Fatalf("rewritten settings.json not v2: %s", data)
			}
		})
	}
}

// Concurrent PUTs must serialise the Load→Save read-modify-write: one writer
// sets a fresh password while the other omits the password (keep semantics).
// Without the mutex the keep writer can overwrite the new ciphertext with the
// old one (lost update). Every round must end with the round's secret stored.
func TestSettingsConcurrentPutNoLostUpdate(t *testing.T) {
	s, _ := newSettingsTestService(t)
	view, err := s.SetSettings(SettingsRequest{SSHHosts: []SSHHostRequest{{
		IP: "192.168.1.9", Port: 2222, User: "root", Auth: "password", Password: strPtr("old-secret"),
	}}})
	if err != nil {
		t.Fatalf("preset host: %v", err)
	}
	id := view.SSHHosts[0].ID
	const rounds = 25
	for round := 1; round <= rounds; round++ {
		secret := fmt.Sprintf("round-secret-%d", round)
		pwd := secret
		errCh := make(chan error, 2)
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			if _, err := s.SetSettings(SettingsRequest{SSHHosts: []SSHHostRequest{{
				ID: id, IP: "192.168.1.9", Port: 2222, User: "root", Auth: "password", Password: &pwd,
			}}}); err != nil {
				errCh <- fmt.Errorf("password writer: %w", err)
			}
		}()
		go func() {
			defer wg.Done()
			if _, err := s.SetSettings(SettingsRequest{SSHHosts: []SSHHostRequest{{
				ID: id, IP: "192.168.1.9", Port: 2222, User: "root", Auth: "password",
			}}}); err != nil {
				errCh <- fmt.Errorf("keep writer: %w", err)
			}
		}()
		wg.Wait()
		close(errCh)
		for err := range errCh {
			t.Fatalf("round %d: %v", round, err)
		}
		stored := s.settings.Load()
		if len(stored.SSHHosts) != 1 {
			t.Fatalf("round %d: stored hosts = %d", round, len(stored.SSHHosts))
		}
		got, err := s.settings.box.Decrypt(stored.SSHHosts[0].PasswordEnc)
		if err != nil {
			t.Fatalf("round %d: decrypt: %v", round, err)
		}
		if got != secret {
			t.Fatalf("round %d: lost password update: stored %q, want %q", round, got, secret)
		}
	}
	final := s.Settings()
	if len(final.SSHHosts) != 1 || !final.SSHHosts[0].PasswordSet {
		t.Fatalf("final view must report password_set=true: %+v", final)
	}
}

func TestSSHHostTestStoredCredentialsAndFallback(t *testing.T) {
	s, _ := newSettingsTestService(t)
	view, err := s.SetSettings(SettingsRequest{SSHHosts: []SSHHostRequest{{
		IP: "127.0.0.1", Port: 65001, User: "root", Auth: "password", Password: strPtr("stored-pw"),
	}}})
	if err != nil {
		t.Fatalf("store host: %v", err)
	}
	id := view.SSHHosts[0].ID

	origDial := sshDial
	defer func() { sshDial = origDial }()
	var targets []sshDialTarget
	sshDial = func(t sshDialTarget) (sshClient, error) {
		targets = append(targets, t)
		return fakeSSHClient{}, nil
	}

	// host_id alone: stored IP/port/user/decrypted password are used.
	res, err := s.SSHTest(context.Background(), SSHTestRequest{HostID: id})
	if err != nil || !res.OK {
		t.Fatalf("SSHTest with host_id: res=%+v err=%v", res, err)
	}
	if len(targets) != 1 {
		t.Fatalf("dial calls = %d, want 1", len(targets))
	}
	last := targets[0]
	if last.Addr != "127.0.0.1:65001" || last.User != "root" || last.Timeout != sshTestTimeout {
		t.Fatalf("stored target wrong: %+v", last)
	}
	if last.Credential.Auth != sshAuthPassword || last.Credential.Password != "stored-pw" || len(last.Methods) != 1 {
		t.Fatalf("stored credential wrong: %+v methods=%d", last.Credential, len(last.Methods))
	}
	if !strings.Contains(res.Message, "连接成功") || !containsChinese(res.Message) {
		t.Fatalf("success message wrong: %q", res.Message)
	}

	// Explicit fields override the stored host fields.
	res, err = s.SSHTest(context.Background(), SSHTestRequest{
		HostID: id, IP: "10.0.0.5", Port: 2200, User: "override", Password: "override-pw",
	})
	if err != nil || !res.OK {
		t.Fatalf("SSHTest override: res=%+v err=%v", res, err)
	}
	last = targets[len(targets)-1]
	if last.Addr != "10.0.0.5:2200" || last.User != "override" || last.Credential.Password != "override-pw" {
		t.Fatalf("override target wrong: %+v", last)
	}

	// Temporary values without host_id; absent port defaults to 22.
	res, err = s.SSHTest(context.Background(), SSHTestRequest{
		IP: "10.0.0.2", User: "admin", Auth: "password", Password: "explicit",
	})
	if err != nil || !res.OK {
		t.Fatalf("SSHTest temp: res=%+v err=%v", res, err)
	}
	last = targets[len(targets)-1]
	if last.Addr != "10.0.0.2:22" || last.User != "admin" || last.Credential.Password != "explicit" || len(last.Methods) != 1 {
		t.Fatalf("temp target wrong: %+v", last)
	}

	// A nearer caller deadline shrinks the dial timeout.
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if _, err := s.SSHTest(ctx, SSHTestRequest{IP: "10.0.0.9", User: "u", Auth: "password", Password: "p"}); err != nil {
		t.Fatalf("SSHTest with deadline: %v", err)
	}
	last = targets[len(targets)-1]
	if last.Timeout <= 0 || last.Timeout > 100*time.Millisecond {
		t.Fatalf("deadline timeout = %s, want <= 100ms", last.Timeout)
	}
}

func TestSSHHostTestKeyAuthAndParse(t *testing.T) {
	s, _ := newSettingsTestService(t)
	plainKey := generateTestPrivateKey(t, "")
	encKey := generateTestPrivateKey(t, "key-pass")

	origDial := sshDial
	defer func() { sshDial = origDial }()
	var targets []sshDialTarget
	sshDial = func(t sshDialTarget) (sshClient, error) {
		targets = append(targets, t)
		return fakeSSHClient{}, nil
	}

	// Plaintext private key (key auth).
	res, err := s.SSHTest(context.Background(), SSHTestRequest{
		IP: "10.0.0.2", Port: 2200, User: "admin", Auth: "key", PrivateKey: plainKey,
	})
	if err != nil || !res.OK {
		t.Fatalf("plain key SSHTest: res=%+v err=%v", res, err)
	}
	last := targets[len(targets)-1]
	if last.Credential.Auth != sshAuthKey || last.Credential.PrivateKey != plainKey || len(last.Methods) != 1 {
		t.Fatalf("plain key target wrong: %+v methods=%d", last.Credential, len(last.Methods))
	}

	// Encrypted key with the right passphrase.
	res, err = s.SSHTest(context.Background(), SSHTestRequest{
		IP: "10.0.0.2", Port: 2200, User: "admin", Auth: "key", PrivateKey: encKey, Passphrase: "key-pass",
	})
	if err != nil || !res.OK {
		t.Fatalf("encrypted key SSHTest: res=%+v err=%v", res, err)
	}
	if len(targets) != 2 || len(targets[1].Methods) != 1 {
		t.Fatalf("encrypted key must yield one auth method, calls=%d", len(targets))
	}

	dialCalls := len(targets)
	failCases := []struct {
		name string
		req  SSHTestRequest
	}{
		{"wrong-passphrase", SSHTestRequest{IP: "10.0.0.2", User: "admin", Auth: "key", PrivateKey: encKey, Passphrase: "wrong"}},
		{"missing-passphrase", SSHTestRequest{IP: "10.0.0.2", User: "admin", Auth: "key", PrivateKey: encKey}},
		{"invalid-key", SSHTestRequest{IP: "10.0.0.2", User: "admin", Auth: "key", PrivateKey: "not-a-private-key"}},
	}
	for _, tc := range failCases {
		res, err := s.SSHTest(context.Background(), tc.req)
		if err != nil {
			t.Fatalf("%s must be a business result, got error %v", tc.name, err)
		}
		if res.OK || !strings.Contains(res.Message, "私钥") || !containsChinese(res.Message) {
			t.Fatalf("%s result wrong: %+v", tc.name, res)
		}
	}
	if len(targets) != dialCalls {
		t.Fatalf("key parse failures must not dial: before=%d after=%d", dialCalls, len(targets))
	}

	// Stored key host: private key and passphrase are decrypted from disk.
	view, err := s.SetSettings(SettingsRequest{SSHHosts: []SSHHostRequest{{
		IP: "192.168.1.10", Port: 22, User: "admin", Auth: "key", PrivateKey: strPtr(encKey), Passphrase: strPtr("key-pass"),
	}}})
	if err != nil {
		t.Fatalf("store key host: %v", err)
	}
	res, err = s.SSHTest(context.Background(), SSHTestRequest{HostID: view.SSHHosts[0].ID})
	if err != nil || !res.OK {
		t.Fatalf("stored key SSHTest: res=%+v err=%v", res, err)
	}
	last = targets[len(targets)-1]
	if last.Credential.PrivateKey != encKey || last.Credential.Passphrase != "key-pass" || len(last.Methods) != 1 {
		t.Fatalf("stored key credential wrong (methods=%d)", len(last.Methods))
	}
}

func TestSSHHostTestEmptyCredentialsStillDials(t *testing.T) {
	s, _ := newSettingsTestService(t)
	view, err := s.SetSettings(SettingsRequest{SSHHosts: []SSHHostRequest{{
		IP: "127.0.0.1", Port: 65001, User: "root", Auth: "password",
	}}})
	if err != nil {
		t.Fatalf("store host: %v", err)
	}
	id := view.SSHHosts[0].ID
	if view.SSHHosts[0].PasswordSet {
		t.Fatal("empty credential host must report password_set=false")
	}

	origDial := sshDial
	defer func() { sshDial = origDial }()
	called := 0
	var last sshDialTarget
	sshDial = func(t sshDialTarget) (sshClient, error) {
		called++
		last = t
		return nil, errors.New("dial tcp 127.0.0.1:65001: connect: connection refused")
	}
	res, err := s.SSHTest(context.Background(), SSHTestRequest{HostID: id})
	if err != nil {
		t.Fatalf("empty credential test must not take error channel: %v", err)
	}
	if res.OK || !containsChinese(res.Message) || !strings.Contains(res.Message, "连接被拒绝") {
		t.Fatalf("empty credential failure message wrong: %+v", res)
	}
	if called != 1 {
		t.Fatalf("empty credential must still dial, calls=%d", called)
	}
	if len(last.Methods) != 0 || last.Credential.Password != "" || last.Addr != "127.0.0.1:65001" {
		t.Fatalf("empty credential dial target wrong: %+v methods=%d", last, len(last.Methods))
	}

	// Authentication failure (including no methods attempted) maps to Chinese.
	sshDial = func(t sshDialTarget) (sshClient, error) {
		called++
		return nil, errors.New("ssh: handshake failed: ssh: unable to authenticate, attempted methods [none], no supported methods remain")
	}
	res, err = s.SSHTest(context.Background(), SSHTestRequest{IP: "127.0.0.1", Port: 65001, User: "root", Auth: "password"})
	if err != nil {
		t.Fatalf("auth failure must not take error channel: %v", err)
	}
	if res.OK || !strings.Contains(res.Message, "认证失败") || !containsChinese(res.Message) {
		t.Fatalf("auth failure message wrong: %+v", res)
	}
}

func TestSSHHostTestDecryptFailureTreatedAsNoCredential(t *testing.T) {
	dir := t.TempDir()
	var logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, nil))
	s := &Service{
		cfg:      config.Config{StateDir: dir},
		settings: newSettingsStore(dir, log),
		log:      log,
		started:  time.Now(),
		now:      time.Now,
	}
	view, err := s.SetSettings(SettingsRequest{SSHHosts: []SSHHostRequest{{
		IP: "127.0.0.1", Port: 65001, User: "root", Auth: "password", Password: strPtr("stored-secret"),
	}}})
	if err != nil {
		t.Fatalf("store host: %v", err)
	}
	id := view.SSHHosts[0].ID
	// Losing the key file makes the stored ciphertext undecryptable once the
	// process restarts (a fresh store has no cached key in memory).
	if err := os.Remove(filepath.Join(dir, settingsKeyFileName)); err != nil {
		t.Fatalf("remove settings.key: %v", err)
	}
	restarted := &Service{
		cfg:      config.Config{StateDir: dir},
		settings: newSettingsStore(dir, log),
		log:      log,
		started:  time.Now(),
		now:      time.Now,
	}

	origDial := sshDial
	defer func() { sshDial = origDial }()
	called := 0
	var last sshDialTarget
	sshDial = func(t sshDialTarget) (sshClient, error) {
		called++
		last = t
		return nil, errors.New("dial tcp 127.0.0.1:65001: connect: connection refused")
	}
	res, err := restarted.SSHTest(context.Background(), SSHTestRequest{HostID: id})
	if err != nil {
		t.Fatalf("decrypt failure must not take error channel: %v", err)
	}
	if res.OK || !containsChinese(res.Message) {
		t.Fatalf("decrypt failure result wrong: %+v", res)
	}
	if called != 1 || len(last.Methods) != 0 || last.Credential.Password != "" {
		t.Fatalf("decrypt failure must be treated as no credential: called=%d methods=%d cred=%+v",
			called, len(last.Methods), last.Credential)
	}
	if !strings.Contains(logs.String(), "解密失败") {
		t.Fatalf("decrypt failure must log a Chinese warning, got %q", logs.String())
	}
}

func TestSSHHostTestRequestValidation(t *testing.T) {
	s, _ := newSettingsTestService(t)
	origDial := sshDial
	defer func() { sshDial = origDial }()
	dialed := 0
	sshDial = func(t sshDialTarget) (sshClient, error) {
		dialed++
		return fakeSSHClient{}, nil
	}

	cases := []struct {
		name       string
		req        SSHTestRequest
		wantCode   string
		wantStatus int
		wantMsg    string
	}{
		{"blank-ip", SSHTestRequest{IP: "  "}, qmerr.CodeInvalidArgument, 400, "IP"},
		{"negative-port", SSHTestRequest{IP: "1.2.3.4", Port: -1, User: "u", Auth: "password"}, qmerr.CodeInvalidArgument, 400, "端口"},
		{"large-port", SSHTestRequest{IP: "1.2.3.4", Port: 70000, User: "u", Auth: "password"}, qmerr.CodeInvalidArgument, 400, "端口"},
		{"bad-auth", SSHTestRequest{IP: "1.2.3.4", User: "u", Auth: "token"}, qmerr.CodeInvalidArgument, 400, "认证方式"},
		{"unknown-host", SSHTestRequest{HostID: "missing-host"}, qmerr.CodeNotFound, 404, "不存在"},
	}
	for _, tc := range cases {
		_, err := s.SSHTest(context.Background(), tc.req)
		if err == nil {
			t.Fatalf("%s must be rejected", tc.name)
		}
		if !qmerr.IsCode(err, tc.wantCode) {
			t.Fatalf("%s code = %v, want %s", tc.name, err, tc.wantCode)
		}
		qe := qmerr.From(err)
		if qe.HTTPStatus != tc.wantStatus {
			t.Fatalf("%s status = %d, want %d", tc.name, qe.HTTPStatus, tc.wantStatus)
		}
		if !containsChinese(qe.Message) || !strings.Contains(qe.Message, tc.wantMsg) {
			t.Fatalf("%s message %q must be Chinese and contain %q", tc.name, qe.Message, tc.wantMsg)
		}
	}
	if dialed != 0 {
		t.Fatalf("validation failures must not dial, calls=%d", dialed)
	}
}

// A server that accepts the TCP connection but never sends an SSH banner must
// not hang the probe: the handshake timeout has to cover the banner exchange,
// not just the TCP connect.
func TestSSHTestHandshakeTimeoutCovered(t *testing.T) {
	s, _ := newSettingsTestService(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	done := make(chan struct{})
	t.Cleanup(func() {
		close(done)
		_ = ln.Close()
	})
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer func() { _ = c.Close() }()
				<-done
			}(conn)
		}
	}()
	port := ln.Addr().(*net.TCPAddr).Port
	ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer cancel()
	type probeResult struct {
		res SSHTestResult
		err error
	}
	start := time.Now()
	ch := make(chan probeResult, 1)
	go func() {
		res, err := s.SSHTest(ctx, SSHTestRequest{
			IP: "127.0.0.1", Port: port, User: "root", Auth: "password", Password: "pw",
		})
		ch <- probeResult{res: res, err: err}
	}()
	select {
	case got := <-ch:
		if got.err != nil {
			t.Fatalf("SSHTest returned error: %v", got.err)
		}
		if got.res.OK || !containsChinese(got.res.Message) || !strings.Contains(got.res.Message, "超时") {
			t.Fatalf("silent server result = %+v, want ok:false Chinese timeout message", got.res)
		}
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("SSHTest took %v; handshake must respect the timeout", elapsed)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("SSHTest hung on a server that accepts TCP but never sends an SSH banner")
	}
}

// A temporary private_key supplied with host_id must not inherit the stored
// passphrase: that passphrase belongs to the stored key. Only a request that
// omits private_key falls back to the stored key + passphrase pair.
func TestSSHHostTestTemporaryKeyDoesNotInheritStoredPassphrase(t *testing.T) {
	s, _ := newSettingsTestService(t)
	storedKey := generateTestPrivateKey(t, "stored-pass")
	view, err := s.SetSettings(SettingsRequest{SSHHosts: []SSHHostRequest{{
		IP: "192.168.1.10", Port: 22, User: "admin", Auth: "key",
		PrivateKey: strPtr(storedKey), Passphrase: strPtr("stored-pass"),
	}}})
	if err != nil {
		t.Fatalf("store key host: %v", err)
	}
	id := view.SSHHosts[0].ID

	origDial := sshDial
	defer func() { sshDial = origDial }()
	var targets []sshDialTarget
	sshDial = func(t sshDialTarget) (sshClient, error) {
		targets = append(targets, t)
		return fakeSSHClient{}, nil
	}

	tempKey := generateTestPrivateKey(t, "")
	res, err := s.SSHTest(context.Background(), SSHTestRequest{HostID: id, PrivateKey: tempKey})
	if err != nil || !res.OK {
		t.Fatalf("temporary key SSHTest: res=%+v err=%v", res, err)
	}
	last := targets[len(targets)-1]
	if last.Credential.PrivateKey != tempKey || last.Credential.Passphrase != "" {
		t.Fatalf("temporary key must not inherit stored passphrase: got key match=%v passphrase=%q",
			last.Credential.PrivateKey == tempKey, last.Credential.Passphrase)
	}
	if len(last.Methods) != 1 {
		t.Fatalf("temporary plain key must yield one auth method, got %d", len(last.Methods))
	}

	// Explicit request passphrase is kept as-is for the temporary key.
	encTempKey := generateTestPrivateKey(t, "request-pass")
	res, err = s.SSHTest(context.Background(), SSHTestRequest{
		HostID: id, PrivateKey: encTempKey, Passphrase: "request-pass",
	})
	if err != nil || !res.OK {
		t.Fatalf("temporary key + passphrase SSHTest: res=%+v err=%v", res, err)
	}
	last = targets[len(targets)-1]
	if last.Credential.PrivateKey != encTempKey || last.Credential.Passphrase != "request-pass" {
		t.Fatalf("temporary key passphrase = %q, want request-pass", last.Credential.Passphrase)
	}

	// No temporary private_key: the stored key and its stored passphrase are
	// both decrypted and used.
	res, err = s.SSHTest(context.Background(), SSHTestRequest{HostID: id})
	if err != nil || !res.OK {
		t.Fatalf("stored key fallback SSHTest: res=%+v err=%v", res, err)
	}
	last = targets[len(targets)-1]
	if last.Credential.PrivateKey != storedKey || last.Credential.Passphrase != "stored-pass" {
		t.Fatalf("stored fallback wrong: key match=%v passphrase=%q",
			last.Credential.PrivateKey == storedKey, last.Credential.Passphrase)
	}
}

// Load runs on every GET /api/settings; corrupt or v1 files must produce one
// warning per process, not one line per read.
func TestSettingsLoadWarningOncePerProcess(t *testing.T) {
	cases := []struct {
		name    string
		content string
		marker  string
	}{
		{"corrupt", `{"version":2,"ssh_hosts":[`, "已损坏"},
		{"v1", `{"scan":{"enabled":true,"cidrs":["192.168.1.0/24"]},"ssh":{"port":2222,"user":"root","password":"old"}}`, "旧版 v1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, settingsFileName), []byte(tc.content), 0o600); err != nil {
				t.Fatalf("write settings.json: %v", err)
			}
			var logs bytes.Buffer
			store := newSettingsStore(dir, slog.New(slog.NewTextHandler(&logs, nil)))
			for i := 0; i < 3; i++ {
				got := store.Load()
				if got.Version != settingsSchemaVersion || len(got.SSHHosts) != 0 {
					t.Fatalf("Load #%d = %+v, want defaults", i+1, got)
				}
			}
			if count := strings.Count(logs.String(), tc.marker); count != 1 {
				t.Fatalf("warning %q logged %d times across 3 Loads, want once: %s", tc.marker, count, logs.String())
			}
		})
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

type fakeSSHClient struct{}

func (fakeSSHClient) Close() error { return nil }
