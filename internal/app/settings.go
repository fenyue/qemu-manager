package app

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"

	"qemu-manager/internal/qmerr"
)

// The settings page backend: StateDir/settings.json schema v2 (0600, atomic
// write) holds an arbitrary list of SSH hosts. Credentials are write-only and
// encrypted at rest with AES-256-GCM (see secretbox.go); every API view carries
// only the *_set booleans, never a credential value.

const (
	// settingsSchemaVersion is the current settings.json schema. v1 stored a
	// LAN scan section plus one SSH credential; v2 keeps only the host list.
	settingsSchemaVersion = 2
	// defaultSSHPort applies when a host port is unset (0).
	defaultSSHPort = 22
	// sshTestTimeout bounds one SSH reachability probe.
	sshTestTimeout = 5 * time.Second
	// settingsFileName is the settings.json name inside StateDir.
	settingsFileName = "settings.json"
	// sshHostIDBytes is the random id length (8 bytes = 16 hex characters).
	sshHostIDBytes = 8
	// sshAuthPassword and sshAuthKey are the two supported auth modes.
	sshAuthPassword = "password"
	sshAuthKey      = "key"
)

// SSHHost is the on-disk shape of one SSH target. Credentials exist only as
// AES-256-GCM ciphertexts (empty omitted); plaintext is never written to disk.
type SSHHost struct {
	ID            string `json:"id"`
	IP            string `json:"ip"`
	Port          int    `json:"port"`
	User          string `json:"user"`
	Auth          string `json:"auth"`
	PasswordEnc   string `json:"password_enc,omitempty"`
	PrivateKeyEnc string `json:"private_key_enc,omitempty"`
	PassphraseEnc string `json:"passphrase_enc,omitempty"`
}

// Settings is the settings.json on-disk shape (schema v2).
type Settings struct {
	Version  int       `json:"version"`
	SSHHosts []SSHHost `json:"ssh_hosts"`
}

func defaultSettings() Settings {
	return Settings{Version: settingsSchemaVersion, SSHHosts: []SSHHost{}}
}

// withDefaults normalises a loaded/saved config: version 2, non-nil host list
// and the default port for any unset entry.
func (c Settings) withDefaults() Settings {
	c.Version = settingsSchemaVersion
	if c.SSHHosts == nil {
		c.SSHHosts = []SSHHost{}
	}
	for i := range c.SSHHosts {
		if c.SSHHosts[i].Port == 0 {
			c.SSHHosts[i].Port = defaultSSHPort
		}
	}
	return c
}

// validate checks the stored form. All messages are user-facing Chinese.
func (c Settings) validate() error {
	seen := make(map[string]struct{}, len(c.SSHHosts))
	for i, h := range c.SSHHosts {
		field := fmt.Sprintf("ssh_hosts[%d]", i)
		if strings.TrimSpace(h.ID) == "" {
			return qmerr.New(qmerr.CodeInvalidArgument, 400, "SSH 主机缺少 ID").
				WithDetail("field", field+".id")
		}
		if _, dup := seen[h.ID]; dup {
			return qmerr.New(qmerr.CodeInvalidArgument, 400,
				fmt.Sprintf("SSH 主机 ID 重复：%q", h.ID)).
				WithDetail("field", field+".id")
		}
		seen[h.ID] = struct{}{}
		if strings.TrimSpace(h.IP) == "" || net.ParseIP(h.IP) == nil {
			return qmerr.New(qmerr.CodeInvalidArgument, 400,
				fmt.Sprintf("SSH 主机 IP 地址不合法：%q", h.IP)).
				WithDetail("field", field+".ip")
		}
		if h.Port < 1 || h.Port > 65535 {
			return qmerr.New(qmerr.CodeInvalidArgument, 400, "SSH 端口必须在 1-65535").
				WithDetail("field", field+".port")
		}
		if h.Auth != sshAuthPassword && h.Auth != sshAuthKey {
			return qmerr.New(qmerr.CodeInvalidArgument, 400, "SSH 认证方式必须为 password 或 key").
				WithDetail("field", field+".auth")
		}
	}
	return nil
}

// SettingsView is the GET/PUT /api/settings response shape (API contract).
type SettingsView struct {
	SSHHosts []SSHHostView `json:"ssh_hosts"`
}

