// Subnet scanning for the settings page: when the stored ARP lookup misses a
// bridged guest's MAC, one throttled background round pings every host
// address of the configured CIDRs (bounded concurrency, network/broadcast
// skipped) and lets the answers land in the host ARP table. The caller then
// re-reads the table; results surface on the following refresh round.
package qemu

import (
	"context"
	"encoding/binary"
	"fmt"
	"log/slog"
	"net"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"time"

	"qemu-manager/internal/qmerr"
)

const (
	// scanConcurrency caps one round's in-flight pings; more turns a scan
	// into a small ping storm against the LAN.
	scanConcurrency = 32
	// scanPingTimeout is one host's ping budget (aligned with -W 1).
	scanPingTimeout = time.Second
	// scanInterval throttles rounds, mirroring the 10 s ARP sweep semantics.
	scanInterval = 10 * time.Second
	// scanRoundTimeout bounds one round. When it fires no further pings are
	// launched, but the ARP entries already earned stay usable and the next
	// throttled round covers the rest.
	scanRoundTimeout = 120 * time.Second
	// maxScanHostsPerCIDR mirrors the settings-page per-subnet cap; it is
	// re-checked here so ScanSubnets stays safe for any caller.
	maxScanHostsPerCIDR = 4096
)

// ScanHost is one LAN host discovered in the host ARP table.
type ScanHost struct {
	IP  string
	MAC string // normalized upper-case colon form
}

// Scan round state. scanStateMu guards the throttle and the in-flight flag;
// clock/ping are test seams.
var (
	scanStateMu  sync.Mutex
	scanLastKick time.Time
	scanInFlight bool
	scanClock    = time.Now
	scanPingIP   = pingHostOnce
)

// ScanSubnets runs one scan round over cidrs: it pings every host address
// (network/broadcast skipped, concurrency capped) and then returns the MAC→IP
// pairs found in the host ARP table. Invalid CIDRs and oversized subnets are
// errors; individual ping failures are deliberately ignored — only the ARP
// table afterwards matters.
func ScanSubnets(ctx context.Context, cidrs []string) ([]ScanHost, error) {
	targets, err := subnetHostIPs(cidrs)
	if err != nil {
		return nil, err
	}
	sem := make(chan struct{}, scanConcurrency)
	var wg sync.WaitGroup
	for _, ip := range targets {
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
		}
		if ctx.Err() != nil {
			break
		}
		wg.Add(1)
		go func(ip string) {
			defer wg.Done()
			defer func() { <-sem }()
			// The exit status is irrelevant: the ping only exists to provoke
			// an ARP entry for the target.
			_ = scanPingIP(ctx, ip)
		}(ip)
	}
	wg.Wait()
	hosts := parseARPHosts(arpTableReader())
	return hosts, ctx.Err()
}

// subnetHostIPs expands cidrs into the ping target list: IPv4 only, network
// and broadcast addresses skipped (/31 point-to-point and /32 keep all their
// addresses), duplicates from overlapping subnets removed.
func subnetHostIPs(cidrs []string) ([]string, error) {
	seen := make(map[string]struct{})
	var out []string
	for _, raw := range cidrs {
		s := strings.TrimSpace(raw)
		if s == "" {
			continue
		}
		ip, ipnet, err := net.ParseCIDR(s)
		if err != nil {
			return nil, qmerr.New(qmerr.CodeInvalidArgument, 400,
				fmt.Sprintf("网段 %q 不是合法的 CIDR（示例 192.168.1.0/24）", s)).
				WithDetail("field", "scan_cidrs")
		}
		ip4 := ip.To4()
		ones, bits := ipnet.Mask.Size()
		if ip4 == nil || bits != 32 {
			return nil, qmerr.New(qmerr.CodeInvalidArgument, 400,
				fmt.Sprintf("网段 %q 不是 IPv4 网段，暂仅支持 IPv4", s)).
				WithDetail("field", "scan_cidrs")
		}
		if hosts := usableHostCount(ones); hosts > maxScanHostsPerCIDR {
			return nil, qmerr.New(qmerr.CodeInvalidArgument, 400,
				fmt.Sprintf("网段 %q 主机数 %d 超过单网段上限 %d", s, hosts, maxScanHostsPerCIDR)).
				WithDetail("field", "scan_cidrs")
		}
		base := binary.BigEndian.Uint32(ip4.Mask(ipnet.Mask))
		hosts := usableHostCount(ones)
		// /31 and /32 enumerate from the network address itself (they have no
		// dedicated network/broadcast addresses to skip); everything else
		// walks base+1..base+hosts, dropping network and broadcast.
		start, end := uint32(1), hosts
		if ones >= 31 {
			start, end = 0, hosts-1
		}
		for i := start; i <= end; i++ {
			addr := make(net.IP, 4)
			binary.BigEndian.PutUint32(addr, base+i)
			key := addr.String()
			if _, dup := seen[key]; dup {
				continue
			}
			seen[key] = struct{}{}
			out = append(out, key)
		}
	}
	return out, nil
}

