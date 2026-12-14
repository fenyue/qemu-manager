package qemu

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"qemu-manager/internal/config"
)

// startBlockstatsQMPStub runs a minimal QMP peer that answers the handshake and
// returns response for query-blockstats. It mirrors the fake QMP peers in
// qmp_vnc_test.go.
func startBlockstatsQMPStub(t *testing.T, response string) string {
	t.Helper()
	// QMP is line-oriented; the test response may be formatted for readability.
	var compact bytes.Buffer
	if err := json.Compact(&compact, []byte(response)); err != nil {
		t.Fatalf("compact response: %v", err)
	}
	dir, err := os.MkdirTemp("/tmp", "qmb-")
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
			switch req.Execute {
			case "qmp_capabilities":
				fmt.Fprintf(conn, `{"return":{},"id":%d}`+"\n", req.ID)
			case "query-blockstats":
				fmt.Fprintf(conn, `{"return":%s,"id":%d}`+"\n", compact.String(), req.ID)
			default:
				fmt.Fprintf(conn, `{"return":{},"id":%d}`+"\n", req.ID)
			}
		}
	}()
	return sock
}

func TestQueryBlockstatsTopLevelOnly(t *testing.T) {
	const response = `[
		{"device":"drive0","node-name":"#block1","stats":{"rd_bytes":1000,"wr_bytes":2000},
		 "parent":{"node-name":"file0","stats":{"rd_bytes":9000,"wr_bytes":9000}}},
		{"device":"cd0","stats":{"rd_bytes":10,"wr_bytes":20}},
		{"device":"pflash0","stats":{"rd_bytes":500,"wr_bytes":600}},
		{"device":"drive1","stats":{"rd_bytes":30,"wr_bytes":40}}
	]`
	sock := startBlockstatsQMPStub(t, response)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	client, err := Dial(ctx, sock, 2*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })

	entries, err := client.QueryBlockstats(ctx)
	if err != nil {
		t.Fatalf("query-blockstats: %v", err)
	}
	if len(entries) != 4 {
		t.Fatalf("entries = %d, want 4 top-level entries", len(entries))
	}
	read, write := sumDriveBytes(entries)
	if read != 1030 || write != 2040 {
		t.Fatalf("drive bytes = (%d, %d), want (1030, 2040); cd0/pflash/parent must be excluded", read, write)
	}
}

func TestIsDriveDevice(t *testing.T) {
	cases := map[string]bool{
		"drive0":  true,
		"drive12": true,
		"drive":   false,
		"driveX":  false,
		"cd0":     false,
		"pflash0": false,
		"":        false,
	}
	for device, want := range cases {
		if got := isDriveDevice(device); got != want {
			t.Fatalf("isDriveDevice(%q) = %v, want %v", device, got, want)
		}
	}
}

