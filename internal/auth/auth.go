// Package auth owns the manager login password and its in-memory sessions. The
// password record is PBKDF2-HMAC-SHA256 in auth.json; no external dependency is
// needed. Sessions and login throttling live only in memory, so a restart
// invalidates every cookie.
package auth

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	// CookieName is the session cookie name shared with the HTTP layer.
	// Versioned suffix: browsers refuse to let a plain-HTTP response overwrite
	// an existing Secure cookie of the same name, which would leave users who
	// logged in over the old HTTPS build stuck in a login loop.
	CookieName = "qm_session_v2"

	// DefaultUsername and DefaultPassword are the first-run credentials chosen
	// by the user. SetPassword replaces the password but keeps the username.
	DefaultUsername = "admin"
	DefaultPassword = "changeme-please"

	// SessionTTL is the fixed cookie and in-memory session lifetime.
	SessionTTL = 12 * time.Hour

	iterations = 210000
	saltBytes  = 16
	hashBytes  = 32

	maxFailures  = 5
	lockDuration = 5 * time.Minute

	maxUsernameLen = 64
	maxPasswordLen = 256

	initialPasswordFile = "initial-password.txt"
	authFileName        = "auth.json"

	// passwordAlphabet omits look-alike characters (0/O, 1/l/I).
	passwordAlphabet = "abcdefghijkmnopqrstuvwxyzABCDEFGHJKLMNPQRSTUVWXYZ23456789"
)

// File is the on-disk auth.json shape. Username is optional so records written
// before username support keep working with DefaultUsername.
type File struct {
	Version    int       `json:"version"`
	Username   string    `json:"username,omitempty"`
	Iterations int       `json:"iterations"`
	Salt       string    `json:"salt"`
	Hash       string    `json:"hash"`
	UpdatedAt  time.Time `json:"updated_at"`
}

// InitResult reports what EnsureInitialized did on this startup.
type InitResult struct {
	// Created is true when auth.json did not exist and was written now.
	Created bool
	// FromEnv is true when QM_PASSWORD supplied the initial password.
	FromEnv bool
	// Username is the account name stored in auth.json.
	Username string
	// InitialPasswordPath is set when the first-run credentials file was written.
	InitialPasswordPath string
}

// failureState tracks consecutive failed logins for one source IP.
type failureState struct {
	count       int
	lockedUntil time.Time
}

// Manager verifies passwords and owns sessions plus the per-IP throttle.
type Manager struct {
	mu          sync.Mutex
	path        string
	initialPath string
	record      File
	loaded      bool
	sessions    map[string]time.Time
	failures    map[string]failureState
	now         func() time.Time
	ttl         time.Duration
}

// Options configures New. Zero values use production defaults.
type Options struct {
	// StateDir is the manager state directory (auth.json lives there).
	StateDir string
	// SessionTTL overrides the 12h default; tests use short values.
	SessionTTL time.Duration
	// Now overrides the clock; tests use it for expiry and lockout.
	Now func() time.Time
}

