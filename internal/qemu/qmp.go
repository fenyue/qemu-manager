package qemu

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"strings"
	"sync"
	"time"

	"qemu-manager/internal/qmerr"
)

// Client is a minimal QMP client: greeting, qmp_capabilities, query-status,
// system_powerdown and quit are all the manager needs.
type Client struct {
	conn net.Conn
	r    *bufio.Reader
	mu   sync.Mutex
	next int
}

type qmpMessage struct {
	Event  string          `json:"event"`
	Return json.RawMessage `json:"return"`
	Error  *qmpErrorBody   `json:"error"`
	ID     *int            `json:"id"`
}

type qmpErrorBody struct {
	Class string `json:"class"`
	Desc  string `json:"desc"`
}

const qmpDefaultTimeout = 5 * time.Second

// Dial connects to a QMP endpoint and completes the capabilities handshake.
// endpoint is either a bare unix socket path (legacy), "unix:<path>" or
// "tcp:<host:port>" on Windows.
func Dial(ctx context.Context, endpoint string, timeout time.Duration) (*Client, error) {
	if timeout <= 0 {
		timeout = qmpDefaultTimeout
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
		return nil, qmerr.Wrap("qmp_unavailable", 500,
			fmt.Sprintf("连接 QMP 失败：%s", endpoint), err).WithDetail("path", endpoint)
	}
	c := &Client{conn: conn, r: bufio.NewReaderSize(conn, 64*1024)}

	readCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	line, err := c.readLine(readCtx)
	if err != nil {
		c.Close()
		return nil, err
	}
	var greeting map[string]json.RawMessage
	if err := json.Unmarshal(line, &greeting); err != nil {
		c.Close()
		return nil, qmerr.Wrap("qmp_unavailable", 500, "QMP greeting 不是 JSON", err)
	}
	if _, ok := greeting["QMP"]; !ok {
		c.Close()
		return nil, qmerr.New("qmp_unavailable", 500, "QMP greeting 缺少 QMP 字段")
	}
	if err := c.Execute(ctx, "qmp_capabilities", nil, nil); err != nil {
		c.Close()
		return nil, err
	}
	return c, nil
}

func (c *Client) setDeadline(ctx context.Context) {
	deadline := time.Now().Add(qmpDefaultTimeout)
	if d, ok := ctx.Deadline(); ok {
		deadline = d
	}
	_ = c.conn.SetDeadline(deadline)
}

func (c *Client) readLine(ctx context.Context) ([]byte, error) {
	c.setDeadline(ctx)
	line, err := c.r.ReadBytes('\n')
	if err != nil {
		return nil, qmerr.Wrap("qmp_unavailable", 500, "QMP 读取失败", err)
	}
	return line, nil
}

// Execute sends one command and waits for its matching reply, skipping events
// and stale responses.
func (c *Client) Execute(ctx context.Context, cmd string, args any, out any) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.conn == nil {
		return qmerr.New("qmp_unavailable", 500, "QMP 连接已关闭")
	}

	c.next++
	id := c.next
	req := map[string]any{"execute": cmd, "id": id}
	if args != nil {
		req["arguments"] = args
	}
	payload, err := json.Marshal(req)
	if err != nil {
		return qmerr.Wrap("internal", 500, "编码 QMP 请求失败", err)
	}
	payload = append(payload, '\n')
	c.setDeadline(ctx)
	if _, err := c.conn.Write(payload); err != nil {
		return qmerr.Wrap("qmp_unavailable", 500, "写入 QMP 请求失败", err)
	}

	for {
		line, err := c.readLine(ctx)
		if err != nil {
			return err
		}
		var msg qmpMessage
		if err := json.Unmarshal(line, &msg); err != nil {
			return qmerr.Wrap("qmp_unavailable", 500, "QMP 响应不是 JSON", err)
		}
		if msg.Event != "" {
			continue
		}
		if msg.Error != nil {
			return qmerr.New("qmp_error", 500,
				fmt.Sprintf("QMP %s 失败：%s: %s", cmd, msg.Error.Class, msg.Error.Desc)).
				WithDetail("class", msg.Error.Class).WithDetail("desc", msg.Error.Desc)
		}
		if msg.ID == nil || *msg.ID != id {
			// Response for an earlier command (or unsolicited): ignore it.
			continue
		}
		if out != nil && len(msg.Return) > 0 && string(msg.Return) != "{}" {
			if err := json.Unmarshal(msg.Return, out); err != nil {
				return qmerr.Wrap("qmp_unavailable", 500,
					fmt.Sprintf("解析 QMP %s 返回值失败", cmd), err)
			}
		}
		return nil
	}
}

