package qemu

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"qemu-manager/internal/config"
	"qemu-manager/internal/qmerr"
	"qemu-manager/internal/store"
)

// State is the in-memory run state. It is never persisted.
type State string

const (
	StateStopped  State = "stopped"
	StateStarting State = "starting"
	StateRunning  State = "running"
	StateStopping State = "stopping"
	StateError    State = "error"
	StateExternal State = "external"
)

// Guest IP query states (ip_state in the API view). ok means the agent
// answered (with the usable addresses); unavailable means the QGA channel
// works but the guest has no qemu-guest-agent. no_channel/channel_down describe
// the QGA wiring of a running VM; user_net is an address observed on QEMU's
// user-mode network (not reported by the guest); probing is the first 90 s
// after start without a conclusion. unknown means nothing was learned and
// callers must never render it as an empty list or as unavailable.
const (
	IPStateOK          = "ok"
	IPStateUnavailable = "unavailable"
	// IPStateNoChannel marks a running VM that was launched without a QGA
	// chardev at all (older manager builds, imported VMs started elsewhere).
	// The UI can point at the VM configuration instead of guessing.
	IPStateNoChannel = "no_channel"
	// IPStateChannelDown marks a VM that owns a QGA endpoint but whose socket
	// cannot be reached (missing or refused). Distinct from unavailable: the
	// request never reached a guest, so nothing is known about the agent.
	IPStateChannelDown = "channel_down"
	// IPStateUserNet marks an address observed on QEMU's user-mode network
	// (the `info usernet` connection table or a verified SSH host-forward)
	// instead of one reported by the guest agent.
	IPStateUserNet = "user_net"
	// IPStateARP marks a bridged guest's address resolved from the host ARP
	// table by MAC when QGA had no usable answer. User-NAT guests never use it.
	IPStateARP = "arp"
	// IPStateProbing marks the first userNetProbeWindow after a VM was first
	// seen running, while QGA and the user network have no answer yet. The UI
	// shows "probing" instead of concluding that no agent is installed.
	IPStateProbing = "probing"
	IPStateUnknown = "unknown"
)

// RuntimeView is what app/API consumes. Holders are external disk holders.
type RuntimeView struct {
	State     State     `json:"state"`
	PID       int       `json:"pid"`
	StartedAt time.Time `json:"started_at,omitempty"`
	QMPOK     bool      `json:"qmp_ok"`
	Adopted   bool      `json:"adopted"`
	LastError string    `json:"last_error,omitempty"`
	Holders   []Holder  `json:"holders,omitempty"`
	// Stats is a memory-only snapshot; empty means unknown or stopped.
	Stats VMStats `json:"stats"`
}

// Runtime is the manager-owned record for one VM.
type Runtime struct {
	State     State
	PID       int
	StartedAt time.Time
	QMPOK     bool
	Adopted   bool
	LastError string
	ExitCode  *int
	// QGAEndpoint is the guest-agent chardev DSN LaunchPlan produced
	// ("unix:<path>" or "tcp:<host:port>"); empty means no QGA channel.
	QGAEndpoint string
	// BridgeMAC is the normalized MAC of a bridged VM; empty for user NAT (and
	// for records without a usable MAC). Only bridged guests are looked up in
	// the host ARP table.
	BridgeMAC string
	proc      *Process
	Paths     []string
}

// Controller is the interface app depends on.
type Controller interface {
	Reconcile(ctx context.Context) error
	Start(ctx context.Context, vm *store.VM) (RuntimeView, error)
	Stop(ctx context.Context, vm *store.VM, force bool, timeout time.Duration) error
	Restart(ctx context.Context, vm *store.VM, timeout time.Duration) error
	Runtime(id string) RuntimeView
	// VNCClients reports the QMP-visible VNC clients for one VM, including each
	// client's source port so the HTTP layer can attribute browser consoles.
	// known is false when no QMP channel exists or the query failed/timed out;
	// callers must not treat that as zero clients.
	VNCClients(ctx context.Context, id string) (clients []VNCClient, known bool, err error)
	// InvalidateVNCClients drops the cached VNC client list for one VM so the
	// next VNCClients call queries QMP instead of replaying a snapshot taken
	// before a browser console opened or closed.
	InvalidateVNCClients(id string)
	// ClipboardAgentOpen reports whether the guest has opened the clipboard
	// virtio port. open=true usually means spice-vdagent is running, but UEFI
	// firmware also opens the port; only open=false (known=true) reliably means
	// "no agent". known is false when no QMP channel exists or the query failed/
	// timed out; callers must not treat that as "agent missing".
	ClipboardAgentOpen(ctx context.Context, id string) (open bool, known bool, err error)
	// GuestIPs reports the cached guest IP answer for one VM plus one of the
	// IPState* states. It never queries QGA on the request path: a background
	// loop refreshes running VMs on an independent ~5 s cycle, so a missing or
	// stale cache entry means "unknown", never an empty list.
	GuestIPs(id string) (ips []string, state string)
	BuildPlan(vm *store.VM) (LaunchPlan, error)
	Shutdown()
}

// VNC client lists feed the 2 s list poll. The query gets a much shorter
// deadline than qmpDefaultTimeout so one wedged QEMU cannot stall the list, and
// the answer is cached slightly longer than one poll period (5 s) so multiple
// browser tabs and consecutive poll cycles reuse the same snapshot.
const (
	vncCountQueryTimeout = 300 * time.Millisecond
	vncCountCacheTTL     = 5 * time.Second
)

// vncClientCacheEntry memoises one VNC client list. known=false entries are
// cached too: a missing QMP channel or a failed query should not be retried on
// every request within the same poll cycle.
type vncClientCacheEntry struct {
	clients []VNCClient
	known   bool
	at      time.Time
}

// Manager supervises QEMU children and adopts survivors after a restart.
type Manager struct {
	cfg       config.Config
	st        *store.Store
	occupancy *Occupancy
	metrics   *metricsSampler

	mu       sync.Mutex
	runtimes map[string]*Runtime
	qmps     map[string]*Client

	// vncMu guards the short-lived VNC client cache only; queries run without
	// holding mu so a slow QMP peer cannot block Runtime/Stop callers.
	vncMu    sync.Mutex
	vncCache map[string]vncClientCacheEntry
	// vncGen is bumped by InvalidateVNCClients. A query captures the generation
	// before it starts and discards its result if the value moved, so a slow
	// query started before a console opened/closed cannot repopulate the cache
	// with the pre-change snapshot.
	vncGen map[string]uint64

	// guestMu guards the guest-IP answer cache only. The cache is written by
	// the ~5 s guestIPsLoop and read by GuestIPs; nothing queries QGA on the
	// request path.
	guestMu  sync.Mutex
	guestIPs map[string]guestIPsEntry
	// guestIPsKick wakes guestIPsLoop for an immediate refresh after a VM
	// starts. Buffered size one coalesces kicks; the loop stays the single
	// writer of guestIPs so Start never races with a refresh in flight.
	guestIPsKick chan struct{}

	// userNetMu guards the user-network fallback bookkeeping only: firstSeen
	// records when a VM was first observed running (the 90 s probing window
	// starts there) and lastSSHProbe rate-limits banner probes. It is never
	// taken while m.mu is held: refreshGuestIPs snapshots runtimes under m.mu,
	// releases it, then updates these maps. The reverse order (userNetMu then
	// m.mu) is also avoided, so the two locks never nest.
	userNetMu           sync.Mutex
	userNetFirstSeen    map[string]time.Time
	userNetLastSSHProbe map[string]time.Time

	// agentMu guards agents: one long-lived QGA connection per running VM.
	// A chardev started with server=on,wait=off stops listening after its
	// client disconnects (measured against QEMU 11.1.0), so redialing every
	// refresh round permanently kills the channel; the manager keeps the
	// connection until it breaks or the VM leaves service. shutdown is set by
	// Shutdown so an in-flight dial cannot install a connection afterwards.
	agentMu  sync.Mutex
	agents   map[string]*GuestAgent
	shutdown bool
	// qgaQueryLocks serializes queries per VM: one connection must never carry
	// two in-flight requests. Kept separate from vmLock so a 2 s silent query
	// cannot delay stop/start.
	qgaQueryLocks sync.Map // vm id -> *sync.Mutex

	locks sync.Map // vm id -> *sync.Mutex

	// scanMu guards the settings-page subnet scan config. app.Service pushes
	// it on save and at startup; the guest-IP refresh reads it on every ARP
	// miss.
	scanMu      sync.Mutex
	scanEnabled bool
	scanCIDRs   []string

	quit chan struct{}
	wg   sync.WaitGroup
}

var _ Controller = (*Manager)(nil)

// ScanConfigSetter is the minimal surface app.Service uses to push the
// settings-page scan config into the manager; a type assertion (instead of
// widening Controller) keeps test fakes unaffected.
type ScanConfigSetter interface {
	SetScanConfig(enabled bool, cidrs []string)
}

// scanKick is the package-level seam for tests; production uses the
// throttled background kick.
var scanKick = kickSubnetScan

