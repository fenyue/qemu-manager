package api

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"qemu-manager/internal/app"
	"qemu-manager/internal/auth"
)

const testPassword = "test-password-1"

func newAuthTestServer(t *testing.T, backend Backend, addr string, tlsMode bool) (*Server, *auth.Manager) {
	t.Helper()
	manager := auth.New(auth.Options{StateDir: t.TempDir()})
	if _, err := manager.EnsureInitialized(testPassword); err != nil {
		t.Fatalf("init auth: %v", err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	server := New(Options{
		Backend: backend,
		Token:   testToken,
		Addr:    addr,
		TLS:     tlsMode,
		Auth:    manager,
		Version: "test",
		Logger:  logger,
	})
	return server, manager
}

func newAuthTestHandler(t *testing.T, backend Backend, addr string, tlsMode bool) (http.Handler, *auth.Manager) {
	t.Helper()
	server, manager := newAuthTestServer(t, backend, addr, tlsMode)
	return server.Handler(), manager
}

func loginRequest(t *testing.T, handler http.Handler, host, remoteAddr, origin, next, password string) *httptest.ResponseRecorder {
	t.Helper()
	form := url.Values{"username": {auth.DefaultUsername}, "password": {password}}
	if next != "" {
		form.Set("next", next)
	}
	return doRequest(t, handler, http.MethodPost, "/login", []byte(form.Encode()), requestOptions{
		host:       host,
		remoteAddr: remoteAddr,
		origin:     origin,
		headers:    map[string]string{"Content-Type": "application/x-www-form-urlencoded"},
	})
}

func sessionCookie(t *testing.T, rec *httptest.ResponseRecorder) *http.Cookie {
	t.Helper()
	for _, cookie := range rec.Result().Cookies() {
		if cookie.Name == auth.CookieName && cookie.Value != "" {
			return cookie
		}
	}
	t.Fatalf("no %s cookie in %v", auth.CookieName, rec.Header().Values("Set-Cookie"))
	return nil
}

func TestExternalRequiresLogin(t *testing.T) {
	server, _ := newAuthTestServer(t, &fakeBackend{}, "0.0.0.0:8787", true)
	handler := server.Handler()
	versionedStyle := "/v/" + server.assetVersion + "/style.css"
	const host = "192.168.1.51:8787"
	const remote = "192.168.1.9:40000"
	const origin = "https://192.168.1.51:8787"

	rec := doRequest(t, handler, http.MethodGet, "/api/vms", nil, requestOptions{host: host, remoteAddr: remote})
	if rec.Code != http.StatusUnauthorized || errorCode(t, rec) != "auth_required" {
		t.Fatalf("api without session: %d %s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("Referrer-Policy") != "no-referrer" {
		t.Fatalf("api referrer policy = %q", rec.Header().Get("Referrer-Policy"))
	}
	rec = doRequest(t, handler, http.MethodGet, "/", nil, requestOptions{host: host, remoteAddr: remote})
	if rec.Code != http.StatusFound || !strings.HasPrefix(rec.Header().Get("Location"), "/login?next=") {
		t.Fatalf("index without session: %d %q", rec.Code, rec.Header().Get("Location"))
	}
	rec = doRequest(t, handler, http.MethodGet, "/novnc/vnc.html", nil, requestOptions{host: host, remoteAddr: remote})
	if rec.Code != http.StatusFound {
		t.Fatalf("novnc without session: %d", rec.Code)
	}
	rec = doRequest(t, handler, http.MethodGet, "/ws/vnc/vm1", nil, requestOptions{host: host, remoteAddr: remote})
	if rec.Code != http.StatusUnauthorized || errorCode(t, rec) != "auth_required" {
		t.Fatalf("ws without session: %d %s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("Strict-Transport-Security") != "max-age=31536000" {
		t.Fatalf("HSTS = %q", rec.Header().Get("Strict-Transport-Security"))
	}

	rec = doRequest(t, handler, http.MethodGet, "/login", nil, requestOptions{host: host, remoteAddr: remote})
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "账号") ||
		!strings.Contains(rec.Body.String(), `name="username"`) ||
		!strings.Contains(rec.Body.String(), `value="admin"`) {
		t.Fatalf("login page: %d %s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("login cache = %q", rec.Header().Get("Cache-Control"))
	}
	if rec.Header().Get("Referrer-Policy") != "same-origin" {
		t.Fatalf("login referrer policy = %q", rec.Header().Get("Referrer-Policy"))
	}
	// The login page's stylesheet must load before a session exists.
	if !strings.Contains(rec.Body.String(), `href="`+versionedStyle+`"`) {
		t.Fatalf("login page stylesheet not versioned: %s", rec.Body.String())
	}
	rec = doRequest(t, handler, http.MethodGet, "/style.css", nil, requestOptions{host: host, remoteAddr: remote})
	if rec.Code != http.StatusOK || !strings.Contains(rec.Header().Get("Content-Type"), "text/css") {
		t.Fatalf("login stylesheet: %d %q", rec.Code, rec.Header().Get("Content-Type"))
	}
	rec = doRequest(t, handler, http.MethodGet, versionedStyle, nil, requestOptions{host: host, remoteAddr: remote})
	if rec.Code != http.StatusOK || !strings.Contains(rec.Header().Get("Content-Type"), "text/css") {
		t.Fatalf("versioned login stylesheet: %d %q", rec.Code, rec.Header().Get("Content-Type"))
	}
	if got := rec.Header().Get("Cache-Control"); got != "public, max-age=31536000, immutable" {
		t.Fatalf("versioned stylesheet cache = %q", got)
	}
	// Versioned JS modules still require a session, matching legacy /app.js.
	for _, jsPath := range []string{
		"/v/" + server.assetVersion + "/app.js",
		"/v/" + server.assetVersion + "/api.js",
		"/v/" + server.assetVersion + "/chart.js",
		"/v/" + server.assetVersion + "/ui.js",
		"/app.js",
	} {
		rec = doRequest(t, handler, http.MethodGet, jsPath, nil, requestOptions{host: host, remoteAddr: remote})
		if rec.Code != http.StatusFound || !strings.HasPrefix(rec.Header().Get("Location"), "/login?next=") {
			t.Fatalf("%s without session: %d %q", jsPath, rec.Code, rec.Header().Get("Location"))
		}
	}
	wrongVersionStyle := "/v/"
	if server.assetVersion == "0000000000000000" {
		wrongVersionStyle += "1111111111111111"
	} else {
		wrongVersionStyle += "0000000000000000"
	}
	wrongVersionStyle += "/style.css"
	rec = doRequest(t, handler, http.MethodGet, wrongVersionStyle, nil, requestOptions{host: host, remoteAddr: remote})
	if rec.Code == http.StatusOK {
		t.Fatalf("wrong-version stylesheet served without session: %d", rec.Code)
	}
	rec = doRequest(t, handler, http.MethodGet, "/login?next=%2Fapi%2Fvms", nil, requestOptions{host: host, remoteAddr: remote})
	if !strings.Contains(rec.Body.String(), `name="next" value="/api/vms"`) {
		t.Fatalf("login next missing: %s", rec.Body.String())
	}
	rec = doRequest(t, handler, http.MethodGet, "/login?next=%2F%2Fevil.example", nil, requestOptions{host: host, remoteAddr: remote})
	if !strings.Contains(rec.Body.String(), `name="next" value="/"`) {
		t.Fatalf("unsafe next not neutralised: %s", rec.Body.String())
	}

	rec = loginRequest(t, handler, host, remote, origin, "/api/vms", "wrong-password")
	if rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Body.String(), "账号或密码错误") {
		t.Fatalf("wrong login: %d %s", rec.Code, rec.Body.String())
	}
	// A valid password with the wrong account must fail identically.
	form := url.Values{"username": {"other"}, "password": {testPassword}}
	rec = doRequest(t, handler, http.MethodPost, "/login", []byte(form.Encode()), requestOptions{
		host:       host,
		remoteAddr: remote,
		origin:     origin,
		headers:    map[string]string{"Content-Type": "application/x-www-form-urlencoded"},
	})
	if rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Body.String(), "账号或密码错误") {
		t.Fatalf("wrong username: %d %s", rec.Code, rec.Body.String())
	}
	// Cross-origin login POST is rejected before the password is checked.
	rec = loginRequest(t, handler, host, remote, "https://evil.example", "/", testPassword)
	if rec.Code != http.StatusForbidden || errorCode(t, rec) != "origin_forbidden" {
		t.Fatalf("cross-origin login: %d %s", rec.Code, rec.Body.String())
	}

	rec = loginRequest(t, handler, host, remote, origin, "/novnc/vnc.html", testPassword)
	if rec.Code != http.StatusFound || rec.Header().Get("Location") != "/novnc/vnc.html" {
		t.Fatalf("login: %d location=%q body=%s", rec.Code, rec.Header().Get("Location"), rec.Body.String())
	}
	cookie := sessionCookie(t, rec)
	if !cookie.Secure || !cookie.HttpOnly {
		t.Fatalf("cookie flags: secure=%v httpOnly=%v", cookie.Secure, cookie.HttpOnly)
	}
	if cookie.SameSite != http.SameSiteStrictMode {
		t.Fatalf("SameSite = %v", cookie.SameSite)
	}
	authHeader := map[string]string{"Cookie": cookie.Name + "=" + cookie.Value}

	rec = doRequest(t, handler, http.MethodGet, "/api/vms", nil, requestOptions{
		host: host, remoteAddr: remote, headers: authHeader,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("api with session: %d %s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, handler, http.MethodGet, "/novnc/vnc.html", nil, requestOptions{
		host: host, remoteAddr: remote, headers: authHeader,
	})
	if rec.Code != http.StatusOK || !strings.Contains(rec.Header().Get("Content-Security-Policy"), "unsafe-inline") {
		t.Fatalf("novnc with session: %d csp=%q", rec.Code, rec.Header().Get("Content-Security-Policy"))
	}
	rec = doRequest(t, handler, http.MethodPost, "/api/vms", []byte(`{}`), requestOptions{
		host: host, remoteAddr: remote, origin: origin, token: testToken, headers: authHeader,
	})
	if rec.Code == http.StatusUnauthorized || rec.Code == http.StatusForbidden {
		t.Fatalf("authenticated write rejected: %d %s", rec.Code, rec.Body.String())
	}

	// Logout invalidates the in-memory token.
	rec = doRequest(t, handler, http.MethodGet, "/logout", nil, requestOptions{
		host: host, remoteAddr: remote, headers: authHeader,
	})
	if rec.Code != http.StatusFound || rec.Header().Get("Location") != "/login" {
		t.Fatalf("logout: %d %q", rec.Code, rec.Header().Get("Location"))
	}
	rec = doRequest(t, handler, http.MethodGet, "/api/vms", nil, requestOptions{
		host: host, remoteAddr: remote, headers: authHeader,
	})
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("old cookie still valid: %d", rec.Code)
	}
}

func TestMultipleSessionsStayValid(t *testing.T) {
	handler, _ := newAuthTestHandler(t, &fakeBackend{}, "0.0.0.0:8787", true)
	const host = "192.168.1.51:8787"
	const origin = "https://192.168.1.51:8787"

	// Two devices log in independently; neither cookie may evict the other.
	recA := loginRequest(t, handler, host, "192.168.1.10:40000", origin, "/", testPassword)
	recB := loginRequest(t, handler, host, "192.168.1.11:40000", origin, "/", testPassword)
	if recA.Code != http.StatusFound || recB.Code != http.StatusFound {
		t.Fatalf("login A=%d B=%d", recA.Code, recB.Code)
	}
	cookieA := sessionCookie(t, recA)
	cookieB := sessionCookie(t, recB)
	if cookieA.Value == cookieB.Value {
		t.Fatal("two logins must receive distinct session tokens")
	}
	for _, cookie := range []*http.Cookie{cookieA, cookieB} {
		rec := doRequest(t, handler, http.MethodGet, "/api/vms", nil, requestOptions{
			host:       host,
			remoteAddr: "192.168.1.12:40000",
			headers:    map[string]string{"Cookie": cookie.Name + "=" + cookie.Value},
		})
		if rec.Code != http.StatusOK {
			t.Fatalf("session %s rejected: %d %s", cookie.Value[:6], rec.Code, rec.Body.String())
		}
	}
}

func TestLoopbackBypassAndHostRule(t *testing.T) {
	handler, _ := newAuthTestHandler(t, &fakeBackend{}, "127.0.0.1:8787", false)

	rec := doRequest(t, handler, http.MethodGet, "/api/vms", nil, requestOptions{
		host: "127.0.0.1:8787", remoteAddr: "127.0.0.1:5555",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("loopback bypass: %d %s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, handler, http.MethodGet, "/", nil, requestOptions{
		host: "localhost:8787", remoteAddr: "[::1]:5555",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("localhost bypass: %d", rec.Code)
	}
	rec = doRequest(t, handler, http.MethodGet, "/api/vms", nil, requestOptions{
		host: "127.0.0.1:8787", remoteAddr: "192.168.1.9:5555",
	})
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("non-loopback peer must log in: %d", rec.Code)
	}

	// External listener: a request from this machine via the LAN IP still has to
	// log in, because only the Host half is loopback.
	external, _ := newAuthTestHandler(t, &fakeBackend{}, "0.0.0.0:8787", false)
	rec = doRequest(t, external, http.MethodGet, "/api/vms", nil, requestOptions{
		host: "192.168.1.51:8787", remoteAddr: "127.0.0.1:5555",
	})
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("LAN host from loopback peer must log in: %d", rec.Code)
	}
}

func TestExternalHostAndOrigin(t *testing.T) {
	handler, _ := newAuthTestHandler(t, &fakeBackend{}, "0.0.0.0:8787", false)
	opts := requestOptions{host: "192.168.1.51:8787", remoteAddr: "192.168.1.9:1"}

	rec := doRequest(t, handler, http.MethodGet, "/api/vms", nil, opts)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("same origin without session: %d", rec.Code)
	}
	opts.origin = "http://evil.example"
	rec = doRequest(t, handler, http.MethodGet, "/api/vms", nil, opts)
	if rec.Code != http.StatusForbidden || errorCode(t, rec) != "origin_forbidden" {
		t.Fatalf("evil origin: %d %s", rec.Code, rec.Body.String())
	}
	opts.origin = "http://192.168.1.51:8787"
	rec = doRequest(t, handler, http.MethodGet, "/api/vms", nil, opts)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("matching origin must reach auth: %d", rec.Code)
	}
	opts.origin = "http://192.168.1.51:9999"
	rec = doRequest(t, handler, http.MethodGet, "/api/vms", nil, opts)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("wrong-port origin: %d", rec.Code)
	}
}

