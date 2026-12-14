package qemu

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"qemu-manager/internal/config"
)

// startChardevQMPStub runs a minimal QMP peer that answers the handshake and
// lets each test decide how query-chardev behaves. reply returns
// (responseLine, true) to answer or ("", false) to stay silent; queries counts
// query-chardev requests.
func startChardevQMPStub(t *testing.T, reply func(id int) (string, bool)) (string, *int32) {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "qmc-")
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

	var queries int32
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
			switch req.Execute {
			case "qmp_capabilities":
				fmt.Fprintf(conn, `{"return":{},"id":%d}`+"\n", req.ID)
			case "query-chardev":
				atomic.AddInt32(&queries, 1)
				if body, ok := reply(req.ID); ok {
					_, _ = conn.Write([]byte(body + "\n"))
				}
			default:
				fmt.Fprintf(conn, `{"return":{},"id":%d}`+"\n", req.ID)
			}
		}
	}()
	return sock, &queries
}

func TestQueryChardevOpen(t *testing.T) {
	cases := []struct {
		name  string
		reply string
		want  bool
	}{
		{
			name:  "vdagent open",
			reply: `{"return":[{"label":"vdagent","filename":"","frontend-open":true}],"id":%d}`,
			want:  true,
		},
		{
			name:  "vdagent closed",
			reply: `{"return":[{"label":"vdagent","filename":"","frontend-open":false}],"id":%d}`,
			want:  false,
		},
		{
			name:  "vdagent absent",
			reply: `{"return":[{"label":"serial0","filename":"pty:/dev/pts/3","frontend-open":true}],"id":%d}`,
			want:  false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			response := tc.reply
			sock, _ := startChardevQMPStub(t, func(id int) (string, bool) {
				return fmt.Sprintf(response, id), true
			})
			client := dialVNCTestClient(t, sock)
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			got, err := client.QueryChardevOpen(ctx, "vdagent")
			if err != nil {
				t.Fatalf("query-chardev: %v", err)
			}
			if got != tc.want {
				t.Fatalf("open = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestManagerClipboardAgentOpen(t *testing.T) {
	sock, _ := startChardevQMPStub(t, func(id int) (string, bool) {
		return fmt.Sprintf(`{"return":[{"label":"vdagent","filename":"","frontend-open":true}],"id":%d}`, id), true
	})
	client := dialVNCTestClient(t, sock)

	m := NewManager(config.Config{StateDir: t.TempDir()}, nil)
	defer m.Shutdown()
	m.mu.Lock()
	m.qmps["vm-1"] = client
	m.mu.Unlock()

	open, known, err := m.ClipboardAgentOpen(context.Background(), "vm-1")
	if err != nil {
		t.Fatalf("err = %v, want nil", err)
	}
	if !known || !open {
		t.Fatalf("open=%v known=%v, want true/true", open, known)
	}
}

func TestClipboardAgentOpenUnknownOnTimeout(t *testing.T) {
	sock, _ := startChardevQMPStub(t, func(int) (string, bool) { return "", false })
	client := dialVNCTestClient(t, sock)

	m := NewManager(config.Config{StateDir: t.TempDir()}, nil)
	defer m.Shutdown()
	m.mu.Lock()
	m.qmps["vm-1"] = client
	m.mu.Unlock()

	start := time.Now()
	open, known, err := m.ClipboardAgentOpen(context.Background(), "vm-1")
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("expected timeout error")
	}
	if known {
		t.Fatal("known = true, want false on timeout")
	}
	if open {
		t.Fatal("open = true, want false on timeout")
	}
	if elapsed > time.Second {
		t.Fatalf("query took %s, want under 1s", elapsed)
	}
}

func TestClipboardAgentOpenUnknownWithoutQMP(t *testing.T) {
	m := NewManager(config.Config{StateDir: t.TempDir()}, nil)
	defer m.Shutdown()

	open, known, err := m.ClipboardAgentOpen(context.Background(), "external-vm")
	if err != nil {
		t.Fatalf("err = %v, want nil for a VM without a QMP channel", err)
	}
	if known {
		t.Fatal("known = true, want false without a QMP channel")
	}
	if open {
		t.Fatal("open = true, want false")
	}
}