// SetScanConfig stores the settings-page subnet scan config (mutex
// protected, replaceable at any time; takes effect on the next ARP miss).
func (m *Manager) SetScanConfig(enabled bool, cidrs []string) {
	m.scanMu.Lock()
	m.scanEnabled = enabled
	m.scanCIDRs = append([]string(nil), cidrs...)
	m.scanMu.Unlock()
}

// New is an alias for NewManager (plan.md names the constructor "New").
func New(cfg config.Config, st *store.Store) *Manager { return NewManager(cfg, st) }

// NewManager creates the supervisor and starts its 2 s liveness monitor.
func NewManager(cfg config.Config, st *store.Store) *Manager {
	m := &Manager{
		cfg:       cfg,
		st:        st,
		occupancy: NewOccupancy(cfg.Lsof, cfg.Ps),
		metrics:   newMetricsSampler(cfg.Ps),
		runtimes:  make(map[string]*Runtime),
		qmps:      make(map[string]*Client),
		vncCache:  make(map[string]vncClientCacheEntry),
		vncGen:    make(map[string]uint64),
		guestIPs:  make(map[string]guestIPsEntry),
		agents:    make(map[string]*GuestAgent),

		guestIPsKick: make(chan struct{}, 1),

		userNetFirstSeen:    make(map[string]time.Time),
		userNetLastSSHProbe: make(map[string]time.Time),

		quit: make(chan struct{}),
	}
	m.wg.Add(3)
	go m.monitorLoop(m.quit)
	go m.metricsLoop(m.quit)
	go m.guestIPsLoop(m.quit)
	return m
}

// BuildPlan implements Controller.
func (m *Manager) BuildPlan(vm *store.VM) (LaunchPlan, error) {
	return BuildPlan(m.cfg, vm)
}

// Runtime returns the current view, deriving "external" from cached lsof data.
func (m *Manager) Runtime(id string) RuntimeView {
	m.mu.Lock()
	rt := m.runtimes[id]
	view := RuntimeView{State: StateStopped}
	var paths []string
	if rt != nil {
		view = RuntimeView{
			State:     rt.State,
			PID:       rt.PID,
			StartedAt: rt.StartedAt,
			QMPOK:     rt.QMPOK,
			Adopted:   rt.Adopted,
			LastError: rt.LastError,
		}
		paths = rt.Paths
	}
	m.mu.Unlock()

	if len(paths) == 0 && m.st != nil {
		if vm, ok := m.st.Get(id); ok {
			paths = vmDiskPaths(vm)
		}
	}
	if hs := m.occupancy.Cached(paths); len(hs) > 0 {
		external := false
		// The same process usually holds several of the VM's files (disk and
		// EFI vars), so it appears once per path. The view is per process:
		// collapse duplicates so the UI shows one line per holder instead of
		// repeating the same warning for every open file.
		seen := make(map[string]struct{}, len(hs))
		for _, holders := range hs {
			for _, h := range holders {
				if view.PID > 0 && h.PID == view.PID {
					continue
				}
				key := strconv.Itoa(h.PID) + "\x00" + h.Command
				if _, dup := seen[key]; dup {
					continue
				}
				seen[key] = struct{}{}
				external = true
				view.Holders = append(view.Holders, h)
			}
		}
		if (view.State == StateStopped || view.State == StateError) && external {
			view.State = StateExternal
		}
		sort.Slice(view.Holders, func(i, j int) bool { return view.Holders[i].PID < view.Holders[j].PID })
	}
	if m.metrics != nil {
		view.Stats = m.metrics.snapshot(id)
	}
	return view
}

// VNCClients implements Controller. Only QMP channels owned by this manager are
// queryable; externally started QEMU processes have none and stay unknown.
func (m *Manager) VNCClients(ctx context.Context, id string) ([]VNCClient, bool, error) {
	gen, cached, ok := m.cachedVNCClients(id)
	if ok {
		return cloneVNCClients(cached.clients), cached.known, nil
	}

	m.mu.Lock()
	client := m.qmps[id]
	m.mu.Unlock()
	if client == nil {
		m.storeVNCClients(id, gen, vncClientCacheEntry{known: false})
		return nil, false, nil
	}

	queryCtx, cancel := context.WithTimeout(ctx, vncCountQueryTimeout)
	defer cancel()
	clients, err := client.QueryVNC(queryCtx)
	if err != nil {
		// A failed or timed-out query is "unknown", never "zero clients".
		m.storeVNCClients(id, gen, vncClientCacheEntry{known: false})
		return nil, false, err
	}
	m.storeVNCClients(id, gen, vncClientCacheEntry{clients: clients, known: true})
	return cloneVNCClients(clients), true, nil
}

// InvalidateVNCClients implements Controller. Dropping the entry forces the
// next VNCClients call to query QMP. Bumping the generation also discards any
// query that was already in flight when the console opened/closed, so a stale
// snapshot cannot be cached again.
func (m *Manager) InvalidateVNCClients(id string) {
	m.vncMu.Lock()
	delete(m.vncCache, id)
	m.vncGen[id]++
	m.vncMu.Unlock()
}

// cloneVNCClients keeps callers from mutating the cached slice.
func cloneVNCClients(in []VNCClient) []VNCClient {
	if in == nil {
		return nil
	}
	return append([]VNCClient(nil), in...)
}

func (m *Manager) cachedVNCClients(id string) (uint64, vncClientCacheEntry, bool) {
	m.vncMu.Lock()
	defer m.vncMu.Unlock()
	gen := m.vncGen[id]
	entry, ok := m.vncCache[id]
	if !ok || time.Since(entry.at) >= vncCountCacheTTL {
		return gen, vncClientCacheEntry{}, false
	}
	return gen, entry, true
}

func (m *Manager) storeVNCClients(id string, gen uint64, entry vncClientCacheEntry) {
	entry.at = time.Now()
	m.vncMu.Lock()
	defer m.vncMu.Unlock()
	if m.vncGen[id] != gen {
		// Invalidated while this query ran; keep the cache empty so the next
		// call observes the console change instead of a stale snapshot.
		return
	}
	m.vncCache[id] = entry
}

// clipboardAgentChardevLabel is the id BuildPlan gives the qemu-vdagent chardev.
const clipboardAgentChardevLabel = "vdagent"

// Clipboard agent status is fetched on demand (dialog open or selection change),
// not on the 2 s list poll, so it needs a short deadline but no cache: caching a
// pre-start "unknown" would hide an agent that connected right after the VM
// started.
const clipboardAgentQueryTimeout = 300 * time.Millisecond

// ClipboardAgentOpen implements Controller. Only QMP channels owned by this
// manager are queryable; externally started QEMU processes have none and stay
// unknown.
func (m *Manager) ClipboardAgentOpen(ctx context.Context, id string) (bool, bool, error) {
	m.mu.Lock()
	client := m.qmps[id]
	m.mu.Unlock()
	if client == nil {
		return false, false, nil
	}

	queryCtx, cancel := context.WithTimeout(ctx, clipboardAgentQueryTimeout)
	defer cancel()
	open, err := client.QueryChardevOpen(queryCtx, clipboardAgentChardevLabel)
	if err != nil {
		// A failed or timed-out query is "unknown", never "agent missing".
		return false, false, err
	}
	return open, true, nil
}

// Guest IP answers feed the 2 s list poll but are refreshed on an independent
// ~5 s cycle. Each VM keeps one long-lived QGA connection, so only the first
// round after a connect pays the 1 s dial; a silent guest still costs the 2 s
// request timeout. The queries run off the request path and off the 2 s
// metrics loop — exactly like refreshOccupancy, one goroutine of their own.
const (
	guestIPsRefreshInterval = 5 * time.Second
	guestIPsQueryTimeout    = 3 * time.Second
)

// User-network fallback budget. QMP exposes only the HMP connection table, so
// every query is short and best-effort: a timeout means "not observed this
// round", never a negative answer. The probing window covers a guest that is
// still booting; SSH banner probes are rate-limited so a closed port is not
// hammered every refresh cycle.
const (
	userNetQueryTimeout     = 800 * time.Millisecond
	userNetProbeWindow      = 90 * time.Second
	userNetSSHFastWindow    = 5 * time.Minute
	userNetSSHFastInterval  = 10 * time.Second
	userNetSSHSlowInterval  = 60 * time.Second
	userNetSSHBannerTimeout = 900 * time.Millisecond
	userNetSSHDialTimeout   = 700 * time.Millisecond
	// userNetDefaultGuestIP is where libslirp's DHCP client lands when a
	// hostfwd leaves the guest address empty (QEMU's default vdhcp_startaddr).
	userNetDefaultGuestIP = "10.0.2.15"
)

// guestIPsEntry is one cached GuestIPs answer; state is one of IPState*.
type guestIPsEntry struct {
	ips   []string
	state string
}

// userNetSSHForward is one host listener that forwards to the guest's SSH
// port. The guest address is not trusted until the listener answers with an
// SSH banner: the forward table only proves the host side exists.
type userNetSSHForward struct {
	host    string
	port    int
	guestIP string
}