func TestLoginRateLimit(t *testing.T) {
	handler, _ := newAuthTestHandler(t, &fakeBackend{}, "0.0.0.0:8787", false)
	const host = "192.168.1.51:8787"
	const remote = "192.168.1.9:40000"
	for i := 0; i < 5; i++ {
		rec := loginRequest(t, handler, host, remote, "", "/", "wrong-password")
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("attempt %d: %d", i+1, rec.Code)
		}
	}
	rec := loginRequest(t, handler, host, remote, "", "/", testPassword)
	if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") == "" {
		t.Fatalf("locked login: %d retry=%q", rec.Code, rec.Header().Get("Retry-After"))
	}
	// A different source IP is not locked.
	rec = loginRequest(t, handler, host, "192.168.1.10:40000", "", "/", testPassword)
	if rec.Code != http.StatusFound {
		t.Fatalf("other IP login: %d %s", rec.Code, rec.Body.String())
	}
}

func TestNoVNCRoutes(t *testing.T) {
	handler := newTestHandler(t, &fakeBackend{})

	rec := doRequest(t, handler, http.MethodGet, "/novnc/", nil, requestOptions{})
	if rec.Code != http.StatusFound || rec.Header().Get("Location") != "/novnc/vnc.html" {
		t.Fatalf("/novnc/: %d %q", rec.Code, rec.Header().Get("Location"))
	}
	rec = doRequest(t, handler, http.MethodGet, "/novnc", nil, requestOptions{})
	if rec.Code < 300 || rec.Code >= 400 || rec.Header().Get("Location") != "/novnc/" {
		t.Fatalf("/novnc: %d %q", rec.Code, rec.Header().Get("Location"))
	}
	rec = doRequest(t, handler, http.MethodGet, "/novnc/../README.md", nil, requestOptions{})
	if rec.Code == http.StatusOK {
		t.Fatalf("path traversal served content: %s", rec.Body.String())
	}
	rec = doRequest(t, handler, http.MethodGet, "/novnc/vnc.html", nil, requestOptions{})
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "noVNC") {
		t.Fatalf("vnc.html: %d %s", rec.Code, rec.Body.String()[:min(len(rec.Body.String()), 200)])
	}
	if !strings.Contains(rec.Header().Get("Content-Security-Policy"), "connect-src 'self' ws: wss:") {
		t.Fatalf("novnc CSP = %q", rec.Header().Get("Content-Security-Policy"))
	}
	if !strings.Contains(rec.Header().Get("Cache-Control"), "max-age=") {
		t.Fatalf("novnc cache = %q", rec.Header().Get("Cache-Control"))
	}
	rec = doRequest(t, handler, http.MethodGet, "/novnc/app/styles/base.css", nil, requestOptions{})
	if rec.Code != http.StatusOK || !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/css") {
		t.Fatalf("novnc css: %d %q", rec.Code, rec.Header().Get("Content-Type"))
	}
	rec = doRequest(t, handler, http.MethodGet, "/novnc/does-not-exist.js", nil, requestOptions{})
	if rec.Code != http.StatusNotFound {
		t.Fatalf("missing novnc file: %d", rec.Code)
	}

	rec = doRequest(t, handler, http.MethodGet, "/console/vm%201", nil, requestOptions{})
	if rec.Code != http.StatusFound {
		t.Fatalf("console: %d", rec.Code)
	}
	location, err := url.Parse(rec.Header().Get("Location"))
	if err != nil {
		t.Fatalf("console location: %v", err)
	}
	if location.Path != "/novnc/vnc.html" {
		t.Fatalf("console path = %q", location.Path)
	}
	query := location.Query()
	if query.Get("path") != "/ws/vnc/vm 1" {
		t.Fatalf("console ws path = %q", query.Get("path"))
	}
	for key, want := range map[string]string{
		"autoconnect": "1", "resize": "scale", "reconnect": "1", "view_only": "0",
	} {
		if query.Get(key) != want {
			t.Fatalf("console %s = %q", key, query.Get(key))
		}
	}

	stopped := &fakeBackend{getFn: func(context.Context, string) (app.VMView, error) {
		return app.VMView{ID: "vm1", State: "stopped"}, nil
	}}
	rec = doRequest(t, newTestHandler(t, stopped), http.MethodGet, "/ws/vnc/vm1", nil, requestOptions{})
	if rec.Code != http.StatusConflict || errorCode(t, rec) != "vnc_unavailable" {
		t.Fatalf("ws on stopped VM: %d %s", rec.Code, rec.Body.String())
	}
}

