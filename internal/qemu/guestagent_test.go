package qemu

import (
	"bufio"
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"sync/atomic"
	"testing"
	"time"
)

// testSocketPath returns a unix socket path short enough for macOS's 104-byte
// sun_path limit: os.TempDir() can exceed it, /tmp usually cannot.
func testSocketPath(t *testing.T, name string) string {
	t.Helper()
	for _, dir := range []string{"/tmp", os.TempDir(), "."} {
		if dir == "" {
			continue
		}
		d, err := os.MkdirTemp(dir, name+"-")
		if err != nil {
			continue
		}
		path := filepath.Join(d, "qga.sock")
		if len(path) < 104 {
			t.Cleanup(func() { _ = os.RemoveAll(d) })
			return path
		}
		_ = os.RemoveAll(d)
	}
	t.Fatalf("no short directory available for a unix socket test path")
	return ""
}

// fakeQGA listens on a unix socket and runs handler for each accepted
// connection after reading the request line. The listener closes at cleanup;
// handlers that must hold the connection open block on the same done channel.
func fakeQGA(t *testing.T, handler func(conn net.Conn, request string)) string {
	t.Helper()
	path := testSocketPath(t, "qga-test")
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	done := make(chan struct{})
	t.Cleanup(func() {
		close(done)
		_ = ln.Close()
	})
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer func() { _ = c.Close() }()
				line, err := bufio.NewReader(c).ReadString('\n')
				if err != nil {
					return
				}
				select {
				case <-done:
					return
				default:
				}
				if handler != nil {
					handler(c, line)
				}
			}(conn)
		}
	}()
	return "unix:" + path
}

// qgaStreamServer is fakeQGA for long-lived channels: it accepts connections
// for the whole test and serves every request line on them. accepts pins
// whether the client reused its connection or redialed; closed reports the
// 1-based accept index of a connection once its server side has ended (EOF or
// a handler close).
type qgaStreamServer struct {
	Endpoint string
	closed   chan int
	accepts  atomic.Int32
}

// Accepts reports how many connections the server accepted so far.
func (s *qgaStreamServer) Accepts() int { return int(s.accepts.Load()) }

// Closed yields the accept index of each connection whose server side ended.
func (s *qgaStreamServer) Closed() <-chan int { return s.closed }

// newFakeQGAStream extends fakeQGA to long-lived connections: handler runs for
// every request line and requestIndex counts requests on that connection from
// zero, so a handler can stay silent on request 0 and answer request 1. The
// handler may close conn to simulate the chardev going away.
func newFakeQGAStream(t *testing.T, handler func(conn net.Conn, request string, requestIndex int)) *qgaStreamServer {
	t.Helper()
	path := testSocketPath(t, "qga-stream")
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	s := &qgaStreamServer{Endpoint: "unix:" + path, closed: make(chan int, 8)}
	done := make(chan struct{})
	t.Cleanup(func() {
		close(done)
		_ = ln.Close()
	})
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			index := int(s.accepts.Add(1))
			go func(c net.Conn, index int) {
				defer func() {
					_ = c.Close()
					select {
					case s.closed <- index:
					default:
					}
				}()
				reader := bufio.NewReader(c)
				for requestIndex := 0; ; requestIndex++ {
					line, err := reader.ReadString('\n')
					if err != nil {
						return
					}
					select {
					case <-done:
						return
					default:
					}
					if handler != nil {
						handler(c, line, requestIndex)
					}
				}
			}(conn, index)
		}
	}()
	return s
}

// qgaSampleResponse is a realistic guest-network-get-interfaces answer per
// qga/qapi-schema.json (GuestNetworkInterface[]): the agent writes exactly one
// compact JSON object plus newline per reply, so the sample is single-line. It
// covers the optional statistics block, duplicates across NICs, loopback and
// IPv6 link-local addresses to filter.
const qgaSampleResponse = `{"return":[{"name":"eth0","hardware-address":"fa:53:03:42:91:cf","ip-addresses":[{"ip-address":"10.0.2.15","ip-address-type":"ipv4","prefix":24},{"ip-address":"fd15:4ba5:5a2b:1008::15","ip-address-type":"ipv6","prefix":128},{"ip-address":"fe80::5054:ff:fe12:3456","ip-address-type":"ipv6","prefix":64}],"statistics":{"rx-bytes":1024,"tx-bytes":2048}},{"name":"lo","hardware-address":"00:00:00:00:00:00","ip-addresses":[{"ip-address":"127.0.0.1","ip-address-type":"ipv4","prefix":8},{"ip-address":"::1","ip-address-type":"ipv6","prefix":128}]},{"name":"eth1","hardware-address":"fa:53:03:42:91:d0","ip-addresses":[{"ip-address":"10.0.2.15","ip-address-type":"ipv4","prefix":24},{"ip-address":"192.168.8.15","ip-address-type":"ipv4","prefix":24}]}],"id":1}` + "\n"