// GuestIPs implements Controller. It only reads the cache the guestIPsLoop
// maintains. The cache wins over the channel check: a running VM without a
// QGA chardev can still be located through the user-network fallback, and its
// user_net/probing answer must reach the UI. A stopped VM or one the loop has
// not answered for yet is unknown; a running VM with no channel and no cached
// answer is no_channel. Externally started VMs never register a channel.
func (m *Manager) GuestIPs(id string) ([]string, string) {
	m.mu.Lock()
	rt := m.runtimes[id]
	running := rt != nil && rt.State == StateRunning
	endpoint := ""
	if rt != nil {
		endpoint = rt.QGAEndpoint
	}
	m.mu.Unlock()
	if !running {
		return nil, IPStateUnknown
	}

	m.guestMu.Lock()
	entry, ok := m.guestIPs[id]
	m.guestMu.Unlock()
	if ok {
		return append([]string(nil), entry.ips...), entry.state
	}
	if endpoint == "" {
		return nil, IPStateNoChannel
	}
	return nil, IPStateUnknown
}

// guestIPsLoop refreshes guest IP answers on an independent ~5 s cycle, off
// the request path and off the 2 s metrics loop. Every running VM is queried;
// QGA is authoritative, and the user-network fallback covers guests without an
// agent. Every other VM keeps the "unknown" default.
func (m *Manager) guestIPsLoop(quit <-chan struct{}) {
	defer m.wg.Done()
	ticker := time.NewTicker(guestIPsRefreshInterval)
	defer ticker.Stop()
	for {
		select {
		case <-quit:
			return
		case <-m.guestIPsKick:
			m.refreshGuestIPs()
		case <-ticker.C:
			m.refreshGuestIPs()
		}
	}
}

// kickGuestIPs asks guestIPsLoop to refresh right away without blocking the
// caller; repeated kicks coalesce into one pending refresh.
func (m *Manager) kickGuestIPs() {
	select {
	case m.guestIPsKick <- struct{}{}:
	default:
	}
}

// refreshGuestIPs queries every running VM and drops answers for VMs that
// stopped. State transitions are handled by the GuestIPs gate, so this only
// keeps the cache fresh.
func (m *Manager) refreshGuestIPs() {
	type guestIPTarget struct {
		id        string
		endpoint  string
		bridgeMAC string
		qmp       *Client
		firstSeen time.Time
		startedAt time.Time
	}
	m.mu.Lock()
	targets := make([]guestIPTarget, 0, len(m.runtimes))
	for id, rt := range m.runtimes {
		if rt.State == StateRunning {
			targets = append(targets, guestIPTarget{
				id:        id,
				endpoint:  rt.QGAEndpoint,
				bridgeMAC: rt.BridgeMAC,
				qmp:       m.qmps[id],
				startedAt: rt.StartedAt,
			})
		}
	}
	m.mu.Unlock()

	// firstSeen starts the 90 s probing window. It is maintained under its own
	// lock after m.mu is released: the SSH probe rate limiter (called from the
	// query goroutines) uses the same lock, and nesting it under m.mu would
	// invert the start/stop lock order.
	running := make(map[string]struct{}, len(targets))
	now := time.Now()
	m.userNetMu.Lock()
	for i := range targets {
		running[targets[i].id] = struct{}{}
		if seen, ok := m.userNetFirstSeen[targets[i].id]; ok {
			targets[i].firstSeen = seen
			continue
		}
		m.userNetFirstSeen[targets[i].id] = now
		targets[i].firstSeen = now
	}
	for id := range m.userNetFirstSeen {
		if _, ok := running[id]; !ok {
			delete(m.userNetFirstSeen, id)
		}
	}
	for id := range m.userNetLastSSHProbe {
		if _, ok := running[id]; !ok {
			delete(m.userNetLastSSHProbe, id)
		}
	}
	m.userNetMu.Unlock()

	// Query all targets concurrently: a guest without an agent costs the full
	// dial+request timeout, and serial queries would stretch one refresh cycle
	// to k× that for k silent guests. Each goroutine owns its own timeout
	// context; results land in per-index slots (no shared mutation), and the
	// batch is applied in one guestMu section without any IO under the lock.
	type guestIPAnswer struct {
		ips   []string
		state string
	}
	answers := make([]guestIPAnswer, len(targets))
	var wg sync.WaitGroup
	for i, target := range targets {
		wg.Add(1)
		go func(i int, target guestIPTarget) {
			defer wg.Done()
			ips, state := m.queryGuestIPState(target.id, target.endpoint, target.qmp, target.firstSeen, target.bridgeMAC)
			answers[i] = guestIPAnswer{ips: ips, state: state}
		}(i, target)
	}
	wg.Wait()

	// Re-check the runtime generation after the queries. A stop or restart can
	// run clearGuestIPState while these queries are in flight; a late answer
	// from the previous run must not resurrect the old address or probing state.
	m.mu.Lock()
	valid := make(map[string]struct{}, len(targets))
	for _, target := range targets {
		if rt := m.runtimes[target.id]; rt != nil &&
			rt.State == StateRunning && rt.StartedAt.Equal(target.startedAt) {
			valid[target.id] = struct{}{}
		}
	}
	m.mu.Unlock()

	m.guestMu.Lock()
	for i, target := range targets {
		if _, ok := valid[target.id]; !ok {
			continue
		}
		answer := guestIPsEntry{ips: answers[i].ips, state: answers[i].state}
		// SSH banner probes are rate-limited to 10 s/60 s while refreshes run
		// every 5 s. A round that is not allowed to probe reports probing or
		// the QGA state; letting that overwrite an earlier user_net answer
		// would make the UI alternate between "has IP" and "no IP". The same
		// applies to an ARP answer: the host ARP entry can vanish for a round
		// (guest silent/expired) and must not flicker the IP away. Keep the
		// last user_net/arp result until QGA or a fresh fallback answers.
		if previous, ok := m.guestIPs[target.id]; ok &&
			(previous.state == IPStateUserNet || previous.state == IPStateARP) &&
			answer.state != IPStateOK && answer.state != IPStateUserNet && answer.state != IPStateARP {
			answer = previous
		}
		m.guestIPs[target.id] = answer
	}
	for id := range m.guestIPs {
		if _, ok := valid[id]; !ok {
			delete(m.guestIPs, id)
		}
	}
	m.guestMu.Unlock()

	// Connections are only valid for VMs that still have a running QGA
	// channel. Closing the rest here also covers VMs whose stop path did not
	// run through finishStop/handleExit (external removal, failed start).
	keep := make(map[string]struct{}, len(valid))
	for id := range valid {
		keep[id] = struct{}{}
	}
	m.closeStaleGuestAgents(keep)
}

// queryGuestIPState asks QGA first and falls back to the user network (or the
// host ARP table for bridged guests) when QGA has no usable answer. A QGA
// answer with addresses is final: the fallback may contribute an observation
// but must never replace what the guest reported.
//
// Bridged guests own a LAN address that user-mode networking never sees, so
// when bridgeMAC is set the host ARP table is consulted and the user-net
// fallback is skipped entirely (bridged guests have no slirp user network or
// usable hostfwd, so probing QMP/SSH would only add latency to the 5 s
// refresh). User-NAT VMs (bridgeMAC empty) never touch ARP. A missing ARP
// entry falls through to the normal probing/QGA state logic so the next
// refresh retries.
//
// After the fallback fails, a VM first seen less than userNetProbeWindow ago
// is probing; older VMs fall back to the QGA state (after the window, an empty
// ok list stays ok). A VM with neither QGA nor QMP has no probing surface at
// all and is no_channel, unless a stored SSH forward exists (adopted VMs lose
// their QMP socket but keep their host forwards).
func (m *Manager) queryGuestIPState(id, endpoint string, qmp *Client, firstSeen time.Time, bridgeMAC string) ([]string, string) {
	state := IPStateNoChannel
	var ips []string
	if endpoint != "" {
		ips, state = m.queryQGAState(id, endpoint)
		if state == IPStateOK && len(ips) > 0 {
			return ips, state
		}
	}
	if bridgeMAC != "" {
		if ip := arpLookup(bridgeMAC); ip != "" {
			return []string{ip}, IPStateARP
		}
		if ip := m.scanRecheck(bridgeMAC); ip != "" {
			return []string{ip}, IPStateARP
		}
	} else if uips, ok := m.queryUserNet(id, qmp, firstSeen); ok {
		return uips, IPStateUserNet
	}
	if endpoint == "" && qmp == nil && len(m.sshForwardsForVM(id)) == 0 {
		return nil, IPStateNoChannel
	}
	if time.Since(firstSeen) < userNetProbeWindow {
		return nil, IPStateProbing
	}
	return ips, state
}

// scanRecheck runs after an ARP lookup miss for a bridged guest: when the
// settings-page scan is enabled it kicks one throttled background subnet
// scan round (10 s apart, single round in flight) and re-reads the host ARP
// table. The scan is asynchronous, so this round usually still misses and
// the following 5 s refresh picks the answer up. With scanning disabled the
// behavior is exactly as before (an empty answer).
func (m *Manager) scanRecheck(mac string) string {
	m.scanMu.Lock()
	enabled, cidrs := m.scanEnabled, m.scanCIDRs
	m.scanMu.Unlock()
	if !enabled || len(cidrs) == 0 {
		return ""
	}
	scanKick(cidrs)
	// Plain table re-read: the broadcast sweep already ran inside the
	// preceding arpLookup call, so no second ping is needed here.
	return lookupARPByMAC(mac)
}

