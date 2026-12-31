package api

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"strings"
	"testing"

	"qemu-manager/web"
)

func decompressGzip(t *testing.T, body []byte) []byte {
	t.Helper()
	zr, err := gzip.NewReader(bytes.NewReader(body))
	if err != nil {
		t.Fatalf("gzip.NewReader: %v", err)
	}
	out, readErr := io.ReadAll(zr)
	closeErr := zr.Close()
	if readErr != nil {
		t.Fatalf("读取 gzip 响应失败：%v", readErr)
	}
	if closeErr != nil {
		t.Fatalf("关闭 gzip 响应失败：%v", closeErr)
	}
	return out
}

func TestStaticETagNotModified(t *testing.T) {
	handler := newTestHandler(t, &fakeBackend{})
	first := doRequest(t, handler, http.MethodGet, "/app.js", nil, requestOptions{})
	if first.Code != http.StatusOK {
		t.Fatalf("app.js status = %d", first.Code)
	}
	etag := first.Header().Get("ETag")
	if !strings.HasPrefix(etag, "W/\"") || len(etag) < 6 {
		t.Fatalf("app.js ETag = %q", etag)
	}

	second := doRequest(t, handler, http.MethodGet, "/app.js", nil, requestOptions{
		headers: map[string]string{"If-None-Match": etag},
	})
	if second.Code != http.StatusNotModified {
		t.Fatalf("If-None-Match status = %d, want 304", second.Code)
	}
	if second.Body.Len() != 0 {
		t.Fatalf("304 body must be empty, got %d bytes", second.Body.Len())
	}
	if got := second.Header().Get("ETag"); got != etag {
		t.Fatalf("304 ETag = %q, want %q", got, etag)
	}
	if got := second.Header().Get("Cache-Control"); got != "no-cache" {
		t.Fatalf("304 Cache-Control = %q, want no-cache", got)
	}

	listed := doRequest(t, handler, http.MethodGet, "/app.js", nil, requestOptions{
		headers: map[string]string{"If-None-Match": "\"other\", " + etag},
	})
	if listed.Code != http.StatusNotModified {
		t.Fatalf("listed If-None-Match status = %d, want 304", listed.Code)
	}

	miss := doRequest(t, handler, http.MethodGet, "/app.js", nil, requestOptions{
		headers: map[string]string{"If-None-Match": "W/\"0000000000000000\""},
	})
	if miss.Code != http.StatusOK {
		t.Fatalf("non-matching If-None-Match status = %d, want 200", miss.Code)
	}
	if miss.Body.Len() == 0 {
		t.Fatal("non-matching If-None-Match returned an empty body")
	}
}