func TestCPUPercent(t *testing.T) {
	cases := []struct {
		name    string
		prev    time.Duration
		cur     time.Duration
		elapsed time.Duration
		want    float64
		ok      bool
	}{
		{"two samples", 10 * time.Second, 11 * time.Second, 2 * time.Second, 50, true},
		{"no cpu used", 10 * time.Second, 10 * time.Second, 2 * time.Second, 0, true},
		{"clock rollback", 10 * time.Second, 9 * time.Second, 2 * time.Second, 0, false},
		{"zero elapsed", 1 * time.Second, 2 * time.Second, 0, 0, false},
		{"negative elapsed", 1 * time.Second, 2 * time.Second, -time.Second, 0, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := cpuPercent(tc.prev, tc.cur, tc.elapsed)
			if ok != tc.ok {
				t.Fatalf("ok = %v, want %v", ok, tc.ok)
			}
			if ok && got != tc.want {
				t.Fatalf("percent = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestDiskRates(t *testing.T) {
	cases := []struct {
		name         string
		prevR, prevW int64
		curR, curW   int64
		elapsed      time.Duration
		wantR        float64
		wantW        float64
		ok           bool
	}{
		{"two samples", 1000, 2000, 3000, 5000, 2 * time.Second, 1000, 1500, true},
		{"no io", 1000, 2000, 1000, 2000, 2 * time.Second, 0, 0, true},
		{"read rolled back", 1000, 2000, 900, 3000, 2 * time.Second, 0, 0, false},
		{"write rolled back", 1000, 2000, 3000, 1900, 2 * time.Second, 0, 0, false},
		{"zero elapsed", 0, 0, 100, 100, 0, 0, 0, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			read, write, ok := diskRates(tc.prevR, tc.prevW, tc.curR, tc.curW, tc.elapsed)
			if ok != tc.ok {
				t.Fatalf("ok = %v, want %v", ok, tc.ok)
			}
			if ok && (read != tc.wantR || write != tc.wantW) {
				t.Fatalf("rates = (%v, %v), want (%v, %v)", read, write, tc.wantR, tc.wantW)
			}
		})
	}
}

func TestSamplerNeedsTwoSamples(t *testing.T) {
	s := newMetricsSampler("/bin/ps")
	now := time.Unix(1_700_000_000, 0)
	s.now = func() time.Time { return now }
	totals := []time.Duration{10 * time.Second, 11 * time.Second}
	call := 0
	s.cpuTime = func(context.Context, string, int) (time.Duration, error) {
		total := totals[call]
		call++
		return total, nil
	}
	target := []metricTarget{{ID: "vm-1", PID: 42}}

	s.sample(target)
	if got := s.snapshot("vm-1"); got.CPUKnown {
		t.Fatalf("first sample must be unknown, got %+v", got)
	}
	if got := s.snapshot("vm-1"); got.DiskKnown {
		t.Fatalf("missing QMP channel must keep disk unknown, got %+v", got)
	}

	now = now.Add(2 * time.Second)
	s.sample(target)
	got := s.snapshot("vm-1")
	if !got.CPUKnown || got.CPUPct != 50 {
		t.Fatalf("second sample = %+v, want 50%%", got)
	}
	if got.SampledAt.IsZero() {
		t.Fatal("sampled_at must be set")
	}
}

func TestSamplerRejectsNegativeDelta(t *testing.T) {
	s := newMetricsSampler("/bin/ps")
	now := time.Unix(1_700_000_000, 0)
	s.now = func() time.Time { return now }
	totals := []time.Duration{11 * time.Second, 10 * time.Second}
	call := 0
	s.cpuTime = func(context.Context, string, int) (time.Duration, error) {
		total := totals[call]
		call++
		return total, nil
	}
	target := []metricTarget{{ID: "vm-1", PID: 42}}
	s.sample(target)
	now = now.Add(2 * time.Second)
	s.sample(target)
	got := s.snapshot("vm-1")
	if got.CPUKnown {
		t.Fatalf("clock rollback must be unknown, got %+v", got)
	}
	if got.CPUPct < 0 {
		t.Fatalf("negative CPU percent leaked: %v", got.CPUPct)
	}
}

func blockStats(device string, read, write int64) BlockStats {
	var entry BlockStats
	entry.Device = device
	entry.Stats.RdBytes = read
	entry.Stats.WrBytes = write
	return entry
}

func TestSamplerDiskRatesFromBlockstats(t *testing.T) {
	s := newMetricsSampler("")
	now := time.Unix(1_700_000_000, 0)
	s.now = func() time.Time { return now }
	responses := [][]BlockStats{
		{blockStats("drive0", 1000, 2000), blockStats("cd0", 100, 100)},
		{blockStats("drive0", 3000, 5000), blockStats("cd0", 999, 999), blockStats("pflash0", 999, 999)},
	}
	call := 0
	s.blockstats = func(context.Context, *Client) ([]BlockStats, error) {
		out := responses[call]
		call++
		return out, nil
	}
	target := []metricTarget{{ID: "vm-1", PID: 42, QMP: &Client{}}}
	s.sample(target)
	if got := s.snapshot("vm-1"); got.DiskKnown {
		t.Fatalf("first disk sample must be unknown, got %+v", got)
	}
	now = now.Add(2 * time.Second)
	s.sample(target)
	got := s.snapshot("vm-1")
	if !got.DiskKnown {
		t.Fatalf("disk must be known after two samples, got %+v", got)
	}
	if got.DiskReadBPS != 1000 || got.DiskWriteBPS != 1500 {
		t.Fatalf("disk rates = (%v, %v), want (1000, 1500)", got.DiskReadBPS, got.DiskWriteBPS)
	}
}

func TestSamplerFailureMarksUnknown(t *testing.T) {
	s := newMetricsSampler("/bin/ps")
	now := time.Unix(1_700_000_000, 0)
	s.now = func() time.Time { return now }
	calls := 0
	s.cpuTime = func(context.Context, string, int) (time.Duration, error) {
		calls++
		if calls == 1 {
			return 10 * time.Second, nil
		}
		return 0, fmt.Errorf("进程已退出")
	}
	s.blockstats = func(context.Context, *Client) ([]BlockStats, error) {
		return nil, fmt.Errorf("QMP 读失败")
	}
	target := []metricTarget{{ID: "vm-1", PID: 42, QMP: &Client{}}}
	s.sample(target)
	now = now.Add(2 * time.Second)
	s.sample(target)
	got := s.snapshot("vm-1")
	if got.CPUKnown || got.DiskKnown {
		t.Fatalf("failed samples must be unknown, got %+v", got)
	}
}

func TestSamplerStaleAndForget(t *testing.T) {
	s := newMetricsSampler("/bin/ps")
	now := time.Unix(1_700_000_000, 0)
	s.now = func() time.Time { return now }
	totals := []time.Duration{10 * time.Second, 12 * time.Second}
	call := 0
	s.cpuTime = func(context.Context, string, int) (time.Duration, error) {
		total := totals[call]
		call++
		return total, nil
	}
	target := []metricTarget{{ID: "vm-1", PID: 42}}
	s.sample(target)
	now = now.Add(2 * time.Second)
	s.sample(target)
	if got := s.snapshot("vm-1"); !got.CPUKnown {
		t.Fatalf("expected fresh stats, got %+v", got)
	}

	now = now.Add(metricsStaleAfter + time.Second)
	if got := s.snapshot("vm-1"); got.CPUKnown {
		t.Fatalf("stale sample must be unknown, got %+v", got)
	}

	s.forget("vm-1")
	now = time.Unix(1_700_000_000, 0)
	if got := s.snapshot("vm-1"); got.CPUKnown {
		t.Fatalf("forget must drop the record, got %+v", got)
	}
}

func TestUniqueHolderPID(t *testing.T) {
	cases := []struct {
		name    string
		holders map[string][]Holder
		want    int
		ok      bool
	}{
		{"one holder", map[string][]Holder{"a": {{PID: 7}}}, 7, true},
		{"same pid on two paths", map[string][]Holder{"a": {{PID: 7}}, "b": {{PID: 7}}}, 7, true},
		{"two pids", map[string][]Holder{"a": {{PID: 7}}, "b": {{PID: 8}}}, 0, false},
		{"zero pid", map[string][]Holder{"a": {{PID: 0}}}, 0, false},
		{"empty", nil, 0, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := uniqueHolderPID(tc.holders)
			if ok != tc.ok || got != tc.want {
				t.Fatalf("uniqueHolderPID = (%d, %v), want (%d, %v)", got, ok, tc.want, tc.ok)
			}
		})
	}
}

func TestManagerFinishStopForgetsMetrics(t *testing.T) {
	m := NewManager(config.Config{StateDir: t.TempDir()}, nil)
	defer m.Shutdown()

	m.metrics.mu.Lock()
	m.metrics.states["vm-1"] = &vmMetricState{
		pid: 42, cpuPct: 12.5, cpuAt: time.Now(), cpuValid: true,
	}
	m.metrics.mu.Unlock()

	if err := m.finishStop("vm-1", nil); err != nil {
		t.Fatalf("finishStop: %v", err)
	}
	if got := m.metrics.snapshot("vm-1"); got.CPUKnown {
		t.Fatalf("stats survived stop: %+v", got)
	}
}

func TestManagerRuntimeCarriesStats(t *testing.T) {
	m := NewManager(config.Config{StateDir: t.TempDir()}, nil)
	defer m.Shutdown()

	m.metrics.mu.Lock()
	m.metrics.states["vm-1"] = &vmMetricState{
		pid: 42, cpuPct: 37.5, cpuAt: time.Now(), cpuValid: true,
		diskReadBPS: 2048, diskWriteBPS: 4096, diskAt: time.Now(), diskValid: true,
	}
	m.metrics.mu.Unlock()

	view := m.Runtime("vm-1")
	if !view.Stats.CPUKnown || view.Stats.CPUPct != 37.5 {
		t.Fatalf("cpu stats = %+v", view.Stats)
	}
	if !view.Stats.DiskKnown || view.Stats.DiskReadBPS != 2048 || view.Stats.DiskWriteBPS != 4096 {
		t.Fatalf("disk stats = %+v", view.Stats)
	}
}