func TestGuestAgentNetworkInterfaces(t *testing.T) {
	// Buffered channel hands the request line from the handler goroutine to
	// the test goroutine; the buffer keeps the handler from ever blocking.
	requestCh := make(chan string, 1)
	endpoint := fakeQGA(t, func(conn net.Conn, line string) {
		requestCh <- line
		_, _ = conn.Write([]byte(qgaSampleResponse))
	})
	ga, err := DialGuestAgent(context.Background(), endpoint, 200*time.Millisecond)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = ga.Close() }()

	ips, err := ga.GuestNetworkInterfaces(context.Background())
	if err != nil {
		t.Fatalf("GuestNetworkInterfaces: %v", err)
	}
	// Loopback and IPv6 link-local filtered, duplicates collapsed, IPv4 first.
	want := []string{"10.0.2.15", "192.168.8.15", "fd15:4ba5:5a2b:1008::15"}
	if !reflect.DeepEqual(ips, want) {
		t.Fatalf("ips = %v, want %v", ips, want)
	}
	// The reply has already been read, so the handler's send precedes this
	// receive; the receive never blocks.
	if request := <-requestCh; request != `{"execute": "guest-network-get-interfaces"}`+"\n" {
		t.Fatalf("request = %q", request)
	}
}

func TestGuestAgentToleratesNoise(t *testing.T) {
	endpoint := fakeQGA(t, func(conn net.Conn, line string) {
		_, _ = conn.Write([]byte("not json at all\n"))
		_, _ = conn.Write([]byte(qgaSampleResponse))
	})
	ga, err := DialGuestAgent(context.Background(), endpoint, 200*time.Millisecond)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = ga.Close() }()

	ips, err := ga.GuestNetworkInterfaces(context.Background())
	if err != nil {
		t.Fatalf("GuestNetworkInterfaces: %v", err)
	}
	if len(ips) == 0 {
		t.Fatalf("ips empty after noise: %v", ips)
	}
}

func TestGuestAgentFiltersUnusableIPs(t *testing.T) {
	endpoint := fakeQGA(t, func(conn net.Conn, line string) {
		resp := `{"return":[{"name":"lo","ip-addresses":[{"ip-address":"127.0.0.1","ip-address-type":"ipv4","prefix":8},{"ip-address":"::1","ip-address-type":"ipv6","prefix":128},{"ip-address":"fe80::5054:ff:fe12:3456","ip-address-type":"ipv6","prefix":64}]}],"id":1}` + "\n"
		_, _ = conn.Write([]byte(resp))
	})
	ga, err := DialGuestAgent(context.Background(), endpoint, 200*time.Millisecond)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = ga.Close() }()

	ips, err := ga.GuestNetworkInterfaces(context.Background())
	if err != nil {
		t.Fatalf("GuestNetworkInterfaces: %v", err)
	}
	if len(ips) != 0 {
		t.Fatalf("ips = %v, want empty", ips)
	}
}

// TestGuestAgentSilentMeansUnavailable pins the "connected but no answer"
// signature of a guest without qemu-guest-agent: request delivered, reply
// never arrives, caller gets ErrAgentUnavailable. Unlike the EOF case the
// server keeps the connection open, so the client must hit the read deadline.
func TestGuestAgentSilentMeansUnavailable(t *testing.T) {
	path := testSocketPath(t, "qga-silent")
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				buf := make([]byte, 4096)
				for {
					if _, err := c.Read(buf); err != nil {
						return // keep the connection open, never answer
					}
				}
			}(conn)
		}
	}()
	t.Cleanup(func() { _ = ln.Close() })

	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	ga, err := DialGuestAgent(ctx, "unix:"+path, 200*time.Millisecond)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = ga.Close() }()

	_, err = ga.GuestNetworkInterfaces(ctx)
	if !errors.Is(err, ErrAgentUnavailable) {
		t.Fatalf("err = %v, want ErrAgentUnavailable", err)
	}
}