// SSHHostView exposes one host's editable fields and the three credential
// *_set booleans only; credential values are never serialised into any view.
type SSHHostView struct {
	ID            string `json:"id"`
	IP            string `json:"ip"`
	Port          int    `json:"port"`
	User          string `json:"user"`
	Auth          string `json:"auth"`
	PasswordSet   bool   `json:"password_set"`
	PrivateKeySet bool   `json:"private_key_set"`
	PassphraseSet bool   `json:"passphrase_set"`
}

// SettingsRequest is the PUT /api/settings body (full replacement list).
type SettingsRequest struct {
	SSHHosts []SSHHostRequest `json:"ssh_hosts"`
}

// SSHHostRequest carries one host of a PUT. The credential fields keep the
// fixed semantics per field: absent (nil) = keep stored ciphertext, "" = clear,
// non-empty = encrypt and store.
type SSHHostRequest struct {
	ID         string  `json:"id"`
	IP         string  `json:"ip"`
	Port       int     `json:"port"`
	User       string  `json:"user"`
	Auth       string  `json:"auth"`
	Password   *string `json:"password"`
	PrivateKey *string `json:"private_key"`
	Passphrase *string `json:"passphrase"`
}

// settingsViewOf converts stored settings into the external view; credential
// values are dropped here, so nothing downstream can leak them.
func settingsViewOf(c Settings) SettingsView {
	hosts := make([]SSHHostView, 0, len(c.SSHHosts))
	for _, h := range c.SSHHosts {
		hosts = append(hosts, SSHHostView{
			ID:            h.ID,
			IP:            h.IP,
			Port:          h.Port,
			User:          h.User,
			Auth:          h.Auth,
			PasswordSet:   h.PasswordEnc != "",
			PrivateKeySet: h.PrivateKeyEnc != "",
			PassphraseSet: h.PassphraseEnc != "",
		})
	}
	return SettingsView{SSHHosts: hosts}
}

// settingsStore owns StateDir/settings.json: 0600 atomic writes, load with
// defaults/migration, save applies immediately.
type settingsStore struct {
	// mu serialises the Load→Save read-modify-write cycle of SetSettings:
	// without it two concurrent PUTs each read the same stored state and the
	// later write silently drops the other request's change (lost update).
	mu sync.Mutex
	// warnOnce keeps Load's fallback warnings (v1 migration, corrupt or
	// unsupported settings.json) to one log line per process. Load runs on
	// every GET /api/settings, so repeated reads must not flood the log.
	warnOnce sync.Once
	stateDir string
	log      *slog.Logger
	box      *secretBox
}

func newSettingsStore(stateDir string, log *slog.Logger) *settingsStore {
	if log == nil {
		log = slog.Default()
	}
	return &settingsStore{
		stateDir: stateDir,
		log:      log,
		box:      newSecretBox(stateDir, log),
	}
}

func (s *settingsStore) path() string {
	return filepath.Join(s.stateDir, settingsFileName)
}

// warnLoad logs a settings-load warning once per process.
func (s *settingsStore) warnLoad(msg string, args ...any) {
	s.warnOnce.Do(func() { s.log.Warn(msg, args...) })
}