func TestStaticGzipAndIdentity(t *testing.T) {
	server := newTestServer(t, &fakeBackend{})
	handler := server.Handler()
	appJS, err := web.FS.ReadFile("app.js")
	if err != nil {
		t.Fatalf("read embedded app.js: %v", err)
	}
	styleCSS, err := web.FS.ReadFile("style.css")
	if err != nil {
		t.Fatalf("read embedded style.css: %v", err)
	}
	indexHTML, err := web.FS.ReadFile("index.html")
	if err != nil {
		t.Fatalf("read embedded index.html: %v", err)
	}
	// The index page is served with its token and versioned asset placeholders
	// replaced; assert the exact rendered bytes rather than falling back to
	// whatever came back.
	indexBody := bytes.ReplaceAll(indexHTML, []byte("__QM_STYLE_CSS__"), []byte(server.assetURL("style.css")))
	indexBody = bytes.ReplaceAll(indexBody, []byte("__QM_APP_JS__"), []byte(server.assetURL("app.js")))
	indexBody = bytes.ReplaceAll(indexBody, []byte("__QM_TOKEN__"), []byte(testToken))
	if len(indexBody) == 0 || bytes.Contains(indexBody, []byte("__QM_TOKEN__")) ||
		bytes.Contains(indexBody, []byte("__QM_STYLE_CSS__")) ||
		bytes.Contains(indexBody, []byte("__QM_APP_JS__")) {
		t.Fatalf("rendered index body is empty or still holds a placeholder")
	}

	cases := []struct {
		path string
		want []byte
	}{
		{path: "/app.js", want: appJS},
		{path: "/style.css", want: styleCSS},
		{path: "/", want: indexBody},
	}
	for _, tc := range cases {
		t.Run(tc.path, func(t *testing.T) {
			plain := doRequest(t, handler, http.MethodGet, tc.path, nil, requestOptions{})
			if plain.Code != http.StatusOK {
				t.Fatalf("plain status = %d", plain.Code)
			}
			if got := plain.Header().Get("Content-Encoding"); got != "" {
				t.Fatalf("without Accept-Encoding Content-Encoding = %q, want empty", got)
			}
			want := tc.want
			if len(want) == 0 {
				t.Fatalf("expected body for %s must not be empty", tc.path)
			}
			if !bytes.Equal(plain.Body.Bytes(), want) {
				t.Fatalf("plain body differs from embedded source")
			}

			zipped := doRequest(t, handler, http.MethodGet, tc.path, nil, requestOptions{
				headers: map[string]string{"Accept-Encoding": "br, gzip;q=1.0"},
			})
			if zipped.Code != http.StatusOK {
				t.Fatalf("gzip status = %d", zipped.Code)
			}
			if got := zipped.Header().Get("Content-Encoding"); got != "gzip" {
				t.Fatalf("gzip Content-Encoding = %q, want gzip", got)
			}
			if !strings.Contains(zipped.Header().Get("Vary"), "Accept-Encoding") {
				t.Fatalf("gzip Vary = %q, want Accept-Encoding", zipped.Header().Get("Vary"))
			}
			if got := zipped.Header().Get("ETag"); got == "" {
				t.Fatal("gzip response missing ETag")
			}
			if decoded := decompressGzip(t, zipped.Body.Bytes()); !bytes.Equal(decoded, want) {
				t.Fatalf("decompressed body differs from source (%d vs %d bytes)", len(decoded), len(want))
			}

			refused := doRequest(t, handler, http.MethodGet, tc.path, nil, requestOptions{
				headers: map[string]string{"Accept-Encoding": "gzip;q=0"},
			})
			if refused.Code != http.StatusOK {
				t.Fatalf("q=0 status = %d", refused.Code)
			}
			if got := refused.Header().Get("Content-Encoding"); got != "" {
				t.Fatalf("gzip;q=0 Content-Encoding = %q, want empty", got)
			}
			if !bytes.Equal(refused.Body.Bytes(), want) {
				t.Fatalf("gzip;q=0 body differs from source")
			}
		})
	}
}

func TestStaticHeadersPreserved(t *testing.T) {
	handler := newTestHandler(t, &fakeBackend{})
	cases := []struct {
		name        string
		path        string
		cache       string
		contentType string
	}{
		{name: "js gzip", path: "/app.js", cache: "no-cache", contentType: "text/javascript"},
		{name: "css gzip", path: "/style.css", cache: "no-cache", contentType: "text/css"},
		{name: "index gzip", path: "/", cache: "no-store", contentType: "text/html"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := doRequest(t, handler, http.MethodGet, tc.path, nil, requestOptions{
				headers: map[string]string{"Accept-Encoding": "gzip"},
			})
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d", rec.Code)
			}
			h := rec.Header()
			if !strings.HasPrefix(h.Get("Content-Type"), tc.contentType) {
				t.Fatalf("Content-Type = %q, want prefix %q", h.Get("Content-Type"), tc.contentType)
			}
			if got := h.Get("Cache-Control"); got != tc.cache {
				t.Fatalf("Cache-Control = %q, want %q", got, tc.cache)
			}
			if !strings.Contains(h.Get("Content-Security-Policy"), "default-src 'self'") {
				t.Fatalf("CSP = %q", h.Get("Content-Security-Policy"))
			}
			if got := h.Get("X-Content-Type-Options"); got != "nosniff" {
				t.Fatalf("X-Content-Type-Options = %q", got)
			}
			if got := h.Get("X-Frame-Options"); got != "DENY" {
				t.Fatalf("X-Frame-Options = %q", got)
			}
			if got := h.Get("Referrer-Policy"); got != "no-referrer" {
				t.Fatalf("Referrer-Policy = %q", got)
			}
			if got := h.Get("Content-Encoding"); got != "gzip" {
				t.Fatalf("Content-Encoding = %q, want gzip", got)
			}
		})
	}
}

