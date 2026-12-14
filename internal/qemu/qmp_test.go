package qemu

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"qemu-manager/internal/qmerr"
)

// qmpStubHandler answers commands the default stub does not know. Returning
// true means the handler wrote the reply for this command.
type qmpStubHandler func(conn net.Conn, cmd string, id int) bool

// startQMPStub runs a minimal QMP peer on a short /tmp unix socket.
func startQMPStub(t *testing.T) string {
	return startQMPStubWithHandler(t, nil)
}

func startQMPStubWithHandler(t *testing.T, handler qmpStubHandler) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "qmt-")
	if err != nil {
		t.Fatalf("mkdtemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "q.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = conn.Write([]byte(`{"QMP":{"version":{"qemu":{"major":11,"minor":1,"micro":0}}}}` + "\n"))
		r := bufio.NewReader(conn)
		for {
			line, err := r.ReadString('\n')
			if err != nil {
				return
			}
			var req struct {
				Execute string `json:"execute"`
				ID      int    `json:"id"`
			}
			if err := json.Unmarshal([]byte(line), &req); err != nil {
				return
			}
			if handler != nil && handler(conn, req.Execute, req.ID) {
				continue
			}
			switch req.Execute {
			case "qmp_capabilities":
				fmt.Fprintf(conn, `{"return":{},"id":%d}`+"\n", req.ID)
			case "query-status":
				// An unsolicited event before the matching response must be skipped.
				_, _ = conn.Write([]byte(`{"event":"RESUME","data":{}}` + "\n"))
				fmt.Fprintf(conn, `{"return":{"status":"running"},"id":%d}`+"\n", req.ID)
			case "system_powerdown":
				fmt.Fprintf(conn, `{"error":{"class":"GenericError","desc":"powerdown denied"},"id":%d}`+"\n", req.ID)
			case "quit":
				return
			default:
				fmt.Fprintf(conn, `{"return":{},"id":%d}`+"\n", req.ID)
			}
		}
	}()
	return sock
}

func TestQMPHandshake(t *testing.T) {
	sock := startQMPStub(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	client, err := Dial(ctx, sock, 2*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	status, err := client.Status(ctx)
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	if status != "running" {
		t.Fatalf("status = %q", status)
	}
	if err := client.Quit(ctx); err != nil {
		t.Fatalf("quit: %v", err)
	}
}

func TestQMPError(t *testing.T) {
	sock := startQMPStub(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	client, err := Dial(ctx, sock, 2*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer client.Close()
	if err := client.Powerdown(ctx); !qmerr.IsCode(err, "qmp_error") {
		t.Fatalf("powerdown err = %v, want qmp_error", err)
	}
}

func TestQMPEventSkip(t *testing.T) {
	sock := startQMPStub(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	client, err := Dial(ctx, sock, 2*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer client.Close()
	for i := 0; i < 3; i++ {
		status, err := client.Status(ctx)
		if err != nil {
			t.Fatalf("status %d: %v", i, err)
		}
		if status != "running" {
			t.Fatalf("status %d = %q", i, status)
		}
	}
}

func TestQMPHumanMonitor(t *testing.T) {
	const usernet = "Hub 0 (net0):\n  TCP[HOST_FORWARD]   10  127.0.0.1  2200  10.0.2.15  22  0  0\n"
	sock := startQMPStubWithHandler(t, func(conn net.Conn, cmd string, id int) bool {
		if cmd != "human-monitor-command" {
			return false
		}
		fmt.Fprintf(conn, `{"return":%q,"id":%d}`+"\n", usernet, id)
		return true
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	client, err := Dial(ctx, sock, 2*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer client.Close()
	out, err := client.HumanMonitor(ctx, "info usernet")
	if err != nil {
		t.Fatalf("human monitor: %v", err)
	}
	if !strings.Contains(out, "10.0.2.15") {
		t.Fatalf("output = %q, want a line containing 10.0.2.15", out)
	}
}

func TestQMPDialMissingSocket(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if _, err := Dial(ctx, "/tmp/qm-definitely-missing.sock", time.Second); !qmerr.IsCode(err, "qmp_unavailable") {
		t.Fatalf("err = %v, want qmp_unavailable", err)
	}
}

func TestQMPEOF(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "qme-")
	if err != nil {
		t.Fatalf("mkdtemp: %v", err)
	}
	defer os.RemoveAll(dir)
	sock := filepath.Join(dir, "q.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = conn.Write([]byte(`{"QMP":{"version":{}}}` + "\n"))
		line, err := bufio.NewReader(conn).ReadString('\n')
		if err != nil {
			return
		}
		var req struct {
			ID int `json:"id"`
		}
		_ = json.Unmarshal([]byte(line), &req)
		fmt.Fprintf(conn, `{"return":{},"id":%d}`+"\n", req.ID)
		// Close without answering the next command.
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	client, err := Dial(ctx, sock, 2*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer client.Close()
	if _, err := client.Status(ctx); !qmerr.IsCode(err, "qmp_unavailable") {
		t.Fatalf("status err = %v, want qmp_unavailable", err)
	}
}
