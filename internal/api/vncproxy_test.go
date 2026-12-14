package api

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// startVNCPump upgrades one WebSocket over httptest and runs pumpVNC on it with
// the given upstream connection. probe may be nil to use the real WebSocket
// connection, which is what production does. The returned channel receives the
// pump outcome once the handler returns. Upstream is a net.Pipe end so the test
// controls exactly when that side closes.
func startVNCPump(t *testing.T, upstream net.Conn, probe pinger, heartbeat, pongWait time.Duration) (*websocket.Conn, <-chan vncPumpResult) {
	t.Helper()
	results := make(chan vncPumpResult, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			// The dial in the test body reports the same failure.
			return
		}
		p := probe
		if p == nil {
			p = ws
		}
		results <- pumpVNC(ws, p, upstream, heartbeat, pongWait)
	}))
	t.Cleanup(srv.Close)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	browser, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	// Cleanups run last-in-first-out: close the browser before srv.Close, which
	// otherwise waits for the still-running handler.
	t.Cleanup(func() { browser.CloseNow() })
	return browser, results
}

func waitPumpResult(t *testing.T, results <-chan vncPumpResult) vncPumpResult {
	t.Helper()
	select {
	case res := <-results:
		return res
	case <-time.After(2 * time.Second):
		t.Fatal("pump did not finish within 2s")
		return vncPumpResult{}
	}
}

// expectClosedRead requires a read on conn to fail within timeout because the
// proxy closed its end. net.Pipe reports a peer close as io.EOF and only a
// local close as io.ErrClosedPipe. Any other error - most importantly a stale
// os.ErrDeadlineExceeded - would make the close assertion meaningless, so it
// fails the test.
func expectClosedRead(t *testing.T, conn net.Conn, timeout time.Duration) {
	t.Helper()
	done := make(chan error, 1)
	go func() {
		_, err := conn.Read(make([]byte, 1))
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrClosedPipe) {
			t.Fatalf("read error = %v, want io.EOF (peer closed) or io.ErrClosedPipe", err)
		}
	case <-time.After(timeout):
		t.Fatal("connection still open: read did not fail in time")
	}
}

// TestVNCPumpRelaysBrowserToUpstream checks the browser -> QEMU direction and
// that closing the browser releases the upstream TCP connection within 2 s.
func TestVNCPumpRelaysBrowserToUpstream(t *testing.T) {
	proxySide, qemuSide := net.Pipe()
	defer qemuSide.Close()
	browser, results := startVNCPump(t, proxySide, nil, time.Minute, time.Minute)

	payload := []byte("browser-to-qemu")
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := browser.Write(ctx, websocket.MessageBinary, payload); err != nil {
		t.Fatalf("browser write: %v", err)
	}
	if err := qemuSide.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatalf("upstream deadline: %v", err)
	}
	got := make([]byte, len(payload))
	if _, err := io.ReadFull(qemuSide, got); err != nil {
		t.Fatalf("upstream read: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("browser -> qemu = %q, want %q", got, payload)
	}
	// Clear the deadline so the close read below cannot be satisfied by a stale
	// os.ErrDeadlineExceeded instead of an actual close.
	if err := qemuSide.SetReadDeadline(time.Time{}); err != nil {
		t.Fatalf("clear upstream deadline: %v", err)
	}

	browser.CloseNow()
	res := waitPumpResult(t, results)
	if res.trigger != vncTriggerBrowser {
		t.Fatalf("trigger = %q (cause %v), want %q", res.trigger, res.cause, vncTriggerBrowser)
	}
	if res.bytesToUpstream != int64(len(payload)) || res.bytesToBrowser != 0 {
		t.Fatalf("bytes browser->qemu / qemu->browser = %d/%d, want %d/0",
			res.bytesToUpstream, res.bytesToBrowser, len(payload))
	}
	expectClosedRead(t, qemuSide, 2*time.Second)
}