// usableHostCount returns the scannable host count of an IPv4 prefix: /31
// point-to-point keeps both addresses, /32 keeps the one address, everything
// else drops network and broadcast. Computed in uint64 so a /0 never
// overflows before the cap check rejects it.
func usableHostCount(ones int) uint32 {
	hostBits := 32 - ones
	switch {
	case hostBits <= 0:
		return 1
	case hostBits == 1:
		return 2
	default:
		return uint32((uint64(1) << hostBits) - 2)
	}
}

// pingHostOnce sends one bounded unicast ping. macOS uses /sbin/ping by
// absolute path (same reasoning as broadcastPing), Linux uses the PATH ping;
// other platforms have no scan support.
func pingHostOnce(ctx context.Context, ip string) error {
	ctx, cancel := context.WithTimeout(ctx, scanPingTimeout)
	defer cancel()
	switch runtime.GOOS {
	case "darwin":
		return exec.CommandContext(ctx, "/sbin/ping", "-c", "1", "-t", "1", ip).Run()
	case "linux":
		return exec.CommandContext(ctx, "ping", "-c", "1", "-W", "1", ip).Run()
	default:
		return fmt.Errorf("ping: unsupported platform %s", runtime.GOOS)
	}
}

// kickSubnetScan launches one background scan round for cidrs. At most one
// round is in flight and rounds are at least scanInterval apart; the caller
// returns immediately and reads the outcome through the host ARP table. It
// reports whether a new round actually started.
func kickSubnetScan(cidrs []string) bool {
	hasCIDR := false
	for _, c := range cidrs {
		if strings.TrimSpace(c) != "" {
			hasCIDR = true
			break
		}
	}
	if !hasCIDR {
		return false
	}
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		return false
	}
	list := append([]string(nil), cidrs...)
	scanStateMu.Lock()
	if scanInFlight {
		scanStateMu.Unlock()
		return false
	}
	now := scanClock()
	if !scanLastKick.IsZero() && now.Sub(scanLastKick) < scanInterval {
		scanStateMu.Unlock()
		return false
	}
	scanLastKick = now
	scanInFlight = true
	scanStateMu.Unlock()

	go func() {
		defer func() {
			scanStateMu.Lock()
			scanInFlight = false
			scanStateMu.Unlock()
		}()
		ctx, cancel := context.WithTimeout(context.Background(), scanRoundTimeout)
		defer cancel()
		if _, err := ScanSubnets(ctx, list); err != nil {
			slog.Warn("网段扫描轮未完整结束", "error", err)
		}
	}()
	return true
}

// parseARPHosts lists every usable (IP, MAC) pair in the host ARP table,
// reusing the row parsing and MAC normalization from arp.go. All-zero,
// broadcast and multicast MACs are not discoveries.
func parseARPHosts(text string) []ScanHost {
	var out []ScanHost
	seen := make(map[string]struct{})
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		ip, rawMAC := arpRowFields(line)
		if ip == "" || rawMAC == "" || net.ParseIP(ip).To4() == nil {
			continue
		}
		mac := normalizeMAC(rawMAC)
		if mac == "" || !usableARPMAC(mac) {
			continue
		}
		if _, dup := seen[mac]; dup {
			continue
		}
		seen[mac] = struct{}{}
		out = append(out, ScanHost{IP: ip, MAC: mac})
	}
	return out
}