// bridgeMAC returns the canonical MAC to query in the host ARP table for a
// bridged VM, or "" for user-NAT records and records without a usable MAC.
// Bridged guests own a LAN address; user-NAT guests are invisible to ARP.
func bridgeMAC(vm *store.VM) string {
	if vm == nil {
		return ""
	}
	if vm.Network != nil && strings.EqualFold(strings.TrimSpace(vm.Network.Mode), "bridged") {
		return normalizeMAC(vm.Network.MAC)
	}
	for i := range vm.ExtraNetworks {
		n := &vm.ExtraNetworks[i]
		if strings.EqualFold(strings.TrimSpace(n.Mode), "bridged") {
			return normalizeMAC(n.MAC)
		}
	}
	return ""
}

// queryQGAState sends one guest-network-get-interfaces request for a VM,
// reusing its cached connection and dialing only when it has none. The per-VM
// query lock is taken here so one connection never carries two requests.
//
// State mapping: agent answered → ok; request delivered and the peer stayed
// silent (timeout) → unavailable with the connection kept for the next round;
// dial failed → channel_down; a transport error broke the cached connection →
// it is dropped and the request retried once on a fresh dial (which answers →
// ok, fails to dial → channel_down, breaks again → unknown).
func (m *Manager) queryQGAState(id, endpoint string) ([]string, string) {
	lock := m.qgaQueryLock(id)
	lock.Lock()
	defer lock.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), guestIPsQueryTimeout)
	defer cancel()

	ga := m.guestAgentFor(ctx, id, endpoint)
	if ga == nil {
		return nil, IPStateChannelDown
	}
	ips, err := ga.GuestNetworkInterfaces(ctx)
	if errors.Is(err, ErrAgentConnBroken) {
		// The cached connection died (peer closed, reset). Drop it and retry
		// once on a fresh dial so the round after a QEMU restart or a guest
		// agent reconnect still answers instead of waiting a full cycle.
		m.dropGuestAgent(id, ga)
		ga = m.guestAgentFor(ctx, id, endpoint)
		if ga == nil {
			return nil, IPStateChannelDown
		}
		ips, err = ga.GuestNetworkInterfaces(ctx)
	}
	if err == nil {
		return ips, IPStateOK
	}
	if errors.Is(err, ErrAgentUnavailable) {
		return nil, IPStateUnavailable
	}
	if errors.Is(err, ErrAgentConnBroken) {
		m.dropGuestAgent(id, ga)
	}
	return nil, IPStateUnknown
}

// queryUserNet looks for the guest through QEMU's user-mode network: the HMP
// `info usernet` connection table (when QMP is reachable) plus the host
// forwards stored for the VM. Neither source alone proves the guest address:
// the connection table reports what the guest sent, and a forward candidate is
// accepted only after its host listener returns an SSH banner. qmp may be nil:
// an adopted VM can lose its QMP socket while its stored forwards stay valid.
func (m *Manager) queryUserNet(id string, qmp *Client, firstSeen time.Time) ([]string, bool) {
	var candidates []userNetSSHForward
	if qmp != nil {
		ctx, cancel := context.WithTimeout(context.Background(), userNetQueryTimeout)
		out, err := qmp.HumanMonitor(ctx, "info usernet")
		cancel()
		if err == nil {
			observed, forwards := parseUserNet(out)
			if len(observed) > 0 {
				return observed, true
			}
			candidates = append(candidates, forwards...)
		}
	}
	candidates = append(candidates, m.sshForwardsForVM(id)...)
	candidates = dedupeUserNetForwards(candidates)
	if len(candidates) == 0 {
		return nil, false
	}
	if !m.sshProbeDue(id, firstSeen) {
		return nil, false
	}
	for _, fwd := range candidates {
		if sshBanner(fwd.host, fwd.port) {
			return []string{fwd.guestIP}, true
		}
	}
	return nil, false
}

// sshForwardsForVM derives SSH banner candidates from the stored VM record.
// Adopted QEMU processes lose their QMP socket when the previous client
// disconnects, but the host forwards configured at launch keep listening, so
// this path works without any QMP channel.
//
// args.go passes hostfwd values with an empty guest address ("-:22"). libslirp
// resolves an empty guest address to vdhcp_startaddr, which QEMU leaves at the
// default 10.0.2.15. That is still a hypothesis: queryUserNet accepts the
// address only after the forward answers with an SSH banner, so a wrong
// default cannot manufacture an IP.
func (m *Manager) sshForwardsForVM(id string) []userNetSSHForward {
	if m.st == nil {
		return nil
	}
	vm, ok := m.st.Get(id)
	if !ok || vm == nil || vm.Network == nil {
		return nil
	}
	var out []userNetSSHForward
	for _, fwd := range vm.Network.HostFwd {
		if fwd.Protocol != "tcp" || fwd.GuestPort != 22 {
			continue
		}
		host := fwd.HostAddress
		if host == "" || host == "0.0.0.0" || host == "::" {
			host = "127.0.0.1"
		}
		out = append(out, userNetSSHForward{host: host, port: fwd.HostPort, guestIP: userNetDefaultGuestIP})
	}
	return out
}

// dedupeUserNetForwards keeps one candidate per host:port. The HMP row is
// kept when both sources report the same forward: it carries the guest address
// QEMU actually uses instead of the DHCP default.
func dedupeUserNetForwards(in []userNetSSHForward) []userNetSSHForward {
	out := make([]userNetSSHForward, 0, len(in))
	seen := make(map[string]struct{}, len(in))
	for _, fwd := range in {
		if fwd.host == "" || fwd.port <= 0 || fwd.port > 65535 {
			continue
		}
		key := net.JoinHostPort(fwd.host, strconv.Itoa(fwd.port))
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, fwd)
	}
	return out
}

// parseUserNet extracts guest addresses and SSH host-forward candidates from
// one `info usernet` answer. HMP output is not a stable interface, so unknown
// lines are ignored instead of failing the whole round.
func parseUserNet(output string) ([]string, []userNetSSHForward) {
	var observed []string
	var forwards []userNetSSHForward
	seen := make(map[string]struct{})
	for _, line := range strings.Split(output, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 3 {
			continue
		}
		proto := fields[0]
		if !strings.HasPrefix(proto, "TCP[") &&
			!strings.HasPrefix(proto, "UDP[") &&
			!strings.HasPrefix(proto, "ICMP[") {
			continue
		}
		if strings.Contains(proto, "HOST_FORWARD") {
			if len(fields) < 8 {
				continue
			}
			guestPort, err := strconv.Atoi(fields[5])
			if err != nil || guestPort != 22 {
				continue
			}
			guest := net.ParseIP(fields[4]).To4()
			if guest == nil || !userNetGuestIP(guest) {
				continue
			}
			host := fields[2]
			if host == "*" || host == "0.0.0.0" {
				host = "127.0.0.1"
			}
			if net.ParseIP(host).To4() == nil {
				continue
			}
			hostPort, err := strconv.Atoi(fields[3])
			if err != nil || hostPort <= 0 || hostPort > 65535 {
				continue
			}
			forwards = append(forwards, userNetSSHForward{host: host, port: hostPort, guestIP: guest.String()})
			continue
		}
		// Non-forward rows carry the guest's own source address, but a row for
		// an inbound host->guest connection uses the host source in column 2
		// (libslirp misc.c SS_HOSTFWD|SS_INCOMING). A destination inside the
		// user-net subnet is exactly that case (or guest->gateway/DNS); skip it
		// so a host interface that happens to sit on 10.0.2.0/24 cannot be
		// reported as the guest.
		dst := net.ParseIP(fields[4]).To4()
		if dst == nil || userNetSubnet(dst) {
			continue
		}
		ip := net.ParseIP(fields[2]).To4()
		if ip == nil || !userNetGuestIP(ip) {
			continue
		}
		key := ip.String()
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		observed = append(observed, key)
	}
	sort.Slice(observed, func(i, j int) bool {
		return bytes.Compare(net.ParseIP(observed[i]).To4(), net.ParseIP(observed[j]).To4()) < 0
	})
	// Probe loopback listeners first: they are the manager's own forwards and
	// are reachable without host LAN routing.
	sort.SliceStable(forwards, func(i, j int) bool {
		return isLoopbackHost(forwards[i].host) && !isLoopbackHost(forwards[j].host)
	})
	return observed, forwards
}

// userNetSubnet reports whether ip is inside the QEMU user-net subnet. args.go
// starts the NIC with "user,id=net0" (QEMU's default user network,
// 10.0.2.0/24, unless extra_args overrides net=, which this manager does not).
func userNetSubnet(ip net.IP) bool {
	ip4 := ip.To4()
	return ip4 != nil && ip4[0] == 10 && ip4[1] == 0 && ip4[2] == 2
}

// userNetGuestIP accepts only addresses libslirp assigns to guests. .0 is the
// network address, .2/.3 are libslirp's gateway and DNS, and .255 is the
// broadcast address, so none of them can be a guest.
func userNetGuestIP(ip net.IP) bool {
	if !userNetSubnet(ip) {
		return false
	}
	switch ip.To4()[3] {
	case 0, 2, 3, 255:
		return false
	}
	return true
}

