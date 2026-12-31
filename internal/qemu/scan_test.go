package qemu

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"qemu-manager/internal/config"
	"qemu-manager/internal/qmerr"
)

// resetScanRoundState clears the package-level throttle state before a test
// and restores it afterwards so package seams stay usable for other tests.
func resetScanRoundState(t *testing.T) {
	t.Helper()
	clear := func() {
		scanStateMu.Lock()
		scanLastKick = time.Time{}
		scanInFlight = false
		scanStateMu.Unlock()
	}
	clear()
	t.Cleanup(clear)
}

// waitFor polls cond until it holds or the deadline passes.
func waitFor(t *testing.T, cond func() bool, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("condition not reached within timeout")
}

func scanInFlightLocked() bool {
	scanStateMu.Lock()
	defer scanStateMu.Unlock()
	return scanInFlight
}

func TestScanHostExpansion(t *testing.T) {
	ips, err := subnetHostIPs([]string{"192.168.1.0/24"})
	if err != nil {
		t.Fatalf("expand /24: %v", err)
	}
	if len(ips) != 254 {
		t.Fatalf("/24 must yield 254 hosts, got %d", len(ips))
	}
	if ips[0] != "192.168.1.1" || ips[len(ips)-1] != "192.168.1.254" {
		t.Fatalf("/24 range wrong: first=%s last=%s", ips[0], ips[len(ips)-1])
	}
	for _, ip := range []string{"192.168.1.0", "192.168.1.255"} {
		for _, got := range ips {
			if got == ip {
				t.Fatalf("network/broadcast address %s must be skipped", ip)
			}
		}
	}

	// /31 point-to-point keeps both addresses; /32 keeps the single one.
	p2p, err := subnetHostIPs([]string{"10.0.0.0/31"})
	if err != nil {
		t.Fatalf("expand /31: %v", err)
	}
	if len(p2p) != 2 || p2p[0] != "10.0.0.0" || p2p[1] != "10.0.0.1" {
		t.Fatalf("/31 must keep both addresses, got %v", p2p)
	}
	single, err := subnetHostIPs([]string{"10.0.0.7/32"})
	if err != nil {
		t.Fatalf("expand /32: %v", err)
	}
	if len(single) != 1 || single[0] != "10.0.0.7" {
		t.Fatalf("/32 must keep the one address, got %v", single)
	}

	// Overlapping/duplicate subnets dedupe; blank entries are skipped.
	dup, err := subnetHostIPs([]string{"10.0.0.0/30", "  10.0.0.2/30 ", ""})
	if err != nil {
		t.Fatalf("expand duplicates: %v", err)
	}
	if len(dup) != 2 || dup[0] != "10.0.0.1" || dup[1] != "10.0.0.2" {
		t.Fatalf("overlapping /30s must dedupe to 2 hosts, got %v", dup)
	}
}

func TestScanRejectsInvalidCIDR(t *testing.T) {
	for _, cidr := range []string{"not-a-cidr", "300.1.2.3/24", "fe80::/64"} {
		_, err := subnetHostIPs([]string{cidr})
		if err == nil {
			t.Fatalf("CIDR %q must be rejected", cidr)
		}
		if !qmerr.IsCode(err, qmerr.CodeInvalidArgument) {
			t.Fatalf("CIDR %q error must be invalid_argument, got %v", cidr, err)
		}
		if !strings.Contains(err.Error(), "网段") {
			t.Fatalf("CIDR %q error must be Chinese, got %q", cidr, err.Error())
		}
	}
}

func TestScanRejectsOversizedSubnet(t *testing.T) {
	_, err := subnetHostIPs([]string{"10.0.0.0/19"}) // 8190 hosts
	if err == nil {
		t.Fatal("/19 must be rejected")
	}
	if !strings.Contains(err.Error(), "上限") {
		t.Fatalf("/19 error must mention the cap, got %q", err.Error())
	}
	// /20 (4094 hosts) stays inside the cap and must be accepted.
	ips, err := subnetHostIPs([]string{"10.0.0.0/20"})
	if err != nil {
		t.Fatalf("/20 must be accepted: %v", err)
	}
	if len(ips) != 4094 {
		t.Fatalf("/20 must yield 4094 hosts, got %d", len(ips))
	}
}

func TestScanPingsHostsAndReadsARP(t *testing.T) {
	resetScanRoundState(t)
	origPing, origTable := scanPingIP, arpTableReader
	defer func() { scanPingIP, arpTableReader = origPing, origTable }()

	var mu sync.Mutex
	pinged := map[string]bool{}
	scanPingIP = func(ctx context.Context, ip string) error {
		mu.Lock()
		pinged[ip] = true
		mu.Unlock()
		return nil
	}
	// macOS `arp -an` shape: one usable row, one broadcast-MAC row that must
	// not count as a discovery.
	arpTableReader = func() string {
		return "? (192.168.1.9) at 0:c:29:4e:4e:f0 on en0 ifscope [ethernet]\n" +
			"? (192.168.1.1) at ff:ff:ff:ff:ff:ff on en0 ifscope [ethernet]\n"
	}

	hosts, err := ScanSubnets(context.Background(), []string{"192.168.1.0/28"})
	if err != nil {
		t.Fatalf("ScanSubnets: %v", err)
	}
	for _, edge := range []string{"192.168.1.0", "192.168.1.15"} {
		if pinged[edge] {
			t.Fatalf("network/broadcast address %s must not be pinged", edge)
		}
	}
	if len(pinged) != 14 {
		t.Fatalf("/28 must ping 14 hosts, got %d", len(pinged))
	}
	if len(hosts) != 1 {
		t.Fatalf("must discover exactly one host, got %v", hosts)
	}
	if hosts[0].IP != "192.168.1.9" || hosts[0].MAC != "00:0C:29:4E:4E:F0" {
		t.Fatalf("discovery mismatch: %+v", hosts[0])
	}
}

