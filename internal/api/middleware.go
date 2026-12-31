package api

import (
	"crypto/subtle"
	"net"
	"net/http"
	"net/url"
	"runtime/debug"
	"strings"
	"time"

	"qemu-manager/internal/auth"
	"qemu-manager/internal/config"
	"qemu-manager/internal/qmerr"
)

const (
	strictCSP = "default-src 'self'; img-src 'self' data:; style-src 'self'; script-src 'self'; frame-ancestors 'none'"

	// noVNCCSP relaxes inline script/style and WebSocket connections for the
	// vendored noVNC page only. Every other route keeps strictCSP.
	noVNCCSP = "default-src 'self'; script-src 'self' 'unsafe-inline'; " +
		"style-src 'self' 'unsafe-inline'; img-src 'self' data: blob:; " +
		"connect-src 'self' ws: wss:; font-src 'self' data:; worker-src 'self' blob:; frame-ancestors 'none'"
)

func (s *Server) securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		if r.URL.Path == "/login" {
			// Chrome/Edge emit "Origin: null" on a form POST when the document
			// policy is no-referrer, which would fail the same-origin check.
			// The login page has no external resources, so same-origin is safe.
			h.Set("Referrer-Policy", "same-origin")
		} else {
			h.Set("Referrer-Policy", "no-referrer")
		}
		if strings.HasPrefix(r.URL.Path, "/novnc/") {
			h.Set("Content-Security-Policy", noVNCCSP)
		} else {
			h.Set("Content-Security-Policy", strictCSP)
			if strings.HasPrefix(r.URL.Path, "/api/") {
				// API payloads are session-visible; a shared cache must never
				// replay them to an unauthenticated client.
				h.Set("Cache-Control", "no-store")
			}
		}
		if s.tlsMode {
			h.Set("Strict-Transport-Security", "max-age=31536000")
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) hostMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !s.hostAllowed(r.Host) {
			writeError(w, qmerr.New("host_forbidden", 403, "Host 不在允许列表内").
				WithDetail("host", r.Host))
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) originMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("Origin")
		if origin != "" && !s.originAllowed(origin, r.Host) {
			writeError(w, qmerr.New("origin_forbidden", 403, "Origin 不在允许列表内").
				WithDetail("origin", origin))
			return
		}
		next.ServeHTTP(w, r)
	})
}

// authMiddleware gates every route except /login and /logout. Loopback requests
// (both RemoteAddr and Host are loopback) stay login-free so local use is
// unchanged; a request arriving over the LAN IP must carry a valid session even
// when it originates on this machine.
func (s *Server) authMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.auth == nil || s.isAuthExempt(r.URL.Path) || s.isLoopbackRequest(r) {
			next.ServeHTTP(w, r)
			return
		}
		if cookie, err := r.Cookie(auth.CookieName); err == nil && s.auth.Valid(cookie.Value) {
			next.ServeHTTP(w, r)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/api/") || strings.HasPrefix(r.URL.Path, "/ws/") {
			writeError(w, qmerr.New(qmerr.CodeAuthRequired, 401, "需要登录"))
			return
		}
		target := "/login?next=" + url.QueryEscape(r.URL.RequestURI())
		http.Redirect(w, r, target, http.StatusFound)
	})
}

func (s *Server) tokenMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isWriteMethod(r.Method) || s.isAuthExempt(r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}
		got := r.Header.Get("X-QM-Token")
		if got == "" {
			writeError(w, qmerr.New("token_missing", 401, "缺少 X-QM-Token 请求头"))
			return
		}
		if !tokenMatches(got, s.token) {
			writeError(w, qmerr.New("token_invalid", 401, "X-QM-Token 无效"))
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) accessLog(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)
		s.logger.Info("http request",
			"method", r.Method,
			"path", r.URL.Path,
			"status", rec.status,
			"duration_ms", time.Since(start).Milliseconds(),
		)
	})
}

func (s *Server) recoverMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if rec := recover(); rec != nil {
				s.logger.Error("http panic", "method", r.Method, "path", r.URL.Path,
					"panic", rec, "stack", string(debug.Stack()))
				writeError(w, errorf("请求处理发生内部错误"))
			}
		}()
		next.ServeHTTP(w, r)
	})
}

func isWriteMethod(method string) bool {
	switch method {
	case http.MethodPost, http.MethodPatch, http.MethodPut, http.MethodDelete:
		return true
	default:
		return false
	}
}

// isAuthExempt reports whether path may be served without a session. The login
// page links the stylesheet before a session exists; it contains no secrets, so
// serving it unauthenticated is intentional. Only the current versioned
// style.css is exempt under /v/; the JS modules always require a session.
func (s *Server) isAuthExempt(path string) bool {
	if path == "/login" || path == "/logout" || path == "/style.css" {
		return true
	}
	return s.assetVersion != "" && path == "/v/"+s.assetVersion+"/style.css"
}

