package api

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"qemu-manager/internal/qmerr"
	"qemu-manager/web"
)

// handleIndex serves the embedded index.html with the token and versioned
// asset URLs injected. The token is injected only here, and the page must
// never be cached.
func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	data, err := web.FS.ReadFile("index.html")
	if err != nil {
		writeError(w, qmerr.Wrap("internal", 500, "读取内嵌页面失败", err))
		return
	}
	body := bytes.ReplaceAll(data, []byte("__QM_STYLE_CSS__"), []byte(s.assetURL("style.css")))
	body = bytes.ReplaceAll(body, []byte("__QM_APP_JS__"), []byte(s.assetURL("app.js")))
	body = bytes.ReplaceAll(body, []byte("__QM_TOKEN__"), []byte(s.token))
	w.Header().Set("Cache-Control", "no-store")
	s.serveStaticContent(w, r, "index.html", body, "text/html; charset=utf-8")
}

// staticAssetSpec lists the embedded files exposed under the versioned prefix.
// The order is part of the assetVersion hash contract: reordering it changes
// every URL even when no file content changes.
type staticAssetSpec struct {
	name        string
	contentType string
}

var staticAssetSpecs = []staticAssetSpec{
	{name: "app.js", contentType: "text/javascript; charset=utf-8"},
	{name: "api.js", contentType: "text/javascript; charset=utf-8"},
	{name: "chart.js", contentType: "text/javascript; charset=utf-8"},
	{name: "ui.js", contentType: "text/javascript; charset=utf-8"},
	{name: "style.css", contentType: "text/css; charset=utf-8"},
}

// assetEntry is one precomputed embedded asset. Reading, ETag and gzip work
// happens once in New so requests only copy bytes and compare headers.
type assetEntry struct {
	contentType string
	etag        string
	data        []byte
	gzip        []byte
}

// immutableAssetCacheControl is only used for versioned URLs whose content is
// pinned by the hash in the path.
const immutableAssetCacheControl = "public, max-age=31536000, immutable"

// buildStaticAssets loads the whitelisted assets from web.FS and derives the
// shared bundle version: sha256 over name+"\x00"+content for each file in
// staticAssetSpecs order, first 16 hex characters. Failing to read an embedded
// file is a build error and panics, matching the noVNC FS setup in New.
func buildStaticAssets() (string, map[string]assetEntry) {
	hasher := sha256.New()
	entries := make(map[string]assetEntry, len(staticAssetSpecs))
	for _, spec := range staticAssetSpecs {
		data, err := web.FS.ReadFile(spec.name)
		if err != nil {
			panic("api: embedded static asset " + spec.name + " is missing: " + err.Error())
		}
		hasher.Write([]byte(spec.name))
		hasher.Write([]byte{0})
		hasher.Write(data)
		entry := assetEntry{
			contentType: spec.contentType,
			etag:        staticContentETag(data),
			data:        data,
		}
		if isCompressibleContentType(spec.contentType) {
			zipped, err := gzipBytes(data)
			if err != nil {
				panic("api: precompress embedded static asset " + spec.name + ": " + err.Error())
			}
			entry.gzip = zipped
		}
		entries[spec.name] = entry
	}
	return hex.EncodeToString(hasher.Sum(nil))[:16], entries
}

func (s *Server) assetURL(name string) string {
	return "/v/" + s.assetVersion + "/" + name
}

// handleStatic serves one embedded asset by exact name. There is deliberately no
// file server and no path joining, so directory traversal is impossible. Legacy
// unversioned routes keep no-cache semantics; the immutable versioned route
// uses handleVersionedAsset.
func (s *Server) handleStatic(name string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		entry, ok := s.assets[name]
		if !ok {
			writeError(w, qmerr.Wrap("internal", 500, "读取内嵌资源失败", fmt.Errorf("未知内嵌资源 %q", name)))
			return
		}
		w.Header().Set("Cache-Control", "no-cache")
		s.servePreparedAsset(w, r, name, entry)
	}
}