func isLoopbackHost(host string) bool {
	return host == "127.0.0.1" || host == "::1"
}

// sshBanner dials one host forward and reads at most 128 bytes, looking only
// for the SSH identification prefix. It sends no authentication data and closes
// the connection in every case, so the probe is a reachability check, not a
// login attempt.
func sshBanner(host string, port int) bool {
	addr := net.JoinHostPort(host, strconv.Itoa(port))
	conn, err := net.DialTimeout("tcp", addr, userNetSSHDialTimeout)
	if err != nil {
		return false
	}
	defer conn.Close()
	if err := conn.SetReadDeadline(time.Now().Add(userNetSSHBannerTimeout)); err != nil {
		return false
	}
	buf := make([]byte, 128)
	n, _ := conn.Read(buf)
	return n > 0 && bytes.HasPrefix(buf[:n], []byte("SSH-"))
}

// sshProbeDue rate-limits banner probes per VM: every 10 s during the first
// five minutes after the VM was first seen running (the guest may still be
// booting), then every 60 s. The timestamp is recorded when a probe is allowed,
// not when it succeeds, so a listener that accepts but stays silent is not
// retried in a tight loop.
func (m *Manager) sshProbeDue(id string, firstSeen time.Time) bool {
	now := time.Now()
	interval := userNetSSHSlowInterval
	if now.Sub(firstSeen) < userNetSSHFastWindow {
		interval = userNetSSHFastInterval
	}
	m.userNetMu.Lock()
	defer m.userNetMu.Unlock()
	if m.userNetLastSSHProbe == nil {
		m.userNetLastSSHProbe = make(map[string]time.Time)
	}
	if last, ok := m.userNetLastSSHProbe[id]; ok && now.Sub(last) < interval {
		return false
	}
	m.userNetLastSSHProbe[id] = now
	return true
}

// clearGuestIPState drops every cached probe result for one VM. Called on
// start (a new run must begin a fresh probing window) and on stop/exit (a
// stopped VM must never expose the previous run's address).
func (m *Manager) clearGuestIPState(id string) {
	m.guestMu.Lock()
	delete(m.guestIPs, id)
	m.guestMu.Unlock()
	m.userNetMu.Lock()
	delete(m.userNetFirstSeen, id)
	delete(m.userNetLastSSHProbe, id)
	m.userNetMu.Unlock()
}

// guestAgentFor returns the VM's cached QGA connection, dialing one when
// absent. It returns nil when the dial fails or the manager is shutting down;
// both map to channel_down at the call site.
func (m *Manager) guestAgentFor(ctx context.Context, id, endpoint string) *GuestAgent {
	m.agentMu.Lock()
	if m.shutdown {
		m.agentMu.Unlock()
		return nil
	}
	if ga := m.agents[id]; ga != nil {
		m.agentMu.Unlock()
		return ga
	}
	m.agentMu.Unlock()

	ga, err := DialGuestAgent(ctx, endpoint, qgaConnectTimeout)
	if err != nil {
		return nil
	}
	m.agentMu.Lock()
	defer m.agentMu.Unlock()
	// Re-check under agentMu so a stop/shutdown that ran during the dial cannot
	// leave this connection installed: closeGuestAgent also deletes under
	// agentMu, so store-then-close and close-then-store are both safe, and a
	// stale dial is discarded here. Lock order: no path takes agentMu while
	// holding m.mu (all teardown paths unlock m.mu first), so agentMu → m.mu
	// here cannot deadlock.
	m.mu.Lock()
	rt := m.runtimes[id]
	current := rt != nil && rt.State == StateRunning && rt.QGAEndpoint == endpoint
	m.mu.Unlock()
	if m.shutdown || !current {
		_ = ga.Close()
		return nil
	}
	m.agents[id] = ga
	return ga
}

// dropGuestAgent closes and forgets one connection that reported a transport
// error. The next refresh round dials a fresh channel.
func (m *Manager) dropGuestAgent(id string, ga *GuestAgent) {
	m.agentMu.Lock()
	if m.agents[id] == ga {
		delete(m.agents, id)
	}
	m.agentMu.Unlock()
	_ = ga.Close()
}

// closeGuestAgent closes and forgets one VM's cached connection. It is called
// on every path that takes the VM out of service.
func (m *Manager) closeGuestAgent(id string) {
	m.agentMu.Lock()
	ga := m.agents[id]
	delete(m.agents, id)
	m.agentMu.Unlock()
	if ga != nil {
		_ = ga.Close()
	}
}

// closeStaleGuestAgents closes connections for VMs that no longer hold a
// running QGA channel, so stopping or deleting a VM never leaks a socket.
func (m *Manager) closeStaleGuestAgents(keep map[string]struct{}) {
	m.agentMu.Lock()
	var stale []*GuestAgent
	for id, ga := range m.agents {
		if _, ok := keep[id]; ok {
			continue
		}
		stale = append(stale, ga)
		delete(m.agents, id)
	}
	m.agentMu.Unlock()
	for _, ga := range stale {
		_ = ga.Close()
	}
}

// qgaQueryLock serializes queries on one VM's connection.
func (m *Manager) qgaQueryLock(id string) *sync.Mutex {
	if v, ok := m.qgaQueryLocks.Load(id); ok {
		return v.(*sync.Mutex)
	}
	lock := &sync.Mutex{}
	actual, _ := m.qgaQueryLocks.LoadOrStore(id, lock)
	return actual.(*sync.Mutex)
}

// Start launches one VM. The per-VM lock serializes start/stop/restart.
func (m *Manager) Start(ctx context.Context, vm *store.VM) (RuntimeView, error) {
	if vm == nil {
		return RuntimeView{State: StateStopped}, qmerr.New("invalid_argument", 400, "VM 记录为空")
	}
	lock := m.vmLock(vm.ID)
	lock.Lock()
	defer lock.Unlock()
	if err := m.startLocked(ctx, vm); err != nil {
		return m.Runtime(vm.ID), err
	}
	return m.Runtime(vm.ID), nil
}

