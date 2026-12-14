package qemu

import (
	"context"
	"strings"
	"sync"
	"time"
)

const (
	// metricsSampleInterval matches the UI's 2 s list poll. Sampling less often
	// makes the numbers look frozen; more often only burns ps/QMP time.
	metricsSampleInterval = 2 * time.Second
	// metricsQueryTimeout bounds one ps or QMP query. The QMP connection is
	// shared with stop/shutdown commands, so a wedged QEMU must not hold it for
	// long enough to make those feel slow.
	metricsQueryTimeout = 300 * time.Millisecond
	// metricsStaleAfter is five missed rounds. A successful value older than
	// this is reported as unknown instead of showing a frozen number.
	metricsStaleAfter = 10 * time.Second
)

// VMStats is the latest sampled resource usage of one VM. CPUKnown and
// DiskKnown are false when no fresh sample exists; callers must render that as
// unknown, never as zero.
type VMStats struct {
	CPUPct       float64 `json:"cpu_pct"`
	CPUKnown     bool    `json:"cpu_known"`
	DiskReadBPS  float64 `json:"disk_read_bps"`
	DiskWriteBPS float64 `json:"disk_write_bps"`
	DiskKnown    bool    `json:"disk_known"`
	// SampledAt is the newest successful sample behind the known values.
	SampledAt time.Time `json:"sampled_at"`
}

// metricTarget is one VM that should be sampled in a round. QMP is nil for
// externally started VMs and for any VM without a manager-owned channel.
type metricTarget struct {
	ID  string
	PID int
	QMP *Client
}

// vmMetricState keeps the previous cumulative counters for one VM. CPU and
// disk carry independent validity because either source can fail alone.
type vmMetricState struct {
	pid int

	cpuPrevTotal time.Duration
	cpuPrevAt    time.Time
	cpuPrevValid bool

	cpuPct   float64
	cpuAt    time.Time
	cpuValid bool

	diskPrevRead  int64
	diskPrevWrite int64
	diskPrevAt    time.Time
	diskPrevValid bool

	diskReadBPS  float64
	diskWriteBPS float64
	diskAt       time.Time
	diskValid    bool
}

// metricsSampler owns per-VM previous samples and turns cumulative counters
// into rates. The platform clock and QMP query are function fields so tests can
// drive them without a real ps or QEMU.
type metricsSampler struct {
	psPath string

	now        func() time.Time
	cpuTime    func(context.Context, string, int) (time.Duration, error)
	blockstats func(context.Context, *Client) ([]BlockStats, error)

	mu     sync.Mutex
	states map[string]*vmMetricState
}

func newMetricsSampler(psPath string) *metricsSampler {
	return &metricsSampler{
		psPath:  psPath,
		now:     time.Now,
		cpuTime: processCPUTime,
		blockstats: func(ctx context.Context, client *Client) ([]BlockStats, error) {
			if client == nil {
				return nil, nil
			}
			return client.QueryBlockstats(ctx)
		},
		states: make(map[string]*vmMetricState),
	}
}

// sample refreshes every target once. It does not prune: the caller keeps the
// set of live VMs and calls prune so a VM can be forgotten exactly when it
// stops.
func (s *metricsSampler) sample(targets []metricTarget) {
	for _, target := range targets {
		s.sampleTarget(target, s.now())
	}
}