// New returns a Manager that has not loaded auth.json yet. Call
// EnsureInitialized once during startup.
func New(opts Options) *Manager {
	ttl := opts.SessionTTL
	if ttl <= 0 {
		ttl = SessionTTL
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	return &Manager{
		path:        filepath.Join(opts.StateDir, authFileName),
		initialPath: filepath.Join(opts.StateDir, initialPasswordFile),
		sessions:    make(map[string]time.Time),
		failures:    make(map[string]failureState),
		now:         now,
		ttl:         ttl,
	}
}

// PasswordPath is the auth.json path.
func (m *Manager) PasswordPath() string { return m.path }

// InitialPasswordPath is the first-run password file path.
func (m *Manager) InitialPasswordPath() string { return m.initialPath }

// EnsureInitialized loads auth.json or creates it. The account name is always
// DefaultUsername. When envPassword is non-empty it becomes the initial
// password; otherwise the user-chosen DefaultPassword is used. In both cases a
// first-run credentials file (0600) is written so the user can find the
// account without reading this source, and the caller logs only its path.
func (m *Manager) EnsureInitialized(envPassword string) (InitResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	username := DefaultUsername
	if _, err := os.Stat(m.path); err == nil {
		if err := m.loadLocked(); err != nil {
			return InitResult{}, err
		}
		return InitResult{Username: m.record.Username}, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return InitResult{}, fmt.Errorf("stat auth file: %w", err)
	}

	password := DefaultPassword
	fromEnv := false
	if envPassword != "" {
		password = envPassword
		fromEnv = true
	}
	if err := validatePassword(password); err != nil {
		if fromEnv {
			return InitResult{}, fmt.Errorf("QM_PASSWORD: %w", err)
		}
		return InitResult{}, err
	}
	if err := m.setPasswordLocked(username, password); err != nil {
		return InitResult{}, err
	}
	if fromEnv {
		// A secret supplied through the environment should not be copied to a
		// second file; setPasswordLocked already removed any stale one.
		return InitResult{Created: true, FromEnv: true, Username: username}, nil
	}
	body := username + "\n" + password + "\n"
	if err := writeFile(m.initialPath, []byte(body), 0o600); err != nil {
		return InitResult{}, err
	}
	return InitResult{
		Created:             true,
		Username:            username,
		InitialPasswordPath: m.initialPath,
	}, nil
}

// loadLocked reads and validates auth.json. The file is forced to 0600 so a
// loose umask cannot widen it.
func (m *Manager) loadLocked() error {
	data, err := os.ReadFile(m.path)
	if err != nil {
		return fmt.Errorf("read auth file %s: %w", m.path, err)
	}
	if err := os.Chmod(m.path, 0o600); err != nil {
		return fmt.Errorf("chmod auth file: %w", err)
	}
	var record File
	if err := json.Unmarshal(data, &record); err != nil {
		return fmt.Errorf("parse auth file %s: %w", m.path, err)
	}
	if record.Version != 1 {
		return fmt.Errorf("auth file version %d is unsupported", record.Version)
	}
	if record.Username == "" {
		// Records written before username support belong to the default account.
		record.Username = DefaultUsername
	}
	if err := validateUsername(record.Username); err != nil {
		return fmt.Errorf("auth file username: %w", err)
	}
	if record.Iterations < 1 {
		return fmt.Errorf("auth file iterations %d is invalid", record.Iterations)
	}
	salt, err := base64.StdEncoding.DecodeString(record.Salt)
	if err != nil || len(salt) != saltBytes {
		return fmt.Errorf("auth file salt is invalid")
	}
	hash, err := base64.StdEncoding.DecodeString(record.Hash)
	if err != nil || len(hash) != hashBytes {
		return fmt.Errorf("auth file hash is invalid")
	}
	m.record = record
	m.loaded = true
	return nil
}

// SetPassword hashes password, atomically replaces auth.json and removes the
// first-run credentials file. Existing in-memory sessions are dropped; new
// logins from any number of browsers remain independent until then.
func (m *Manager) SetPassword(password string) error {
	if err := validatePassword(password); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	username := m.record.Username
	if username == "" {
		username = DefaultUsername
	}
	if err := m.setPasswordLocked(username, password); err != nil {
		return err
	}
	m.sessions = make(map[string]time.Time)
	return nil
}

func (m *Manager) setPasswordLocked(username, password string) error {
	if err := validateUsername(username); err != nil {
		return err
	}
	salt := make([]byte, saltBytes)
	if _, err := rand.Read(salt); err != nil {
		return fmt.Errorf("generate salt: %w", err)
	}
	record := File{
		Version:    1,
		Username:   username,
		Iterations: iterations,
		Salt:       base64.StdEncoding.EncodeToString(salt),
		Hash:       base64.StdEncoding.EncodeToString(pbkdf2SHA256([]byte(password), salt, iterations, hashBytes)),
		UpdatedAt:  m.now().UTC(),
	}
	data, err := json.Marshal(record)
	if err != nil {
		return fmt.Errorf("encode auth file: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(m.path), 0o700); err != nil {
		return fmt.Errorf("create state dir: %w", err)
	}
	if err := writeFile(m.path, data, 0o600); err != nil {
		return err
	}
	m.record = record
	m.loaded = true
	if err := os.Remove(m.initialPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove initial credentials file: %w", err)
	}
	return nil
}

// Username is the account name stored in auth.json.
func (m *Manager) Username() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.record.Username == "" {
		return DefaultUsername
	}
	return m.record.Username
}

// Verify reports whether username and password match the stored record.
// Hashing happens outside the mutex so concurrent logins do not serialise on
// PBKDF2; the username check is constant-time as well.
func (m *Manager) Verify(username, password string) bool {
	m.mu.Lock()
	if !m.loaded {
		m.mu.Unlock()
		return false
	}
	record := m.record
	m.mu.Unlock()

	wantUser := record.Username
	if wantUser == "" {
		wantUser = DefaultUsername
	}
	if len(username) != len(wantUser) ||
		subtle.ConstantTimeCompare([]byte(username), []byte(wantUser)) != 1 {
		return false
	}
	salt, err := base64.StdEncoding.DecodeString(record.Salt)
	if err != nil {
		return false
	}
	want, err := base64.StdEncoding.DecodeString(record.Hash)
	if err != nil {
		return false
	}
	got := pbkdf2SHA256([]byte(password), salt, record.Iterations, len(want))
	return subtle.ConstantTimeCompare(got, want) == 1
}

// NewSession creates a random 32-byte token with a fixed expiry.
func (m *Manager) NewSession() (token string, expiry time.Time) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		// crypto/rand failing is unrecoverable in practice; a panic is better
		// than issuing a predictable session token.
		panic(fmt.Sprintf("auth: generate session token: %v", err))
	}
	token = base64.RawURLEncoding.EncodeToString(raw)
	expiry = m.now().Add(m.ttl)
	m.mu.Lock()
	m.sessions[token] = expiry
	m.mu.Unlock()
	return token, expiry
}

