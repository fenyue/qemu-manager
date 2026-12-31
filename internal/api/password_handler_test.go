package api

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"qemu-manager/internal/auth"
)

const passwordTestOld = "old-pass-1"
const passwordTestIP = "127.0.0.1:4321"

// newPasswordTestHandler builds the full middleware tree with a real auth
// manager so handlePasswordChange exercises its own per-IP throttle bucket.
// RemoteAddr is loopback: authMiddleware stays login-free, but clientIP still
// yields a stable source address shared by the password and login endpoints.
func newPasswordTestHandler(t *testing.T) (http.Handler, *auth.Manager) {
	t.Helper()
	manager := auth.New(auth.Options{StateDir: t.TempDir()})
	if _, err := manager.EnsureInitialized(passwordTestOld); err != nil {
		t.Fatalf("init auth: %v", err)
	}
	server := New(Options{
		Backend:    &fakeBackend{},
		Token:      testToken,
		LocalToken: testToken,
		Addr:       "127.0.0.1:8787",
		Auth:       manager,
		Version:    "test",
		Logger:     slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	return server.Handler(), manager
}

func doPasswordChange(t *testing.T, handler http.Handler, oldPwd, newPwd string) *httptest.ResponseRecorder {
	t.Helper()
	body, err := json.Marshal(map[string]string{
		"old_password": oldPwd,
		"new_password": newPwd,
	})
	if err != nil {
		t.Fatalf("marshal password body: %v", err)
	}
	return doRequest(t, handler, http.MethodPost, "/api/auth/password", body,
		requestOptions{remoteAddr: passwordTestIP, token: testToken})
}

func doLoginPost(t *testing.T, handler http.Handler, password string) *httptest.ResponseRecorder {
	t.Helper()
	form := url.Values{"username": {auth.DefaultUsername}, "password": {password}}
	req := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(form.Encode()))
	req.Host = "127.0.0.1:8787"
	req.RemoteAddr = passwordTestIP
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

// Wrong old passwords must return 401 with the dedicated invalid_credentials
// code (api.js only auto-redirects on auth_required, so the settings page can
// show the "设置已保存；登录密码未修改：旧密码不正确" toast instead of losing
// the form to a reload).
func TestPasswordChangeWrongOldUsesInvalidCredentials(t *testing.T) {
	handler, _ := newPasswordTestHandler(t)
	for i := 1; i <= 5; i++ {
		rec := doPasswordChange(t, handler, "wrong-old", "new-pass-1")
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("attempt #%d: status = %d, body=%s", i, rec.Code, rec.Body.String())
		}
		if code := errorCode(t, rec); code != "invalid_credentials" {
			t.Fatalf("attempt #%d: code = %q, want invalid_credentials", i, code)
		}
		if !strings.Contains(rec.Body.String(), "旧密码不正确") {
			t.Fatalf("attempt #%d: body missing Chinese message: %s", i, rec.Body.String())
		}
	}
}

// The sixth attempt must be locked even when it carries the correct old
// password, with Retry-After and the too_many_requests code.
func TestPasswordChangeLocksAfterFiveFailures(t *testing.T) {
	handler, manager := newPasswordTestHandler(t)
	for i := 1; i <= 5; i++ {
		rec := doPasswordChange(t, handler, "wrong-old", "new-pass-1")
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("attempt #%d: status = %d, body=%s", i, rec.Code, rec.Body.String())
		}
	}
	rec := doPasswordChange(t, handler, passwordTestOld, "new-pass-1")
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("6th attempt status = %d, want 429, body=%s", rec.Code, rec.Body.String())
	}
	if code := errorCode(t, rec); code != "too_many_requests" {
		t.Fatalf("6th attempt code = %q, want too_many_requests", code)
	}
	retryAfter := rec.Header().Get("Retry-After")
	seconds, err := strconv.Atoi(retryAfter)
	if err != nil || seconds <= 0 {
		t.Fatalf("Retry-After = %q, want positive integer seconds", retryAfter)
	}
	if !strings.Contains(rec.Body.String(), "尝试次数过多") {
		t.Fatalf("locked body missing Chinese message: %s", rec.Body.String())
	}
	if !manager.Verify(auth.DefaultUsername, passwordTestOld) {
		t.Fatal("locked attempt must not change the password")
	}
}

