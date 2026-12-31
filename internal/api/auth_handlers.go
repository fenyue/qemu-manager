package api

import (
	"bytes"
	"html/template"
	"net/http"
	"strconv"
	"strings"
	"time"

	"qemu-manager/internal/auth"
	"qemu-manager/web"
)

// loginView is the data passed to the embedded login page.
type loginView struct {
	Next      string
	Username  string
	Error     string
	StyleHref string
}

// handleLoginGet renders the login form. It never calls the API, which keeps
// the 401 redirect in api.js from looping.
func (s *Server) handleLoginGet(w http.ResponseWriter, r *http.Request) {
	s.renderLogin(w, r, safeNext(r.URL.Query().Get("next")), "", http.StatusOK)
}

// handleLoginPost verifies the password. Only the source IP and the outcome are
// logged; the submitted password is never written anywhere.
func (s *Server) handleLoginPost(w http.ResponseWriter, r *http.Request) {
	if s.auth == nil {
		http.Error(w, "登录未启用", http.StatusServiceUnavailable)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	if err := r.ParseForm(); err != nil {
		s.renderLogin(w, r, "/", "请求格式错误", http.StatusBadRequest)
		return
	}
	next := safeNext(r.PostFormValue("next"))
	ip := clientIP(r)
	if retry, locked := s.auth.Locked(ip); locked {
		seconds := int(retry.Seconds())
		if seconds < 1 {
			seconds = 1
		}
		w.Header().Set("Retry-After", strconv.Itoa(seconds))
		s.logger.Warn("login locked", "ip", ip, "retry_after_s", seconds)
		s.renderLogin(w, r, next, "尝试次数过多，请在 "+strconv.Itoa(seconds)+" 秒后重试", http.StatusTooManyRequests)
		return
	}
	if !s.auth.Verify(r.PostFormValue("username"), r.PostFormValue("password")) {
		s.auth.Failure(ip)
		s.logger.Warn("login failed", "ip", ip)
		s.renderLogin(w, r, next, "账号或密码错误", http.StatusUnauthorized)
		return
	}
	s.auth.Success(ip)
	token, expiry := s.auth.NewSession()
	http.SetCookie(w, &http.Cookie{
		Name:     auth.CookieName,
		Value:    token,
		Path:     "/",
		HttpOnly: true,
		Secure:   s.secureCookie(r),
		SameSite: http.SameSiteStrictMode,
		Expires:  expiry,
		MaxAge:   int(s.auth.TTL().Seconds()),
	})
	s.logger.Info("login succeeded", "ip", ip)
	http.Redirect(w, r, next, http.StatusFound)
}

// handleLogout deletes the session and redirects to the login page.
func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if s.auth != nil {
		if cookie, err := r.Cookie(auth.CookieName); err == nil {
			s.auth.Delete(cookie.Value)
		}
	}
	http.SetCookie(w, &http.Cookie{
		Name:     auth.CookieName,
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		Secure:   s.secureCookie(r),
		SameSite: http.SameSiteStrictMode,
		Expires:  time.Unix(1, 0),
		MaxAge:   -1,
	})
	s.logger.Info("logout", "ip", clientIP(r))
	http.Redirect(w, r, "/login", http.StatusFound)
}

func (s *Server) secureCookie(r *http.Request) bool {
	return s.tlsMode || r.TLS != nil
}

func (s *Server) renderLogin(w http.ResponseWriter, r *http.Request, next, errMsg string, status int) {
	raw, err := web.FS.ReadFile("login.html")
	if err != nil {
		http.Error(w, "登录页不可用", http.StatusInternalServerError)
		return
	}
	tmpl, err := template.New("login").Parse(string(raw))
	if err != nil {
		s.logger.Error("parse login page", "err", err)
		http.Error(w, "登录页不可用", http.StatusInternalServerError)
		return
	}
	var buf bytes.Buffer
	username := r.PostFormValue("username")
	if username == "" {
		username = auth.DefaultUsername
	}
	if err := tmpl.Execute(&buf, loginView{Next: next, Username: username, Error: errMsg, StyleHref: s.assetURL("style.css")}); err != nil {
		s.logger.Error("render login page", "err", err)
		http.Error(w, "登录页不可用", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = w.Write(buf.Bytes())
}

// safeNext only allows same-site absolute paths; anything else becomes "/".
func safeNext(next string) string {
	if next == "" {
		return "/"
	}
	if !strings.HasPrefix(next, "/") || strings.HasPrefix(next, "//") {
		return "/"
	}
	if strings.ContainsAny(next, "\\\r\n") {
		return "/"
	}
	return next
}

func clientIP(r *http.Request) string {
	if host := remoteHost(r.RemoteAddr); host != "" {
		return host
	}
	return "unknown"
}
