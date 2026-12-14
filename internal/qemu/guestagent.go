package qemu

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"sort"
	"strings"
	"time"

	"qemu-manager/internal/qmerr"
)

// The guest-agent (QGA) protocol is line-delimited JSON shaped like QMP's, but
// a QGA chardev sends no greeting and does no qmp_capabilities handshake: the
// first message from the client is already a command, and the agent answers
// with the same {"return":...}/{"error":...} envelope. This client must not be
// merged with the QMP Client — QMP has no guest-* commands (probed against
// QEMU 11.1.0: 240 commands, 0 guest-*), so agent queries only work over the
// dedicated chardev channel BuildPlan wires up.

// ErrAgentUnavailable reports that the request was delivered to the QEMU
// chardev but no agent answer came back within the deadline. With
// server=on,wait=off the socket accepts host connections even when the guest
// never attached an agent, so "connected but silent" is the signature of a
// guest without qemu-guest-agent. Callers must distinguish it from dial or
// parse failures, which say nothing about agent presence.
var ErrAgentUnavailable = errors.New("guest agent 不可用")

// ErrAgentConnBroken reports a transport-level failure on the agent connection
// (EOF, connection reset, EPIPE, ...). Unlike ErrAgentUnavailable the peer did
// not merely stay silent: the connection is no longer usable, so callers must
// close it and dial again before the next request. With server=on,wait=off a
// QEMU chardev stops listening after its client disconnects, so dropping the
// broken connection deliberately trades one round for a fresh channel.
var ErrAgentConnBroken = errors.New("QGA 连接已断开")

const (
	// qgaConnectTimeout bounds the dial. The manager refreshes guest IPs every
	// ~5 s, so a dead socket must cost less than one cycle.
	qgaConnectTimeout = 1 * time.Second
	// qgaRequestTimeout bounds one command round trip. A live agent answers in
	// milliseconds; a slower answer is indistinguishable from "no agent" for
	// the user anyway.
	qgaRequestTimeout = 2 * time.Second
)

// GuestAgent is a long-lived qemu-guest-agent JSON client over a QEMU chardev
// socket endpoint ("unix:<path>" or "tcp:<host:port>"). One connection carries
// any number of sequential commands: a request that times out leaves the
// connection open, because with server=on,wait=off QEMU stops listening after
// the client disconnects and redialing would permanently kill the channel.
// Only transport errors (ErrAgentConnBroken) invalidate the connection.
// Callers must not run concurrent requests on one GuestAgent.
type GuestAgent struct {
	conn net.Conn
	r    *bufio.Reader
}

// DialGuestAgent connects to endpoint within timeout.
func DialGuestAgent(ctx context.Context, endpoint string, timeout time.Duration) (*GuestAgent, error) {
	if timeout <= 0 {
		timeout = qgaConnectTimeout
	}
	network, address := "unix", endpoint
	switch {
	case strings.HasPrefix(endpoint, "unix:"):
		address = strings.TrimPrefix(endpoint, "unix:")
	case strings.HasPrefix(endpoint, "tcp:"):
		network = "tcp"
		address = strings.TrimPrefix(endpoint, "tcp:")
	}
	dialer := net.Dialer{Timeout: timeout}
	conn, err := dialer.DialContext(ctx, network, address)
	if err != nil {
		return nil, qmerr.Wrap("qga_unavailable", 500,
			fmt.Sprintf("连接 QGA 失败：%s", endpoint), err).WithDetail("path", endpoint)
	}
	return &GuestAgent{conn: conn, r: bufio.NewReaderSize(conn, 64*1024)}, nil
}

// Close releases the connection.
func (g *GuestAgent) Close() error {
	if g == nil || g.conn == nil {
		return nil
	}
	return g.conn.Close()
}

// qgaMessage is the agent answer envelope; qmpErrorBody carries {class, desc}.
type qgaMessage struct {
	Return json.RawMessage `json:"return"`
	Error  *qmpErrorBody   `json:"error"`
}

// qgaNetworkInterface mirrors QEMU's GuestNetworkInterface struct
// (qga/qapi-schema.json). ip-addresses is required by the schema but older
// agents have omitted it, so it is read defensively.
type qgaNetworkInterface struct {
	Name        string  `json:"name"`
	Hardware    string  `json:"hardware-address"`
	IPAddresses []qgaIP `json:"ip-addresses"`
}

