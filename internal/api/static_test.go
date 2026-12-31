package api

import (
	"bytes"
	"compress/gzip"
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
	handler := newTestHandler(t, &fakeBackend{})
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
	// The index page is served with its token placeholder replaced; assert the
	// exact rendered bytes rather than falling back to whatever came back.
	indexBody := bytes.ReplaceAll(indexHTML, []byte("__QM_TOKEN__"), []byte(testToken))
	if len(indexBody) == 0 || bytes.Contains(indexBody, []byte("__QM_TOKEN__")) {
		t.Fatalf("rendered index body is empty or still holds the token placeholder")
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
