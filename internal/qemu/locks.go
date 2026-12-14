package qemu

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Holder is one external process holding a disk/vars file open.
type Holder struct {
	PID     int    `json:"pid"`
	Command string `json:"command"`
}

// HolderLabel shortens a holder command line to the program name for display.
// The full command line is hundreds of characters for a UTM-launched QEMU and
// would swamp a one-line warning; the PID stays in the message so the process
// can still be identified.
func HolderLabel(command string) string {
	fields := strings.Fields(command)
	if len(fields) == 0 {
		return "未知进程"
	}
	name := filepath.Base(fields[0])
	const maxLen = 48
	if runes := []rune(name); len(runes) > maxLen {
		name = string(runes[:maxLen]) + "…"
	}
	return name
}

// IsUTMHolder reports whether the holder was started by UTM (its launcher or
// the qemu binary shipped inside UTM.app). UTM-managed VMs are normally run
// from UTM, so the caller can phrase that as a plain fact instead of an error.
func IsUTMHolder(command string) bool {
	return strings.Contains(command, "UTM.app/")
}

// CheckDisks runs lsof for the given paths and enriches holders with ps.
//
// lsof exits 1 when at least one requested path is not open, even though it
// still prints the holders of the other paths (measured on macOS). Both 0 and 1
// therefore carry a usable result, and exit 1 is not "no matches": it may be
// "some matches, some paths untouched". Only other exit codes, or a failure to
// run lsof at all, are errors.
func CheckDisks(ctx context.Context, lsof, ps string, paths []string) (map[string][]Holder, error) {
	cleaned := cleanPaths(paths)
	if len(cleaned) == 0 {
		return map[string][]Holder{}, nil
	}
	if lsof == "" {
		return nil, fmt.Errorf("lsof path is not configured")
	}
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()

	args := append([]string{"-nP", "-Fpcfn", "--"}, cleaned...)
	cmd := exec.CommandContext(ctx, lsof, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) {
			return nil, fmt.Errorf("lsof failed: %w", err)
		}
		// Exit code 1 still has a valid stdout: lsof reports 1 whenever any
		// requested path was not open. Parse it below like exit 0.
		if exitErr.ExitCode() != 1 {
			return nil, fmt.Errorf("lsof failed (%d): %s", exitErr.ExitCode(), strings.TrimSpace(stderr.String()))
		}
	}

	holders := parseLsofOutput(string(out))
	enrichWithPs(ctx, ps, holders)
	// lsof canonicalises paths (on macOS /var -> /private/var), so accept both
	// the requested spelling and its symlink-resolved form.
	aliases := make(map[string]string, len(cleaned)*2)
	for _, p := range cleaned {
		aliases[pathKey(p)] = p
		if resolved, err := filepath.EvalSymlinks(p); err == nil && resolved != p {
			aliases[pathKey(resolved)] = p
		}
	}
	result := make(map[string][]Holder)
	for key, hs := range holders {
		requested, ok := aliases[key]
		if !ok || len(hs) == 0 {
			continue
		}
		result[requested] = append(result[requested], hs...)
	}
	return result, nil
}

func cleanPaths(paths []string) []string {
	seen := make(map[string]struct{}, len(paths))
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		p = filepath.Clean(p)
		key := pathKey(p)
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, p)
	}
	return out
}

func pathKey(p string) string { return strings.ToLower(filepath.Clean(p)) }

// parseLsofOutput parses "-Fpcfn" records. lsof's "f" is the file descriptor
// number, so the path must come from the following "n" line.
func parseLsofOutput(out string) map[string][]Holder {
	result := make(map[string][]Holder)
	pid := 0
	command := ""
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimRight(line, "\r")
		if line == "" {
			continue
		}
		switch line[0] {
		case 'p':
			pid, _ = strconv.Atoi(line[1:])
			command = ""
		case 'c':
			command = line[1:]
		case 'n':
			if pid <= 0 {
				continue
			}
			key := pathKey(line[1:])
			dup := false
			for _, h := range result[key] {
				if h.PID == pid {
					dup = true
					break
				}
			}
			if !dup {
				result[key] = append(result[key], Holder{PID: pid, Command: command})
			}
		}
	}
	return result
}

func enrichWithPs(ctx context.Context, ps string, holders map[string][]Holder) {
	if ps == "" || len(holders) == 0 {
		return
	}
	pids := make(map[int]struct{})
	for _, hs := range holders {
		for _, h := range hs {
			pids[h.PID] = struct{}{}
		}
	}
	if len(pids) == 0 {
		return
	}
	list := make([]string, 0, len(pids))
	for pid := range pids {
		list = append(list, strconv.Itoa(pid))
	}
	sort.Slice(list, func(i, j int) bool {
		a, _ := strconv.Atoi(list[i])
		b, _ := strconv.Atoi(list[j])
		return a < b
	})

	psCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	cmd := exec.CommandContext(psCtx, ps, "-p", strings.Join(list, ","), "-o", "pid=,command=")
	out, err := cmd.Output()
	if err != nil {
		return
	}
	cmds := make(map[int]string)
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		fields := strings.SplitN(line, " ", 2)
		pid, err := strconv.Atoi(strings.TrimSpace(fields[0]))
		if err != nil {
			continue
		}
		if len(fields) == 2 {
			cmds[pid] = strings.TrimSpace(fields[1])
		}
	}
	for path, hs := range holders {
		for i := range hs {
			if full, ok := cmds[hs[i].PID]; ok && full != "" {
				hs[i].Command = full
			}
		}
		holders[path] = hs
	}
}

// Occupancy caches lsof results for 5 s. Start and Reconcile force a refresh;
// list views read the cache only.
type Occupancy struct {
	lsof string
	ps   string
	ttl  time.Duration

	mu     sync.Mutex
	cached map[string][]Holder
	at     time.Time
}

// NewOccupancy returns a cache with the documented 5 s TTL.
func NewOccupancy(lsof, ps string) *Occupancy {
	return &Occupancy{
		lsof:   lsof,
		ps:     ps,
		ttl:    5 * time.Second,
		cached: make(map[string][]Holder),
	}
}

// Check always runs lsof and updates the cache.
func (o *Occupancy) Check(ctx context.Context, paths []string) (map[string][]Holder, error) {
	res, err := CheckDisks(ctx, o.lsof, o.ps, paths)
	if err != nil {
		return nil, err
	}
	o.mu.Lock()
	o.cached = res
	o.at = time.Now()
	o.mu.Unlock()
	return res, nil
}

// Cached returns the last lsof result for paths when it is still fresh.
func (o *Occupancy) Cached(paths []string) map[string][]Holder {
	o.mu.Lock()
	defer o.mu.Unlock()
	if time.Since(o.at) > o.ttl {
		return nil
	}
	wanted := make(map[string]string) // lower-case key -> requested spelling
	for _, p := range cleanPaths(paths) {
		wanted[pathKey(p)] = p
	}
	result := make(map[string][]Holder)
	for cachedPath, holders := range o.cached {
		orig, ok := wanted[pathKey(cachedPath)]
		if !ok || len(holders) == 0 {
			continue
		}
		result[orig] = append([]Holder(nil), holders...)
	}
	return result
}

// Invalidate drops the cache.
func (o *Occupancy) Invalidate() {
	o.mu.Lock()
	o.cached = make(map[string][]Holder)
	o.at = time.Time{}
	o.mu.Unlock()
}