// Four failures followed by a correct change succeed and clear the counter:
// four more failures must still be 401 (not 429), and a second change works.
func TestPasswordChangeSuccessClearsFailureCounter(t *testing.T) {
	handler, manager := newPasswordTestHandler(t)
	for i := 1; i <= 4; i++ {
		rec := doPasswordChange(t, handler, "wrong-old", "new-pass-1")
		if rec.Code != http.StatusUnauthorized || errorCode(t, rec) != "invalid_credentials" {
			t.Fatalf("pre-success failure #%d: %d %s", i, rec.Code, rec.Body.String())
		}
	}
	rec := doPasswordChange(t, handler, passwordTestOld, "new-pass-2")
	if rec.Code != http.StatusOK {
		t.Fatalf("change after 4 failures status = %d, body=%s", rec.Code, rec.Body.String())
	}
	if !manager.Verify(auth.DefaultUsername, "new-pass-2") {
		t.Fatal("new password must verify after the change")
	}
	for i := 1; i <= 4; i++ {
		rec = doPasswordChange(t, handler, "wrong-old", "new-pass-3")
		if rec.Code != http.StatusUnauthorized || errorCode(t, rec) != "invalid_credentials" {
			t.Fatalf("post-success failure #%d: %d %s (counter was not cleared)", i, rec.Code, rec.Body.String())
		}
	}
	rec = doPasswordChange(t, handler, "new-pass-2", "new-pass-3")
	if rec.Code != http.StatusOK {
		t.Fatalf("second change after 4 failures status = %d, body=%s", rec.Code, rec.Body.String())
	}
	if !manager.Verify(auth.DefaultUsername, "new-pass-3") {
		t.Fatal("second new password must verify")
	}
}

// Every browser behind Docker port mapping shares one source IP, so the login
// and password-change throttle buckets must be independent: locking one must
// not lock the other for the same client IP.
func TestPasswordChangeThrottleBucketIsIndependent(t *testing.T) {
	t.Run("password lock does not lock login", func(t *testing.T) {
		handler, _ := newPasswordTestHandler(t)
		for i := 1; i <= 5; i++ {
			if rec := doPasswordChange(t, handler, "wrong-old", "new-pass-1"); rec.Code != http.StatusUnauthorized {
				t.Fatalf("failure #%d: %d %s", i, rec.Code, rec.Body.String())
			}
		}
		if rec := doPasswordChange(t, handler, passwordTestOld, "new-pass-1"); rec.Code != http.StatusTooManyRequests {
			t.Fatalf("password bucket must be locked, got %d %s", rec.Code, rec.Body.String())
		}
		rec := doLoginPost(t, handler, passwordTestOld)
		if rec.Code != http.StatusFound {
			t.Fatalf("login must stay unlocked after password bucket lock: status=%d body=%s", rec.Code, rec.Body.String())
		}
	})

	t.Run("login lock does not lock password change", func(t *testing.T) {
		handler, manager := newPasswordTestHandler(t)
		for i := 1; i <= 5; i++ {
			if rec := doLoginPost(t, handler, "wrong-password"); rec.Code != http.StatusUnauthorized {
				t.Fatalf("login failure #%d: %d %s", i, rec.Code, rec.Body.String())
			}
		}
		if rec := doLoginPost(t, handler, passwordTestOld); rec.Code != http.StatusTooManyRequests {
			t.Fatalf("login bucket must be locked, got %d %s", rec.Code, rec.Body.String())
		}
		rec := doPasswordChange(t, handler, passwordTestOld, "new-pass-1")
		if rec.Code != http.StatusOK {
			t.Fatalf("password change must stay unlocked after login bucket lock: status=%d body=%s", rec.Code, rec.Body.String())
		}
		if !manager.Verify(auth.DefaultUsername, "new-pass-1") {
			t.Fatal("password change must take effect while login bucket is locked")
		}
	})
}