func (m *Manager) startLocked(ctx context.Context, vm *store.VM) error {
	m.mu.Lock()
	rt := m.runtimes[vm.ID]
	state := StateStopped
	var oldPID int
	if rt != nil {
		state = rt.State
		oldPID = rt.PID
	}
	m.mu.Unlock()
	if state != StateStopped && state != StateError {
		return qmerr.New("vm_running", 409,
			fmt.Sprintf("VM %s 当前状态为 %s，不能启动", vm.Name, state)).WithDetail("id", vm.ID)
	}
	if state == StateError && oldPID > 0 && processAlive(oldPID) {
		return qmerr.New("vm_running", 409,
			fmt.Sprintf("VM %s 的旧 QEMU 进程 %d 仍在运行，请先停止", vm.Name, oldPID)).
			WithDetail("id", vm.ID).WithDetail("pid", oldPID)
	}
	if vm.StartBlocked {
		return qmerr.New("vm_blocked", 409, "该虚拟机首版禁止启动").
			WithDetail("reasons", vm.StartBlockReasons)
	}

	// Ports must have been allocated at import/create time and stay stable.
	used := m.usedPortsExcluding(vm.ID)
	alloc := NewAllocatorWithProbe(m.cfg, nil)
	if vm.Display.VNCPort == 0 {
		return qmerr.New("invalid_port", 409, "VNC 端口尚未分配").WithDetail("id", vm.ID)
	}
	if err := alloc.Validate(PortVNC, vm.Display.VNCPort, used); err != nil {
		return err
	}
	if vm.Network != nil {
		for _, fwd := range vm.Network.HostFwd {
			if err := alloc.Validate(PortSSH, fwd.HostPort, used); err != nil {
				return err
			}
		}
	}
	for _, ser := range vm.Serial {
		if err := alloc.Validate(PortSerial, ser.Port, used); err != nil {
			return err
		}
	}
	if err := EnsureVars(m.cfg, vm); err != nil {
		m.recordError(vm.ID, err)
		return err
	}

	// External disk holders (UTM or another QEMU) win over anything we could do.
	paths := vmDiskPaths(vm)
	if hs, err := m.occupancy.Check(ctx, paths); err == nil {
		if busy := filterOwnHolders(hs, oldPID); len(busy) > 0 {
			var (
				firstPath string
				first     Holder
			)
			for path, holders := range busy {
				for _, h := range holders {
					if first.PID == 0 {
						firstPath, first = path, h
					}
				}
			}
			msg := fmt.Sprintf("磁盘被外部进程占用：PID %d（%s）", first.PID, HolderLabel(first.Command))
			if vm.Source == store.SourceUTM && IsUTMHolder(first.Command) {
				msg = fmt.Sprintf("该虚拟机正在 UTM 中运行，请先在 UTM 中停止它（PID %d）", first.PID)
			}
			return qmerr.New("external_busy", 409, msg).
				WithDetail("path", firstPath).
				WithDetail("pid", first.PID).
				WithDetail("command", first.Command).
				WithDetail("holders", flattenHolders(busy))
		}
	}
	for _, probe := range []struct {
		kind Kind
		port int
	}{
		{PortVNC, vm.Display.VNCPort},
	} {
		if err := ProbeBindable(m.cfg, vm, probe.port); err != nil {
			return qmerr.New("port_in_use", 409,
				fmt.Sprintf("%s 端口 %d 已被占用", probe.kind, probe.port)).
				WithDetail("port", probe.port).WithDetail("kind", string(probe.kind))
		}
	}
	if vm.Network != nil {
		for _, fwd := range vm.Network.HostFwd {
			if err := ProbeBindable(m.cfg, vm, fwd.HostPort); err != nil {
				return qmerr.New("port_in_use", 409,
					fmt.Sprintf("ssh 端口 %d 已被占用", fwd.HostPort)).
					WithDetail("port", fwd.HostPort).WithDetail("kind", string(PortSSH))
			}
		}
	}
	for _, ser := range vm.Serial {
		if err := ProbeBindable(m.cfg, vm, ser.Port); err != nil {
			return qmerr.New("port_in_use", 409,
				fmt.Sprintf("serial 端口 %d 已被占用", ser.Port)).
				WithDetail("port", ser.Port).WithDetail("kind", string(PortSerial))
		}
	}

	plan, err := BuildPlan(m.cfg, vm)
	if err != nil {
		return err
	}
	for _, dir := range []string{m.cfg.RunDir(vm.ID)} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return qmerr.Wrap("internal", 500, "创建运行目录失败", err).WithDetail("path", dir)
		}
		if err := os.Chmod(dir, 0o700); err != nil {
			return qmerr.Wrap("internal", 500, "设置运行目录权限失败", err).WithDetail("path", dir)
		}
	}
	if err := m.cfg.EnsureQMPDir(); err != nil {
		return qmerr.Wrap("internal", 500, "QMP 目录不可用", err)
	}
	// No QEMU of ours is running for this VM (state check above), so the files
	// are stale. Both paths are DSNs; strip the scheme or Remove silently
	// targets a file literally named "unix:/…".
	_ = os.Remove(strings.TrimPrefix(plan.QMPPath, "unix:"))
	// plan.QGAPath is a DSN ("unix:<path>", or "tcp:host:port" on Windows):
	// strip the scheme so the stale socket file is actually removed. The tcp
	// DSN is not a filesystem path, so the ignored Remove failure on Windows
	// is expected.
	_ = os.Remove(strings.TrimPrefix(plan.QGAPath, "unix:"))
	_ = os.Remove(plan.PIDPath)

	if err := WriteStartHeader(plan.LogPath, vm.ID, plan.Argv); err != nil {
		return qmerr.Wrap("internal", 500, "写入 QEMU 日志头失败", err)
	}
	proc, err := Spawn(m.cfg, plan.Argv, plan.LogPath)
	if err != nil {
		m.recordError(vm.ID, err)
		return qmerr.Wrap("qemu_start_failed", 500, "QEMU 启动失败", err)
	}

	m.mu.Lock()
	m.runtimes[vm.ID] = &Runtime{
		State:       StateStarting,
		PID:         proc.PID,
		StartedAt:   time.Now(),
		Adopted:     false,
		proc:        proc,
		Paths:       paths,
		QGAEndpoint: plan.QGAPath,
		BridgeMAC:   bridgeMAC(vm),
	}
	m.mu.Unlock()
	// A connection left over from an earlier run points at the old socket;
	// the next refresh must dial the channel this start created. Cached probe
	// answers are from the previous run too, so drop them and start a fresh
	// probing window.
	m.closeGuestAgent(vm.ID)
	m.clearGuestIPState(vm.ID)

	client, exited, err := m.waitForQMP(ctx, proc, plan.QMPPath)
	if exited != nil {
		ex := *exited
		// A signal death (Code == -1) on macOS is almost always the kernel's
		// TASK_EXC_GUARD_VM_FATAL guard around HVF's hv_vm_unmap, which QEMU
		// 11.x triggers unconditionally. Surface the signal and the two useful
		// next steps instead of a bare "exit code -1".
		detail := fmt.Sprintf("QEMU 启动后立即退出（code=%d）", ex.Code)
		startErr := qmerr.New("qemu_start_failed", 500, "QEMU 启动后立即退出").
			WithDetail("exit_code", ex.Code)
		if ex.Signal != "" {
			detail += "，signal=" + ex.Signal
			startErr = startErr.WithDetail("signal", ex.Signal).
				WithDetail("hint", "进程被信号终止：macOS 上多为 HVF 内核 guard（SIGKILL/SIGBUS）。"+
					"查看 ~/Library/Logs/DiagnosticReports 下 qemu-system 的报告；"+
					"运行 install-qemu --auto 安装管理器自带的 QEMU 10.2.2 后再试")
		}
		m.setErrorState(vm.ID, detail)
		cleanupRuntimeFiles(m.cfg, vm.ID)
		return startErr.WithDetail("log_tail", tailFile(plan.LogPath, 30))
	}
	if err != nil {
		m.killPID(proc.PID)
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			m.setErrorState(vm.ID, "启动被取消")
			cleanupRuntimeFiles(m.cfg, vm.ID)
			return qmerr.Wrap("qemu_start_failed", 500, "启动被取消", err)
		}
		m.setErrorState(vm.ID, qmerr.From(err).Message)
		cleanupRuntimeFiles(m.cfg, vm.ID)
		return qmerr.New("qemu_start_failed", 500, "QMP 未就绪："+qmerr.From(err).Message).
			WithDetail("log_tail", tailFile(plan.LogPath, 30))
	}
	if strings.HasPrefix(plan.QMPPath, "unix:") {
		_ = os.Chmod(strings.TrimPrefix(plan.QMPPath, "unix:"), 0o600)
	}
	if strings.HasPrefix(plan.QGAPath, "unix:") {
		_ = os.Chmod(strings.TrimPrefix(plan.QGAPath, "unix:"), 0o600)
	}
	statusCtx, statusCancel := context.WithTimeout(ctx, 5*time.Second)
	_, statusErr := client.Status(statusCtx)
	statusCancel()
	if statusErr != nil {
		_ = client.Close()
		m.killPID(proc.PID)
		m.setErrorState(vm.ID, qmerr.From(statusErr).Message)
		cleanupRuntimeFiles(m.cfg, vm.ID)
		return qmerr.New("qemu_start_failed", 500, "QMP query-status 失败").
			WithDetail("log_tail", tailFile(plan.LogPath, 30))
	}

	if !waitPIDFile(plan.PIDPath, proc.PID, 2*time.Second) {
		if err := os.WriteFile(plan.PIDPath, []byte(strconv.Itoa(proc.PID)+"\n"), 0o600); err != nil {
			_ = client.Close()
			m.killPID(proc.PID)
			m.setErrorState(vm.ID, "写入 pidfile 失败")
			cleanupRuntimeFiles(m.cfg, vm.ID)
			return qmerr.Wrap("qemu_start_failed", 500, "写入 pidfile 失败", err)
		}
	}
	// QEMU creates the pidfile with the process umask; the state files are 0600.
	_ = os.Chmod(plan.PIDPath, 0o600)

	m.mu.Lock()
	if rt := m.runtimes[vm.ID]; rt != nil {
		rt.State = StateRunning
		rt.QMPOK = true
		rt.LastError = ""
	}
	m.qmps[vm.ID] = client
	m.mu.Unlock()
	m.occupancy.Invalidate()
	// Refresh guest IPs right after start instead of waiting up to one 5 s
	// cycle; the loop performs the refresh so no concurrent writer races here.
	m.kickGuestIPs()
	return nil
}

// QMP readiness polling starts immediately after Spawn: the first dial runs
// without the old fixed 300 ms wait, and failed attempts back off from 10 ms to
// 25 ms. The StartupTimeout deadline, process-exit detection and context
// cancellation semantics are unchanged.
const (
	qmpPollInitialBackoff = 10 * time.Millisecond
	qmpPollMaxBackoff     = 25 * time.Millisecond
)

// exitResult turns a WaitCh receive into an Exit. A closed channel without a
// value (ok=false) still means the process exited, but its exit code is
// unknown: report -1 rather than reading the zero value, which would look
// like a clean exit.
func exitResult(ex Exit, ok bool) *Exit {
	if !ok {
		return &Exit{Code: -1, Err: errors.New("进程已退出，退出码未知")}
	}
	return &ex
}

// waitForQMP returns the QMP client, or the child's Exit if it died while
// waiting, or the last dial/context/timeout error.
func (m *Manager) waitForQMP(ctx context.Context, proc *Process, socketPath string) (*Client, *Exit, error) {
	deadline := time.Now().Add(m.cfg.StartupTimeout)
	backoff := qmpPollInitialBackoff
	var lastErr error
	for {
		select {
		case ex, ok := <-proc.WaitCh:
			return nil, exitResult(ex, ok), nil
		default:
		}
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		dialCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		client, err := Dial(dialCtx, socketPath, 2*time.Second)
		cancel()
		if err == nil {
			return client, nil, nil
		}
		lastErr = err
		select {
		case ex, ok := <-proc.WaitCh:
			return nil, exitResult(ex, ok), nil
		default:
		}
		if !processAlive(proc.PID) {
			select {
			case ex, ok := <-proc.WaitCh:
				return nil, exitResult(ex, ok), nil
			case <-time.After(100 * time.Millisecond):
			}
			return nil, nil, fmt.Errorf("QEMU 已退出：%w", lastErr)
		}
		if time.Now().After(deadline) {
			// Distinguish caller cancellation from "QMP never became ready":
			// a failed Dial attempt may wrap dialCtx's DeadlineExceeded, which
			// must not be mistaken for a cancelled start.
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, nil, ctxErr
			}
			return nil, nil, qmerr.New("qmp_unavailable", 500,
				fmt.Sprintf("等待 QMP 就绪超时（%s）：%v", m.cfg.StartupTimeout, lastErr))
		}
		select {
		case ex, ok := <-proc.WaitCh:
			return nil, exitResult(ex, ok), nil
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		case <-time.After(backoff):
		}
		if backoff < qmpPollMaxBackoff {
			backoff *= 2
			if backoff > qmpPollMaxBackoff {
				backoff = qmpPollMaxBackoff
			}
		}
	}
}