func TestScanConcurrencyCap(t *testing.T) {
	resetScanRoundState(t)
	origPing, origTable := scanPingIP, arpTableReader
	defer func() { scanPingIP, arpTableReader = origPing, origTable }()

	var mu sync.Mutex
	inFlight, maxInFlight := 0, 0
	scanPingIP = func(ctx context.Context, ip string) error {
		mu.Lock()
		inFlight++
		if inFlight > maxInFlight {
			maxInFlight = inFlight
		}
		mu.Unlock()
		time.Sleep(2 * time.Millisecond)
		mu.Lock()
		inFlight--
		mu.Unlock()
		return nil
	}
	arpTableReader = func() string { return "" }

	hosts, err := ScanSubnets(context.Background(), []string{"192.168.1.0/25"}) // 126 hosts
	if err != nil {
		t.Fatalf("ScanSubnets: %v", err)
	}
	if len(hosts) != 0 {
		t.Fatalf("empty ARP table must yield no hosts, got %v", hosts)
	}
	mu.Lock()
	defer mu.Unlock()
	if maxInFlight > scanConcurrency {
		t.Fatalf("concurrency %d exceeded the %d cap", maxInFlight, scanConcurrency)
	}
}

func TestScanKickThrottle(t *testing.T) {
	resetScanRoundState(t)
	origClock, origPing, origTable := scanClock, scanPingIP, arpTableReader
	defer func() { scanClock, scanPingIP, arpTableReader = origClock, origPing, origTable }()

	now := time.Unix(1_000_000, 0)
	scanClock = func() time.Time { return now }

	// The ping seam blocks until released so the first round stays in flight.
	release := make(chan struct{})
	scanPingIP = func(ctx context.Context, ip string) error {
		<-release
		return nil
	}
	arpTableReader = func() string { return "" }

	if !kickSubnetScan([]string{"192.168.1.0/24"}) {
		t.Fatal("first kick must start a round")
	}
	waitFor(t, scanInFlightLocked, 2*time.Second)

	// While a round is in flight no second round may start, even past the
	// throttle window.
	now = now.Add(20 * time.Second)
	if kickSubnetScan([]string{"192.168.1.0/24"}) {
		t.Fatal("kick during an in-flight round must be refused")
	}

	close(release)
	waitFor(t, func() bool { return !scanInFlightLocked() }, 2*time.Second)

	// Past the interval a new round is allowed; an immediate third kick is
	// throttled again.
	if !kickSubnetScan([]string{"192.168.1.0/24"}) {
		t.Fatal("kick after the throttle window must start a round")
	}
	if kickSubnetScan([]string{"192.168.1.0/24"}) {
		t.Fatal("immediate second kick must be throttled")
	}
	// Let the second round finish before the deferred seam restore; otherwise
	// its ping goroutines can read scanPingIP while the test writes it back.
	waitFor(t, func() bool { return !scanInFlightLocked() }, 2*time.Second)
}

func TestScanKickSkipsEmptyCIDRs(t *testing.T) {
	resetScanRoundState(t)
	if kickSubnetScan(nil) {
		t.Fatal("empty CIDR list must never start a round")
	}
	if kickSubnetScan([]string{"  "}) {
		t.Fatal("blank-only CIDR list must never start a round")
	}
}

func TestScanRecheckManagerHook(t *testing.T) {
	origKick, origLookup, origTable := scanKick, arpLookup, arpTableReader
	defer func() { scanKick, arpLookup, arpTableReader = origKick, origLookup, origTable }()

	kicks := 0
	scanKick = func(cidrs []string) bool {
		kicks++
		return true
	}
	// The first ARP lookup misses (broadcast sweep found nothing); the table
	// read after the scan kick finds the guest.
	arpLookup = func(mac string) string { return "" }
	arpTableReader = func() string {
		return "? (192.168.1.9) at 0:c:29:4e:4e:f0 on en0 ifscope [ethernet]\n"
	}

	m := NewManager(config.Config{}, nil)
	defer m.Shutdown()

	m.SetScanConfig(true, []string{"192.168.1.0/24"})
	ips, state := m.queryGuestIPState("vm-scan", "", nil, time.Now().Add(-2*time.Minute), "0:c:29:4e:4e:f0")
	if len(ips) != 1 || ips[0] != "192.168.1.9" {
		t.Fatalf("scan recheck must answer the guest IP, got %v", ips)
	}
	if state != IPStateARP {
		t.Fatalf("state must be %s, got %s", IPStateARP, state)
	}
	if kicks != 1 {
		t.Fatalf("exactly one scan kick expected, got %d", kicks)
	}

	// Disabled scanning must behave exactly like before: no kick, empty ARP
	// answer falls through to no_channel.
	m.SetScanConfig(false, nil)
	ips, state = m.queryGuestIPState("vm-scan", "", nil, time.Now().Add(-2*time.Minute), "0:c:29:4e:4e:f0")
	if ips != nil {
		t.Fatalf("disabled scan must not answer, got %v", ips)
	}
	if state != IPStateNoChannel {
		t.Fatalf("disabled scan must keep the old no_channel result, got %s", state)
	}
	if kicks != 1 {
		t.Fatalf("disabled scan must not kick, total kicks %d", kicks)
	}
}