// Load reads the persisted settings. A missing file yields empty defaults; a
// corrupt or unsupported file logs a warning and yields defaults without
// touching the file on disk. A schema v1 file (scan + single SSH credential)
// is migrated in memory to an empty v2 host list; the legacy plaintext
// credentials are discarded and the file is rewritten only by the next Save.
func (s *settingsStore) Load() Settings {
	data, err := os.ReadFile(s.path())
	if err != nil {
		if !os.IsNotExist(err) {
			s.warnLoad("settings.json 不可读，使用默认配置", "path", s.path(), "error", err)
		}
		return defaultSettings()
	}
	var raw struct {
		Version  int       `json:"version"`
		SSHHosts []SSHHost `json:"ssh_hosts"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		s.warnLoad("settings.json 已损坏，使用默认配置", "path", s.path(), "error", err)
		return defaultSettings()
	}
	if raw.Version != settingsSchemaVersion {
		if raw.Version == 0 || raw.Version == 1 {
			s.warnLoad("settings.json 为旧版 v1 格式，已迁移为默认 v2 配置（旧网段与 SSH 凭据弃用，下次保存写回 v2）",
				"path", s.path(), "version", raw.Version)
			return defaultSettings()
		}
		s.warnLoad("settings.json 版本不受支持，使用默认配置",
			"path", s.path(), "version", raw.Version)
		return defaultSettings()
	}
	cfg := Settings{Version: raw.Version, SSHHosts: raw.SSHHosts}.withDefaults()
	if err := cfg.validate(); err != nil {
		s.warnLoad("settings.json 内容无效，使用默认配置", "path", s.path(), "error", err)
		return defaultSettings()
	}
	return cfg
}

// Save validates and atomically rewrites settings.json with 0600.
func (s *settingsStore) Save(cfg Settings) error {
	cfg = cfg.withDefaults()
	if err := cfg.validate(); err != nil {
		return err
	}
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return qmerr.Wrap(qmerr.CodeInternal, 500, "序列化设置失败", err)
	}
	if err := writeFileAtomic(s.path(), data); err != nil {
		return qmerr.Wrap(qmerr.CodeInternal, 500, "保存设置失败", err)
	}
	return nil
}

// decryptCredential decrypts one stored credential field. Failure is treated
// as "no credential" with a Chinese warning (never a panic): the caller still
// attempts the connection and reports a Chinese failure to the user.
func (s *settingsStore) decryptCredential(hostID, field, enc string) string {
	if enc == "" {
		return ""
	}
	plain, err := s.box.Decrypt(enc)
	if err != nil {
		s.log.Warn("SSH 主机凭据解密失败，按未配置凭据处理",
			"host_id", hostID, "field", field, "error", err)
		return ""
	}
	return plain
}

// writeFileAtomic writes data to a 0600 temp file in the target directory,
// fsyncs and renames it over path, so a crash never leaves a truncated or
// world-readable settings file.
func writeFileAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create %s: %w", dir, err)
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+"-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp file: %w", err)
	}
	name := tmp.Name()
	// The rename makes this cleanup a no-op on success; on any failure path
	// it removes the leftover temp file.
	defer func() { _ = os.Remove(name) }()
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return fmt.Errorf("chmod temp file: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return fmt.Errorf("write temp file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return fmt.Errorf("sync temp file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp file: %w", err)
	}
	if err := os.Rename(name, path); err != nil {
		return fmt.Errorf("rename to %s: %w", path, err)
	}
	return nil
}

// Settings returns the current settings view. The stored credentials never
// appear in the result — only the *_set booleans.
func (s *Service) Settings() SettingsView {
	return settingsViewOf(s.settings.Load())
}

// normalizedSSHHost is one validated PUT entry before credential encryption.
type normalizedSSHHost struct {
	id         string
	ip         string
	port       int
	user       string
	auth       string
	password   *string
	privateKey *string
	passphrase *string
	previous   *SSHHost
}

// planSSHHost validates one PUT entry and resolves its id: a known id updates
// the stored host, while an absent or unknown id creates a new host with a
// server-generated id. It never touches the key file.
func planSSHHost(index int, rh SSHHostRequest, stored map[string]SSHHost, seen map[string]struct{}) (normalizedSSHHost, error) {
	field := func(name string) string {
		return fmt.Sprintf("ssh_hosts[%d].%s", index, name)
	}
	ip := strings.TrimSpace(rh.IP)
	if ip == "" {
		return normalizedSSHHost{}, qmerr.New(qmerr.CodeInvalidArgument, 400, "请填写 SSH 主机 IP 地址").
			WithDetail("field", field("ip"))
	}
	if net.ParseIP(ip) == nil {
		return normalizedSSHHost{}, qmerr.New(qmerr.CodeInvalidArgument, 400,
			fmt.Sprintf("SSH 主机 IP 地址不合法：%q（示例 192.168.1.9）", ip)).
			WithDetail("field", field("ip"))
	}
	port := rh.Port
	if port < 0 || port > 65535 {
		return normalizedSSHHost{}, qmerr.New(qmerr.CodeInvalidArgument, 400,
			"SSH 端口必须在 1-65535（0 表示默认 22）").
			WithDetail("field", field("port"))
	}
	if port == 0 {
		port = defaultSSHPort
	}
	auth := strings.ToLower(strings.TrimSpace(rh.Auth))
	if auth != sshAuthPassword && auth != sshAuthKey {
		return normalizedSSHHost{}, qmerr.New(qmerr.CodeInvalidArgument, 400,
			"SSH 认证方式必须为 password 或 key").
			WithDetail("field", field("auth"))
	}
	user := strings.TrimSpace(rh.User)

	id := strings.TrimSpace(rh.ID)
	var prev *SSHHost
	if id != "" {
		if existing, ok := stored[id]; ok {
			if _, dup := seen[id]; dup {
				return normalizedSSHHost{}, qmerr.New(qmerr.CodeInvalidArgument, 400,
					fmt.Sprintf("SSH 主机 ID 重复：%q", id)).
					WithDetail("field", field("id"))
			}
			cp := existing
			prev = &cp
		}
	}
	if prev == nil {
		newID, err := newSSHHostID(stored, seen)
		if err != nil {
			return normalizedSSHHost{}, qmerr.Wrap(qmerr.CodeInternal, 500, "生成 SSH 主机 ID 失败", err).
				WithDetail("field", field("id"))
		}
		id = newID
	}
	seen[id] = struct{}{}
	return normalizedSSHHost{
		id:         id,
		ip:         ip,
		port:       port,
		user:       user,
		auth:       auth,
		password:   rh.Password,
		privateKey: rh.PrivateKey,
		passphrase: rh.Passphrase,
		previous:   prev,
	}, nil
}

// newSSHHostID generates a random 8-byte hex id that collides with neither a
// stored host nor an id already claimed in this request.
func newSSHHostID(stored map[string]SSHHost, seen map[string]struct{}) (string, error) {
	for attempt := 0; attempt < 16; attempt++ {
		buf := make([]byte, sshHostIDBytes)
		if _, err := io.ReadFull(rand.Reader, buf); err != nil {
			return "", fmt.Errorf("生成 SSH 主机 ID 随机数失败：%w", err)
		}
		id := hex.EncodeToString(buf)
		if _, dup := stored[id]; dup {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		return id, nil
	}
	return "", fmt.Errorf("连续生成 %d 次 SSH 主机 ID 均冲突", 16)
}

// applyCredential implements the three-state credential contract for one
// field: nil keeps the stored ciphertext, "" clears it, non-empty encrypts it.
func (s *Service) applyCredential(field string, incoming *string, kept string) (string, error) {
	if incoming == nil {
		return kept, nil
	}
	if *incoming == "" {
		return "", nil
	}
	enc, err := s.settings.box.Encrypt(*incoming)
	if err != nil {
		return "", qmerr.Wrap(qmerr.CodeInternal, 500, "加密 SSH 凭据失败", err).
			WithDetail("field", field)
	}
	return enc, nil
}

// SetSettings validates, persists and applies the full SSH host list. Hosts
// absent from the request are deleted; credential fields keep the three-state
// semantics (absent = keep, "" = clear, non-empty = set). Concurrent PUTs are
// serialised so the "keep" semantics always read the state the previous write
// left behind.
func (s *Service) SetSettings(req SettingsRequest) (SettingsView, error) {
	s.settings.mu.Lock()
	defer s.settings.mu.Unlock()

	cur := s.settings.Load()
	stored := make(map[string]SSHHost, len(cur.SSHHosts))
	for _, h := range cur.SSHHosts {
		stored[h.ID] = h
	}

	// Phase 1: validate every entry and resolve ids without creating the key
	// file, so a rejected request leaves no side effects on disk.
	seen := make(map[string]struct{}, len(req.SSHHosts))
	plans := make([]normalizedSSHHost, 0, len(req.SSHHosts))
	for i, rh := range req.SSHHosts {
		plan, err := planSSHHost(i, rh, stored, seen)
		if err != nil {
			return SettingsView{}, err
		}
		plans = append(plans, plan)
	}

	// Phase 2: encrypt the incoming credential values over the kept ones.
	hosts := make([]SSHHost, 0, len(plans))
	for i, p := range plans {
		host := SSHHost{ID: p.id, IP: p.ip, Port: p.port, User: p.user, Auth: p.auth}
		if p.previous != nil {
			host.PasswordEnc = p.previous.PasswordEnc
			host.PrivateKeyEnc = p.previous.PrivateKeyEnc
			host.PassphraseEnc = p.previous.PassphraseEnc
		}
		var err error
		if host.PasswordEnc, err = s.applyCredential(fmt.Sprintf("ssh_hosts[%d].password", i), p.password, host.PasswordEnc); err != nil {
			return SettingsView{}, err
		}
		if host.PrivateKeyEnc, err = s.applyCredential(fmt.Sprintf("ssh_hosts[%d].private_key", i), p.privateKey, host.PrivateKeyEnc); err != nil {
			return SettingsView{}, err
		}
		if host.PassphraseEnc, err = s.applyCredential(fmt.Sprintf("ssh_hosts[%d].passphrase", i), p.passphrase, host.PassphraseEnc); err != nil {
			return SettingsView{}, err
		}
		hosts = append(hosts, host)
	}
	next := Settings{Version: settingsSchemaVersion, SSHHosts: hosts}
	if err := s.settings.Save(next); err != nil {
		return SettingsView{}, err
	}
	return settingsViewOf(next), nil
}

// SSHTestRequest is the POST /api/settings/ssh-test body. With HostID the
// stored host supplies any field left empty (and its credentials are decrypted
// from settings.json); without HostID the fields are used as temporary probe
// values. Credentials are always optional: a probe without credentials still
// dials and reports a Chinese failure.
type SSHTestRequest struct {
	HostID     string `json:"host_id"`
	IP         string `json:"ip"`
	Port       int    `json:"port"`
	User       string `json:"user"`
	Auth       string `json:"auth"`
	Password   string `json:"password"`
	PrivateKey string `json:"private_key"`
	Passphrase string `json:"passphrase"`
}

// SSHTestResult is the response; message is user-facing Chinese.
type SSHTestResult struct {
	OK      bool   `json:"ok"`
	Message string `json:"message"`
}

// sshClient is the minimal surface of a successful SSH dial; tests return
// fakes through the sshDial seam.
type sshClient interface {
	Close() error
}

// sshCredential is the resolved authentication material for one probe.
type sshCredential struct {
	Auth       string
	Password   string
	PrivateKey string
	Passphrase string
}

// sshDialTarget is what the dial seam receives; production dialSSH turns it
// into a real x/crypto/ssh connection.
type sshDialTarget struct {
	Ctx        context.Context
	Addr       string
	User       string
	Timeout    time.Duration
	Credential sshCredential
	Methods    []ssh.AuthMethod
}

// sshDial is the test seam; production wires dialSSH.
var sshDial = dialSSH

// dialSSH performs one real SSH dial bounded by t.Timeout for both the TCP
// connect and the SSH handshake. ssh.Dial only bounds the TCP connect (its
// Config.Timeout maps to net.DialTimeout), so a peer that accepts the
// connection and never sends an SSH banner would hang forever. We therefore
// dial ourselves, set a deadline covering the banner/auth handshake, and clear
// it once the session is established.
func dialSSH(t sshDialTarget) (sshClient, error) {
	timeout := t.Timeout
	if timeout <= 0 {
		timeout = sshTestTimeout
	}
	ctx := t.Ctx
	if ctx == nil {
		ctx = context.Background()
	}
	dialer := net.Dialer{Timeout: timeout}
	conn, err := dialer.DialContext(ctx, "tcp", t.Addr)
	if err != nil {
		return nil, err
	}
	if err := conn.SetDeadline(time.Now().Add(timeout)); err != nil {
		_ = conn.Close()
		return nil, err
	}
	cfg := &ssh.ClientConfig{
		User:            t.User,
		Auth:            t.Methods,
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
	}
	cconn, chans, reqs, err := ssh.NewClientConn(conn, t.Addr, cfg)
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	if err := conn.SetDeadline(time.Time{}); err != nil {
		_ = cconn.Close()
		return nil, err
	}
	return ssh.NewClient(cconn, chans, reqs), nil
}

// sshTestTarget is the resolved probe target after host_id fallback/validation.
type sshTestTarget struct {
	ip         string
	port       int
	user       string
	auth       string
	password   string
	privateKey string
	passphrase string
}

// resolveSSHTestHost applies host_id fallback (including decrypted stored
// credentials), defaults and validation. Malformed input is a 400 Chinese error.
func (s *Service) resolveSSHTestHost(req SSHTestRequest) (sshTestTarget, error) {
	hostID := strings.TrimSpace(req.HostID)
	var stored *SSHHost
	if hostID != "" {
		cfg := s.settings.Load()
		for i := range cfg.SSHHosts {
			if cfg.SSHHosts[i].ID == hostID {
				h := cfg.SSHHosts[i]
				stored = &h
				break
			}
		}
		if stored == nil {
			return sshTestTarget{}, qmerr.New(qmerr.CodeNotFound, 404, "SSH 主机不存在").
				WithDetail("host_id", hostID)
		}
	}
	t := sshTestTarget{
		ip:         strings.TrimSpace(req.IP),
		port:       req.Port,
		user:       strings.TrimSpace(req.User),
		auth:       strings.ToLower(strings.TrimSpace(req.Auth)),
		password:   req.Password,
		privateKey: req.PrivateKey,
		passphrase: req.Passphrase,
	}
	if stored != nil {
		if t.ip == "" {
			t.ip = stored.IP
		}
		if t.port == 0 {
			t.port = stored.Port
		}
		if t.user == "" {
			t.user = stored.User
		}
		if t.auth == "" {
			t.auth = stored.Auth
		}
	}
	if t.ip == "" {
		return sshTestTarget{}, qmerr.New(qmerr.CodeInvalidArgument, 400, "请填写要测试的 IP 地址").
			WithDetail("field", "ip")
	}
	if t.port == 0 {
		t.port = defaultSSHPort
	}
	if t.port < 0 || t.port > 65535 {
		return sshTestTarget{}, qmerr.New(qmerr.CodeInvalidArgument, 400, "SSH 端口必须在 1-65535").
			WithDetail("field", "port")
	}
	if t.auth == "" {
		t.auth = sshAuthPassword
	}
	if t.auth != sshAuthPassword && t.auth != sshAuthKey {
		return sshTestTarget{}, qmerr.New(qmerr.CodeInvalidArgument, 400,
			"SSH 认证方式必须为 password 或 key").
			WithDetail("field", "auth")
	}
	if stored != nil {
		// Only decrypt the credential fields relevant to the resolved auth
		// mode; a decrypt failure logs a Chinese warning and yields "".
		// A temporary private_key is used as-is with only the request's own
		// passphrase (absent = empty): the stored passphrase belongs to the
		// stored key and must not be mixed into a different key.
		if t.auth == sshAuthKey {
			if t.privateKey == "" {
				t.privateKey = s.settings.decryptCredential(stored.ID, "private_key_enc", stored.PrivateKeyEnc)
				if t.passphrase == "" {
					t.passphrase = s.settings.decryptCredential(stored.ID, "passphrase_enc", stored.PassphraseEnc)
				}
			}
		} else if t.password == "" {
			t.password = s.settings.decryptCredential(stored.ID, "password_enc", stored.PasswordEnc)
		}
	}
	return t, nil
}

// sshAuthMethods turns the resolved credential into x/crypto/ssh auth methods.
// Missing credentials return no methods but no error: SSHTest still dials and
// reports the handshake failure as a Chinese ok:false result.
func sshAuthMethods(cred sshCredential) ([]ssh.AuthMethod, error) {
	if cred.Auth == sshAuthKey {
		if cred.PrivateKey == "" {
			return nil, nil
		}
		signer, err := parseSSHPrivateKey(cred.PrivateKey, cred.Passphrase)
		if err != nil {
			return nil, err
		}
		return []ssh.AuthMethod{ssh.PublicKeys(signer)}, nil
	}
	if cred.Password == "" {
		return nil, nil
	}
	return []ssh.AuthMethod{ssh.Password(cred.Password)}, nil
}

// parseSSHPrivateKey parses an encrypted or plaintext private key.
func parseSSHPrivateKey(pemText, passphrase string) (ssh.Signer, error) {
	if passphrase != "" {
		return ssh.ParsePrivateKeyWithPassphrase([]byte(pemText), []byte(passphrase))
	}
	return ssh.ParsePrivateKey([]byte(pemText))
}

// sshKeyParseMessage translates a private-key parse error into Chinese.
func sshKeyParseMessage(err error) string {
	msg := err.Error()
	switch {
	case strings.Contains(msg, "passphrase"):
		return "私钥已加密：请填写正确的私钥口令"
	case strings.Contains(msg, "no key found"):
		return "私钥格式不正确：未找到有效的私钥内容"
	case strings.Contains(msg, "password"):
		return "私钥口令不正确：请检查私钥口令"
	default:
		return "私钥解析失败：请检查私钥内容或口令是否正确"
	}
}

// SSHTest tries one SSH login against a guest with stored (host_id) or
// temporary credentials. Reachability/auth/parse failures return ok:false with
// a Chinese message; only a malformed request takes the error channel.
func (s *Service) SSHTest(ctx context.Context, req SSHTestRequest) (SSHTestResult, error) {
	target, err := s.resolveSSHTestHost(req)
	if err != nil {
		return SSHTestResult{}, err
	}
	cred := sshCredential{
		Auth:       target.auth,
		Password:   target.password,
		PrivateKey: target.privateKey,
		Passphrase: target.passphrase,
	}
	methods, err := sshAuthMethods(cred)
	if err != nil {
		s.log.Info("ssh test key parse failed", "host", target.ip, "error", err)
		return SSHTestResult{OK: false, Message: sshKeyParseMessage(err)}, nil
	}
	addr := net.JoinHostPort(target.ip, strconv.Itoa(target.port))
	// ssh.Dial's Timeout is the hard bound (it cannot observe ctx); shrink it
	// when the caller already has a nearer deadline.
	timeout := sshTestTimeout
	if dl, ok := ctx.Deadline(); ok {
		if d := time.Until(dl); d > 0 && d < timeout {
			timeout = d
		}
	}
	client, err := sshDial(sshDialTarget{
		Ctx:        ctx,
		Addr:       addr,
		User:       target.user,
		Timeout:    timeout,
		Credential: cred,
		Methods:    methods,
	})
	if err != nil {
		s.log.Info("ssh test failed", "addr", addr, "user", target.user, "error", err)
		return SSHTestResult{OK: false, Message: sshTestFailMessage(err, target.auth)}, nil
	}
	if err := client.Close(); err != nil {
		s.log.Warn("ssh test close failed", "addr", addr, "error", err)
	}
	return SSHTestResult{OK: true, Message: fmt.Sprintf("连接成功：%s@%s", target.user, addr)}, nil
}

// sshTestFailMessage translates the driver-level error into a short Chinese
// message; the raw English text is kept as the fallback tail.
func sshTestFailMessage(err error, auth string) string {
	msg := err.Error()
	switch {
	case strings.Contains(msg, "unable to authenticate"), strings.Contains(msg, "no supported methods remain"):
		if auth == sshAuthKey {
			return "认证失败：用户名或私钥不正确"
		}
		return "认证失败：用户名或密码不正确"
	case strings.Contains(msg, "i/o timeout") || strings.Contains(msg, "timeout") ||
		strings.Contains(msg, "deadline exceeded"):
		return "连接超时：客户机无响应或端口未放行"
	case strings.Contains(msg, "connection refused"):
		return "连接被拒绝：SSH 服务未运行或端口不正确"
	case strings.Contains(msg, "no route to host"), strings.Contains(msg, "host is unreachable"):
		return "无法路由到目标主机"
	default:
		return "连接失败：" + msg
	}
}

// ServerInfo is the GET /api/server-info response (API contract).
type ServerInfo struct {
	Version     string `json:"version"`
	GoVersion   string `json:"go_version"`
	Platform    string `json:"platform"`
	DataDir     string `json:"data_dir"`
	VMsDir      string `json:"vms_dir"`
	QEMUPath    string `json:"qemu_path"`
	QEMUVersion string `json:"qemu_version"`
	Listen      string `json:"listen"`
	UptimeS     int64  `json:"uptime_s"`
}

// ServerInfo gathers the read-only server facts for the settings page. The
// qemu-img --version output is computed once and cached; failures stay
// uncached so the next request retries.
func (s *Service) ServerInfo(ctx context.Context) ServerInfo {
	return ServerInfo{
		Version:     s.cfg.Version,
		GoVersion:   runtime.Version(),
		Platform:    runtime.GOOS + "/" + runtime.GOARCH,
		DataDir:     s.cfg.StateDir,
		VMsDir:      s.cfg.VMsDir,
		QEMUPath:    s.cfg.QEMUImg,
		QEMUVersion: s.cachedQEMUVersion(ctx),
		Listen:      s.cfg.ListenAddr,
		UptimeS:     int64(s.now().Sub(s.started).Seconds()),
	}
}

// cachedQEMUVersion returns the first line of qemu-img --version, running it
// at most once per process on success.
func (s *Service) cachedQEMUVersion(ctx context.Context) string {
	s.qemuVerMu.Lock()
	defer s.qemuVerMu.Unlock()
	if s.qemuVersion != "" {
		return s.qemuVersion
	}
	v, err := s.versionOutput(ctx, s.cfg.QEMUImg)
	if err != nil {
		s.log.Warn("读取 qemu-img 版本失败", "path", s.cfg.QEMUImg, "error", err)
		return ""
	}
	s.qemuVersion = v
	return v
}