// Stop gracefully stops a VM. force skips system_powerdown.
func (m *Manager) Stop(ctx context.Context, vm *store.VM, force bool, timeout time.Duration) error {
	if vm == nil {
		return qmerr.New("invalid_argument", 400, "VM 记录为空")
	}
	lock := m.vmLock(vm.ID)
	lock.Lock()
	defer lock.Unlock()
	return m.stopLocked(ctx, vm.ID, force, timeout)
}

func (m *Manager) stopLocked(ctx context.Context, id string, force bool, timeout time.Duration) error {
	if timeout <= 0 {
		timeout = m.cfg.StopGrace
	}
	if timeout > 120*time.Second {
		timeout = 120 * time.Second
	}

	m.mu.Lock()
	rt := m.runtimes[id]
	retryableError := rt != nil && rt.State == StateError && rt.PID > 0 && processAlive(rt.PID)
	if rt == nil || (rt.State != StateRunning && rt.State != StateStarting && !retryableError) {
		m.mu.Unlock()
		return qmerr.New("vm_not_running", 409, "VM 未运行").WithDetail("id", id)
	}
	pid := rt.PID
	proc := rt.proc
	rt.State = StateStopping
	client := m.qmps[id]
	qmpOK := rt.QMPOK
	m.mu.Unlock()

	exited := func() bool {
		if pid <= 0 {
			return true
		}
		if proc != nil {
			select {
			case <-proc.WaitCh:
				return true
			default:
			}
		}
		return !processAlive(pid)
	}

	if !force && qmpOK && client != nil {
		pctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		_ = client.Powerdown(pctx)
		cancel()
		if waitCondition(exited, timeout) {
			return m.finishStop(id, nil)
		}
	}
	quitWait := 5 * time.Second
	if force {
		quitWait = 3 * time.Second
	}
	if client != nil && processAlive(pid) {
		qctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		_ = client.Quit(qctx)
		cancel()
		if waitCondition(exited, quitWait) {
			return m.finishStop(id, nil)
		}
	}
	if processAlive(pid) {
		_ = signalPID(pid, syscall.SIGTERM)
		if waitCondition(exited, 5*time.Second) {
			return m.finishStop(id, nil)
		}
	}
	if processAlive(pid) {
		_ = signalPID(pid, syscall.SIGKILL)
		if waitCondition(exited, 3*time.Second) {
			return m.finishStop(id, nil)
		}
	}
	if processAlive(pid) {
		m.mu.Lock()
		if rt := m.runtimes[id]; rt != nil {
			// Keep PID/proc so a later force-stop can retry; clearing them would
			// orphan a live QEMU process.
			rt.State = StateError
			rt.LastError = "停止超时，进程仍存活"
			rt.QMPOK = false
		}
		m.mu.Unlock()
		return qmerr.New("qemu_stop_timeout", 500,
			fmt.Sprintf("停止超时，QEMU 进程 %d 仍存活", pid)).WithDetail("pid", pid)
	}
	return m.finishStop(id, nil)
}

func (m *Manager) finishStop(id string, exitCode *int) error {
	m.mu.Lock()
	client := m.qmps[id]
	delete(m.qmps, id)
	if rt := m.runtimes[id]; rt != nil {
		rt.State = StateStopped
		rt.PID = 0
		rt.StartedAt = time.Time{}
		rt.QMPOK = false
		rt.LastError = ""
		rt.ExitCode = exitCode
		rt.proc = nil
	}
	m.mu.Unlock()
	m.closeGuestAgent(id)
	// A stopped VM must not expose the previous run's IP or probing state.
	m.clearGuestIPState(id)
	if client != nil {
		_ = client.Close()
	}
	m.metrics.forget(id)
	cleanupRuntimeFiles(m.cfg, id)
	m.occupancy.Invalidate()
	return nil
}

// Restart stops and starts under one VM lock.
func (m *Manager) Restart(ctx context.Context, vm *store.VM, timeout time.Duration) error {
	if vm == nil {
		return qmerr.New("invalid_argument", 400, "VM 记录为空")
	}
	lock := m.vmLock(vm.ID)
	lock.Lock()
	defer lock.Unlock()

	if err := m.stopLocked(ctx, vm.ID, false, timeout); err != nil {
		if !qmerr.IsCode(err, "vm_not_running") {
			return err
		}
	}
	return m.startLocked(ctx, vm)
}

// Reconcile adopts live QEMU processes after a manager restart. It never sends
// signals to them.
func (m *Manager) Reconcile(ctx context.Context) error {
	if m.st == nil {
		return nil
	}
	var allPaths []string
	for _, vm := range m.st.List() {
		paths := vmDiskPaths(vm)
		allPaths = append(allPaths, paths...)

		pidPath := m.cfg.PIDFile(vm.ID)
		pid := readPIDFile(pidPath)
		if pid <= 0 || !processAlive(pid) {
			cleanupRuntimeFiles(m.cfg, vm.ID)
			continue
		}
		if !m.commandMatches(ctx, pid, vm) {
			cleanupRuntimeFiles(m.cfg, vm.ID)
			continue
		}
		rt := &Runtime{
			State:       StateRunning,
			PID:         pid,
			Adopted:     true,
			Paths:       paths,
			QGAEndpoint: QGAEndpoint(m.cfg, vm),
			BridgeMAC:   bridgeMAC(vm),
		}
		if st, err := os.Stat(pidPath); err == nil {
			rt.StartedAt = st.ModTime()
		}
		dialCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		client, err := Dial(dialCtx, QMPEndpoint(m.cfg, vm), 2*time.Second)
		cancel()
		if err == nil {
			statusCtx, statusCancel := context.WithTimeout(ctx, 3*time.Second)
			_, statusErr := client.Status(statusCtx)
			statusCancel()
			if statusErr == nil {
				rt.QMPOK = true
				m.mu.Lock()
				m.qmps[vm.ID] = client
				m.mu.Unlock()
			} else {
				_ = client.Close()
			}
		}
		m.mu.Lock()
		m.runtimes[vm.ID] = rt
		m.mu.Unlock()
	}
	if len(allPaths) > 0 {
		// lsof failure is only a warning; QEMU image locks remain the last line
		// of defence.
		_, _ = m.occupancy.Check(ctx, allPaths)
	}
	return nil
}

func (m *Manager) commandMatches(ctx context.Context, pid int, vm *store.VM) bool {
	if m.cfg.Ps == "" {
		return false
	}
	psCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	out, err := execCommand(psCtx, m.cfg.Ps, "-p", strconv.Itoa(pid), "-ww", "-o", "command=")
	if err != nil {
		return false
	}
	cmdline := string(out)
	if !strings.Contains(cmdline, "-uuid "+vm.ID) &&
		!strings.Contains(cmdline, "-qmp "+QMPEndpoint(m.cfg, vm)) {
		return false
	}
	if !strings.Contains(cmdline, "qemu-system-aarch64") &&
		!strings.Contains(cmdline, filepath.Base(m.cfg.QEMUBin)) {
		return false
	}
	return true
}

// Shutdown closes QMP connections and stops monitoring. It never signals QEMU.
func (m *Manager) Shutdown() {
	m.mu.Lock()
	if m.quit != nil {
		close(m.quit)
		m.quit = nil
	}
	clients := make([]*Client, 0, len(m.qmps))
	for _, client := range m.qmps {
		clients = append(clients, client)
	}
	m.qmps = make(map[string]*Client)
	m.mu.Unlock()

	for _, client := range clients {
		_ = client.Close()
	}

	// Mark the manager shut down so a dial already in flight cannot install a
	// connection after this drain (guestAgentFor closes its own dial when it
	// sees the flag), then close every cached agent before waiting for the
	// guest-IP loop to exit.
	m.agentMu.Lock()
	m.shutdown = true
	agents := make([]*GuestAgent, 0, len(m.agents))
	for _, ga := range m.agents {
		agents = append(agents, ga)
	}
	m.agents = make(map[string]*GuestAgent)
	m.agentMu.Unlock()
	for _, ga := range agents {
		_ = ga.Close()
	}
	m.wg.Wait()
}

func (m *Manager) monitorLoop(quit <-chan struct{}) {
	defer m.wg.Done()
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	occTicker := time.NewTicker(5 * time.Second)
	defer occTicker.Stop()
	for {
		select {
		case <-quit:
			return
		case <-ticker.C:
			m.checkRuntimes()
		case <-occTicker.C:
			m.refreshOccupancy()
		}
	}
}

