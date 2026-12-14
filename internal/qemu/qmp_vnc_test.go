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

// startVNCQMPStub runs a minimal QMP peer that answers the handshake and lets
// each test decide how query-vnc behaves. reply returns (responseLine, true) to
// answer or ("", false) to stay silent; queryCount tracks query-vnc requests.
func startVNCQMPStub(t *testing.T, reply func(id int) (string, bool)) (string, *int32) {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "qmv-")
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
			case "query-vnc":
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

func dialVNCTestClient(t *testing.T, sock string) *Client {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	client, err := Dial(ctx, sock, 2*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return client
}

func TestQueryVNCClients(t *testing.T) {
	cases := []struct {
		name  string
		reply string
		want  []VNCClient
	}{
		{
			name:  "no clients",
			reply: `{"return":{"enabled":true,"clients":[]},"id":%d}`,
			want:  []VNCClient{},
		},
		{
			name: "two clients",
			reply: `{"return":{"enabled":true,"clients":[` +
				`{"host":"127.0.0.1","service":"50100","family":"ipv4","websocket":false},` +
				`{"host":"127.0.0.1","service":"50101","family":"ipv4","websocket":false}]},"id":%d}`,
			want: []VNCClient{
				{Host: "127.0.0.1", Service: "50100"},
				{Host: "127.0.0.1", Service: "50101"},
			},
		},
		{
			name:  "vnc disabled",
			reply: `{"return":{"enabled":false},"id":%d}`,
			want:  nil,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			response := tc.reply
			sock, _ := startVNCQMPStub(t, func(id int) (string, bool) {
				return fmt.Sprintf(response, id), true
			})
			client := dialVNCTestClient(t, sock)
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			got, err := client.QueryVNC(ctx)
			if err != nil {
				t.Fatalf("query-vnc: %v", err)
			}
			if len(got) != len(tc.want) {
				t.Fatalf("clients = %+v, want %+v", got, tc.want)
			}
			for i := range tc.want {
				if got[i] != tc.want[i] {
					t.Fatalf("client[%d] = %+v, want %+v", i, got[i], tc.want[i])
				}
			}
		})
	}
}

func TestManagerVNCClientCountUnknownOnTimeout(t *testing.T) {
	sock, _ := startVNCQMPStub(t, func(int) (string, bool) { return "", false })
	client := dialVNCTestClient(t, sock)

	m := NewManager(config.Config{StateDir: t.TempDir()}, nil)
	defer m.Shutdown()
	m.mu.Lock()
	m.qmps["vm-1"] = client
	m.mu.Unlock()

	start := time.Now()
	clients, known, err := m.VNCClients(context.Background(), "vm-1")
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("expected timeout error")
	}
	if known {
		t.Fatal("known = true, want false on timeout")
	}
	if len(clients) != 0 {
		t.Fatalf("clients = %+v, want none on timeout", clients)
	}
	if elapsed > time.Second {
		t.Fatalf("query took %s, want under 1s", elapsed)
	}
}

func TestManagerVNCClientCountUnknownWithoutQMP(t *testing.T) {
	m := NewManager(config.Config{StateDir: t.TempDir()}, nil)
	defer m.Shutdown()

	clients, known, err := m.VNCClients(context.Background(), "external-vm")
	if err != nil {
		t.Fatalf("err = %v, want nil for a VM without a QMP channel", err)
	}
	if known {
		t.Fatal("known = true, want false without a QMP channel")
	}
	if len(clients) != 0 {
		t.Fatalf("clients = %+v, want none", clients)
	}
}

func TestManagerVNCClientCountCache(t *testing.T) {
	sock, queries := startVNCQMPStub(t, func(id int) (string, bool) {
		return fmt.Sprintf(`{"return":{"enabled":true,"clients":[`+
			`{"service":"1"},{"service":"2"},{"service":"3"}]},"id":%d}`, id), true
	})
	client := dialVNCTestClient(t, sock)

	m := NewManager(config.Config{StateDir: t.TempDir()}, nil)
	defer m.Shutdown()
	m.mu.Lock()
	m.qmps["vm-1"] = client
	m.mu.Unlock()

	for i := 0; i < 3; i++ {
		clients, known, err := m.VNCClients(context.Background(), "vm-1")
		if err != nil || !known || len(clients) != 3 {
			t.Fatalf("call %d: clients=%+v known=%v err=%v", i, clients, known, err)
		}
		if clients[0].Service != "1" || clients[2].Service != "3" {
			t.Fatalf("call %d: clients = %+v", i, clients)
		}
	}
	if got := atomic.LoadInt32(queries); got != 1 {
		t.Fatalf("query-vnc requests = %d, want 1 within one cache period", got)
	}
}