// handleVersionedAsset serves one whitelisted asset under the content-derived
// version prefix. A stale version or non-whitelisted name is a plain 404 so old
// URLs never silently receive different bytes.
func (s *Server) handleVersionedAsset(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("file")
	entry, ok := s.assets[name]
	if !ok || r.PathValue("ver") != s.assetVersion {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Cache-Control", immutableAssetCacheControl)
	s.servePreparedAsset(w, r, name, entry)
}

// servePreparedAsset writes one precomputed entry. Callers set Cache-Control
// before calling. ETag/If-None-Match 304 and gzip negotiation behave exactly
// like serveStaticContent; 304 responses carry no Content-Encoding.
func (s *Server) servePreparedAsset(w http.ResponseWriter, r *http.Request, name string, entry assetEntry) {
	w.Header().Set("Content-Type", entry.contentType)
	w.Header().Set("ETag", entry.etag)
	if entry.gzip != nil {
		w.Header().Set("Vary", "Accept-Encoding")
	}
	if ifNoneMatchHit(r.Header.Get("If-None-Match"), entry.etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	payload := entry.data
	if entry.gzip != nil && acceptsGzip(r.Header.Get("Accept-Encoding")) {
		payload = entry.gzip
		w.Header().Set("Content-Encoding", "gzip")
	}
	w.WriteHeader(http.StatusOK)
	if _, err := w.Write(payload); err != nil {
		s.logger.Warn("写入静态资源失败", "name", name, "error", err)
	}
}

// serveStaticContent writes one in-memory asset. It always advertises a weak
// ETag and honors If-None-Match with an empty 304; compressible text bodies are
// gzipped when the client accepts it. Callers set Cache-Control before calling
// so no-store/no-cache semantics are preserved, and middleware has already set
// CSP and the other security headers.
func (s *Server) serveStaticContent(w http.ResponseWriter, r *http.Request, name string, data []byte, contentType string) {
	w.Header().Set("Content-Type", contentType)
	etag := staticContentETag(data)
	w.Header().Set("ETag", etag)
	compressible := isCompressibleContentType(contentType)
	if compressible {
		w.Header().Set("Vary", "Accept-Encoding")
	}
	if ifNoneMatchHit(r.Header.Get("If-None-Match"), etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	payload := data
	if compressible && acceptsGzip(r.Header.Get("Accept-Encoding")) {
		compressed, err := gzipBytes(data)
		if err != nil {
			writeError(w, qmerr.Wrap("internal", 500, "静态资源压缩失败", err))
			return
		}
		payload = compressed
		w.Header().Set("Content-Encoding", "gzip")
	}
	w.WriteHeader(http.StatusOK)
	if _, err := w.Write(payload); err != nil {
		s.logger.Warn("写入静态资源失败", "name", name, "error", err)
	}
}

// staticContentETag derives a validator from the response body. Embedded files
// have no reliable mtime, and the weak form is valid across gzip/identity
// codings of the same representation.
func staticContentETag(data []byte) string {
	sum := sha256.Sum256(data)
	return `W/"` + hex.EncodeToString(sum[:16]) + `"`
}

// ifNoneMatchHit implements If-None-Match weak comparison: comma-separated
// candidates, "*" matches anything, and the W/ prefix is ignored on both sides.
func ifNoneMatchHit(header, etag string) bool {
	for _, candidate := range strings.Split(header, ",") {
		candidate = strings.TrimSpace(candidate)
		if candidate == "" {
			continue
		}
		if candidate == "*" {
			return true
		}
		if strings.TrimPrefix(candidate, "W/") == strings.TrimPrefix(etag, "W/") {
			return true
		}
	}
	return false
}

// acceptsGzip reports whether Accept-Encoding permits gzip. q=0 opts out;
// wildcard encodings are deliberately not treated as gzip.
func acceptsGzip(header string) bool {
	for _, part := range strings.Split(header, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		encoding := part
		quality := 1.0
		if idx := strings.IndexByte(part, ';'); idx >= 0 {
			encoding = strings.TrimSpace(part[:idx])
			for _, param := range strings.Split(part[idx+1:], ";") {
				param = strings.TrimSpace(param)
				if strings.HasPrefix(strings.ToLower(param), "q=") {
					q, err := strconv.ParseFloat(strings.TrimSpace(param[2:]), 64)
					if err != nil {
						q = 0
					}
					quality = q
				}
			}
		}
		if strings.EqualFold(encoding, "gzip") && quality > 0 {
			return true
		}
	}
	return false
}

func isCompressibleContentType(contentType string) bool {
	ct := strings.ToLower(contentType)
	if idx := strings.IndexByte(ct, ';'); idx >= 0 {
		ct = strings.TrimSpace(ct[:idx])
	}
	return strings.HasPrefix(ct, "text/") ||
		ct == "application/json" ||
		strings.HasSuffix(ct, "+json") ||
		strings.Contains(ct, "javascript")
}

func gzipBytes(data []byte) ([]byte, error) {
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(data); err != nil {
		return nil, fmt.Errorf("gzip 压缩失败：%w", err)
	}
	if err := zw.Close(); err != nil {
		return nil, fmt.Errorf("gzip 压缩失败：%w", err)
	}
	return buf.Bytes(), nil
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
