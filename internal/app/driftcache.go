package app

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"time"

	"qemu-manager/internal/store"
)

// The UTM drift verdict cache is persisted to StateDir/utm_drift_cache.json so
// a restart does not re-run plutil for every unchanged bundle. The schema is
// versioned; an unreadable, corrupt or unknown-version file is ignored with one
// warning instead of blocking startup.

const (
	driftCacheFileName = "utm_drift_cache.json"
	// Version 2 added the per-entry "ok" flag. Version 1 files (dev builds
	// before the flag) must be ignored: their missing ok loads as false and
	// would be trusted as a cached failure forever, so they are re-warmed.
	driftCacheSchemaVersion = 2
	// utmDriftWarmConcurrency bounds parallel config.plist parses during list
	// prewarm and startup warmup.
	utmDriftWarmConcurrency = 4
)

// driftCacheDiskEntry is one persisted verdict, keyed by VM ID in the file.
// OK is false when the stored verdict came from a failed parse; readers must
// treat ok=false as "unknown", never as "unchanged". Files predating this flag
// are rejected by the schema version check instead.
type driftCacheDiskEntry struct {
	MtimeUnixNano int64  `json:"mtime_unix_nano"`
	Size          int64  `json:"size"`
	Changed       bool   `json:"changed"`
	OK            bool   `json:"ok"`
	BaseSHA       string `json:"base_sha"`
}

// driftCacheDiskFile is the on-disk utm_drift_cache.json shape.
type driftCacheDiskFile struct {
	Version int                            `json:"version"`
	Entries map[string]driftCacheDiskEntry `json:"entries"`
}

func driftCachePath(stateDir string) string {
	return filepath.Join(stateDir, driftCacheFileName)
}

// loadDriftCache replaces the in-memory cache with the persisted verdicts. A
// missing file is the normal first run; any read/parse/version error warns once
// and leaves the cache empty so the service still starts. Only New calls it,
// before the service is shared with other goroutines.
func (s *Service) loadDriftCache() {
	path := driftCachePath(s.cfg.StateDir)
	data, err := os.ReadFile(path)
	if err != nil {
		if !os.IsNotExist(err) {
			s.log.Warn("utm drift cache unreadable, starting empty", "path", path, "error", err)
		}
		return
	}
	var disk driftCacheDiskFile
	if err := json.Unmarshal(data, &disk); err != nil {
		s.log.Warn("utm drift cache corrupt, starting empty", "path", path, "error", err)
		return
	}
	if disk.Version != driftCacheSchemaVersion {
		s.log.Warn("utm drift cache version unsupported, starting empty",
			"path", path, "version", disk.Version)
		return
	}
	loaded := make(map[string]driftVerdict, len(disk.Entries))
	for id, entry := range disk.Entries {
		loaded[id] = driftVerdict{
			mtime:   time.Unix(0, entry.MtimeUnixNano),
			size:    entry.Size,
			changed: entry.Changed,
			ok:      entry.OK,
			baseSHA: entry.BaseSHA,
		}
	}
	s.driftMu.Lock()
	s.driftCache = loaded
	s.driftMu.Unlock()
}

// persistDriftCache atomically rewrites utm_drift_cache.json from the current
// in-memory cache. driftSaveMu serializes the snapshot+marshal+fsync+rename so
// an older snapshot can never overwrite a newer one, while the snapshot is
// copied under driftMu only for the map read: cache hits and in-flight dedup
// never wait for disk I/O. Lock order is driftSaveMu -> driftMu, never reverse.
// Failures are logged and never surface to callers: a missing/stale cache file
// only costs a re-parse on the next check.
func (s *Service) persistDriftCache() {
	s.driftSaveMu.Lock()
	defer s.driftSaveMu.Unlock()
	s.driftMu.Lock()
	entries := make(map[string]driftCacheDiskEntry, len(s.driftCache))
	for id, v := range s.driftCache {
		entries[id] = driftCacheDiskEntry{
			MtimeUnixNano: v.mtime.UnixNano(),
			Size:          v.size,
			Changed:       v.changed,
			OK:            v.ok,
			BaseSHA:       v.baseSHA,
		}
	}
	s.driftMu.Unlock()
	data, err := json.MarshalIndent(driftCacheDiskFile{
		Version: driftCacheSchemaVersion,
		Entries: entries,
	}, "", "  ")
	if err != nil {
		s.log.Warn("marshal utm drift cache failed", "error", err)
		return
	}
	path := driftCachePath(s.cfg.StateDir)
	if err := writeFileAtomic(path, data); err != nil {
		s.log.Warn("save utm drift cache failed", "path", path, "error", err)
	}
}

// WarmUTMDrift pre-parses every UTM VM's config.plist in the background so the
// first list poll hits warm cache entries. It returns early when ctx is
// cancelled; individual parses still use utmConfigDrifted's own 3 s timeout.
func (s *Service) WarmUTMDrift(ctx context.Context) {
	if ctx == nil {
		ctx = context.Background()
	}
	s.warmUTMDriftVMs(ctx, s.store.List())
}

// warmUTMDriftVMs runs utmConfigDrifted concurrently (bounded to
// utmDriftWarmConcurrency) for every VM carrying a UTM path and imported config
// hash. No caller lock is held here; each check only takes driftMu around its
// cache entry, never around parseBundle.
func (s *Service) warmUTMDriftVMs(ctx context.Context, vms []*store.VM) {
	var wg sync.WaitGroup
	sem := make(chan struct{}, utmDriftWarmConcurrency)
	for _, vm := range vms {
		if vm.UTMPath == "" || vm.UTMConfigSHA256 == "" {
			continue
		}
		if ctx.Err() != nil {
			break
		}
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			wg.Wait()
			return
		}
		wg.Add(1)
		go func(vm *store.VM) {
			defer wg.Done()
			defer func() { <-sem }()
			if ctx.Err() != nil {
				return
			}
			s.utmConfigDrifted(vm)
		}(vm)
	}
	wg.Wait()
}