// A conditional request that also accepts gzip must still get an empty 304
// with the same weak ETag (valid across identity/gzip representations).
func TestStaticIfNoneMatchWithGzip(t *testing.T) {
	handler := newTestHandler(t, &fakeBackend{})
	first := doRequest(t, handler, http.MethodGet, "/app.js", nil, requestOptions{
		headers: map[string]string{"Accept-Encoding": "gzip"},
	})
	if first.Code != http.StatusOK {
		t.Fatalf("gzip status = %d", first.Code)
	}
	etag := first.Header().Get("ETag")
	if etag == "" {
		t.Fatal("gzip response missing ETag")
	}
	second := doRequest(t, handler, http.MethodGet, "/app.js", nil, requestOptions{
		headers: map[string]string{"Accept-Encoding": "gzip", "If-None-Match": etag},
	})
	if second.Code != http.StatusNotModified {
		t.Fatalf("gzip If-None-Match status = %d, want 304", second.Code)
	}
	if second.Body.Len() != 0 {
		t.Fatalf("gzip 304 body must be empty, got %d bytes", second.Body.Len())
	}
	if got := second.Header().Get("ETag"); got != etag {
		t.Fatalf("gzip 304 ETag = %q, want %q", got, etag)
	}
	if got := second.Header().Get("Content-Encoding"); got != "" {
		t.Fatalf("304 Content-Encoding = %q, want empty", got)
	}
}

func TestAssetVersionHashContract(t *testing.T) {
	server := newTestServer(t, &fakeBackend{})
	hasher := sha256.New()
	for _, name := range []string{"app.js", "api.js", "chart.js", "ui.js", "style.css"} {
		data, err := web.FS.ReadFile(name)
		if err != nil {
			t.Fatalf("read embedded %s: %v", name, err)
		}
		hasher.Write([]byte(name))
		hasher.Write([]byte{0})
		hasher.Write(data)
	}
	want := hex.EncodeToString(hasher.Sum(nil))[:16]
	if len(server.assetVersion) != 16 {
		t.Fatalf("assetVersion = %q (len %d), want 16 hex chars", server.assetVersion, len(server.assetVersion))
	}
	if server.assetVersion != want {
		t.Fatalf("assetVersion = %q, want %q", server.assetVersion, want)
	}
	if len(server.assets) != 5 {
		t.Fatalf("cached assets = %d, want 5", len(server.assets))
	}
	for name, entry := range server.assets {
		data, err := web.FS.ReadFile(name)
		if err != nil {
			t.Fatalf("read embedded %s: %v", name, err)
		}
		if !bytes.Equal(entry.data, data) {
			t.Fatalf("cached %s data differs from embedded source", name)
		}
		if entry.etag != staticContentETag(data) {
			t.Fatalf("cached %s ETag = %q, want %q", name, entry.etag, staticContentETag(data))
		}
		if entry.gzip == nil {
			t.Fatalf("cached %s missing precompressed gzip", name)
		}
	}
}

func TestIndexAndLoginUseVersionedAssets(t *testing.T) {
	server := newTestServer(t, &fakeBackend{})
	handler := server.Handler()
	styleURL := "/v/" + server.assetVersion + "/style.css"
	appURL := "/v/" + server.assetVersion + "/app.js"

	rec := doRequest(t, handler, http.MethodGet, "/", nil, requestOptions{})
	if rec.Code != http.StatusOK {
		t.Fatalf("index status = %d", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, `href="`+styleURL+`"`) {
		t.Fatalf("index missing versioned style URL %s", styleURL)
	}
	if !strings.Contains(body, `src="`+appURL+`"`) {
		t.Fatalf("index missing versioned app URL %s", appURL)
	}
	for _, placeholder := range []string{"__QM_TOKEN__", "__QM_STYLE_CSS__", "__QM_APP_JS__"} {
		if strings.Contains(body, placeholder) {
			t.Fatalf("index still contains placeholder %s", placeholder)
		}
	}
	if strings.Contains(body, `href="/style.css"`) || strings.Contains(body, `src="/app.js"`) {
		t.Fatal("index still references legacy unversioned asset URLs")
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("index Cache-Control = %q, want no-store", got)
	}
	etag := rec.Header().Get("ETag")
	if etag == "" {
		t.Fatal("index missing ETag")
	}
	notModified := doRequest(t, handler, http.MethodGet, "/", nil, requestOptions{
		headers: map[string]string{"If-None-Match": etag},
	})
	if notModified.Code != http.StatusNotModified || notModified.Body.Len() != 0 {
		t.Fatalf("index If-None-Match = %d body %d bytes, want empty 304", notModified.Code, notModified.Body.Len())
	}
	if got := notModified.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("index 304 Cache-Control = %q, want no-store", got)
	}

	login := doRequest(t, handler, http.MethodGet, "/login", nil, requestOptions{})
	if login.Code != http.StatusOK {
		t.Fatalf("login status = %d", login.Code)
	}
	loginBody := login.Body.String()
	if !strings.Contains(loginBody, `href="`+styleURL+`"`) {
		t.Fatalf("login missing versioned style URL %s", styleURL)
	}
	if strings.Contains(loginBody, `href="/style.css"`) || strings.Contains(loginBody, "{{.StyleHref}}") {
		t.Fatalf("login stylesheet link not rendered as versioned URL: %s", loginBody)
	}
	if got := login.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("login Cache-Control = %q, want no-store", got)
	}
}