// Powerdown asks the guest to shut down through ACPI.
func (c *Client) Powerdown(ctx context.Context) error {
	return c.Execute(ctx, "system_powerdown", nil, nil)
}

// Quit tells QEMU to exit. The response is not awaited: QEMU closes the socket.
func (c *Client) Quit(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.conn == nil {
		return qmerr.New("qmp_unavailable", 500, "QMP 连接已关闭")
	}
	c.next++
	payload, err := json.Marshal(map[string]any{"execute": "quit", "id": c.next})
	if err != nil {
		return qmerr.Wrap("internal", 500, "编码 QMP quit 失败", err)
	}
	payload = append(payload, '\n')
	c.setDeadline(ctx)
	_, writeErr := c.conn.Write(payload)
	closeErr := c.conn.Close()
	c.conn = nil
	if writeErr != nil {
		return qmerr.Wrap("qmp_unavailable", 500, "写入 QMP quit 失败", writeErr)
	}
	if closeErr != nil && writeErr == nil {
		// Closing errors are not actionable after the request was sent.
		_ = closeErr
	}
	return nil
}

// VNCClient is one client connected to the VNC server. Service is the client's
// source port as a decimal string (QEMU 11.1.0 measured); Host is the source
// address. The manager attributes the web console proxy to one of these
// clients by matching Service against the proxy's own local source port.
type VNCClient struct {
	Host    string `json:"host"`
	Service string `json:"service"`
}

// QueryVNC returns the clients connected to the VNC server. QEMU reports every
// accepted TCP connection, including ones that have not completed the RFB
// handshake. A disabled VNC server has no clients by definition.
func (c *Client) QueryVNC(ctx context.Context) ([]VNCClient, error) {
	var out struct {
		Enabled bool        `json:"enabled"`
		Clients []VNCClient `json:"clients"`
	}
	if err := c.Execute(ctx, "query-vnc", nil, &out); err != nil {
		return nil, err
	}
	if !out.Enabled {
		return nil, nil
	}
	return out.Clients, nil
}

// HumanMonitor runs one human-monitor (HMP) command through QMP and returns
// its text output. HMP output is a free-form string whose layout and command
// set are not part of QEMU's stable interface, so callers must treat an error
// or an unparsable answer as "not observed this round", never as a negative
// conclusion about the guest.
func (c *Client) HumanMonitor(ctx context.Context, command string) (string, error) {
	var out string
	if err := c.Execute(ctx, "human-monitor-command", map[string]string{"command-line": command}, &out); err != nil {
		return "", err
	}
	return out, nil
}

// QueryChardevOpen reports whether the guest side of the chardev with the given
// label is open (frontend-open). QEMU creates the listed chardevs only; a label
// that is absent from query-chardev means the chardev does not exist at all and
// is therefore reported as not open, not as an error.
//
// frontend-open is not proof that the guest agent runs: measured on macOS with
// UEFI firmware but no guest OS, the vdagent chardev was already open; without
// the firmware it stayed closed. Only a closed port is a reliable signal
// ("nothing has opened it"). Treat true as "the port is open, usually the
// agent".
func (c *Client) QueryChardevOpen(ctx context.Context, label string) (bool, error) {
	var out []struct {
		Label        string `json:"label"`
		FrontendOpen bool   `json:"frontend-open"`
	}
	if err := c.Execute(ctx, "query-chardev", nil, &out); err != nil {
		return false, err
	}
	for _, chardev := range out {
		if chardev.Label == label {
			return chardev.FrontendOpen, nil
		}
	}
	return false, nil
}

// BlockStats is one top-level query-blockstats entry. The optional parent
// object describes the same device's backing node and is deliberately not
// modeled: adding both layers would count the same IO twice.
type BlockStats struct {
	Device string `json:"device"`
	Stats  struct {
		RdBytes int64 `json:"rd_bytes"`
		WrBytes int64 `json:"wr_bytes"`
	} `json:"stats"`
}

// QueryBlockstats returns one entry per top-level block device. Callers must
// filter by device name (drive0, drive1, ...): CD-ROMs, pflash and internal
// nodes share the same result.
func (c *Client) QueryBlockstats(ctx context.Context) ([]BlockStats, error) {
	var out []BlockStats
	if err := c.Execute(ctx, "query-blockstats", nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// Status returns the QEMU run state (running, paused, shutdown, ...).
func (c *Client) Status(ctx context.Context) (string, error) {
	var out struct {
		Status string `json:"status"`
	}
	if err := c.Execute(ctx, "query-status", nil, &out); err != nil {
		return "", err
	}
	return out.Status, nil
}

// Close closes the connection.
func (c *Client) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.conn == nil {
		return nil
	}
	err := c.conn.Close()
	c.conn = nil
	return err
}