func TestVNCWebSocketProxy(t *testing.T) {
	echo, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("echo listen: %v", err)
	}
	t.Cleanup(func() { _ = echo.Close() })
	go func() {
		for {
			conn, err := echo.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				_, _ = io.Copy(c, c)
			}(conn)
		}
	}()
	port := echo.Addr().(*net.TCPAddr).Port
	var invalidations int32
	backend := &fakeBackend{
		getFn: func(_ context.Context, id string) (app.VMView, error) {
			return app.VMView{
				ID:      id,
				State:   "running",
				Display: app.DisplayView{VNCPort: port, BindHost: "127.0.0.1"},
			}, nil
		},
		invalidateVNCClientsFn: func(string) { atomic.AddInt32(&invalidations, 1) },
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	server := New(Options{
		Backend: backend,
		Token:   testToken,
		Addr:    "0.0.0.0:8787",
		Version: "test",
		Logger:  logger,
	})
	ts := httptest.NewServer(server.Handler())
	t.Cleanup(ts.Close)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws/vnc/vm1"
	conn, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.CloseNow()

	payload := []byte("hello-vnc")
	if err := conn.Write(ctx, websocket.MessageBinary, payload); err != nil {
		t.Fatalf("write: %v", err)
	}
	typ, got, err := conn.Read(ctx)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if typ != websocket.MessageBinary || string(got) != string(payload) {
		t.Fatalf("echo = %v %q", typ, got)
	}
	// Opening a console must invalidate the cached QMP snapshot once.
	waitForInvalidations := func(want int32) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if atomic.LoadInt32(&invalidations) >= want {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("cache invalidations = %d, want at least %d", atomic.LoadInt32(&invalidations), want)
	}
	waitForInvalidations(1)
	_ = conn.Close(websocket.StatusNormalClosure, "")
	// Closing it must invalidate again so the next list poll re-queries QMP.
	waitForInvalidations(2)
}

func TestSecurityHeadersTLSAndLoginCSP(t *testing.T) {
	handler, _ := newAuthTestHandler(t, &fakeBackend{}, "127.0.0.1:8787", true)
	rec := doRequest(t, handler, http.MethodGet, "/login", nil, requestOptions{})
	if rec.Header().Get("Strict-Transport-Security") != "max-age=31536000" {
		t.Fatalf("HSTS = %q", rec.Header().Get("Strict-Transport-Security"))
	}
	if !strings.Contains(rec.Header().Get("Content-Security-Policy"), "script-src 'self'") ||
		strings.Contains(rec.Header().Get("Content-Security-Policy"), "unsafe-inline") {
		t.Fatalf("login CSP = %q", rec.Header().Get("Content-Security-Policy"))
	}
}

func TestSafeNext(t *testing.T) {
	cases := map[string]string{
		"":                "/",
		"/api/vms":        "/api/vms",
		"//evil.example":  "/",
		"https://evil.io": "/",
		"/ok?x=1":         "/ok?x=1",
		"/back\\slash":    "/",
	}
	for in, want := range cases {
		if got := safeNext(in); got != want {
			t.Fatalf("safeNext(%q) = %q, want %q", in, got, want)
		}
	}
}