func TestVersionedAssetsServedImmutable(t *testing.T) {
	server := newTestServer(t, &fakeBackend{})
	handler := server.Handler()
	specs := []struct {
		name        string
		contentType string
	}{
		{name: "app.js", contentType: "text/javascript"},
		{name: "api.js", contentType: "text/javascript"},
		{name: "chart.js", contentType: "text/javascript"},
		{name: "ui.js", contentType: "text/javascript"},
		{name: "style.css", contentType: "text/css"},
	}
	for _, spec := range specs {
		t.Run(spec.name, func(t *testing.T) {
			source, err := web.FS.ReadFile(spec.name)
			if err != nil {
				t.Fatalf("read embedded %s: %v", spec.name, err)
			}
			path := "/v/" + server.assetVersion + "/" + spec.name
			wantETag := staticContentETag(source)

			plain := doRequest(t, handler, http.MethodGet, path, nil, requestOptions{})
			if plain.Code != http.StatusOK {
				t.Fatalf("status = %d", plain.Code)
			}
			if got := plain.Header().Get("Content-Type"); !strings.HasPrefix(got, spec.contentType) {
				t.Fatalf("Content-Type = %q, want prefix %q", got, spec.contentType)
			}
			if got := plain.Header().Get("Cache-Control"); got != "public, max-age=31536000, immutable" {
				t.Fatalf("Cache-Control = %q, want immutable", got)
			}
			if got := plain.Header().Get("ETag"); got != wantETag {
				t.Fatalf("ETag = %q, want %q", got, wantETag)
			}
			if got := plain.Header().Get("Content-Encoding"); got != "" {
				t.Fatalf("plain Content-Encoding = %q, want empty", got)
			}
			if !strings.Contains(plain.Header().Get("Vary"), "Accept-Encoding") {
				t.Fatalf("Vary = %q, want Accept-Encoding", plain.Header().Get("Vary"))
			}
			if !bytes.Equal(plain.Body.Bytes(), source) {
				t.Fatalf("plain body differs from embedded source")
			}

			zipped := doRequest(t, handler, http.MethodGet, path, nil, requestOptions{
				headers: map[string]string{"Accept-Encoding": "gzip"},
			})
			if zipped.Code != http.StatusOK {
				t.Fatalf("gzip status = %d", zipped.Code)
			}
			if got := zipped.Header().Get("Content-Encoding"); got != "gzip" {
				t.Fatalf("gzip Content-Encoding = %q, want gzip", got)
			}
			if got := zipped.Header().Get("ETag"); got != wantETag {
				t.Fatalf("gzip ETag = %q, want %q", got, wantETag)
			}
			if decoded := decompressGzip(t, zipped.Body.Bytes()); !bytes.Equal(decoded, source) {
				t.Fatalf("decompressed body differs from source")
			}

			refused := doRequest(t, handler, http.MethodGet, path, nil, requestOptions{
				headers: map[string]string{"Accept-Encoding": "gzip;q=0"},
			})
			if refused.Code != http.StatusOK {
				t.Fatalf("q=0 status = %d", refused.Code)
			}
			if got := refused.Header().Get("Content-Encoding"); got != "" {
				t.Fatalf("gzip;q=0 Content-Encoding = %q, want empty", got)
			}
			if !bytes.Equal(refused.Body.Bytes(), source) {
				t.Fatalf("gzip;q=0 body differs from source")
			}

			wildcard := doRequest(t, handler, http.MethodGet, path, nil, requestOptions{
				headers: map[string]string{"Accept-Encoding": "*"},
			})
			if wildcard.Code != http.StatusOK {
				t.Fatalf("wildcard status = %d", wildcard.Code)
			}
			if got := wildcard.Header().Get("Content-Encoding"); got != "" {
				t.Fatalf("Accept-Encoding * Content-Encoding = %q, want empty", got)
			}
			if !bytes.Equal(wildcard.Body.Bytes(), source) {
				t.Fatalf("Accept-Encoding * body differs from source")
			}

			notModified := doRequest(t, handler, http.MethodGet, path, nil, requestOptions{
				headers: map[string]string{"Accept-Encoding": "gzip", "If-None-Match": wantETag},
			})
			if notModified.Code != http.StatusNotModified {
				t.Fatalf("If-None-Match status = %d, want 304", notModified.Code)
			}
			if notModified.Body.Len() != 0 {
				t.Fatalf("304 body must be empty, got %d bytes", notModified.Body.Len())
			}
			if got := notModified.Header().Get("ETag"); got != wantETag {
				t.Fatalf("304 ETag = %q, want %q", got, wantETag)
			}
			if got := notModified.Header().Get("Content-Encoding"); got != "" {
				t.Fatalf("304 Content-Encoding = %q, want empty", got)
			}
			if got := notModified.Header().Get("Cache-Control"); got != "public, max-age=31536000, immutable" {
				t.Fatalf("304 Cache-Control = %q, want immutable", got)
			}
		})
	}
}

