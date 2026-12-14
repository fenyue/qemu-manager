package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"qemu-manager/internal/app"
	"qemu-manager/internal/qemu"
)

// fetchListConnections runs one GET /api/vms through the handler.
func fetchListConnections(t *testing.T, s *Server) *app.ConnectionsInfo {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/api/vms", nil)
	rec := httptest.NewRecorder()
	s.handleList(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("list status = %d: %s", rec.Code, rec.Body.String())
	}
	var resp listResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	if len(resp.VMs) != 1 {
		t.Fatalf("vms = %d, want 1", len(resp.VMs))
	}
	if resp.VMs[0].Connections == nil {
		t.Fatal("connections missing from list item")
	}
	return resp.VMs[0].Connections
}

func decodeListConnections(t *testing.T, backend Backend, ports []int) *app.ConnectionsInfo {
	t.Helper()
	endpoints := make([]vncEndpoint, 0, len(ports))
	for _, port := range ports {
		endpoints = append(endpoints, newVNCEndpoint("127.0.0.1", port))
	}
	return decodeListConnectionsEndpoints(t, backend, endpoints)
}

func decodeListConnectionsEndpoints(t *testing.T, backend Backend, endpoints []vncEndpoint) *app.ConnectionsInfo {
	t.Helper()
	s := New(Options{Backend: backend, Addr: "127.0.0.1:8787"})
	for _, endpoint := range endpoints {
		s.addVNCConnection("vm-1", endpoint)
	}
	return fetchListConnections(t, s)
}

func TestVNCConnectionRegistry(t *testing.T) {
	s := New(Options{Backend: &fakeBackend{}})

	endpoints := []vncEndpoint{
		newVNCEndpoint("127.0.0.1", 41001),
		newVNCEndpoint("127.0.0.1", 41002),
	}
	var wg sync.WaitGroup
	for _, endpoint := range endpoints {
		wg.Add(1)
		go func(endpoint vncEndpoint) {
			defer wg.Done()
			s.addVNCConnection("vm-1", endpoint)
		}(endpoint)
	}
	wg.Wait()
	if got := s.vncConnectionCount("vm-1"); got != 2 {
		t.Fatalf("count after two consoles = %d, want 2", got)
	}
	if got := s.vncConnectionEndpoints("vm-1"); len(got) != 2 {
		t.Fatalf("matchable endpoints = %v, want both consoles", got)
	}

	s.removeVNCConnection("vm-1", endpoints[0])
	if got := s.vncConnectionCount("vm-1"); got != 1 {
		t.Fatalf("count after one close = %d, want 1", got)
	}
	s.removeVNCConnection("vm-1", endpoints[1])
	if got := s.vncConnectionCount("vm-1"); got != 0 {
		t.Fatalf("count after both closed = %d, want 0", got)
	}
	// Both endpoints stay matchable for the tombstone window so a cached QMP
	// snapshot listing them is not mistaken for remote clients.
	if got := s.vncConnectionEndpoints("vm-1"); len(got) != 2 {
		t.Fatalf("matchable endpoints right after close = %v, want both tombstones", got)
	}
	// An extra removal (double-exit bug) must not drive the counter negative.
	s.removeVNCConnection("vm-1", endpoints[1])
	if got := s.vncConnectionCount("vm-1"); got != 0 {
		t.Fatalf("count after extra removal = %d, want 0", got)
	}
	// Expired tombstones disappear.
	now := time.Now()
	s.vncMu.Lock()
	for endpoint, state := range s.vncConns["vm-1"] {
		state.closedAt = now.Add(-vncConnectionTTL - time.Second)
		s.vncConns["vm-1"][endpoint] = state
	}
	s.vncMu.Unlock()
	if got := s.vncConnectionEndpoints("vm-1"); len(got) != 0 {
		t.Fatalf("matchable endpoints after expiry = %v, want none", got)
	}
}

// TestVNCConnectionRegistryMappedIPv4Address checks both sides of the address
// comparison: a console registered under the IPv4-mapped form must match QEMU's
// plain IPv4 host and vice versa.
func TestVNCConnectionRegistryMappedIPv4Address(t *testing.T) {
	s := New(Options{Backend: &fakeBackend{}})
	s.addVNCConnection("vm-1", newVNCEndpoint("::ffff:127.0.0.1", 41001))
	endpoints := s.vncConnectionEndpoints("vm-1")
	if _, ok := endpoints[newVNCEndpoint("127.0.0.1", 41001)]; !ok {
		t.Fatalf("mapped endpoint not matchable as plain IPv4: %v", endpoints)
	}
}