func tokenMatches(got, want string) bool {
	if got == "" || want == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(got), []byte(want)) == 1
}

// isLoopbackRequest implements the login-free rule: the TCP peer must be a
// loopback address AND the Host header must name loopback. Visiting via the LAN
// IP from the same machine therefore still requires a session.
func (s *Server) isLoopbackRequest(r *http.Request) bool {
	remoteIP := remoteHost(r.RemoteAddr)
	if remoteIP == "" || !config.IsLoopbackHost(remoteIP) {
		return false
	}
	host := hostWithoutPort(r.Host)
	switch strings.ToLower(strings.Trim(host, "[]")) {
	case "127.0.0.1", "localhost", "::1":
		return true
	default:
		return false
	}
}

func remoteHost(remoteAddr string) string {
	if host, _, err := net.SplitHostPort(remoteAddr); err == nil {
		return strings.Trim(host, "[]")
	}
	if ip := net.ParseIP(strings.Trim(remoteAddr, "[]")); ip != nil {
		return ip.String()
	}
	return ""
}

func hostWithoutPort(host string) string {
	host = strings.TrimSpace(host)
	if name, _, err := net.SplitHostPort(host); err == nil {
		return strings.Trim(name, "[]")
	}
	return strings.Trim(host, "[]")
}

// hostAllowed implements the Host policy. Loopback mode keeps the strict
// allowlist from design.md §9.1: only 127.0.0.1:<port> and localhost:<port>.
// External mode accepts any non-empty Host; originMiddleware then enforces
// same-origin for state-changing and WebSocket requests.
func (s *Server) hostAllowed(host string) bool {
	host = strings.TrimSpace(host)
	if host == "" {
		return false
	}
	if s.external {
		return true
	}
	lower := strings.ToLower(host)
	name, port, ok := splitHostPort(lower)
	if !ok {
		return false
	}
	if name != "127.0.0.1" && name != "localhost" {
		return false
	}
	return port == s.listenPort()
}

func (s *Server) originAllowed(origin, requestHost string) bool {
	u, err := url.Parse(origin)
	if err != nil || u.User != nil || u.RawQuery != "" || u.Fragment != "" ||
		(u.Path != "" && u.Path != "/") {
		return false
	}
	wantScheme := "http"
	if s.tlsMode {
		wantScheme = "https"
	}
	if u.Scheme != wantScheme {
		return false
	}
	if s.external {
		return sameOriginHost(u.Host, requestHost, u.Scheme)
	}
	name, port, ok := splitHostPort(strings.ToLower(u.Host))
	if !ok {
		return false
	}
	if name != "127.0.0.1" && name != "localhost" {
		return false
	}
	return port == s.listenPort()
}

// sameOriginHost compares an Origin host with the request Host, treating an
// omitted port as the scheme default (80/443).
func sameOriginHost(originHost, requestHost, scheme string) bool {
	originName, originPort, ok := splitHostPortOptional(originHost)
	if !ok {
		return false
	}
	requestName, requestPort, ok := splitHostPortOptional(requestHost)
	if !ok {
		return false
	}
	if !strings.EqualFold(strings.Trim(originName, "[]"), strings.Trim(requestName, "[]")) {
		return false
	}
	defaultPort := "80"
	if scheme == "https" {
		defaultPort = "443"
	}
	if originPort == "" {
		originPort = defaultPort
	}
	if requestPort == "" {
		requestPort = defaultPort
	}
	return originPort == requestPort
}

func splitHostPort(host string) (name, port string, ok bool) {
	idx := strings.LastIndexByte(host, ':')
	if idx <= 0 || idx == len(host)-1 {
		return "", "", false
	}
	return host[:idx], host[idx+1:], true
}

// splitHostPortOptional parses host[:port] and tolerates a missing port. IPv6
// literals must be bracketed, as in the Host header grammar.
func splitHostPortOptional(host string) (name, port string, ok bool) {
	host = strings.TrimSpace(host)
	if host == "" {
		return "", "", false
	}
	if name, port, err := net.SplitHostPort(host); err == nil {
		return name, port, true
	}
	return host, "", true
}

func (s *Server) listenPort() string {
	_, port, ok := splitHostPort(strings.ToLower(s.addr))
	if !ok {
		return ""
	}
	return port
}

type statusRecorder struct {
	http.ResponseWriter
	status int
	wrote  bool
}

func (r *statusRecorder) WriteHeader(status int) {
	if r.wrote {
		return
	}
	r.status = status
	r.wrote = true
	r.ResponseWriter.WriteHeader(status)
}

func (r *statusRecorder) Write(p []byte) (int, error) {
	if !r.wrote {
		r.WriteHeader(http.StatusOK)
	}
	return r.ResponseWriter.Write(p)
}

func (r *statusRecorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }
