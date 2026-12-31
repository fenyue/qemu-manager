// Package app is the orchestration layer between HTTP handlers and the store /
// QEMU lifecycle packages. It owns the API-facing DTOs and keeps HTTP code free
// of filesystem and process details.
package app

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"qemu-manager/internal/config"
	"qemu-manager/internal/qemu"
	"qemu-manager/internal/qmerr"
	"qemu-manager/internal/store"
	"qemu-manager/internal/utm"
)

// PortAllocator is the port allocation seam; *qemu.Allocator satisfies it.
type PortAllocator interface {
	Assign(vm *store.VM, used map[int]string) error
	Validate(kind qemu.Kind, port int, used map[int]string) error
}

// Service implements the app side of design.md §2.1.
type Service struct {
	cfg      config.Config
	store    *store.Store
	mgr      qemu.Controller
	log      *slog.Logger
	alloc    PortAllocator
	remote   *RemoteManager
	settings *settingsStore

	started time.Time
	now     func() time.Time

	// qemuVerMu/qemuVersion cache the one-shot qemu-img --version answer for
	// ServerInfo; failures stay uncached and retry on the next call.
	qemuVerMu   sync.Mutex
	qemuVersion string

	// Test seams for external side effects. New installs the real
	// implementations; package-local tests replace them.
	createDisk    func(ctx context.Context, path string, sizeGB int) error
	ensureVars    func(vm *store.VM) error
	diskFree      func(path string) (free, total int64, err error)
	launchViewer  func(binary, address string) error
	findViewer    func(address string) (pid int, ok bool)
	focusViewer   func(name string, pid int) error
	openURL       func(url string) error
	versionOutput func(ctx context.Context, path string) (string, error)
	parseBundle   func(ctx context.Context, path string) (*utm.Bundle, error)
	newNormalizer func() *utm.Normalizer

	importMu sync.Mutex
	assignMu sync.Mutex
	// actionLocks serialises multi-step start/restart per VM. Restart spans a
	// stop and a start outside one manager lock, so an app-level guard keeps a
	// concurrent start from slipping into that window.
	actionLocks sync.Map // map[string]*sync.Mutex

	// probeBindable and portHolder are test seams; New installs the qemu
	// implementations that probe the real bind addresses and query lsof.
	probeBindable func(vm *store.VM, port int) error
	portHolder    func(port int) string

	// driftMu guards driftCache and driftInflight only; parseBundle never runs
	// under it (it shells out to plutil and can take seconds). Disk
	// serialization/fsync runs under driftSaveMu, never while holding driftMu;
	// lock order is always driftSaveMu -> driftMu, never reverse.
	driftMu       sync.Mutex
	driftCache    map[string]driftVerdict
	driftInflight map[string]chan struct{}
	driftSaveMu   sync.Mutex

	// refreshInterval drives RunBackgroundRefresh (default 30 s; tests shorten
	// it). refreshThrottle bounds RefreshRemote repeat calls (default 5 s; tests
	// may disable it).
	refreshInterval time.Duration
	refreshThrottle time.Duration

	remoteRefreshMu      sync.Mutex
	lastRemoteRefresh    time.Time
	lastRemoteRefreshRes RemoteSyncResult
	lastRemoteRefreshErr error
}

const (
	defaultRefreshInterval = 30 * time.Second
	defaultRefreshThrottle = 5 * time.Second
)

// driftVerdict memoises the expensive "did config.plist change" check for one
// (mtime,size,baseSHA) triple, so the 2 s list poll does not spawn plutil
// repeatedly. baseSHA is the stored UTMConfigSHA256 the verdict was computed
// against: a reset/re-import that changes it must not reuse the old verdict.
// ok is false when the parse failed; failures are cached under the same key so
// callers consistently get (false, false) = "unknown" instead of mistaking a
// failed parse for "unchanged".
type driftVerdict struct {
	mtime   time.Time
	size    int64
	changed bool
	ok      bool
	baseSHA string
}

// New builds a service bound to cfg, the persistent store and a lifecycle
// controller. log may be nil, in which case slog.Default is used.
func New(cfg config.Config, st *store.Store, mgr qemu.Controller, log *slog.Logger) *Service {
	if log == nil {
		log = slog.Default()
	}
	s := &Service{
		cfg:             cfg,
		store:           st,
		mgr:             mgr,
		log:             log,
		alloc:           qemu.NewAllocator(cfg),
		remote:          newRemoteManager(cfg, log),
		settings:        newSettingsStore(cfg.StateDir, log),
		started:         time.Now(),
		now:             time.Now,
		driftCache:      make(map[string]driftVerdict),
		driftInflight:   make(map[string]chan struct{}),
		refreshInterval: defaultRefreshInterval,
		refreshThrottle: defaultRefreshThrottle,
	}
	// 启动时读取并校验 settings.json：旧版/损坏文件在此记录告警并回退默认配置。
	// 网段扫描配置已从设置页移除，不再向 qemu.Manager 推送扫描配置。
	s.settings.Load()
	// 加载持久化的 UTM 漂移缓存：文件损坏/版本不符只告警一次，不阻止启动。
	s.loadDriftCache()
	s.probeBindable = func(vm *store.VM, port int) error {
		return qemu.ProbeBindable(cfg, vm, port)
	}
	s.portHolder = qemu.PortHolder
	s.createDisk = func(ctx context.Context, path string, sizeGB int) error {
		return runQEMUImgCreate(ctx, cfg.QEMUImg, path, sizeGB)
	}
	s.ensureVars = func(vm *store.VM) error {
		return utm.EnsureVars(cfg.FirmwareVars, vm)
	}
	s.diskFree = statfsFree
	initDisplayHooks(s)
	s.versionOutput = commandVersion
	s.parseBundle = utm.ParseBundle
	s.newNormalizer = func() *utm.Normalizer {
		return &utm.Normalizer{
			Prober:       utm.NewQemuImgProber(cfg.QEMUImg),
			VarsDir:      cfg.VarsDir(),
			VarsTemplate: cfg.FirmwareVars,
		}
	}
	return s
}

// List returns every VM with live runtime state and dynamic warnings.
func (s *Service) List(ctx context.Context) ([]VMView, error) {
	if err := ctx.Err(); err != nil {
		return nil, qmerr.Wrap("internal", 500, "请求已取消", err)
	}
	vms := s.store.List()
	// Pre-parse UTM configs concurrently before the sequential view pass, so
	// each view reads a warm cache entry instead of spawning plutil inline.
	s.warmUTMDriftVMs(ctx, vms)
	views := make([]VMView, 0, len(vms))
	for _, vm := range vms {
		views = append(views, s.view(vm, s.mgr.Runtime(vm.ID)))
	}
	return views, nil
}

// RefreshLocalDiskUsage stats every local VM's disk files and persists
// ActualSizeBytes when it changed. Remote records and CD-ROMs are untouched;
// VirtualSizeBytes is never rewritten. A missing file is skipped (the Missing
// flag is maintained elsewhere).
func (s *Service) RefreshLocalDiskUsage() {
	s.refreshLocalDiskUsageFor(nil)
}

// refreshLocalDiskUsageFor refreshes all local VMs, or just one when only is
// non-nil.
func (s *Service) refreshLocalDiskUsageFor(only *store.VM) {
	var vms []*store.VM
	if only != nil {
		vms = []*store.VM{only}
	} else {
		vms = s.store.List()
	}
	for _, vm := range vms {
		if vm.Remote != nil {
			continue
		}
		sizes := make(map[string]int64)
		for _, d := range vm.Disks {
			if d.Media != "disk" {
				continue
			}
			info, err := os.Stat(d.Path)
			if err != nil || info.IsDir() {
				continue
			}
			if info.Size() != d.ActualSizeBytes {
				sizes[d.Path] = info.Size()
			}
		}
		if len(sizes) == 0 {
			continue
		}
		_, err := s.store.Update(vm.ID, func(u *store.VM) error {
			for i := range u.Disks {
				d := &u.Disks[i]
				if d.Media != "disk" {
					continue
				}
				if size, ok := sizes[d.Path]; ok {
					d.ActualSizeBytes = size
				}
			}
			return nil
		})
		if err != nil {
			s.log.Warn("local disk usage refresh failed", "vm", vm.ID, "err", err)
		}
	}
}

// RunBackgroundRefresh runs one refresh immediately, then repeats every
// refreshInterval until ctx is cancelled. Remote failures are logged and never
// interrupt the loop; the stored state stays untouched on failure.
func (s *Service) RunBackgroundRefresh(ctx context.Context) {
	s.runRefreshOnce(ctx)
	interval := s.refreshInterval
	if interval <= 0 {
		interval = defaultRefreshInterval
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.runRefreshOnce(ctx)
		}
	}
}

func (s *Service) runRefreshOnce(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	// 先刷本地磁盘，再刷远程：远程 SSH 可能耗时，不能拖慢本地大小更新。
	s.RefreshLocalDiskUsage()
	if ctx.Err() != nil {
		return
	}
	// 未配置远程主机时后台循环静默跳过，不调用 SSH 也不记 Warn。
	if strings.TrimSpace(s.remote.Config().Host) == "" {
		return
	}
	if _, err := s.RefreshRemote(ctx); err != nil && ctx.Err() == nil {
		s.log.Warn("remote background refresh failed", "err", err)
	}
}

// VNCClients exposes the controller's QMP client list to the HTTP layer, which
// attributes each client to a browser console by its source endpoint.
func (s *Service) VNCClients(ctx context.Context, id string) ([]qemu.VNCClient, bool, error) {
	return s.mgr.VNCClients(ctx, id)
}

// InvalidateVNCClients drops the cached QMP client snapshot for one VM so the
// next list poll re-queries QMP after a browser console opens or closes.
func (s *Service) InvalidateVNCClients(id string) {
	s.mgr.InvalidateVNCClients(id)
}

// Get returns one VM.
func (s *Service) Get(ctx context.Context, id string) (VMView, error) {
	if err := ctx.Err(); err != nil {
		return VMView{}, qmerr.Wrap("internal", 500, "请求已取消", err)
	}
	vm, err := s.get(id)
	if err != nil {
		return VMView{}, err
	}
	return s.view(vm, s.mgr.Runtime(id)), nil
}

// Start boots a VM. Remote VMs take the SSH branch before any local port
// assignment; local VMs materialise ports first so that a restart of the
// manager can reconstruct the exact argv. Automatic ports held by an external
// process are reassigned and written back before QEMU starts.
func (s *Service) Start(ctx context.Context, id string) (VMView, error) {
	vm, err := s.get(id)
	if err != nil {
		return VMView{}, err
	}
	if vm.Remote != nil {
		unlock := s.lockVMAction(id)
		defer unlock()
		return s.startRemote(ctx, vm)
	}
	unlock := s.lockVMAction(id)
	defer unlock()
	vm, err = s.ensureAssigned(ctx, id)
	if err != nil {
		return VMView{}, err
	}
	var changes []PortChange
	if s.portsReassignable(vm, false) {
		changes, err = s.reassignBusyPorts(vm)
		if err != nil {
			return VMView{}, err
		}
	}
	rv, err := s.mgr.Start(ctx, vm)
	if err != nil {
		return VMView{}, err
	}
	s.log.Info("vm start", "vm", id, "pid", rv.PID)
	// 启动后立即刷新这台 VM 的磁盘实际占用，响应里即可看到最新值。
	s.refreshLocalDiskUsageFor(vm)
	if updated, ok := s.store.Get(vm.ID); ok {
		vm = updated
	}
	// Starting must not auto-open a viewer: the console is user-driven via the
	// manual "显示"/noVNC entries, which keep calling Display explicitly.
	view := s.view(vm, rv)
	view.PortChanges = changes
	return view, nil
}

// Stop stops a VM gracefully (force=true skips system_powerdown). Remote VMs
// map force onto vmrun's hard stop before the local timeout logic applies.
func (s *Service) Stop(ctx context.Context, id string, force bool, timeout time.Duration) (VMView, error) {
	vm, err := s.get(id)
	if err != nil {
		return VMView{}, err
	}
	if vm.Remote != nil {
		return s.stopRemote(ctx, vm, force)
	}
	timeout, err = s.stopTimeout(timeout)
	if err != nil {
		return VMView{}, err
	}
	if err := s.mgr.Stop(ctx, vm, force, timeout); err != nil {
		return VMView{}, err
	}
	s.log.Info("vm stop", "vm", id, "force", force, "timeout", timeout.String())
	return s.view(vm, s.mgr.Runtime(id)), nil
}

// Restart stops the VM, reassigns busy automatic ports against the post-stop
// occupancy (its own QEMU has released them by then), persists them and starts.
// Remote VMs take the SSH branch (vmrun reset soft) before port assignment.
func (s *Service) Restart(ctx context.Context, id string, timeout time.Duration) (VMView, error) {
	vm, err := s.get(id)
	if err != nil {
		return VMView{}, err
	}
	if vm.Remote != nil {
		unlock := s.lockVMAction(id)
		defer unlock()
		return s.restartRemote(ctx, vm)
	}
	unlock := s.lockVMAction(id)
	defer unlock()
	vm, err = s.ensureAssigned(ctx, id)
	if err != nil {
		return VMView{}, err
	}
	timeout, err = s.stopTimeout(timeout)
	if err != nil {
		return VMView{}, err
	}
	if err := s.mgr.Stop(ctx, vm, false, timeout); err != nil {
		if !qmerr.IsCode(err, "vm_not_running") {
			return VMView{}, err
		}
		// It was already stopped. Only then is probing safe; an external
		// holder must keep its recorded ports untouched. An error-state VM
		// with a dead old PID is startable (the manager allows it).
		rv := s.mgr.Runtime(id)
		state := string(rv.State)
		if state == "error" && rv.PID == 0 {
			state = "stopped"
		}
		if state != "" && state != "stopped" {
			return VMView{}, qmerr.New("vm_running", 409,
				fmt.Sprintf("VM %s 当前状态为 %s，不能重启", vm.Name, state)).WithDetail("id", id)
		}
	}
	var changes []PortChange
	if s.portsReassignable(vm, true) {
		var err error
		changes, err = s.reassignBusyPorts(vm)
		if err != nil {
			return VMView{}, err
		}
	}
	if _, err := s.mgr.Start(ctx, vm); err != nil {
		return VMView{}, err
	}
	s.log.Info("vm restart", "vm", id, "timeout", timeout.String())
	// 重启后立即刷新这台 VM 的磁盘实际占用，响应里即可看到最新值。
	s.refreshLocalDiskUsageFor(vm)
	if updated, ok := s.store.Get(vm.ID); ok {
		vm = updated
	}
	view := s.view(vm, s.mgr.Runtime(id))
	view.PortChanges = changes
	return view, nil
}

