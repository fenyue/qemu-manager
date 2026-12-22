package main

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"qemu-manager/internal/tlsutil"
)

func TestRedirectHTTPToHTTPS(t *testing.T) {
	var innerCalls atomic.Int32
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		innerCalls.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "inner")
	})
	handler := redirectHTTPToHTTPS(next)

	plainCases := []struct {
		name   string
		method string
		target string
		host   string
		want   string
	}{
		{
			name:   "GET preserves host port path and query",
			method: http.MethodGet,
			target: "/login?next=%2F",
			host:   "192.168.1.51:38787",
			want:   "https://192.168.1.51:38787/login?next=%2F",
		},
		{
			name:   "POST is permanent redirect",
			method: http.MethodPost,
			target: "/api/vms",
			host:   "192.168.1.51:38787",
			want:   "https://192.168.1.51:38787/api/vms",
		},
		{
			name:   "API path keeps query",
			method: http.MethodGet,
			target: "/api/health?probe=1",
			host:   "192.168.1.51:38787",
			want:   "https://192.168.1.51:38787/api/health?probe=1",
		},
		{
			name:   "noVNC path keeps query",
			method: http.MethodGet,
			target: "/novnc/websockify?token=abc",
			host:   "192.168.1.51:38787",
			want:   "https://192.168.1.51:38787/novnc/websockify?token=abc",
		},
	}
	for _, tc := range plainCases {
		t.Run(tc.name, func(t *testing.T) {
			before := innerCalls.Load()
			req := httptest.NewRequest(tc.method, "http://"+tc.host+tc.target, nil)
			req.Host = tc.host
			req.TLS = nil
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != http.StatusPermanentRedirect {
				t.Fatalf("status = %d, want %d", rec.Code, http.StatusPermanentRedirect)
			}
			if got := rec.Header().Get("Location"); got != tc.want {
				t.Fatalf("Location = %q, want %q", got, tc.want)
			}
			if innerCalls.Load() != before {
				t.Fatal("plaintext request reached inner handler")
			}
		})
	}

	t.Run("TLS request passes through", func(t *testing.T) {
		before := innerCalls.Load()
		req := httptest.NewRequest(http.MethodGet, "https://192.168.1.51:38787/api/health", nil)
		req.Host = "192.168.1.51:38787"
		req.TLS = &tls.ConnectionState{}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want %d", rec.Code, http.StatusOK)
		}
		if innerCalls.Load() != before+1 {
			t.Fatalf("inner handler calls = %d, want %d", innerCalls.Load(), before+1)
		}
		if loc := rec.Header().Get("Location"); loc != "" {
			t.Fatalf("unexpected Location header %q", loc)
		}
	})
}