func (s *metricsSampler) sampleTarget(t metricTarget, now time.Time) {
	s.mu.Lock()
	state := s.states[t.ID]
	if state == nil {
		state = &vmMetricState{}
		s.states[t.ID] = state
	}
	if state.pid != t.PID {
		// PID reuse must not mix two processes' cumulative CPU time.
		state.pid = t.PID
		state.cpuPrevTotal = 0
		state.cpuPrevAt = time.Time{}
		state.cpuPrevValid = false
		state.cpuValid = false
	}
	s.mu.Unlock()

	var cpuTotal time.Duration
	cpuOK := false
	if t.PID > 0 {
		ctx, cancel := context.WithTimeout(context.Background(), metricsQueryTimeout)
		total, err := s.cpuTime(ctx, s.psPath, t.PID)
		cancel()
		if err == nil {
			cpuTotal, cpuOK = total, true
		}
	}

	var diskRead, diskWrite int64
	diskOK := false
	if t.QMP != nil {
		ctx, cancel := context.WithTimeout(context.Background(), metricsQueryTimeout)
		entries, err := s.blockstats(ctx, t.QMP)
		cancel()
		if err == nil {
			diskRead, diskWrite = sumDriveBytes(entries)
			diskOK = true
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	// forget may have removed and recreated the state while the IO ran.
	if s.states[t.ID] != state {
		return
	}

	if t.PID > 0 && cpuOK {
		if state.cpuPrevValid {
			elapsed := now.Sub(state.cpuPrevAt)
			if pct, ok := cpuPercent(state.cpuPrevTotal, cpuTotal, elapsed); ok {
				state.cpuPct, state.cpuAt, state.cpuValid = pct, now, true
			} else {
				state.cpuValid = false
			}
		} else {
			// First sample: a cumulative value is not a rate.
			state.cpuValid = false
		}
		state.cpuPrevTotal, state.cpuPrevAt, state.cpuPrevValid = cpuTotal, now, true
	} else {
		// A failed read publishes unknown, but the previous cumulative value is
		// kept so a later success still differentiates across the gap.
		state.cpuValid = false
		if t.PID <= 0 {
			state.cpuPrevValid = false
		}
	}

	if t.QMP != nil && diskOK {
		if state.diskPrevValid {
			elapsed := now.Sub(state.diskPrevAt)
			if read, write, ok := diskRates(state.diskPrevRead, state.diskPrevWrite, diskRead, diskWrite, elapsed); ok {
				state.diskReadBPS, state.diskWriteBPS, state.diskAt, state.diskValid = read, write, now, true
			} else {
				state.diskValid = false
			}
		} else {
			state.diskValid = false
		}
		state.diskPrevRead, state.diskPrevWrite = diskRead, diskWrite
		state.diskPrevAt, state.diskPrevValid = now, true
	} else {
		// No channel or a failed query: disk is unknown, never a stale number.
		state.diskValid = false
		if t.QMP == nil {
			state.diskPrevValid = false
		}
	}
}

// snapshot returns the currently fresh values for id. It only reads memory.
func (s *metricsSampler) snapshot(id string) VMStats {
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	state := s.states[id]
	if state == nil {
		return VMStats{}
	}
	var out VMStats
	if state.cpuValid && fresh(now, state.cpuAt) {
		out.CPUPct = state.cpuPct
		out.CPUKnown = true
		out.SampledAt = state.cpuAt
	}
	if state.diskValid && fresh(now, state.diskAt) {
		out.DiskReadBPS = state.diskReadBPS
		out.DiskWriteBPS = state.diskWriteBPS
		out.DiskKnown = true
		if state.diskAt.After(out.SampledAt) {
			out.SampledAt = state.diskAt
		}
	}
	return out
}

// forget drops one VM's history. Called when its QEMU process is gone so a
// reused PID can never be mistaken for a continuation.
func (s *metricsSampler) forget(id string) {
	s.mu.Lock()
	delete(s.states, id)
	s.mu.Unlock()
}

// prune drops every VM not in keep, covering stop paths that do not go through
// finishStop/handleExit (for example a stop request that timed out).
func (s *metricsSampler) prune(keep map[string]bool) {
	s.mu.Lock()
	for id := range s.states {
		if !keep[id] {
			delete(s.states, id)
		}
	}
	s.mu.Unlock()
}

// fresh reports whether a sample at at may still be shown at now. A clock that
// moved backwards also makes the value stale.
func fresh(now, at time.Time) bool {
	if at.IsZero() {
		return false
	}
	age := now.Sub(at)
	return age >= 0 && age <= metricsStaleAfter
}

// cpuPercent turns a cumulative CPU-time delta into percent of one core.
// elapsed <= 0 or a negative delta (clock rollback / PID reuse) is rejected
// rather than clamped, so the caller can publish unknown.
func cpuPercent(prev, cur time.Duration, elapsed time.Duration) (float64, bool) {
	if elapsed <= 0 || prev < 0 || cur < 0 || cur < prev {
		return 0, false
	}
	return float64(cur-prev) / float64(elapsed) * 100, true
}

// diskRates turns cumulative byte counters into bytes per second. Negative
// deltas mean the counter restarted or the clock moved backwards; both are
// unknown, never negative rates.
func diskRates(prevRead, prevWrite, curRead, curWrite int64, elapsed time.Duration) (float64, float64, bool) {
	if elapsed <= 0 || prevRead < 0 || prevWrite < 0 || curRead < prevRead || curWrite < prevWrite {
		return 0, 0, false
	}
	seconds := elapsed.Seconds()
	return float64(curRead-prevRead) / seconds, float64(curWrite-prevWrite) / seconds, true
}

// sumDriveBytes totals only the manager's data disks, whose QMP device names
// are drive0, drive1, ... CD-ROMs, pflash and parent nodes are excluded.
func sumDriveBytes(entries []BlockStats) (int64, int64) {
	var read, write int64
	for _, entry := range entries {
		if !isDriveDevice(entry.Device) {
			continue
		}
		read += entry.Stats.RdBytes
		write += entry.Stats.WrBytes
	}
	return read, write
}

func isDriveDevice(device string) bool {
	const prefix = "drive"
	if !strings.HasPrefix(device, prefix) || len(device) == len(prefix) {
		return false
	}
	for i := len(prefix); i < len(device); i++ {
		if device[i] < '0' || device[i] > '9' {
			return false
		}
	}
	return true
}
