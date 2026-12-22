package main

import (
	"bufio"
	"crypto/tls"
	"net"
	"net/http"
	"sync"
	"time"
)

const (
	// sniffTimeout bounds how long a new connection may take to send its first
	// byte before it is dropped; it must not stall other connections.
	sniffTimeout = 5 * time.Second

	// tlsHandshakeRecordType is the first byte of a TLS handshake record.
	tlsHandshakeRecordType = 0x16
)

type sniffResult struct {
	conn net.Conn
	err  error
}

// sniffListener accepts raw TCP connections and inspects the first byte of
// each one in its own goroutine. Connections starting with a TLS handshake
// record are wrapped with tls.Server; everything else is handed to the HTTP
// server as plaintext so the handler can redirect it to HTTPS.
type sniffListener struct {
	ln     net.Listener
	tlsCfg *tls.Config

	results chan sniffResult
	done    chan struct{}

	closeOnce sync.Once
	closeErr  error

	mu      sync.Mutex
	pending map[net.Conn]struct{}
}

func newSniffListener(ln net.Listener, tlsCfg *tls.Config) *sniffListener {
	l := &sniffListener{
		ln:      ln,
		tlsCfg:  tlsCfg,
		results: make(chan sniffResult),
		done:    make(chan struct{}),
		pending: make(map[net.Conn]struct{}),
	}
	go l.acceptLoop()
	return l
}

func (l *sniffListener) acceptLoop() {
	for {
		raw, err := l.ln.Accept()
		if err != nil {
			select {
			case <-l.done:
				return
			case l.results <- sniffResult{err: err}:
				return
			}
		}
		if !l.track(raw) {
			_ = raw.Close()
			return
		}
		go l.sniff(raw)
	}
}

func (l *sniffListener) track(raw net.Conn) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	select {
	case <-l.done:
		return false
	default:
	}
	l.pending[raw] = struct{}{}
	return true
}

func (l *sniffListener) untrack(raw net.Conn) {
	l.mu.Lock()
	delete(l.pending, raw)
	l.mu.Unlock()
}

func (l *sniffListener) sniff(raw net.Conn) {
	if err := raw.SetReadDeadline(time.Now().Add(sniffTimeout)); err != nil {
		l.untrack(raw)
		_ = raw.Close()
		return
	}
	br := bufio.NewReader(raw)
	first, err := br.Peek(1)
	if err != nil {
		l.untrack(raw)
		_ = raw.Close()
		return
	}
	if err := raw.SetReadDeadline(time.Time{}); err != nil {
		l.untrack(raw)
		_ = raw.Close()
		return
	}

	var conn net.Conn = &bufferedConn{Conn: raw, r: br}
	if first[0] == tlsHandshakeRecordType {
		conn = tls.Server(conn, l.tlsCfg)
	}

	l.mu.Lock()
	select {
	case <-l.done:
		delete(l.pending, raw)
		l.mu.Unlock()
		_ = conn.Close()
		return
	default:
	}
	delete(l.pending, raw)
	l.mu.Unlock()

	select {
	case l.results <- sniffResult{conn: conn}:
	case <-l.done:
		_ = conn.Close()
	}
}

func (l *sniffListener) Accept() (net.Conn, error) {
	select {
	case <-l.done:
		return nil, net.ErrClosed
	default:
	}
	select {
	case <-l.done:
		return nil, net.ErrClosed
	case res := <-l.results:
		if res.err != nil {
			return nil, res.err
		}
		select {
		case <-l.done:
			_ = res.conn.Close()
			return nil, net.ErrClosed
		default:
		}
		return res.conn, nil
	}
}

func (l *sniffListener) Close() error {
	l.closeOnce.Do(func() {
		close(l.done)
		l.mu.Lock()
		conns := make([]net.Conn, 0, len(l.pending))
		for conn := range l.pending {
			conns = append(conns, conn)
		}
		l.pending = make(map[net.Conn]struct{})
		l.mu.Unlock()
		for _, conn := range conns {
			_ = conn.Close()
		}
		l.closeErr = l.ln.Close()
	})
	return l.closeErr
}

func (l *sniffListener) Addr() net.Addr { return l.ln.Addr() }

// bufferedConn lets a connection that was already peeked by bufio.Reader hand
// the buffered bytes to tls.Server or net/http without losing them.
type bufferedConn struct {
	net.Conn
	r *bufio.Reader
}

func (c *bufferedConn) Read(p []byte) (int, error) { return c.r.Read(p) }

// redirectHTTPToHTTPS sends every plaintext request to the HTTPS version of
// the same URL and returns 308 so methods and bodies are preserved. TLS
// requests pass through untouched. The redirect happens before the business
// handler so plaintext traffic never reaches auth, API or static routes.
func redirectHTTPToHTTPS(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS == nil {
			http.Redirect(w, r, "https://"+r.Host+r.URL.RequestURI(), http.StatusPermanentRedirect)
			return
		}
		next.ServeHTTP(w, r)
	})
}

var _ net.Listener = (*sniffListener)(nil)