// metricsLoop samples running VMs off the request path. It is a separate
// goroutine from monitorLoop so a slow ps or QMP query cannot delay liveness
// checks or shutdown.
func (m *Manager) metricsLoop(quit <-chan struct{}) {
	defer m.wg.Done()
	ticker := time.NewTicker(metricsSampleInterval)
	defer ticker.Stop()
	for {
		select {
		case <-quit:
			return
		case <-ticker.C:
			m.sampleMetrics()
		}
	}
}

func (m *Manager) sampleMetrics() {
	targets := m.metricTargets()
	keep := make(map[string]bool, len(targets))
	for _, target := range targets {
		keep[target.ID] = true
	}
	m.metrics.sample(targets)
	m.metrics.prune(keep)
}

// metricTargets snapshots who should be sampled this round. Managed running
// VMs use their own PID and QMP channel. Externally started VMs have no QMP
// channel; only an unambiguous single disk holder can be attributed, and their
// disk rates stay unknown.
func (m *Manager) metricTargets() []metricTarget {
	m.mu.Lock()
	states := make(map[string]State, len(m.runtimes))
	pids := make(map[string]int, len(m.runtimes))
	clients := make(map[string]*Client, len(m.qmps))
	for id, rt := range m.runtimes {
		states[id] = rt.State
		pids[id] = rt.PID
	}
	for id, client := range m.qmps {
		clients[id] = client
	}
	m.mu.Unlock()

	targets := make([]metricTarget, 0, len(states))
	for id, state := range states {
		if state != StateRunning || pids[id] <= 0 {
			continue
		}
		targets = append(targets, metricTarget{ID: id, PID: pids[id], QMP: clients[id]})
	}
	if m.st == nil {
		return targets
	}
	for _, vm := range m.st.List() {
		switch states[vm.ID] {
		case StateRunning, StateStarting, StateStopping:
			continue
		}
		if pid, ok := uniqueHolderPID(m.occupancy.Cached(vmDiskPaths(vm))); ok {
			targets = append(targets, metricTarget{ID: vm.ID, PID: pid})
		}
	}
	return targets
}

func uniqueHolderPID(holders map[string][]Holder) (int, bool) {
	seen := make(map[int]bool)
	for _, list := range holders {
		for _, holder := range list {
			if holder.PID > 0 {
				seen[holder.PID] = true
			}
		}
	}
	if len(seen) != 1 {
		return 0, false
	}
	pid := 0
	for candidate := range seen {
		pid = candidate
	}
	return pid, pid > 0
}

// refreshOccupancy keeps the external-holder cache fresh for list views (5 s
// TTL, design.md §7.6).
func (m *Manager) refreshOccupancy() {
	if m.st == nil {
		return
	}
	var paths []string
	for _, vm := range m.st.List() {
		paths = append(paths, vmDiskPaths(vm)...)
	}
	if len(paths) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	_, _ = m.occupancy.Check(ctx, paths)
}

func (m *Manager) checkRuntimes() {
	type snap struct {
		id    string
		pid   int
		state State
		proc  *Process
	}
	m.mu.Lock()
	snaps := make([]snap, 0, len(m.runtimes))
	for id, rt := range m.runtimes {
		snaps = append(snaps, snap{id: id, pid: rt.PID, state: rt.State, proc: rt.proc})
	}
	m.mu.Unlock()

	for _, s := range snaps {
		aliveState := s.state == StateRunning || s.state == StateStarting || s.state == StateError
		if s.pid <= 0 || !aliveState {
			continue
		}
		if s.proc != nil {
			select {
			case ex, ok := <-s.proc.WaitCh:
				if ok {
					m.handleExit(s.id, ex)
				}
				continue
			default:
			}
		}
		if !processAlive(s.pid) {
			m.handleExit(s.id, Exit{Code: -1})
		}
	}
}

func (m *Manager) handleExit(id string, ex Exit) {
	lock := m.vmLock(id)
	if !lock.TryLock() {
		// A start/stop/restart holds the VM lock; the next tick will re-check.
		return
	}
	defer lock.Unlock()

	m.mu.Lock()
	rt := m.runtimes[id]
	if rt == nil || rt.State == StateStopping || rt.State == StateStopped {
		m.mu.Unlock()
		return
	}
	client := m.qmps[id]
	delete(m.qmps, id)
	code := ex.Code
	rt.PID = 0
	rt.QMPOK = false
	rt.proc = nil
	rt.ExitCode = &code
	if ex.Code == 0 {
		rt.State = StateStopped
		rt.LastError = ""
	} else {
		rt.State = StateError
		rt.LastError = fmt.Sprintf("QEMU 意外退出（code=%d）", ex.Code)
	}
	m.mu.Unlock()
	m.closeGuestAgent(id)
	// The process is gone; do not keep its last address for the next view.
	m.clearGuestIPState(id)
	if client != nil {
		_ = client.Close()
	}
	m.metrics.forget(id)
	cleanupRuntimeFiles(m.cfg, id)
	m.occupancy.Invalidate()
}

func (m *Manager) recordError(id string, err error) {
	msg := err.Error()
	var qe *qmerr.Error
	if errors.As(err, &qe) {
		msg = qe.Message
	}
	m.setErrorState(id, msg)
}

func (m *Manager) setErrorState(id, message string) {
	m.mu.Lock()
	rt := m.runtimes[id]
	if rt == nil {
		rt = &Runtime{}
		m.runtimes[id] = rt
	}
	rt.State = StateError
	rt.LastError = message
	rt.QMPOK = false
	rt.PID = 0
	rt.proc = nil
	m.mu.Unlock()
	m.metrics.forget(id)
}

func (m *Manager) killPID(pid int) {
	if !processAlive(pid) {
		return
	}
	_ = signalPID(pid, syscall.SIGTERM)
	if waitCondition(func() bool { return !processAlive(pid) }, 3*time.Second) {
		return
	}
	_ = signalPID(pid, syscall.SIGKILL)
	_ = waitCondition(func() bool { return !processAlive(pid) }, 3*time.Second)
}

func (m *Manager) vmLock(id string) *sync.Mutex {
	if v, ok := m.locks.Load(id); ok {
		return v.(*sync.Mutex)
	}
	lock := &sync.Mutex{}
	actual, _ := m.locks.LoadOrStore(id, lock)
	return actual.(*sync.Mutex)
}

func (m *Manager) usedPortsExcluding(id string) map[int]string {
	used := make(map[int]string)
	if m.st == nil {
		return used
	}
	for port, owner := range m.st.UsedPorts() {
		if owner != id {
			used[port] = owner
		}
	}
	return used
}

func vmDiskPaths(vm *store.VM) []string {
	if vm == nil {
		return nil
	}
	paths := make([]string, 0, len(vm.Disks)+1)
	for _, d := range vm.Disks {
		if d.Path != "" {
			paths = append(paths, d.Path)
		}
	}
	if vm.VarsSource == "utm" && vm.VarsPath != "" {
		paths = append(paths, vm.VarsPath)
	}
	return paths
}

func filterOwnHolders(hs map[string][]Holder, ownPID int) map[string][]Holder {
	out := make(map[string][]Holder)
	for path, holders := range hs {
		for _, h := range holders {
			if ownPID > 0 && h.PID == ownPID {
				continue
			}
			out[path] = append(out[path], h)
		}
	}
	return out
}

func flattenHolders(hs map[string][]Holder) []Holder {
	paths := make([]string, 0, len(hs))
	for path := range hs {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	var out []Holder
	for _, path := range paths {
		holders := append([]Holder(nil), hs[path]...)
		sort.Slice(holders, func(i, j int) bool { return holders[i].PID < holders[j].PID })
		out = append(out, holders...)
	}
	return out
}

func waitCondition(cond func() bool, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for {
		if cond() {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// cleanupRuntimeFiles removes manager bookkeeping after a QEMU is believed
// gone. It deliberately never unlinks the QMP socket: a stop/reconcile race can
// call this while the QEMU process is still alive, and a unix listener whose
// path was unlinked can never be reattached — disk stats and VNC client counts
// stay unknown until the VM is restarted. QEMU unlinks its own socket on a clean
// exit; startLocked removes a stale path immediately before the next spawn,
// where it has already verified that no QEMU of ours is running.
//
// The pidfile is only removed when its PID is no longer alive. Keeping it for a
// live process preserves adoption across a manager restart.
func cleanupRuntimeFiles(cfg config.Config, id string) {
	pidPath := cfg.PIDFile(id)
	if pid := readPIDFile(pidPath); pid > 0 && processAlive(pid) {
		return
	}
	_ = os.Remove(pidPath)
}
func readPIDFile(path string) int {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 0 {
		return 0
	}
	return pid
}

func waitPIDFile(path string, pid int, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for {
		if readPIDFile(path) == pid {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func tailFile(path string, lines int) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	all := strings.Split(string(data), "\n")
	if len(all) > lines {
		all = all[len(all)-lines:]
	}
	return strings.Join(all, "\n")
}

func execCommand(ctx context.Context, name string, args ...string) ([]byte, error) {
	return exec.CommandContext(ctx, name, args...).Output()
}
