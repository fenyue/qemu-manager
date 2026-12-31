package qemu

import (
	"errors"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestLookupARP(t *testing.T) {
	const target = "00:0C:29:4E:4E:F0"
	macOSSample := "? (192.168.1.90) at 0:c:29:4e:4e:f0 on en0 ifscope [ethernet]\n"
	linuxTable := "IP address       HW type     Flags       HW address            Mask     Device\n" +
		"192.168.1.90     0x1         0x2         0:c:29:4e:4e:f0     *        en0\n"
	cases := []struct {
		name string
		text string
		mac  string
		want string
	}{
		{"macos real row with zero padding", macOSSample, target, "192.168.1.90"},
		{"macos lowercase target", macOSSample, "0:c:29:4e:4e:f0", "192.168.1.90"},
		{"linux proc row", linuxTable, target, "192.168.1.90"},
		{"mismatched mac", macOSSample, "52:54:00:AA:BB:CC", ""},
		{"incomplete entry", "? (192.168.1.91) at (incomplete) on en0 ifscope [ethernet]\n", target, ""},
		{"all-zero mac", "? (192.168.1.92) at 0:0:0:0:0:0 on en0 ifscope [ethernet]\n", "00:00:00:00:00:00", ""},
		{"all-ff mac", "? (192.168.1.93) at ff:ff:ff:ff:ff:ff on en0 ifscope [ethernet]\n", "FF:FF:FF:FF:FF:FF", ""},
		{"multicast mac", "? (192.168.1.94) at 1:0:5e:0:0:1 on en0 ifscope [ethernet]\n", "01:00:5E:00:00:01", ""},
		{"ipv6 row ignored", "? (fe80::1%en0) at 0:c:29:4e:4e:f0 on en0 ifscope [ethernet]\n", target, ""},
		{"invalid target mac", macOSSample, "not-a-mac", ""},
		{"empty table", "", target, ""},
		{"picks matching row", macOSSample + "? (192.168.1.50) at 52:54:0:aa:bb:cc on en0 ifscope [ethernet]\n", "52:54:00:AA:BB:CC", "192.168.1.50"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := parseARPTable(tc.text, tc.mac); got != tc.want {
				t.Fatalf("parseARPTable(%q, %q) = %q, want %q", tc.text, tc.mac, got, tc.want)
			}
		})
	}
}

func TestLookupARPByMACEmpty(t *testing.T) {
	if got := lookupARPByMAC(""); got != "" {
		t.Fatalf("lookupARPByMAC(\"\") = %q, want empty", got)
	}
	if got := lookupARPByMAC("not-a-mac"); got != "" {
		t.Fatalf("lookupARPByMAC(invalid) = %q, want empty", got)
	}
	// Only darwin/linux have an ARP table source wired up; every other platform
	// must return empty without touching the system.
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		if got := lookupARPByMAC("00:0C:29:4E:4E:F0"); got != "" {
			t.Fatalf("lookupARPByMAC on %s = %q, want empty", runtime.GOOS, got)
		}
	}
}

// resetARPSweepState clears the throttle timestamp so each test starts cold.
func resetARPSweepState() {
	arpSweepMu.Lock()
	arpLastSweep = time.Time{}
	arpSweepMu.Unlock()
}

func TestLookupARPWithSweep(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skipf("active ARP sweep only runs on darwin/linux, got %s", runtime.GOOS)
	}
	origReader := arpTableReader
	origPing := arpPing
	t.Cleanup(func() {
		arpTableReader = origReader
		arpPing = origPing
		resetARPSweepState()
	})

	const target = "A6:CF:8C:59:95:CB"
	hitRow := "? (192.168.1.87) at a6:cf:8c:59:95:cb on en0 ifscope [ethernet]\n"

	t.Run("miss triggers one ping then hits", func(t *testing.T) {
		resetARPSweepState()
		var table atomic.Value
		table.Store("")
		var pings atomic.Int64
		arpTableReader = func() string { return table.Load().(string) }
		arpPing = func() error {
			pings.Add(1)
			table.Store(hitRow)
			return nil
		}
		if got := lookupARPByMACWithSweep(target); got != "192.168.1.87" {
			t.Fatalf("sweep lookup = %q, want 192.168.1.87", got)
		}
		if got := pings.Load(); got != 1 {
			t.Fatalf("ping calls = %d, want 1", got)
		}
	})

	t.Run("hit does not ping", func(t *testing.T) {
		resetARPSweepState()
		var pings atomic.Int64
		arpTableReader = func() string { return hitRow }
		arpPing = func() error {
			pings.Add(1)
			return nil
		}
		if got := lookupARPByMACWithSweep(target); got != "192.168.1.87" {
			t.Fatalf("direct hit = %q, want 192.168.1.87", got)
		}
		if got := pings.Load(); got != 0 {
			t.Fatalf("hit must not ping, got %d calls", got)
		}
	})

	t.Run("throttled within window", func(t *testing.T) {
		resetARPSweepState()
		var table atomic.Value
		table.Store("")
		var pings atomic.Int64
		arpTableReader = func() string { return table.Load().(string) }
		arpPing = func() error {
			pings.Add(1)
			return nil
		}
		if got := lookupARPByMACWithSweep(target); got != "" {
			t.Fatalf("first sweep = %q, want empty", got)
		}
		// Second call inside the 10 s window must re-read the table without
		// sending another ping.
		table.Store(hitRow)
		if got := lookupARPByMACWithSweep(target); got != "192.168.1.87" {
			t.Fatalf("second lookup = %q, want 192.168.1.87", got)
		}
		if got := pings.Load(); got != 1 {
			t.Fatalf("throttled ping calls = %d, want 1", got)
		}
	})

	t.Run("ping failure still returns empty", func(t *testing.T) {
		resetARPSweepState()
		var pings atomic.Int64
		arpTableReader = func() string { return "" }
		arpPing = func() error {
			pings.Add(1)
			return errors.New("ping: operation not permitted")
		}
		if got := lookupARPByMACWithSweep(target); got != "" {
			t.Fatalf("failed ping lookup = %q, want empty", got)
		}
		if got := pings.Load(); got != 1 {
			t.Fatalf("ping calls = %d, want 1", got)
		}
	})

	t.Run("concurrent callers send one ping", func(t *testing.T) {
		resetARPSweepState()
		var table atomic.Value
		table.Store("")
		var pings atomic.Int64
		arpTableReader = func() string { return table.Load().(string) }
		arpPing = func() error {
			pings.Add(1)
			time.Sleep(20 * time.Millisecond)
			table.Store(hitRow)
			return nil
		}
		var wg sync.WaitGroup
		results := make([]string, 5)
		for i := range results {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				results[i] = lookupARPByMACWithSweep(target)
			}(i)
		}
		wg.Wait()
		for i, got := range results {
			if got != "192.168.1.87" {
				t.Fatalf("concurrent lookup %d = %q, want 192.168.1.87", i, got)
			}
		}
		if got := pings.Load(); got != 1 {
			t.Fatalf("concurrent ping calls = %d, want 1", got)
		}
	})
}
