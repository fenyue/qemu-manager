package auth

import "testing"

func newTestAuthManager(t *testing.T) *Manager {
	t.Helper()
	return New(Options{StateDir: t.TempDir()})
}

// TestPasswordChangeKeepsCurrentSessionOnly covers the settings-page password
// change contract: SetPassword drops every session, KeepSession re-instates
// exactly the caller's cookie, and the old password stops verifying.
func TestPasswordChangeKeepsCurrentSessionOnly(t *testing.T) {
	m := newTestAuthManager(t)
	if _, err := m.EnsureInitialized(""); err != nil {
		t.Fatalf("EnsureInitialized: %v", err)
	}
	current, _ := m.NewSession()
	other, _ := m.NewSession()
	if !m.Valid(current) || !m.Valid(other) {
		t.Fatal("fresh sessions must be valid")
	}
	if !m.Verify(DefaultUsername, DefaultPassword) {
		t.Fatal("default password must verify before the change")
	}

	if err := m.SetPassword("n3w-password-9"); err != nil {
		t.Fatalf("SetPassword: %v", err)
	}
	if m.Valid(current) || m.Valid(other) {
		t.Fatal("SetPassword must drop every session, including the caller's")
	}

	m.KeepSession(current)
	if !m.Valid(current) {
		t.Fatal("KeepSession must re-instate the caller's session")
	}
	if m.Valid(other) {
		t.Fatal("other sessions must stay invalid after KeepSession")
	}

	if !m.Verify(DefaultUsername, "n3w-password-9") {
		t.Fatal("the new password must verify")
	}
	if m.Verify(DefaultUsername, DefaultPassword) {
		t.Fatal("the old password must stop verifying")
	}
}

func TestSetPasswordRejectsInvalidNewPassword(t *testing.T) {
	m := newTestAuthManager(t)
	if _, err := m.EnsureInitialized(""); err != nil {
		t.Fatalf("EnsureInitialized: %v", err)
	}
	if err := m.SetPassword(""); err == nil {
		t.Fatal("empty new password must be rejected")
	}
	if err := m.SetPassword("bad\npassword"); err == nil {
		t.Fatal("new password with newline must be rejected")
	}
	if !m.Verify(DefaultUsername, DefaultPassword) {
		t.Fatal("a rejected change must leave the old password working")
	}
}

// KeepSession is a trust-the-caller re-insertion: the HTTP handler only calls
// it for a cookie that was verified valid before SetPassword. Empty tokens
// are a no-op.
func TestKeepSessionEmptyTokenIsNoOp(t *testing.T) {
	m := newTestAuthManager(t)
	if _, err := m.EnsureInitialized(""); err != nil {
		t.Fatalf("EnsureInitialized: %v", err)
	}
	m.KeepSession("")
}