// lockVMAction serialises app-level start/restart sequences for one VM.
func (s *Service) lockVMAction(id string) func() {
	value, _ := s.actionLocks.LoadOrStore(id, &sync.Mutex{})
	mu := value.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

// portsReassignable reports whether moving recorded automatic ports is safe.
// A blocked VM will fail the manager's start gate, and a running/starting/
// stopping/external VM still holds its ports (probing would misread them as an
// external conflict). afterStop is true only after the caller stopped the VM.
func (s *Service) portsReassignable(vm *store.VM, afterStop bool) bool {
	if vm == nil || vm.StartBlocked {
		return false
	}
	if afterStop {
		return true
	}
	rv := s.mgr.Runtime(vm.ID)
	state := string(rv.State)
	if state == "" {
		state = "stopped"
	}
	switch state {
	case "stopped":
		return true
	case "error":
		// An error-state VM may still have a live old QEMU (PID > 0); the
		// manager rejects that start, so do not touch its ports first.
		return rv.PID == 0
	default:
		return false
	}
}

// Delete removes the catalogue record. deleteDisks also removes guest disk
// data with source-specific semantics: new removes the manager-owned VM
// directory, utm removes the original bundle after a fail-closed containment
// check, and portable removes only the referenced disk files.
func (s *Service) Delete(ctx context.Context, id string, deleteDisks bool) error {
	vm, err := s.get(id)
	if err != nil {
		return err
	}
	if vm.Remote != nil {
		// 远程 VM 严禁触碰远端文件：deleteDisks 参数被显式忽略，只删除本地
		// 目录条目，绝不调用 deleteVMDisks 或任何本机磁盘清理，也不做预检。
		if _, err := s.store.Delete(id); err != nil {
			return err
		}
		s.clearDriftCache(id)
		s.log.Info("remote vm record deleted", "vm", id, "host", vm.Remote.Host)
		return nil
	}
	if stateBusy(string(s.mgr.Runtime(id).State)) {
		return qmerr.New("vm_running", 409, "虚拟机运行中，无法删除").WithDetail("id", id)
	}
	if deleteDisks {
		if err := s.deleteVMDisks(vm); err != nil {
			return err
		}
	}
	diskDir := ""
	if vm.Source == store.SourceNew {
		diskDir = s.cfg.VMDir(id)
	}
	if _, err := s.store.Delete(id); err != nil {
		return err
	}
	s.clearDriftCache(id)
	s.log.Info("vm deleted", "vm", id, "delete_disks", deleteDisks, "disk_dir", diskDir)
	return nil
}

// Health is a liveness-only check; it does not touch QEMU.
func (s *Service) Health(ctx context.Context) Health {
	return Health{
		OK:      true,
		Version: s.cfg.Version,
		PID:     os.Getpid(),
		UptimeS: int64(s.now().Sub(s.started).Seconds()),
		Time:    s.now(),
	}
}

func (s *Service) get(id string) (*store.VM, error) {
	if id == "" {
		return nil, qmerr.New("invalid_argument", 400, "缺少 VM ID").WithDetail("field", "id")
	}
	vm, ok := s.store.Get(id)
	if !ok {
		return nil, qmerr.New("not_found", 404, fmt.Sprintf("VM %s 不存在", id)).WithDetail("id", id)
	}
	return vm, nil
}

func (s *Service) stopTimeout(timeout time.Duration) (time.Duration, error) {
	if timeout <= 0 {
		timeout = s.cfg.StopGrace
	}
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	if timeout > 120*time.Second {
		return 0, qmerr.New("invalid_argument", 400, "停止超时必须在 5-120 秒").
			WithDetail("field", "timeout_s")
	}
	return timeout, nil
}

func stateBusy(state string) bool {
	switch state {
	case "starting", "running", "stopping":
		return true
	default:
		return false
	}
}

// statsView maps the memory-only sampler snapshot. Unknown metrics stay nil so
// the JSON omits them instead of showing a fake zero.
func statsView(stats qemu.VMStats) *VMStatsView {
	if !stats.CPUKnown && !stats.DiskKnown {
		return nil
	}
	out := &VMStatsView{SampledAt: stats.SampledAt}
	if stats.CPUKnown {
		pct := stats.CPUPct
		out.CPUPct = &pct
	}
	if stats.DiskKnown {
		read := stats.DiskReadBPS
		write := stats.DiskWriteBPS
		out.DiskReadBps = &read
		out.DiskWriteBps = &write
	}
	return out
}

// view maps store + runtime to the frozen API shape and appends dynamic
// warnings. It never mutates the stored record.
func (s *Service) view(vm *store.VM, rv qemu.RuntimeView) VMView {
	if vm.Remote != nil {
		return s.remoteView(vm)
	}
	state := string(rv.State)
	if state == "" {
		state = "stopped"
	}
	guestIPs, ipState := s.mgr.GuestIPs(vm.ID)
	out := VMView{
		ID:              vm.ID,
		Name:            vm.Name,
		Source:          vm.Source,
		State:           state,
		PID:             rv.PID,
		Blocked:         vm.StartBlocked,
		BlockedReasons:  append([]string(nil), vm.StartBlockReasons...),
		MemoryMB:        vm.MemoryMB,
		CPUs:            vm.CPUs,
		CPUModel:        vm.CPUModel,
		Machine:         vm.Machine,
		Profile:         vm.Profile,
		Accel:           vm.Accel,
		Firmware:        vm.Firmware,
		RTCLocalTime:    vm.RTCLocalTime,
		Network:         networkView(vm.Network, s.cfg.LANIP, guestIPs, ipState, vm.Overrides.SSHHostPort == nil),
		Display:         displayView(vm.Display, qemu.BindHost(s.cfg, vm), vm.Overrides.VNCPort == nil),
		Input:           vm.Input,
		Audio:           vm.Audio,
		RNG:             vm.RNG,
		Balloon:         vm.Balloon,
		ExtraArgs:       append([]string(nil), vm.ExtraArgs...),
		Notes:           append([]string(nil), vm.Notes...),
		Group:           vm.Group,
		LANIP:           s.cfg.LANIP,
		UTMPath:         vm.UTMPath,
		UTMUUID:         vm.UTMUUID,
		UTMConfigSHA256: vm.UTMConfigSHA256,
		LastError:       rv.LastError,
		QMPOK:           rv.QMPOK,
		Stats:           statsView(rv.Stats),
		CreatedAt:       vm.CreatedAt,
		UpdatedAt:       vm.UpdatedAt,
	}
	if out.BlockedReasons == nil {
		out.BlockedReasons = []string{}
	}
	if out.ExtraArgs == nil {
		out.ExtraArgs = []string{}
	}
	if out.Notes == nil {
		out.Notes = []string{}
	}
	out.Disks = make([]DiskView, 0, len(vm.Disks))
	for _, d := range vm.Disks {
		out.Disks = append(out.Disks, DiskView{
			Path:             d.Path,
			Interface:        d.Interface,
			Media:            d.Media,
			Format:           d.Format,
			ReadOnly:         d.ReadOnly,
			BootIndex:        d.BootIndex,
			VirtualSizeBytes: d.VirtualSizeBytes,
			ActualSizeBytes:  d.ActualSizeBytes,
			Missing:          d.Missing,
		})
	}
	if len(vm.ExtraNetworks) > 0 {
		out.ExtraNetworks = make([]NetworkView, 0, len(vm.ExtraNetworks))
		for i := range vm.ExtraNetworks {
			out.ExtraNetworks = append(out.ExtraNetworks, extraNetworkView(&vm.ExtraNetworks[i]))
		}
	}
	out.Serial = make([]SerialView, 0, len(vm.Serial))
	for _, sr := range vm.Serial {
		out.Serial = append(out.Serial, SerialView{
			Hardware:        sr.Hardware,
			Port:            sr.Port,
			OriginalTCPPort: sr.OriginalTCPPort,
		})
	}
	if rv.PID > 0 && !rv.StartedAt.IsZero() &&
		(state == "running" || state == "starting" || state == "stopping" || state == "external") {
		out.UptimeS = int64(s.now().Sub(rv.StartedAt).Seconds())
		if out.UptimeS < 0 {
			out.UptimeS = 0
		}
	}

	warnings := make([]string, 0, len(vm.StartBlockReasons)+len(rv.Holders)+2)
	for _, reason := range vm.StartBlockReasons {
		warnings = append(warnings, "已禁用启动："+reason)
	}
	for _, d := range vm.Disks {
		if d.Missing {
			warnings = append(warnings, "磁盘文件缺失："+d.Path)
		}
	}
	if vm.UTMPath != "" && vm.UTMConfigSHA256 != "" {
		if changed, ok := s.utmConfigDrifted(vm); ok && changed {
			warnings = append(warnings, "UTM 配置已变更；如需重新读取请使用“恢复 UTM 默认”")
		}
	}
	if vm.Display.VNCPort == 0 {
		warnings = append(warnings, "VNC 端口尚未分配，首次启动时自动分配")
	} else if !s.cfg.Ports.VNC.Contains(vm.Display.VNCPort) || s.reservedPort(vm.Display.VNCPort) {
		warnings = append(warnings, fmt.Sprintf("VNC 端口 %d 不在允许范围或为保留端口", vm.Display.VNCPort))
	}
	if vm.Network != nil {
		for _, fwd := range vm.Network.HostFwd {
			if fwd.HostPort > 0 && (!s.cfg.Ports.SSH.Contains(fwd.HostPort) || s.reservedPort(fwd.HostPort)) {
				warnings = append(warnings, fmt.Sprintf("SSH 转发端口 %d 不在允许范围或为保留端口", fwd.HostPort))
			}
		}
	}
	for _, serial := range vm.Serial {
		if serial.Port > 0 && (!s.cfg.Ports.Serial.Contains(serial.Port) || s.reservedPort(serial.Port)) {
			warnings = append(warnings, fmt.Sprintf("串口端口 %d 不在允许范围或为保留端口", serial.Port))
		}
	}
	// One line per holding process: a UTM-launched QEMU keeps both the disk and
	// the EFI vars file open, and repeating the same warning per file made the
	// banner look like a loop of errors.
	seenHolder := make(map[string]struct{}, len(rv.Holders))
	for _, h := range rv.Holders {
		key := fmt.Sprintf("%d\x00%s", h.PID, h.Command)
		if _, dup := seenHolder[key]; dup {
			continue
		}
		seenHolder[key] = struct{}{}
		if vm.Source == store.SourceUTM && qemu.IsUTMHolder(h.Command) {
			warnings = append(warnings, fmt.Sprintf("该虚拟机正在 UTM 中运行（PID %d）", h.PID))
			continue
		}
		warnings = append(warnings, fmt.Sprintf("磁盘被外部进程占用：PID %d（%s）", h.PID, qemu.HolderLabel(h.Command)))
	}
	out.Warnings = warnings
	return out
}

// networkView renders the user-NAT NIC. guestIPs/ipState come from the
// manager's cached guest-agent answer, the QEMU user-network fallback or the
// bridged ARP fallback; only states that describe a running VM reach the view
// — ok/unavailable/no_channel/channel_down/user_net/arp/probing. unknown
// (stopped, external, query failure) stays empty so the API carries no ip
// fields at all instead of an empty list or a fake "unavailable".
func networkView(n *store.Network, lanIP string, guestIPs []string, ipState string, sshPortAuto bool) *NetworkView {
	if n == nil {
		return nil
	}
	lanAccess := n.LANAccessEnabled()
	sshHost := "127.0.0.1"
	if strings.EqualFold(strings.TrimSpace(n.Mode), "bridged") {
		// Bridged guests own a LAN address; there is no host forward to point at.
		sshHost = ""
		if len(guestIPs) > 0 {
			sshHost = guestIPs[0]
		}
	} else if lanAccess && lanIP != "" {
		sshHost = lanIP
	}
	out := &NetworkView{
		Mode:         n.Mode,
		OriginalMode: n.OriginalMode,
		Hardware:     n.Hardware,
		Bridge:       n.Bridge,
		MAC:          n.MAC,
		HostFwd:      make([]HostFwdView, 0, len(n.HostFwd)),
		LANAccess:    lanAccess,
		SSHHost:      sshHost,
		SSHPortAuto:  sshPortAuto,
	}
	if !strings.EqualFold(strings.TrimSpace(n.Mode), "bridged") {
		for _, f := range n.HostFwd {
			out.HostFwd = append(out.HostFwd, HostFwdView{
				Protocol:  f.Protocol,
				Host:      f.HostAddress,
				HostPort:  f.HostPort,
				GuestPort: f.GuestPort,
			})
		}
	}
	if ipState == qemu.IPStateOK || ipState == qemu.IPStateUnavailable ||
		ipState == qemu.IPStateNoChannel || ipState == qemu.IPStateChannelDown ||
		ipState == qemu.IPStateUserNet || ipState == qemu.IPStateARP ||
		ipState == qemu.IPStateProbing {
		out.GuestIPs = guestIPs
		out.IPState = ipState
	}
	return out
}

// extraNetworkView renders one additional NIC. Extras have no SSH forward, no
// hostfwd and no guest-IP attribution of their own, so ssh_host stays empty
// and hostfwd is always an empty list.
func extraNetworkView(n *store.Network) NetworkView {
	out := networkView(n, "", nil, qemu.IPStateUnknown, false)
	if out == nil {
		return NetworkView{}
	}
	out.SSHHost = ""
	out.HostFwd = []HostFwdView{}
	return *out
}

func displayView(d store.Display, bindHost string, vncPortAuto bool) DisplayView {
	display := 0
	if d.VNCPort >= 5900 {
		display = d.VNCPort - 5900
	}
	return DisplayView{
		XRes:        d.XRes,
		YRes:        d.YRes,
		VNCPort:     d.VNCPort,
		VNCDisplay:  display,
		Hardware:    d.Hardware,
		BindHost:    bindHost,
		VNCPortAuto: vncPortAuto,
	}
}

// driftCacheHit reports whether a cached verdict still describes the current
// config.plist stat and imported config hash. baseSHA is part of the key so a
// reset/re-import (new UTMConfigSHA256) never reuses a stale verdict.
func driftCacheHit(cached driftVerdict, mtime time.Time, size int64, baseSHA string) bool {
	return cached.size == size && cached.mtime.Equal(mtime) && cached.baseSHA == baseSHA
}

// utmConfigDrifted compares the bundle's current plutil-normalised hash with the
// hash persisted at import. The raw config.plist hash is not comparable: the
// normalizer hashes plutil's JSON output. Results are cached by file
// mtime/size/baseSHA (persisted under StateDir) and concurrent checks for the
// same VM share one parseBundle call.
func (s *Service) utmConfigDrifted(vm *store.VM) (bool, bool) {
	configPath := filepath.Join(vm.UTMPath, "config.plist")
	st, err := os.Stat(configPath)
	if err != nil || !st.Mode().IsRegular() {
		return false, false
	}
	mtime := st.ModTime()
	size := st.Size()
	for {
		s.driftMu.Lock()
		if cached, ok := s.driftCache[vm.ID]; ok && driftCacheHit(cached, mtime, size, vm.UTMConfigSHA256) {
			s.driftMu.Unlock()
			return cached.changed, cached.ok
		}
		if ch, ok := s.driftInflight[vm.ID]; ok {
			s.driftMu.Unlock()
			// The leader always stores a verdict before closing ch; re-check
			// the cache first and only parse ourselves if it is still missing.
			<-ch
			continue
		}
		if s.driftInflight == nil {
			s.driftInflight = make(map[string]chan struct{})
		}
		ch := make(chan struct{})
		s.driftInflight[vm.ID] = ch
		s.driftMu.Unlock()

		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		bundle, parseErr := s.parseBundle(ctx, vm.UTMPath)
		cancel()
		var changed, ok bool
		if parseErr != nil {
			// Log the failure once per stat/base key: the verdict is cached as
			// ok=false, so without this line a broken plutil/TCC setup would
			// silently disable drift warnings forever.
			s.log.Warn("utm drift check failed", "vm", vm.ID, "path", vm.UTMPath, "error", parseErr)
			// Cache the failure as ok=false under the same stat/base key so
			// repeated polls and concurrent waiters agree on (false, false)
			// instead of respawning plutil every 2 s or reporting "unchanged".
			s.storeDrift(vm.ID, mtime, size, false, vm.UTMConfigSHA256, false)
			changed, ok = false, false
		} else {
			changed = bundle.ConfigSHA256 != vm.UTMConfigSHA256
			s.storeDrift(vm.ID, mtime, size, changed, vm.UTMConfigSHA256, true)
			ok = true
		}

		s.driftMu.Lock()
		if s.driftInflight[vm.ID] == ch {
			delete(s.driftInflight, vm.ID)
		}
		close(ch)
		s.driftMu.Unlock()
		return changed, ok
	}
}

func (s *Service) storeDrift(id string, mtime time.Time, size int64, changed bool, baseSHA string, ok bool) {
	s.driftMu.Lock()
	if s.driftCache == nil {
		s.driftCache = make(map[string]driftVerdict)
	}
	s.driftCache[id] = driftVerdict{mtime: mtime, size: size, changed: changed, ok: ok, baseSHA: baseSHA}
	s.driftMu.Unlock()
	s.persistDriftCache()
}

func (s *Service) clearDriftCache(id string) {
	s.driftMu.Lock()
	delete(s.driftCache, id)
	s.driftMu.Unlock()
	s.persistDriftCache()
}

func (s *Service) reservedPort(port int) bool {
	if port == s.cfg.ManagerPort() {
		return true
	}
	for _, reserved := range s.cfg.ReservedPorts {
		if port == reserved {
			return true
		}
	}
	return false
}

// isDirectChild reports whether target is exactly one level below base.
func isDirectChild(base, target string) bool {
	baseAbs, err := filepath.Abs(base)
	if err != nil {
		return false
	}
	targetAbs, err := filepath.Abs(target)
	if err != nil {
		return false
	}
	return filepath.Dir(targetAbs) == filepath.Clean(baseAbs) &&
		filepath.Base(targetAbs) != "." && filepath.Base(targetAbs) != string(filepath.Separator)
}

// deleteVMDisks removes guest disk data according to the VM's source. It never
// touches the store record; the caller deletes the record only on success.
func (s *Service) deleteVMDisks(vm *store.VM) error {
	switch vm.Source {
	case store.SourceNew:
		dir := s.cfg.VMDir(vm.ID)
		if !isDirectChild(s.cfg.VMsDir, dir) {
			return qmerr.New("invalid_argument", 400, "拒绝删除状态目录之外的路径").
				WithDetail("path", dir)
		}
		if err := os.RemoveAll(dir); err != nil {
			return qmerr.Wrap("internal", 500, "删除虚拟机磁盘失败", err).WithDetail("path", dir)
		}
		s.log.Info("vm disks deleted", "vm", vm.ID, "source", vm.Source, "path", dir)
		return nil
	case store.SourceUTM:
		return s.deleteUTMBundle(vm)
	case store.SourcePortable:
		return s.deletePortableDisks(vm)
	default:
		// Fail closed: an unknown source must not delete anything.
		return qmerr.New(qmerr.CodeDiskPathGuard, 400, "未知来源，拒绝删除磁盘").
			WithDetail("source", string(vm.Source))
	}
}

// deleteUTMBundle removes the whole UTM bundle directory. This is irreversible
// data deletion, so it fails closed: the bundle must be a recorded, existing
// directory and every referenced disk path must live inside it. A single stray
// path rejects the whole operation without deleting anything.
func (s *Service) deleteUTMBundle(vm *store.VM) error {
	if vm.UTMPath == "" {
		return qmerr.New(qmerr.CodeDiskPathGuard, 400, "未记录 UTM bundle 目录，拒绝删除磁盘").
			WithDetail("vm", vm.ID)
	}
	// Defense in depth: the store is a local 0600 file, but a corrupted or
	// hand-edited record must not widen this irreversible RemoveAll onto a
	// shared parent directory. Volume roots and single-component paths (e.g.
	// "/" or "/foo") are never valid bundle locations and slip past the
	// containment check below, since every absolute path sits "inside" a root.
	bundleAbs, err := filepath.Abs(vm.UTMPath)
	if err != nil {
		return qmerr.Wrap(qmerr.CodeDiskPathGuard, 400, "解析 UTM bundle 目录失败，拒绝删除磁盘", err).
			WithDetail("path", vm.UTMPath)
	}
	bundleAbs = filepath.Clean(bundleAbs)
	rest := strings.TrimPrefix(strings.TrimPrefix(bundleAbs, filepath.VolumeName(bundleAbs)), string(filepath.Separator))
	if bundleAbs == filepath.Dir(bundleAbs) || len(strings.Split(rest, string(filepath.Separator))) < 2 {
		return qmerr.New(qmerr.CodeDiskPathGuard, 400, "UTM bundle 目录为卷根或一级路径，拒绝删除磁盘").
			WithDetail("path", bundleAbs)
	}
	info, err := os.Stat(vm.UTMPath)
	if err != nil || !info.IsDir() {
		return qmerr.New(qmerr.CodeDiskPathGuard, 400, "UTM bundle 目录不存在或不是目录，拒绝删除磁盘").
			WithDetail("path", vm.UTMPath)
	}
	extraDir := s.cfg.VMDir(vm.ID)
	extraDirAllowed := isDirectChild(s.cfg.VMsDir, extraDir)
	hasExtraDisk := false
	for _, d := range vm.Disks {
		if d.Path == "" {
			continue
		}
		if isInsideDir(vm.UTMPath, d.Path) {
			continue
		}
		// Disks added through AddDisk live in VMsDir/<id>/data-N.qcow2 rather
		// than inside the UTM bundle. They are allowed only as direct children
		// of this VM's manager directory; any other path still rejects the
		// whole delete so nothing is removed.
		if extraDirAllowed && isDirectChild(extraDir, d.Path) {
			hasExtraDisk = true
			continue
		}
		return qmerr.New(qmerr.CodeDiskPathGuard, 400, "存在 UTM bundle 之外的磁盘路径，拒绝删除磁盘").
			WithDetail("bundle", vm.UTMPath).WithDetail("path", d.Path)
	}
	if err := os.RemoveAll(vm.UTMPath); err != nil {
		return qmerr.Wrap(qmerr.CodeInternal, 500, "删除 UTM bundle 失败", err).WithDetail("path", vm.UTMPath)
	}
	if hasExtraDisk {
		if err := os.RemoveAll(extraDir); err != nil {
			return qmerr.Wrap(qmerr.CodeInternal, 500, "删除新增磁盘目录失败", err).WithDetail("path", extraDir)
		}
	}
	s.log.Info("vm disks deleted", "vm", vm.ID, "source", vm.Source, "path", vm.UTMPath, "extra_dir", extraDir)
	return nil
}

// deletePortableDisks removes only the referenced disk files, never a
// directory and never recursively. Files that are already gone are tolerated.
// Added disks live under VMsDir/<id>; once the referenced files are removed
// that manager directory (holding only added disks) is removed as well.
func (s *Service) deletePortableDisks(vm *store.VM) error {
	paths := vmDiskPaths(vm)
	// Validation pass first: os.Remove would happily delete an empty
	// directory, so a directory on the list must reject the whole delete.
	for _, path := range paths {
		info, err := os.Stat(path)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return qmerr.Wrap(qmerr.CodeInternal, 500, "检查磁盘文件失败", err).WithDetail("path", path)
		}
		if info.IsDir() {
			return qmerr.New(qmerr.CodeDiskPathGuard, 400, "磁盘路径是目录，拒绝删除（只删文件）").
				WithDetail("path", path)
		}
	}
	for _, path := range paths {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return qmerr.Wrap(qmerr.CodeInternal, 500, "删除磁盘文件失败", err).WithDetail("path", path)
		}
	}
	extraDir := s.cfg.VMDir(vm.ID)
	if isDirectChild(s.cfg.VMsDir, extraDir) {
		if _, err := os.Stat(extraDir); err == nil {
			if err := os.RemoveAll(extraDir); err != nil {
				return qmerr.Wrap(qmerr.CodeInternal, 500, "删除新增磁盘目录失败", err).WithDetail("path", extraDir)
			}
		} else if !os.IsNotExist(err) {
			return qmerr.Wrap(qmerr.CodeInternal, 500, "检查新增磁盘目录失败", err).WithDetail("path", extraDir)
		}
	}
	s.log.Info("vm disks deleted", "vm", vm.ID, "source", vm.Source, "paths", len(paths))
	return nil
}

// vmDiskPaths mirrors internal/qemu's vmDiskPaths: every non-empty disk path,
// plus the EFI vars file when it lives inside the UTM bundle.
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

// isInsideDir reports whether target sits strictly below base. Base itself and
// anything outside are rejected. Recorded disk and bundle paths are absolute
// and resolve through the same symlinked prefixes, so a lexical comparison
// after Abs+Clean matches the on-disk layout for those shapes.
func isInsideDir(base, target string) bool {
	baseAbs, err := filepath.Abs(base)
	if err != nil {
		return false
	}
	targetAbs, err := filepath.Abs(target)
	if err != nil {
		return false
	}
	baseAbs = filepath.Clean(baseAbs)
	targetAbs = filepath.Clean(targetAbs)
	if baseAbs == targetAbs {
		return false
	}
	rel, err := filepath.Rel(baseAbs, targetAbs)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}