func TestListConnectionsMerge(t *testing.T) {
	cases := []struct {
		name      string
		state     string
		clients   []qemu.VNCClient
		known     bool
		qmpErr    error
		ports     []int
		wantNoVNC int
		wantVNC   int
		wantKnown bool
		wantCalls int
	}{
		{
			name: "two web consoles matched", state: "running", known: true,
			clients:   []qemu.VNCClient{{Host: "127.0.0.1", Service: "41001"}, {Host: "127.0.0.1", Service: "41002"}},
			ports:     []int{41001, 41002},
			wantNoVNC: 2, wantVNC: 0, wantKnown: true, wantCalls: 1,
		},
		{
			name: "web and remote split", state: "running", known: true,
			clients:   []qemu.VNCClient{{Host: "127.0.0.1", Service: "41001"}, {Host: "127.0.0.1", Service: "41002"}, {Host: "192.168.1.51", Service: "59001"}},
			ports:     []int{41001},
			wantNoVNC: 1, wantVNC: 2, wantKnown: true, wantCalls: 1,
		},
		{
			name: "same port from another address is remote", state: "running", known: true,
			clients:   []qemu.VNCClient{{Host: "192.168.1.51", Service: "41001"}},
			ports:     []int{41001},
			wantNoVNC: 0, wantVNC: 1, wantKnown: true, wantCalls: 1,
		},
		{
			name: "ipv4 mapped client matches loopback console", state: "running", known: true,
			clients:   []qemu.VNCClient{{Host: "::ffff:127.0.0.1", Service: "41001"}},
			ports:     []int{41001},
			wantNoVNC: 1, wantVNC: 0, wantKnown: true, wantCalls: 1,
		},
		{
			name: "registered port absent from the snapshot is not subtracted", state: "running", known: true,
			clients:   []qemu.VNCClient{{Host: "127.0.0.1", Service: "59001"}},
			ports:     []int{41001},
			wantNoVNC: 0, wantVNC: 1, wantKnown: true, wantCalls: 1,
		},
		{
			name: "no clients", state: "running", known: true,
			ports:     []int{41001},
			wantNoVNC: 0, wantVNC: 0, wantKnown: true, wantCalls: 1,
		},
		{
			name: "query failed", state: "running", known: false, qmpErr: errors.New("qmp timeout"),
			ports:     []int{41001},
			wantNoVNC: 1, wantVNC: 0, wantKnown: false, wantCalls: 1,
		},
		{
			name: "stopped", state: "stopped", known: true,
			ports:     []int{41001},
			wantNoVNC: 0, wantVNC: 0, wantKnown: true, wantCalls: 0,
		},
		{
			name: "external", state: "external", known: true,
			ports:     nil,
			wantNoVNC: 0, wantVNC: 0, wantKnown: false, wantCalls: 0,
		},
		{
			// External QEMU has no QMP, but the manager still knows its own
			// proxied console. The remote-desktop side stays unknown.
			name: "external with web console", state: "external", known: true,
			ports:     []int{41001},
			wantNoVNC: 1, wantVNC: 0, wantKnown: false, wantCalls: 0,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			backend := &fakeBackend{
				listFn: func(context.Context) ([]app.VMView, error) {
					return []app.VMView{{ID: "vm-1", State: tc.state}}, nil
				},
				vncClientsFn: func(context.Context, string) ([]qemu.VNCClient, bool, error) {
					calls++
					return tc.clients, tc.known, tc.qmpErr
				},
			}
			conns := decodeListConnections(t, backend, tc.ports)
			if conns.NoVNC != tc.wantNoVNC {
				t.Fatalf("novnc = %d, want %d", conns.NoVNC, tc.wantNoVNC)
			}
			if conns.VNC != tc.wantVNC {
				t.Fatalf("vnc = %d, want %d", conns.VNC, tc.wantVNC)
			}
			if conns.Known != tc.wantKnown {
				t.Fatalf("known = %v, want %v", conns.Known, tc.wantKnown)
			}
			if calls != tc.wantCalls {
				t.Fatalf("VNCClients calls = %d, want %d", calls, tc.wantCalls)
			}
		})
	}
}

// TestListConnectionsClosedConsoleStaleSnapshot reproduces the F3 race: the
// browser tab has closed (the registry no longer counts a live console) but a
// cached QMP snapshot still lists its source port. That client must stay
// attributed to the web console instead of being reported as a remote client.
func TestListConnectionsClosedConsoleStaleSnapshot(t *testing.T) {
	backend := &fakeBackend{
		listFn: func(context.Context) ([]app.VMView, error) {
			return []app.VMView{{ID: "vm-1", State: "running"}}, nil
		},
		vncClientsFn: func(context.Context, string) ([]qemu.VNCClient, bool, error) {
			return []qemu.VNCClient{{Host: "127.0.0.1", Service: "41001"}}, true, nil
		},
	}
	s := New(Options{Backend: backend, Addr: "127.0.0.1:8787"})
	s.addVNCConnection("vm-1", newVNCEndpoint("127.0.0.1", 41001))
	s.removeVNCConnection("vm-1", newVNCEndpoint("127.0.0.1", 41001))

	conns := fetchListConnections(t, s)
	if conns.NoVNC != 1 || conns.VNC != 0 || !conns.Known {
		t.Fatalf("stale snapshot after close = %+v, want novnc=1 vnc=0 known=true", conns)
	}
}

// TestListConnectionsExpiredTombstoneIsRemote checks the shortened tombstone:
// once it expires, a client still listed by QEMU at the same endpoint is a
// remote desktop client again, not a web console.
func TestListConnectionsExpiredTombstoneIsRemote(t *testing.T) {
	backend := &fakeBackend{
		listFn: func(context.Context) ([]app.VMView, error) {
			return []app.VMView{{ID: "vm-1", State: "running"}}, nil
		},
		vncClientsFn: func(context.Context, string) ([]qemu.VNCClient, bool, error) {
			return []qemu.VNCClient{{Host: "127.0.0.1", Service: "41001"}}, true, nil
		},
	}
	s := New(Options{Backend: backend, Addr: "127.0.0.1:8787"})
	endpoint := newVNCEndpoint("127.0.0.1", 41001)
	s.addVNCConnection("vm-1", endpoint)
	s.removeVNCConnection("vm-1", endpoint)

	s.vncMu.Lock()
	for key, state := range s.vncConns["vm-1"] {
		state.closedAt = time.Now().Add(-vncConnectionTTL - time.Second)
		s.vncConns["vm-1"][key] = state
	}
	s.vncMu.Unlock()

	conns := fetchListConnections(t, s)
	if conns.NoVNC != 0 || conns.VNC != 1 || !conns.Known {
		t.Fatalf("expired tombstone = %+v, want novnc=0 vnc=1 known=true", conns)
	}
}