func TestVersionedAssetNotFound(t *testing.T) {
	server := newTestServer(t, &fakeBackend{})
	handler := server.Handler()
	ver := server.assetVersion
	wrongVer := "0000000000000000"
	if wrongVer == ver {
		wrongVer = "1111111111111111"
	}
	cases := []struct {
		name string
		path string
	}{
		{name: "wrong version", path: "/v/" + wrongVer + "/style.css"},
		{name: "short version", path: "/v/" + ver[:15] + "/style.css"},
		{name: "suffixed version", path: "/v/" + ver + "0/style.css"},
		{name: "index html", path: "/v/" + ver + "/index.html"},
		{name: "login html", path: "/v/" + ver + "/login.html"},
		{name: "unknown js", path: "/v/" + ver + "/nope.js"},
		{name: "encoded slash traversal", path: "/v/" + ver + "/..%2Fstyle.css"},
		{name: "encoded dotdot", path: "/v/" + ver + "/%2e%2e"},
		{name: "encoded dotdot slash", path: "/v/" + ver + "/%2e%2e%2fstyle.css"},
		{name: "deep traversal", path: "/v/" + ver + "/..%2F..%2Fetc%2Fpasswd"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := doRequest(t, handler, http.MethodGet, tc.path, nil, requestOptions{})
			if rec.Code != http.StatusNotFound {
				t.Fatalf("%s status = %d, want 404 (body=%q)", tc.path, rec.Code, rec.Body.String())
			}
		})
	}
}

func TestLegacyStaticRoutesKeepNoCache(t *testing.T) {
	handler := newTestHandler(t, &fakeBackend{})
	for _, name := range []string{"app.js", "api.js", "chart.js", "ui.js", "style.css"} {
		t.Run(name, func(t *testing.T) {
			source, err := web.FS.ReadFile(name)
			if err != nil {
				t.Fatalf("read embedded %s: %v", name, err)
			}
			rec := doRequest(t, handler, http.MethodGet, "/"+name, nil, requestOptions{})
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d", rec.Code)
			}
			if got := rec.Header().Get("Cache-Control"); got != "no-cache" {
				t.Fatalf("Cache-Control = %q, want no-cache", got)
			}
			if got := rec.Header().Get("ETag"); got != staticContentETag(source) {
				t.Fatalf("ETag = %q, want %q", got, staticContentETag(source))
			}
			if !bytes.Equal(rec.Body.Bytes(), source) {
				t.Fatalf("body differs from embedded source")
			}
		})
	}
}