// Valid reports whether token exists and has not expired. Expired entries are
// removed on access.
func (m *Manager) Valid(token string) bool {
	if token == "" {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	expiry, ok := m.sessions[token]
	if !ok {
		return false
	}
	if !m.now().Before(expiry) {
		delete(m.sessions, token)
		return false
	}
	return true
}

// Delete removes one session, if present.
func (m *Manager) Delete(token string) {
	if token == "" {
		return
	}
	m.mu.Lock()
	delete(m.sessions, token)
	m.mu.Unlock()
}

// KeepSession re-inserts token after a password change so the browser that
// performed the change stays logged in while SetPassword dropped every other
// session. Unknown or empty tokens are ignored.
func (m *Manager) KeepSession(token string) {
	if token == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sessions[token] = m.now().Add(m.ttl)
}

// Locked reports whether ip is temporarily blocked after repeated failures.
func (m *Manager) Locked(ip string) (retryAfter time.Duration, locked bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	state, ok := m.failures[ip]
	if !ok || state.lockedUntil.IsZero() {
		return 0, false
	}
	now := m.now()
	if !now.Before(state.lockedUntil) {
		delete(m.failures, ip)
		return 0, false
	}
	return state.lockedUntil.Sub(now), true
}

// Failure records one failed login for ip and locks the IP after maxFailures.
func (m *Manager) Failure(ip string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	state := m.failures[ip]
	if !state.lockedUntil.IsZero() && !m.now().Before(state.lockedUntil) {
		state = failureState{}
	}
	state.count++
	if state.count >= maxFailures {
		state.lockedUntil = m.now().Add(lockDuration)
	}
	m.failures[ip] = state
}

// Success clears the failure counter for ip.
func (m *Manager) Success(ip string) {
	m.mu.Lock()
	delete(m.failures, ip)
	m.mu.Unlock()
}

// TTL is the configured session lifetime.
func (m *Manager) TTL() time.Duration { return m.ttl }

func validateUsername(username string) error {
	if username == "" {
		return fmt.Errorf("账号不能为空")
	}
	if len(username) > maxUsernameLen {
		return fmt.Errorf("账号最长 %d 个字符", maxUsernameLen)
	}
	if strings.TrimSpace(username) != username {
		return fmt.Errorf("账号不能以空白开头或结尾")
	}
	if strings.ContainsAny(username, "\r\n\t") {
		return fmt.Errorf("账号不能包含空白控制字符")
	}
	return nil
}

func validatePassword(password string) error {
	if password == "" {
		return fmt.Errorf("密码不能为空")
	}
	if len(password) > maxPasswordLen {
		return fmt.Errorf("密码最长 %d 个字符", maxPasswordLen)
	}
	if strings.ContainsAny(password, "\r\n") {
		return fmt.Errorf("密码不能包含换行")
	}
	return nil
}

func randomPassword(n int) (string, error) {
	if n <= 0 {
		return "", fmt.Errorf("invalid password length %d", n)
	}
	alphabetLen := len(passwordAlphabet)
	remainder := 256 % alphabetLen
	limit := 256
	if remainder != 0 {
		limit = 256 - remainder // reject the biased tail
	}
	out := make([]byte, 0, n)
	buf := make([]byte, n)
	for len(out) < n {
		if _, err := rand.Read(buf); err != nil {
			return "", fmt.Errorf("generate password: %w", err)
		}
		for _, b := range buf {
			if int(b) >= limit {
				continue
			}
			out = append(out, passwordAlphabet[int(b)%alphabetLen])
			if len(out) == n {
				break
			}
		}
	}
	return string(out), nil
}

// pbkdf2SHA256 implements RFC 8018 PBKDF2 with HMAC-SHA256. The standard
// library has no exported PBKDF2, and the manager deliberately avoids a third
// dependency for it.
func pbkdf2SHA256(password, salt []byte, iter, keyLen int) []byte {
	prf := hmac.New(sha256.New, password)
	hashLen := prf.Size()
	numBlocks := (keyLen + hashLen - 1) / hashLen
	out := make([]byte, 0, numBlocks*hashLen)
	var buf [4]byte
	for i := 1; i <= numBlocks; i++ {
		prf.Reset()
		prf.Write(salt)
		binary.BigEndian.PutUint32(buf[:], uint32(i))
		prf.Write(buf[:])
		u := prf.Sum(nil)
		t := make([]byte, len(u))
		copy(t, u)
		for n := 2; n <= iter; n++ {
			prf.Reset()
			prf.Write(u)
			u = prf.Sum(u[:0])
			for j := range t {
				t[j] ^= u[j]
			}
		}
		out = append(out, t...)
	}
	return out[:keyLen]
}

func writeFile(path string, data []byte, mode os.FileMode) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, mode)
	if err != nil {
		return fmt.Errorf("create %s: %w", path, err)
	}
	if err := f.Chmod(mode); err != nil {
		f.Close()
		return fmt.Errorf("chmod %s: %w", path, err)
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return fmt.Errorf("write %s: %w", path, err)
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return fmt.Errorf("sync %s: %w", path, err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("close %s: %w", path, err)
	}
	return nil
}