// TestVNCPumpRelaysUpstreamToBrowser checks the QEMU -> browser direction and
// that closing the upstream end closes the browser socket within 2 s, which is
// what lets noVNC's reconnect logic fire.
func TestVNCPumpRelaysUpstreamToBrowser(t *testing.T) {
	proxySide, qemuSide := net.Pipe()
	browser, results := startVNCPump(t, proxySide, nil, time.Minute, time.Minute)

	payload := []byte("qemu-to-browser")
	if _, err := qemuSide.Write(payload); err != nil {
		t.Fatalf("upstream write: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	typ, got, err := browser.Read(ctx)
	if err != nil {
		t.Fatalf("browser read: %v", err)
	}
	if typ != websocket.MessageBinary || !bytes.Equal(got, payload) {
		t.Fatalf("qemu -> browser = %v %q, want binary %q", typ, got, payload)
	}

	if err := qemuSide.Close(); err != nil {
		t.Fatalf("upstream close: %v", err)
	}
	res := waitPumpResult(t, results)
	if res.trigger != vncTriggerUpstream {
		t.Fatalf("trigger = %q (cause %v), want %q", res.trigger, res.cause, vncTriggerUpstream)
	}
	if res.bytesToBrowser != int64(len(payload)) || res.bytesToUpstream != 0 {
		t.Fatalf("bytes browser->qemu / qemu->browser = %d/%d, want 0/%d",
			res.bytesToUpstream, res.bytesToBrowser, len(payload))
	}
	readCtx, readCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer readCancel()
	if _, _, err := browser.Read(readCtx); err == nil {
		t.Fatal("browser socket still open after the upstream closed")
	}
}

// failingPinger returns a fixed error immediately; the real *websocket.Conn only
// returns once its pong wait expires. Tests pass an error wrapping
// context.DeadlineExceeded to model a pong timeout, or net.ErrClosed to model a
// socket that is already gone.
type failingPinger struct {
	err   error
	calls atomic.Int32
}

func (p *failingPinger) Ping(context.Context) error {
	p.calls.Add(1)
	return p.err
}

// TestVNCPumpHeartbeatTimeoutClosesSession drives the heartbeat failure path
// with a stub: the session must end with the heartbeat trigger and release both
// ends instead of leaving a zombie QEMU VNC client behind.
func TestVNCPumpHeartbeatTimeoutClosesSession(t *testing.T) {
	proxySide, qemuSide := net.Pipe()
	defer qemuSide.Close()

	pingErr := fmt.Errorf("failed to wait for pong: %w", context.DeadlineExceeded)
	probe := &failingPinger{err: pingErr}
	started := time.Now()
	browser, results := startVNCPump(t, proxySide, probe, 20*time.Millisecond, 20*time.Millisecond)

	res := waitPumpResult(t, results)
	if res.trigger != vncTriggerHeartbeat {
		t.Fatalf("trigger = %q (cause %v), want %q", res.trigger, res.cause, vncTriggerHeartbeat)
	}
	if !errors.Is(res.cause, pingErr) {
		t.Fatalf("cause = %v, want %v", res.cause, pingErr)
	}
	if probe.calls.Load() == 0 {
		t.Fatal("heartbeat never pinged")
	}
	if elapsed := time.Since(started); elapsed > 2*time.Second {
		t.Fatalf("heartbeat teardown took %v, want under 2s", elapsed)
	}
	if res.duration < 20*time.Millisecond {
		t.Fatalf("duration = %v, want at least one heartbeat interval", res.duration)
	}

	expectClosedRead(t, qemuSide, 2*time.Second)
	readCtx, readCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer readCancel()
	if _, _, err := browser.Read(readCtx); err == nil {
		t.Fatal("browser socket still open after heartbeat timeout")
	}
}

// TestVNCPumpPingClosedSocketIsNotHeartbeat pins the classification rule: a ping
// that fails because the socket is already gone (net.ErrClosed) is a browser
// disconnect; only an expired pong wait counts as a heartbeat failure.
func TestVNCPumpPingClosedSocketIsNotHeartbeat(t *testing.T) {
	proxySide, qemuSide := net.Pipe()
	defer qemuSide.Close()
	browser, results := startVNCPump(t, proxySide, &failingPinger{err: net.ErrClosed}, 20*time.Millisecond, 20*time.Millisecond)

	res := waitPumpResult(t, results)
	if res.trigger != vncTriggerBrowser {
		t.Fatalf("trigger = %q (cause %v), want %q", res.trigger, res.cause, vncTriggerBrowser)
	}
	if !errors.Is(res.cause, net.ErrClosed) {
		t.Fatalf("cause = %v, want net.ErrClosed", res.cause)
	}
	expectClosedRead(t, qemuSide, 2*time.Second)
	readCtx, readCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer readCancel()
	if _, _, err := browser.Read(readCtx); err == nil {
		t.Fatal("browser socket still open after the ping reported a closed socket")
	}
}

// TestVNCPumpHeartbeatPongTimeout exercises the real *websocket.Conn pinger: the
// client writes but never reads, so it never processes the ping frames and can
// never pong. Only an expired pong wait may be reported as a heartbeat failure.
func TestVNCPumpHeartbeatPongTimeout(t *testing.T) {
	proxySide, qemuSide := net.Pipe()
	defer qemuSide.Close()
	browser, results := startVNCPump(t, proxySide, nil, 50*time.Millisecond, 100*time.Millisecond)

	payload := []byte("write-only-input")
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := browser.Write(ctx, websocket.MessageBinary, payload); err != nil {
		t.Fatalf("browser write: %v", err)
	}
	// Drain the upstream side, otherwise the pending payload would satisfy the
	// close read below.
	if err := qemuSide.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatalf("upstream deadline: %v", err)
	}
	got := make([]byte, len(payload))
	if _, err := io.ReadFull(qemuSide, got); err != nil {
		t.Fatalf("upstream read: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("browser -> qemu = %q, want %q", got, payload)
	}
	if err := qemuSide.SetReadDeadline(time.Time{}); err != nil {
		t.Fatalf("clear upstream deadline: %v", err)
	}

	res := waitPumpResult(t, results)
	if res.trigger != vncTriggerHeartbeat {
		t.Fatalf("trigger = %q (cause %v), want %q", res.trigger, res.cause, vncTriggerHeartbeat)
	}
	if !errors.Is(res.cause, context.DeadlineExceeded) {
		t.Fatalf("cause = %v, want context.DeadlineExceeded", res.cause)
	}
	if res.duration < 100*time.Millisecond {
		t.Fatalf("duration = %v, want at least one pong wait", res.duration)
	}
	expectClosedRead(t, qemuSide, 2*time.Second)
	readCtx, readCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer readCancel()
	if _, _, err := browser.Read(readCtx); err == nil {
		t.Fatal("browser socket still open after pong timeout")
	}
}

// TestVNCPumpBrowserCloseRacesHeartbeat closes the browser while a ping is in
// flight: the client never reads, so the pong never arrives and the in-flight
// ping fails with net.ErrClosed rather than an expired pong wait. That is an
// ordinary disconnect and must never be reported as a heartbeat failure.
func TestVNCPumpBrowserCloseRacesHeartbeat(t *testing.T) {
	for i := 0; i < 20; i++ {
		proxySide, qemuSide := net.Pipe()
		browser, results := startVNCPump(t, proxySide, nil, 25*time.Millisecond, 2*time.Second)
		// Past one heartbeat tick the ping is waiting for a pong this client will
		// never send, because it does not read.
		time.Sleep(30 * time.Millisecond)
		// Send the close frame and drop the socket immediately, like a closing
		// browser tab.
		go func() { _ = browser.Close(websocket.StatusNormalClosure, "") }()
		browser.CloseNow()

		res := waitPumpResult(t, results)
		_ = qemuSide.Close()
		if res.trigger == vncTriggerHeartbeat {
			t.Fatalf("iteration %d: trigger = heartbeat (cause %v), want browser or upstream: a closed socket is not a pong timeout", i, res.cause)
		}
	}
}

// TestVNCPumpReleasesGoroutines runs a live session with a client that keeps
// reading (so pings are answered), closes it, and requires every session
// goroutine to exit within 2 s.
func TestVNCPumpReleasesGoroutines(t *testing.T) {
	// Baseline before the session exists: startVNCPump creates the httptest
	// accept loop, the handler and the client's internal goroutines, so a
	// baseline taken afterwards would already include them and hide a leak.
	base := runtime.NumGoroutine()
	proxySide, qemuSide := net.Pipe()
	defer qemuSide.Close()
	browser, results := startVNCPump(t, proxySide, nil, 25*time.Millisecond, 2*time.Second)

	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		for {
			// Reading is what lets the client answer pings; a client that never
			// reads would trip the heartbeat instead of a clean shutdown.
			if _, _, err := browser.Read(ctx); err != nil {
				return
			}
		}
	}()
	// Let at least one ping/pong round trip complete before closing.
	time.Sleep(120 * time.Millisecond)
	browser.CloseNow()
	<-readDone

	res := waitPumpResult(t, results)
	if res.trigger != vncTriggerBrowser {
		t.Fatalf("trigger = %q (cause %v), want %q: the heartbeat must not fire on a live client",
			res.trigger, res.cause, vncTriggerBrowser)
	}
	// base+1 is the httptest accept loop, which outlives the session until the
	// test's cleanup runs.
	waitGoroutinesBack(t, base+1)
}

// waitGoroutinesBack waits up to 2 s for the goroutine count to fall back to
// limit, which callers pass as the session baseline plus one.
func waitGoroutinesBack(t *testing.T, limit int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		got := runtime.NumGoroutine()
		if got <= limit {
			return
		}
		if time.Now().After(deadline) {
			buf := make([]byte, 1<<20)
			t.Fatalf("goroutine count = %d, want <= %d\n%s", got, limit, buf[:runtime.Stack(buf, true)])
		}
		time.Sleep(20 * time.Millisecond)
	}
}