func TestSniffListenerServesBothProtocols(t *testing.T) {
	certPath, keyPath, err := tlsutil.EnsureCert(t.TempDir(), []string{"127.0.0.1"})
	if err != nil {
		t.Fatalf("EnsureCert: %v", err)
	}
	cert, err := tls.LoadX509KeyPair(certPath, keyPath)
	if err != nil {
		t.Fatalf("LoadX509KeyPair: %v", err)
	}
	tlsCfg := &tls.Config{
		Certificates: []tls.Certificate{cert},
		NextProtos:   []string{"h2", "http/1.1"},
	}

	var innerCalls atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/api/health", func(w http.ResponseWriter, r *http.Request) {
		innerCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"ok":true}`)
	})

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	sniff := newSniffListener(ln, tlsCfg.Clone())
	srv := &http.Server{
		Handler:           redirectHTTPToHTTPS(mux),
		TLSConfig:         tlsCfg,
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       30 * time.Second,
	}
	errCh := make(chan error, 1)
	go func() { errCh <- srv.Serve(sniff) }()

	addr := sniff.Addr().String()

	plainClient := &http.Client{
		Timeout: 5 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	for _, target := range []string{"/login?next=%2F", "/api/vms?limit=10"} {
		plainResp, err := plainClient.Get("http://" + addr + target)
		if err != nil {
			t.Fatalf("plaintext GET %s: %v", target, err)
		}
		_, _ = io.Copy(io.Discard, plainResp.Body)
		_ = plainResp.Body.Close()
		if plainResp.StatusCode != http.StatusPermanentRedirect {
			t.Fatalf("plaintext %s status = %d, want %d", target, plainResp.StatusCode, http.StatusPermanentRedirect)
		}
		wantLoc := "https://" + addr + target
		if got := plainResp.Header.Get("Location"); got != wantLoc {
			t.Fatalf("plaintext %s Location = %q, want %q", target, got, wantLoc)
		}
	}
	if got := innerCalls.Load(); got != 0 {
		t.Fatalf("inner handler called %d times by plaintext requests, want 0", got)
	}

	tlsClient := &http.Client{
		Timeout: 5 * time.Second,
		Transport: &http.Transport{
			TLSClientConfig:   &tls.Config{InsecureSkipVerify: true},
			ForceAttemptHTTP2: true,
		},
	}
	tlsResp, err := tlsClient.Get("https://" + addr + "/api/health")
	if err != nil {
		t.Fatalf("HTTPS GET: %v", err)
	}
	body, readErr := io.ReadAll(tlsResp.Body)
	_ = tlsResp.Body.Close()
	if readErr != nil {
		t.Fatalf("read HTTPS body: %v", readErr)
	}
	if tlsResp.StatusCode != http.StatusOK {
		t.Fatalf("HTTPS status = %d, want %d", tlsResp.StatusCode, http.StatusOK)
	}
	if got, want := string(body), `{"ok":true}`; got != want {
		t.Fatalf("HTTPS body = %q, want %q", got, want)
	}
	if got := innerCalls.Load(); got != 1 {
		t.Fatalf("inner handler calls after HTTPS request = %d, want 1", got)
	}
	if tlsResp.ProtoMajor != 2 {
		t.Fatalf("HTTPS protocol = %q, want HTTP/2", tlsResp.Proto)
	}

	plainClient.CloseIdleConnections()
	tlsClient.CloseIdleConnections()

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	select {
	case err := <-errCh:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			t.Fatalf("Serve returned %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not return after Shutdown")
	}
	if err := sniff.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
		t.Fatalf("sniff.Close: %v", err)
	}
}

func TestSniffListenerPlainModeUnchanged(t *testing.T) {
	var calls atomic.Int32
	var sawTLS atomic.Bool
	mux := http.NewServeMux()
	mux.HandleFunc("/api/health", func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.TLS != nil {
			sawTLS.Store(true)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"ok":true}`)
	})

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	srv := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}
	errCh := make(chan error, 1)
	go func() { errCh <- srv.Serve(ln) }()

	client := &http.Client{
		Timeout: 5 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	resp, err := client.Get("http://" + ln.Addr().String() + "/api/health")
	if err != nil {
		t.Fatalf("plain HTTP GET: %v", err)
	}
	body, readErr := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if readErr != nil {
		t.Fatalf("read plain HTTP body: %v", readErr)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("plain HTTP status = %d, want %d", resp.StatusCode, http.StatusOK)
	}
	if got, want := string(body), `{"ok":true}`; got != want {
		t.Fatalf("plain HTTP body = %q, want %q", got, want)
	}
	if loc := resp.Header.Get("Location"); loc != "" {
		t.Fatalf("unexpected redirect Location %q", loc)
	}
	if calls.Load() != 1 {
		t.Fatalf("handler calls = %d, want 1", calls.Load())
	}
	if sawTLS.Load() {
		t.Fatal("plain mode request unexpectedly carried TLS state")
	}

	client.CloseIdleConnections()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	select {
	case err := <-errCh:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			t.Fatalf("Serve returned %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not return after Shutdown")
	}
}

func TestSniffListenerCloseReturnsErrClosed(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	sniff := newSniffListener(ln, &tls.Config{})
	addr := sniff.Addr().String()

	// A connection that sends no byte stays in the pending sniff set; Close
	// must close it rather than leave the sniff goroutine blocked.
	client, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatalf("dial sniff listener: %v", err)
	}
	defer client.Close()

	deadline := time.Now().Add(2 * time.Second)
	for {
		sniff.mu.Lock()
		pending := len(sniff.pending)
		sniff.mu.Unlock()
		if pending == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("pending sniff connections = %d, want 1", pending)
		}
		time.Sleep(10 * time.Millisecond)
	}

	acceptErr := make(chan error, 1)
	go func() {
		_, err := sniff.Accept()
		acceptErr <- err
	}()

	if err := sniff.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := sniff.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	select {
	case err := <-acceptErr:
		if !errors.Is(err, net.ErrClosed) {
			t.Fatalf("Accept after Close error = %v, want net.ErrClosed", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Accept did not return after Close")
	}

	if err := client.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatalf("SetReadDeadline: %v", err)
	}
	var buf [1]byte
	if _, err := client.Read(buf[:]); err == nil {
		t.Fatal("pending connection still readable after Close")
	}
}
