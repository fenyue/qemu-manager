package qemu

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

// arpLookupTimeout caps one host ARP query so a missing entry cannot stall the
// ~5 s guest-IP refresh cycle.
const arpLookupTimeout = time.Second

// arpSweepPingTimeout caps the broadcast ping that populates the ARP table; a
// silent/failed ping is ignored and the caller just re-reads the table.
const arpSweepPingTimeout = 2 * time.Second

// arpSweepInterval throttles active ARP discovery: concurrent callers share
// one broadcast ping, and calls within the window only re-read the table.
const arpSweepInterval = 10 * time.Second

// arpSweepMu serializes active discovery so concurrent lookups send at most
// one broadcast ping. arpLastSweep is guarded by it.
var (
	arpSweepMu   sync.Mutex
	arpLastSweep time.Time
)

// arpLookup is the package-level seam for tests; production uses the sweeping
// lookup so a bridged guest whose ARP entry aged out can still be located.
var arpLookup = lookupARPByMACWithSweep

// arpTableReader reads the host ARP table text; a seam for tests.
var arpTableReader = readHostARPTable

// arpPing sends one broadcast ping to make LAN hosts answer so they land in
// the host ARP cache; a seam for tests. Failures are deliberately ignored.
var arpPing = broadcastPing

// readHostARPTable returns the raw host ARP table. macOS reads `/usr/sbin/arp
// -an` (absolute path only: a PATH fallback could stack two 1 s timeouts);
// Linux reads /proc/net/arp; other platforms have no source and return "".
func readHostARPTable() string {
	switch runtime.GOOS {
	case "darwin":
		out, err := runARPCmd("/usr/sbin/arp", "-an")
		if err != nil {
			return ""
		}
		return out
	case "linux":
		data, err := os.ReadFile("/proc/net/arp")
		if err != nil {
			return ""
		}
		return string(data)
	}
	return ""
}

// lookupARPByMAC resolves a bridged guest's LAN address from the host ARP
// table by MAC without sending any packet. A missing or malformed entry is ""
// (never an error): the caller keeps its state and retries on the next
// refresh round.
func lookupARPByMAC(mac string) string {
	target := normalizeMAC(mac)
	if target == "" {
		return ""
	}
	return parseARPTable(arpTableReader(), target)
}

// lookupARPByMACWithSweep resolves a bridged guest's LAN address, falling back
// to one broadcast ping when the ARP entry is missing (hosts that have not
// talked to us recently are not in the host ARP cache). The ping is throttled
// to one per arpSweepInterval and concurrent callers wait then re-read the
// table instead of sending their own. Non-darwin/linux platforms return "".
func lookupARPByMACWithSweep(mac string) string {
	target := normalizeMAC(mac)
	if target == "" {
		return ""
	}
	if ip := lookupARPByMAC(target); ip != "" {
		return ip
	}
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		return ""
	}
	arpSweepMu.Lock()
	if arpLastSweep.IsZero() || time.Since(arpLastSweep) >= arpSweepInterval {
		arpLastSweep = time.Now()
		// The ping's exit status is irrelevant: it only exists to provoke ARP
		// replies. Timeouts/failures fall through to the table re-read.
		_ = arpPing()
	}
	arpSweepMu.Unlock()
	return lookupARPByMAC(target)
}

// broadcastPing sends one broadcast ping so LAN hosts answer and populate the
// host ARP cache. The context timeout keeps one call bounded; callers ignore
// the error.
func broadcastPing() error {
	ctx, cancel := context.WithTimeout(context.Background(), arpSweepPingTimeout)
	defer cancel()
	switch runtime.GOOS {
	case "darwin":
		return exec.CommandContext(ctx, "/sbin/ping", "-c", "1", "-t", "2", "255.255.255.255").Run()
	case "linux":
		return exec.CommandContext(ctx, "ping", "-c", "1", "-b", "-W", "1", "255.255.255.255").Run()
	default:
		return nil
	}
}

func runARPCmd(bin string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), arpLookupTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, bin, args...).Output()
	if err != nil {
		return "", err
	}
	return string(out), nil
}

// parseARPTable finds the IPv4 address whose MAC equals mac in either macOS
// `arp -an` output (`? (192.168.1.90) at 0:c:29:4e:4e:f0 on en0 ifscope
// [ethernet]`) or Linux /proc/net/arp rows (`IP HWtype Flags HWaddress Mask
// Device`). MACs are compared after normalization (upper-case, each octet
// zero-padded to two digits); incomplete rows and all-zero/all-FF/multicast
// MACs are ignored.
func parseARPTable(text, mac string) string {
	target := normalizeMAC(mac)
	if target == "" {
		return ""
	}
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		ip, rawMAC := arpRowFields(line)
		if ip == "" || rawMAC == "" || net.ParseIP(ip).To4() == nil {
			continue
		}
		normalized := normalizeMAC(rawMAC)
		if normalized == "" || !usableARPMAC(normalized) {
			continue
		}
		if normalized == target {
			return ip
		}
	}
	return ""
}

// arpRowFields extracts the IPv4 and MAC token from one ARP table row, covering
// both the macOS `(ip) ... at mac` shape and the Linux whitespace columns.
func arpRowFields(line string) (ip, mac string) {
	if open := strings.IndexByte(line, '('); open >= 0 {
		if closeIdx := strings.IndexByte(line[open+1:], ')'); closeIdx >= 0 {
			ip = strings.TrimSpace(line[open+1 : open+1+closeIdx])
		}
	}
	if idx := strings.Index(line, " at "); idx >= 0 {
		fields := strings.Fields(line[idx+len(" at "):])
		if len(fields) > 0 {
			mac = fields[0]
		}
	}
	if ip != "" && mac != "" {
		return ip, mac
	}
	fields := strings.Fields(line)
	if len(fields) >= 4 {
		if ip == "" {
			ip = fields[0]
		}
		if mac == "" {
			mac = fields[3]
		}
	}
	return ip, mac
}

// normalizeMAC canonicalizes a 6-octet colon-separated MAC to upper-case
// two-digit octets. Inputs such as "0:c:29:4e:4e:f0" (macOS arp strips leading
// zeros) are accepted; anything else yields "".
func normalizeMAC(mac string) string {
	parts := strings.Split(strings.TrimSpace(mac), ":")
	if len(parts) != 6 {
		return ""
	}
	out := make([]string, 6)
	for i, p := range parts {
		if p == "" || len(p) > 2 {
			return ""
		}
		v, err := strconv.ParseUint(p, 16, 8)
		if err != nil {
			return ""
		}
		out[i] = fmt.Sprintf("%02X", v)
	}
	return strings.Join(out, ":")
}

// usableARPMAC rejects MACs that cannot identify a guest: all-zero, broadcast
// (all-FF) and multicast (LSB of the first octet set). Expects a normalized
// MAC from normalizeMAC.
func usableARPMAC(mac string) bool {
	parts := strings.Split(mac, ":")
	if len(parts) != 6 {
		return false
	}
	allZero, allFF := true, true
	for i, p := range parts {
		v, err := strconv.ParseUint(p, 16, 8)
		if err != nil {
			return false
		}
		if i == 0 && v&0x01 != 0 {
			return false
		}
		if v != 0x00 {
			allZero = false
		}
		if v != 0xFF {
			allFF = false
		}
	}
	return !allZero && !allFF
}