// TestManagerVNCClientCountInvalidate proves that dropping the cache makes the
// next VNCClients call reach QMP again; the API layer calls it when a browser
// console opens or closes so the 2 s cache no longer delays the list count.
func TestManagerVNCClientCountInvalidate(t *testing.T) {
	sock, queries := startVNCQMPStub(t, func(id int) (string, bool) {
		return fmt.Sprintf(`{"return":{"enabled":true,"clients":[`+
			`{"host":"127.0.0.1","service":"41001"}]},"id":%d}`, id), true
	})
	client := dialVNCTestClient(t, sock)

	m := NewManager(config.Config{StateDir: t.TempDir()}, nil)
	defer m.Shutdown()
	m.mu.Lock()
	m.qmps["vm-1"] = client
	m.mu.Unlock()

	for i := 0; i < 2; i++ {
		clients, known, err := m.VNCClients(context.Background(), "vm-1")
		if err != nil || !known || len(clients) != 1 || clients[0].Host != "127.0.0.1" {
			t.Fatalf("call %d: clients=%+v known=%v err=%v", i, clients, known, err)
		}
	}
	if got := atomic.LoadInt32(queries); got != 1 {
		t.Fatalf("query-vnc requests before invalidate = %d, want 1", got)
	}

	m.InvalidateVNCClients("vm-1")
	if _, _, err := m.VNCClients(context.Background(), "vm-1"); err != nil {
		t.Fatalf("query after invalidate: %v", err)
	}
	if got := atomic.LoadInt32(queries); got != 2 {
		t.Fatalf("query-vnc requests after invalidate = %d, want 2", got)
	}

	// An invalidate for an unknown VM is a no-op; vm-1's new entry survives.
	m.InvalidateVNCClients("missing-vm")
	if _, _, err := m.VNCClients(context.Background(), "vm-1"); err != nil {
		t.Fatalf("query after unrelated invalidate: %v", err)
	}
	if got := atomic.LoadInt32(queries); got != 2 {
		t.Fatalf("query-vnc requests after unrelated invalidate = %d, want 2", got)
	}
}

// TestManagerVNCClientCountInvalidateDiscardsInFlight proves that a query
// already running when the console changes cannot write its stale answer back
// into the cache after InvalidateVNCClients bumped the generation.
func TestManagerVNCClientCountInvalidateDiscardsInFlight(t *testing.T) {
	release := make(chan struct{})
	sock, queries := startVNCQMPStub(t, func(id int) (string, bool) {
		<-release
		return fmt.Sprintf(`{"return":{"enabled":true,"clients":[`+
			`{"host":"127.0.0.1","service":"41001"}]},"id":%d}`, id), true
	})
	client := dialVNCTestClient(t, sock)

	m := NewManager(config.Config{StateDir: t.TempDir()}, nil)
	defer m.Shutdown()
	m.mu.Lock()
	m.qmps["vm-1"] = client
	m.mu.Unlock()

	done := make(chan error, 1)
	go func() {
		_, _, err := m.VNCClients(context.Background(), "vm-1")
		done <- err
	}()
	deadline := time.Now().Add(2 * time.Second)
	for atomic.LoadInt32(queries) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("query-vnc did not reach the stub")
		}
		time.Sleep(time.Millisecond)
	}
	m.InvalidateVNCClients("vm-1")
	close(release)
	if err := <-done; err != nil {
		t.Fatalf("in-flight query: %v", err)
	}

	// The discarded answer must not satisfy the next call: it queries again.
	if _, _, err := m.VNCClients(context.Background(), "vm-1"); err != nil {
		t.Fatalf("query after invalidation: %v", err)
	}
	if got := atomic.LoadInt32(queries); got != 2 {
		t.Fatalf("query-vnc requests after an invalidated in-flight query = %d, want 2", got)
	}
}
