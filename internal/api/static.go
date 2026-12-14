package api

import (
	"bytes"
	"net"
	"net/http"
	"net/url"
	"strconv"

	"qemu-manager/internal/qmerr"
	"qemu-manager/web"
)

// handleIndex serves the embedded index.html with the token placeholder
// replaced. The token is injected only here, and the page must never be cached.
func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	data, err := web.FS.ReadFile("index.html")
	if err != nil {
		writeError(w, qmerr.Wrap("internal", 500, "读取内嵌页面失败", err))
		return
	}
	body := bytes.ReplaceAll(data, []byte("__QM_TOKEN__"), []byte(s.token))
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}

// handleStatic serves one embedded asset by exact name. There is deliberately no
// file server and no path joining, so directory traversal is impossible.
func (s *Server) handleStatic(name, contentType string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		data, err := web.FS.ReadFile(name)
		if err != nil {
			writeError(w, qmerr.Wrap("internal", 500, "读取内嵌资源失败", err))
			return
		}
		w.Header().Set("Content-Type", contentType)
		w.Header().Set("Cache-Control", "no-cache")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(data)
	}
}

// handleNovNC serves the vendored noVNC tree from the embedded filesystem.
// http.FileServer rejects ".." segments itself, and StripPrefix keeps requests
// inside web/novnc. The empty path is the bare /novnc/ URL, which redirects to
// the full console page.
func (s *Server) handleNovNC(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/novnc/" {
		http.Redirect(w, r, "/novnc/vnc.html", http.StatusFound)
		return
	}
	w.Header().Set("Cache-Control", "public, max-age=300")
	s.novnc.ServeHTTP(w, r)
}

// handleConsole redirects to the noVNC page wired to this VM's WebSocket. The
// VM state is checked when the WebSocket handshake happens, so an offline VM
// still lands on a readable noVNC error instead of a broken page.
func (s *Server) handleConsole(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == "" {
		writeError(w, qmerr.New("invalid_argument", 400, "缺少虚拟机 ID"))
		return
	}
	target := "/novnc/vnc.html?path=" + url.QueryEscape("/ws/vnc/"+id) +
		"&autoconnect=1&resize=scale&reconnect=1&view_only=0"
	http.Redirect(w, r, target, http.StatusFound)
}

// vncTarget is the QEMU VNC endpoint for a VM. BindHost is empty only for
// hand-built test views, where loopback is the sensible default.
func vncTarget(bindHost string, port int) string {
	if bindHost == "" {
		bindHost = "127.0.0.1"
	}
	return net.JoinHostPort(bindHost, strconv.Itoa(port))
}