// qgaIP mirrors QEMU's GuestIpAddress struct: ip-address, ip-address-type
// ("ipv4"|"ipv6") and prefix.
type qgaIP struct {
	Address string `json:"ip-address"`
	Type    string `json:"ip-address-type"`
	Prefix  int    `json:"prefix"`
}

// GuestNetworkInterfaces sends guest-network-get-interfaces and returns the
// guest's usable addresses: loopback (127.0.0.0/8, ::1) and IPv6 link-local
// (fe80::/10) are dropped, duplicates collapse, IPv4 sorts before IPv6.
func (g *GuestAgent) GuestNetworkInterfaces(ctx context.Context) ([]string, error) {
	deadline := time.Now().Add(qgaRequestTimeout)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	if err := g.conn.SetDeadline(deadline); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrAgentConnBroken, err)
	}
	payload := []byte(`{"execute": "guest-network-get-interfaces"}` + "\n")
	n, err := g.conn.Write(payload)
	if err != nil {
		// A timed-out write with no byte accepted is the same "delivered but
		// silent" signature as a timed-out read: keep the connection for the
		// next round. A partial write, however, leaves half a request in the
		// stream, so the connection must not be reused. Any other write
		// failure means the socket is gone.
		if isTimeoutError(err) && n == 0 {
			return nil, fmt.Errorf("%w: %v", ErrAgentUnavailable, err)
		}
		return nil, fmt.Errorf("%w: %v", ErrAgentConnBroken, err)
	}
	for {
		line, err := g.r.ReadBytes('\n')
		if err != nil {
			if isTimeoutError(err) {
				// No answer within the deadline: the guest has no
				// qemu-guest-agent attached to the virtio port (or a wedged
				// one). This says nothing bad about the connection itself, and
				// closing it would take the chardev's listener down with it.
				return nil, fmt.Errorf("%w: %v", ErrAgentUnavailable, err)
			}
			// The command was delivered but the channel broke (EOF, reset):
			// the connection cannot be reused.
			return nil, fmt.Errorf("%w: %v", ErrAgentConnBroken, err)
		}
		var msg qgaMessage
		if err := json.Unmarshal(line, &msg); err != nil {
			continue // a chardev can interleave guest noise; keep reading
		}
		if msg.Error != nil {
			return nil, qmerr.New("qga_error", 500,
				fmt.Sprintf("QGA guest-network-get-interfaces 失败：%s: %s", msg.Error.Class, msg.Error.Desc)).
				WithDetail("class", msg.Error.Class).WithDetail("desc", msg.Error.Desc)
		}
		if len(msg.Return) == 0 {
			continue
		}
		var ifaces []qgaNetworkInterface
		if err := json.Unmarshal(msg.Return, &ifaces); err != nil {
			return nil, qmerr.Wrap("qga_unavailable", 500, "解析 QGA 网卡列表失败", err)
		}
		return filterGuestIPs(ifaces), nil
	}
}

// isTimeoutError reports whether err is a deadline expiry (read or write). A
// timeout leaves the connection usable; any other net error means it is not.
func isTimeoutError(err error) bool {
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return true
	}
	return errors.Is(err, os.ErrDeadlineExceeded)
}

// filterGuestIPs keeps parseable, usable, distinct addresses, IPv4 first.
func filterGuestIPs(ifaces []qgaNetworkInterface) []string {
	out := make([]string, 0, 2*len(ifaces))
	seen := make(map[string]bool, len(out)+2)
	for _, iface := range ifaces {
		for _, addr := range iface.IPAddresses {
			address := strings.TrimSpace(addr.Address)
			ip := net.ParseIP(address)
			if ip == nil || !guestIPUsable(ip) || seen[address] {
				continue
			}
			seen[address] = true
			out = append(out, address)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		return guestIPFamily(out[i]) < guestIPFamily(out[j])
	})
	return out
}

// guestIPUsable reports whether ip can be used to reach the guest. Loopback
// (127.0.0.0/8, ::1) and IPv6 link-local (fe80::/10) never are. IPv4
// 169.254.0.0/16 is deliberately kept: a DHCP-less guest may have only that,
// and it is still the guest's real interface address.
func guestIPUsable(ip net.IP) bool {
	if ip.IsLoopback() {
		return false
	}
	if ip.To4() == nil && ip.IsLinkLocalUnicast() {
		return false // fe80::/10
	}
	return true
}

// guestIPFamily ranks IPv4 (0) before IPv6 (1).
func guestIPFamily(address string) int {
	if ip := net.ParseIP(address); ip != nil && ip.To4() != nil {
		return 0
	}
	return 1
}