// TestGuestAgentEOFMeansBroken: QEMU accepting the socket and dropping it
// without an answer is a transport failure, not "no agent": the connection is
// gone, so the caller must close it and dial again. A silent-but-open peer
// stays ErrAgentUnavailable (see TestGuestAgentSilentMeansUnavailable).
func TestGuestAgentEOFMeansBroken(t *testing.T) {
	endpoint := fakeQGA(t, func(conn net.Conn, line string) {
		// handler returns; the deferred conn Close produces EOF client-side.
	})
	ga, err := DialGuestAgent(context.Background(), endpoint, 200*time.Millisecond)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = ga.Close() }()

	_, err = ga.GuestNetworkInterfaces(context.Background())
	if !errors.Is(err, ErrAgentConnBroken) {
		t.Fatalf("err = %v, want ErrAgentConnBroken", err)
	}
	if errors.Is(err, ErrAgentUnavailable) {
		t.Fatalf("EOF misclassified as ErrAgentUnavailable: %v", err)
	}
}

// TestGuestAgentReusesConnection pins the long-connection contract: one
// *GuestAgent carries several sequential requests over a single socket, so the
// chardev is dialed once rather than per refresh round.
func TestGuestAgentReusesConnection(t *testing.T) {
	srv := newFakeQGAStream(t, func(conn net.Conn, request string, requestIndex int) {
		_, _ = conn.Write([]byte(qgaSampleResponse))
	})
	ga, err := DialGuestAgent(context.Background(), srv.Endpoint, 200*time.Millisecond)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = ga.Close() }()

	for round := 0; round < 2; round++ {
		ips, err := ga.GuestNetworkInterfaces(context.Background())
		if err != nil {
			t.Fatalf("round %d: %v", round, err)
		}
		if len(ips) == 0 || ips[0] != "10.0.2.15" {
			t.Fatalf("round %d: ips = %v", round, ips)
		}
	}
	if got := srv.Accepts(); got != 1 {
		t.Fatalf("accepted %d connections, want 1 (the agent redialed instead of reusing)", got)
	}
}

// TestGuestAgentTimeoutKeepsConnection: a request that times out reports
// ErrAgentUnavailable but must leave the socket usable; the next request on the
// same connection still gets its answer.
func TestGuestAgentTimeoutKeepsConnection(t *testing.T) {
	srv := newFakeQGAStream(t, func(conn net.Conn, request string, requestIndex int) {
		if requestIndex == 0 {
			return // stay silent: the first request must hit the read deadline
		}
		_, _ = conn.Write([]byte(qgaSampleResponse))
	})
	ga, err := DialGuestAgent(context.Background(), srv.Endpoint, 200*time.Millisecond)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = ga.Close() }()

	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	_, err = ga.GuestNetworkInterfaces(ctx)
	cancel()
	if !errors.Is(err, ErrAgentUnavailable) {
		t.Fatalf("first request err = %v, want ErrAgentUnavailable", err)
	}

	ips, err := ga.GuestNetworkInterfaces(context.Background())
	if err != nil {
		t.Fatalf("second request after timeout: %v", err)
	}
	if len(ips) == 0 || ips[0] != "10.0.2.15" {
		t.Fatalf("second request ips = %v", ips)
	}
	if got := srv.Accepts(); got != 1 {
		t.Fatalf("accepted %d connections, want 1 (timeout must not close the connection)", got)
	}
}

// TestGuestAgentErrorResponse: an agent that answers with an error envelope is
// present, so this is a plain failure, never ErrAgentUnavailable.
func TestGuestAgentErrorResponse(t *testing.T) {
	endpoint := fakeQGA(t, func(conn net.Conn, line string) {
		_, _ = conn.Write([]byte(`{"error": {"class": "CommandNotFound", "desc": "not supported"}}` + "\n"))
	})
	ga, err := DialGuestAgent(context.Background(), endpoint, 200*time.Millisecond)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = ga.Close() }()

	_, err = ga.GuestNetworkInterfaces(context.Background())
	if err == nil || errors.Is(err, ErrAgentUnavailable) {
		t.Fatalf("err = %v, want non-sentinel error", err)
	}
}

// TestGuestAgentDialFailure: socket missing/refused says nothing about the
// agent and must not surface as ErrAgentUnavailable.
func TestGuestAgentDialFailure(t *testing.T) {
	_, err := DialGuestAgent(context.Background(), "unix:"+filepath.Join(t.TempDir(), "missing.sock"), 200*time.Millisecond)
	if err == nil {
		t.Fatalf("dial to missing socket unexpectedly succeeded")
	}
	if errors.Is(err, ErrAgentUnavailable) {
		t.Fatalf("dial failure misclassified as ErrAgentUnavailable: %v", err)
	}
}
