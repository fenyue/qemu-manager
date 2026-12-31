package api

import (
	"context"
	"errors"
	"net"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"

	"qemu-manager/internal/qmerr"
)

const (
	vncDialTimeout = 3 * time.Second
	vncReadLimit   = 8 << 20

	// vncHeartbeatInterval is how often the proxy pings the browser. A browser
	// socket that dies silently (suspended laptop, Wi-Fi drop) is invisible to
	// both byte pumps: without the ping its QEMU VNC client stays connected
	// until the OS reaps the TCP connection, and each extra client widens the
	// window of the QEMU 11.1.x VNC job-abort race.
	vncHeartbeatInterval = 20 * time.Second
	// vncHeartbeatPongWait bounds the wait for the pong of one ping.
	vncHeartbeatPongWait = 10 * time.Second
)

// vncTrigger* name the side whose operation failed first. They only appear in
// the close log, so a production log tells a browser disconnect from a
// QEMU-side one.
const (
	vncTriggerBrowser   = "browser"
	vncTriggerUpstream  = "upstream"
	vncTriggerHeartbeat = "heartbeat"
)

// pinger is the browser half's liveness probe. *websocket.Conn implements it in
// production; tests substitute stubs to drive the timeout path. A pong is only
// processed while another goroutine reads the connection, which is why the byte
// pump must keep reading.
type pinger interface {
	Ping(context.Context) error
}

// handleVNCWebSocket proxies the browser's WebSocket to the VM's QEMU VNC TCP
// port. The endpoint is behind the normal auth middleware, and Origin is
// checked there too; Accept therefore skips its own duplicate check.
func (s *Server) handleVNCWebSocket(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == "" {
		writeError(w, qmerr.New("invalid_argument", 400, "缺少虚拟机 ID"))
		return
	}
	vm, err := s.backend.Get(r.Context(), id)
	if err != nil {
		writeError(w, err)
		return
	}
	// A remote VM's stored state is only as fresh as the last sync or power
	// op: a VM powered on by hand on the Win host would be bounced by the
	// stale cache below, so re-measure before the gate. On SSH failure the
	// message must read differently from the plain "not running" refusal.
	if vm.Remote != nil {
		state, err := s.backend.RefreshRemoteState(id)
		if err != nil {
			s.logger.Warn("remote state refresh failed", "vm", id, "err", err)
			writeError(w, qmerr.New(qmerr.CodeVNCUnavailable, 409,
				"无法连接远程主机确认状态，请检查 Win 机器是否开机、SSH 是否可达").
				WithDetail("id", id))
			return
		}
		vm.State = state
	}
	if vm.State != "running" || vm.Display.VNCPort <= 0 {
		writeError(w, qmerr.New(qmerr.CodeVNCUnavailable, 409, "虚拟机未运行或 VNC 未就绪").
			WithDetail("id", id).
			WithDetail("state", vm.State))
		return
	}
	target := vncTarget(vm.Display.BindHost, vm.Display.VNCPort)
	if vm.Remote != nil && vm.Remote.VNCEnabled && vm.Remote.VNCPort > 0 {
		// Remote VMs expose their own vmx-configured VNC listener; proxy straight
		// to remote_host:vnc_port instead of any local bind address.
		target = vncTarget(vm.Remote.Host, vm.Remote.VNCPort)
	}
	dialer := net.Dialer{Timeout: vncDialTimeout}
	conn, err := dialer.DialContext(r.Context(), "tcp", target)
	if err != nil {
		writeError(w, qmerr.Wrap(qmerr.CodeVNCUnavailable, 502, "无法连接虚拟机 VNC 端口", err).
			WithDetail("id", id))
		return
	}

	ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		// authMiddleware already rejected cross-origin requests by comparing
		// Origin with the request Host; accepting here must not repeat a weaker
		// loopback-only check.
		InsecureSkipVerify: true,
	})
	if err != nil {
		_ = conn.Close()
		s.logger.Warn("vnc websocket accept failed", "vm", id, "err", err)
		return
	}
	ws.SetReadLimit(vncReadLimit)
	// The console counts as connected only after both the TCP dial and the
	// WebSocket upgrade succeeded. QEMU reports this connection's local address
	// and source port as clients[].host and clients[].service, so the list
	// handler can attribute exactly that client to the web console instead of
	// subtracting asynchronously updated counters.
	endpoint, ok := vncLocalEndpoint(conn)
	if !ok {
		s.logger.Warn("vnc proxy connection has no TCP local address", "vm", id)
	}
	s.addVNCConnection(id, endpoint)
	// Drop the cached QMP snapshot so the next list poll observes the new
	// console immediately instead of after the 2 s cache lifetime.
	s.invalidateVNCConnections(id)
	defer func() {
		s.removeVNCConnection(id, endpoint)
		s.invalidateVNCConnections(id)
	}()
	s.proxyVNC(ws, conn, id, clientIP(r))
}

// invalidateVNCConnections asks the backend to drop the cached QMP client list
// for vmID. Called after a console opens and closes so list polls observe the
// change without waiting for the 2 s cache to expire.
func (s *Server) invalidateVNCConnections(vmID string) {
	s.backend.InvalidateVNCClients(vmID)
}

// vncLocalEndpoint returns the local (source) address and port of the TCP
// connection this server opened towards QEMU.
func vncLocalEndpoint(conn net.Conn) (vncEndpoint, bool) {
	tcp, ok := conn.(*net.TCPConn)
	if !ok {
		return vncEndpoint{}, false
	}
	addr, ok := tcp.LocalAddr().(*net.TCPAddr)
	if !ok {
		return vncEndpoint{}, false
	}
	return newVNCEndpoint(addr.IP.String(), addr.Port), true
}

// vncPumpResult records how one proxied console session ended.
type vncPumpResult struct {
	trigger  string
	cause    error
	duration time.Duration
	// bytesToUpstream counts browser -> QEMU payload bytes; bytesToBrowser
	// counts QEMU -> browser payload bytes. Both exclude WebSocket framing.
	bytesToUpstream int64
	bytesToBrowser  int64
}

// proxyVNC pumps bytes in both directions until either side fails and pings the
// browser in the background. Cancelling the shared context and closing both
// ends unblocks the remaining goroutines; the handler itself only drains one
// more report (waiting at most a second) instead of waiting for all of them.
func (s *Server) proxyVNC(ws *websocket.Conn, conn net.Conn, id, remote string) {
	res := pumpVNC(ws, ws, conn, vncHeartbeatInterval, vncHeartbeatPongWait)
	if res.trigger == vncTriggerHeartbeat {
		s.logger.Warn("vnc heartbeat timeout", "vm", id, "remote", remote, "err", res.cause)
	}
	s.logger.Info("vnc websocket closed",
		"vm", id,
		"remote", remote,
		"reason", res.cause,
		"trigger", res.trigger,
		"duration", res.duration,
		"bytes_browser_to_qemu", res.bytesToUpstream,
		"bytes_qemu_to_browser", res.bytesToBrowser)
}

// pumpVNC forwards WebSocket messages to the upstream VNC TCP connection and
// back, and pings the browser every heartbeat. It returns when either direction
// or the heartbeat fails; the shared context cancel plus closing both ends
// unblocks whatever is still running. probe is separate from ws so tests can
// drive the heartbeat path with a stub.
func pumpVNC(ws *websocket.Conn, probe pinger, upstream net.Conn, heartbeat, pongWait time.Duration) vncPumpResult {
	started := time.Now()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	type event struct {
		trigger string
		err     error
	}
	// Sized for all three goroutines so a late report never blocks after the
	// winner has been consumed.
	events := make(chan event, 3)
	var bytesToUpstream, bytesToBrowser atomic.Int64

	// Browser -> QEMU. This loop must run for the whole session: it is the only
	// reader, so it is also what consumes the pong frames the heartbeat waits
	// for.
	go func() {
		for {
			typ, data, err := ws.Read(ctx)
			if err != nil {
				events <- event{vncTriggerBrowser, err}
				return
			}
			if typ != websocket.MessageBinary && typ != websocket.MessageText {
				continue
			}
			if _, err := upstream.Write(data); err != nil {
				events <- event{vncTriggerUpstream, err}
				return
			}
			bytesToUpstream.Add(int64(len(data)))
		}
	}()

	// QEMU -> browser.
	go func() {
		buf := make([]byte, 32*1024)
		for {
			n, err := upstream.Read(buf)
			if n > 0 {
				if werr := ws.Write(ctx, websocket.MessageBinary, buf[:n]); werr != nil {
					events <- event{vncTriggerBrowser, werr}
					return
				}
				bytesToBrowser.Add(int64(n))
			}
			if err != nil {
				events <- event{vncTriggerUpstream, err}
				return
			}
		}
	}()

	// Heartbeat. A half-open browser socket keeps both pumps silently healthy,
	// so a failed ping is the only signal that the console is gone. Pinging in
	// its own goroutine keeps a slow pong out of both byte paths.
	go func() {
		ticker := time.NewTicker(heartbeat)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
			pingCtx, pingCancel := context.WithTimeout(ctx, pongWait)
			err := probe.Ping(pingCtx)
			pingCancel()
			if err == nil {
				continue
			}
			// Priority: a report that is already queued wins. The browser read
			// loop observes the socket directly, so when the browser closed
			// normally its error races this ping error and must not be relabelled
			// a heartbeat failure. The event is put back for the main select.
			select {
			case ev := <-events:
				events <- ev
				return
			default:
			}
			if ctx.Err() != nil {
				// The session is already shutting down for another reason; that
				// winner has been reported, so this failure is not news.
				return
			}
			if errors.Is(err, context.DeadlineExceeded) {
				// Only an expired pong wait means the peer stopped answering.
				events <- event{vncTriggerHeartbeat, err}
				return
			}
			// Any other error (net.ErrClosed, websocket.CloseError, io.EOF, ...)
			// means the socket is already gone: an ordinary browser-side
			// disconnect, which the browser read loop also reports.
			events <- event{vncTriggerBrowser, err}
			return
		}
	}()

	winner := <-events
	cancel()
	_ = upstream.Close()
	ws.CloseNow()
	select {
	case <-events:
	case <-time.After(time.Second):
	}
	return vncPumpResult{
		trigger:         winner.trigger,
		cause:           winner.err,
		duration:        time.Since(started),
		bytesToUpstream: bytesToUpstream.Load(),
		bytesToBrowser:  bytesToBrowser.Load(),
	}
}
