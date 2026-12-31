package app

import (
	"time"

	"qemu-manager/internal/store"
)

// VMView is the API representation of one VM. Field names are frozen by
// design.md §9.3; the UI and the HTTP tests depend on them.
type VMView struct {
	ID              string          `json:"id"`
	Name            string          `json:"name"`
	Source          store.Source    `json:"source"`
	State           string          `json:"state"`
	PID             int             `json:"pid"`
	UptimeS         int64           `json:"uptime_s"`
	Blocked         bool            `json:"blocked"`
	BlockedReasons  []string        `json:"blocked_reasons"`
	MemoryMB        int             `json:"memory_mb"`
	CPUs            int             `json:"cpus"`
	CPUModel        string          `json:"cpu_model"`
	Machine         string          `json:"machine,omitempty"`
	Profile         string          `json:"profile,omitempty"`
	Accel           string          `json:"accel"`
	Firmware        store.Firmware  `json:"firmware"`
	RTCLocalTime    bool            `json:"rtc_local_time"`
	Disks           []DiskView      `json:"disks"`
	Network         *NetworkView    `json:"network"`
	ExtraNetworks   []NetworkView   `json:"extra_networks,omitempty"`
	Display         DisplayView     `json:"display"`
	Input           store.InputMode `json:"input"`
	Audio           bool            `json:"audio"`
	Serial          []SerialView    `json:"serial"`
	RNG             bool            `json:"rng"`
	Balloon         bool            `json:"balloon"`
	ExtraArgs       []string        `json:"extra_args"`
	Notes           []string        `json:"notes"`
	Group           string          `json:"group,omitempty"`
	Warnings        []string        `json:"warnings"`
	LANIP           string          `json:"lan_ip"`
	UTMPath         string          `json:"utm_path"`
	UTMUUID         string          `json:"utm_uuid"`
	UTMConfigSHA256 string          `json:"utm_config_sha256"`
	// Remote is only set for source=vmware-remote records; nil otherwise.
	Remote    *store.RemoteInfo `json:"remote,omitempty"`
	LastError string            `json:"last_error"`
	QMPOK     bool              `json:"qmp_ok"`
	// Stats is sampled on the background loop; nil means nothing fresh is
	// known (stopped VM, missing channel, or a failed sample).
	Stats *VMStatsView `json:"stats,omitempty"`
	// Connections is filled by the list handler; nil on single-VM responses.
	Connections *ConnectionsInfo `json:"connections,omitempty"`
	// PortChanges is set on start/restart responses when automatic ports were
	// reassigned because an external process held them. Empty otherwise.
	PortChanges []PortChange `json:"port_changes,omitempty"`
	CreatedAt   time.Time    `json:"created_at"`
	UpdatedAt   time.Time    `json:"updated_at"`
}

// PortChange reports one automatic port reassignment performed before a start.
// Holder is empty when lsof could not identify the process.
type PortChange struct {
	Kind   string `json:"kind"`
	Old    int    `json:"old"`
	New    int    `json:"new"`
	Holder string `json:"holder,omitempty"`
}

// VMStatsView is the sampled resource usage block of one VM. Missing fields
// mean the metric is unknown; the UI must render "未知", never zero. cpu_pct is
// the host QEMU process's share of one core (100% = one core, several cores can
// exceed 100); disk rates are block-level bytes per second.
type VMStatsView struct {
	CPUPct       *float64  `json:"cpu_pct,omitempty"`
	DiskReadBps  *float64  `json:"disk_read_bps,omitempty"`
	DiskWriteBps *float64  `json:"disk_write_bps,omitempty"`
	SampledAt    time.Time `json:"sampled_at"`
}

// ConnectionsInfo reports who is attached to a VM's VNC server. NoVNC counts
// clients in the QMP snapshot whose source port matches a console proxied by
// this manager; VNC counts the remaining clients. Known=false means the total
// cannot be determined (no QMP channel or a timed-out query) and must not be
// read as "nobody connected".
type ConnectionsInfo struct {
	NoVNC int  `json:"novnc"`
	VNC   int  `json:"vnc"`
	Known bool `json:"known"`
}

// DiskView mirrors store.Disk with the JSON shape documented for the API.
type DiskView struct {
	Path             string `json:"path"`
	Interface        string `json:"interface"`
	Media            string `json:"media"`
	Format           string `json:"format"`
	ReadOnly         bool   `json:"read_only"`
	BootIndex        int    `json:"boot_index"`
	VirtualSizeBytes int64  `json:"virtual_size_bytes"`
	ActualSizeBytes  int64  `json:"actual_size_bytes"`
	Missing          bool   `json:"missing"`
}

// NetworkView is the single user-NAT NIC.
type NetworkView struct {
	Mode         string        `json:"mode"`
	OriginalMode string        `json:"original_mode"`
	Hardware     string        `json:"hardware"`
	Bridge       string        `json:"bridge,omitempty"`
	MAC          string        `json:"mac"`
	HostFwd      []HostFwdView `json:"hostfwd"`
	LANAccess    bool          `json:"lan_access"`
	SSHHost      string        `json:"ssh_host"`
	// SSHPortAuto reports whether the SSH host port follows automatic
	// allocation (no explicit user pick). Pinned ports are never reassigned.
	SSHPortAuto bool `json:"ssh_port_auto"`
	// GuestIPs are the addresses the in-guest qemu-guest-agent reported
	// (loopback and IPv6 link-local filtered, IPv4 first), the address
	// observed on QEMU's user-mode network when no agent answered, or the
	// bridged guest's address found in the host ARP table by MAC. IPState is
	// one of the qemu IPState* states: ok/unavailable/no_channel/channel_down/
	// user_net/arp/probing. user_net means the address came from QEMU's network
	// view (usernet table or a verified SSH host forward), not from the guest;
	// arp means a bridged guest without a QGA answer was located through the
	// host ARP table; probing means the first 90 s after start without a
	// conclusion yet. Both fields stay empty for unknown (stopped/external), so
	// unknown is never disguised as an empty list or as unavailable; a running
	// VM without a QGA channel can still carry user_net/arp/probing from the
	// fallback.
	GuestIPs []string `json:"guest_ips,omitempty"`
	IPState  string   `json:"ip_state,omitempty"`
}

// HostFwdView is one loopback port forward.
type HostFwdView struct {
	Protocol  string `json:"protocol"`
	Host      string `json:"host"`
	HostPort  int    `json:"host_port"`
	GuestPort int    `json:"guest_port"`
}

// DisplayView is the VNC/GPU configuration.
type DisplayView struct {
	XRes       int    `json:"xres"`
	YRes       int    `json:"yres"`
	VNCPort    int    `json:"vnc_port"`
	VNCDisplay int    `json:"vnc_display"`
	Hardware   string `json:"hardware"`
	BindHost   string `json:"bind_host"`
	// VNCPortAuto reports whether the VNC port follows automatic allocation.
	// False means the user pinned it; a busy pinned port stays a 409.
	VNCPortAuto bool `json:"vnc_port_auto"`
}

// SerialView is one TCP serial console.
type SerialView struct {
	Hardware        string `json:"hardware"`
	Port            int    `json:"port"`
	OriginalTCPPort int    `json:"original_tcp_port,omitempty"`
}

// CreateRequest is the POST /api/vms body. Pointer booleans distinguish an
// omitted field (default true) from an explicit false (rejected for UEFI).
type CreateRequest struct {
	Name        string `json:"name"`
	MemoryMB    int    `json:"memory_mb"`
	CPUs        int    `json:"cpus"`
	DiskGB      int    `json:"disk_gb"`
	DiskBus     string `json:"disk_bus"`
	ISOPath     string `json:"iso_path"`
	UEFI        *bool  `json:"uefi"`
	NetworkMode string `json:"network_mode"`
	MAC         string `json:"mac"`
	SSHForward  *bool  `json:"ssh_forward"`
	SSHPort     int    `json:"ssh_port"`
	LANAccess   *bool  `json:"lan_access"`
	VNCPort     int    `json:"vnc_port"`
	Profile     string `json:"profile"`
}

// AddDiskRequest is the POST /api/vms/{id}/disks body. Interface defaults to
// virtio; SizeGB must be a whole number between 1 and 2048.
type AddDiskRequest struct {
	SizeGB    int    `json:"size_gb"`
	Interface string `json:"interface"`
}

// AddNetworkRequest is the POST /api/vms/{id}/networks body. Mode is user or
// bridged; at most one bridged NIC may exist per VM.
type AddNetworkRequest struct {
	Mode string `json:"mode"`
}

// PatchRequest is the PATCH /api/vms/{id} body. Nil pointers are omitted
// fields; a non-nil pointer is applied even when it carries zero value.
type PatchRequest struct {
	Name        *string   `json:"name"`
	MemoryMB    *int      `json:"memory_mb"`
	CPUs        *int      `json:"cpus"`
	CPUModel    *string   `json:"cpu_model"`
	Accel       *string   `json:"accel"`
	VNCPort     *int      `json:"vnc_port"`
	SSHForward  *bool     `json:"ssh_forward"`
	SSHHostPort *int      `json:"ssh_host_port"`
	XRes        *int      `json:"xres"`
	YRes        *int      `json:"yres"`
	Input       *string   `json:"input"`
	Audio       *bool     `json:"audio"`
	CDISO       *string   `json:"cd_iso"`
	ExtraArgs   *[]string `json:"extra_args"`
	Notes       *[]string `json:"notes"`
	// Group is the sidebar group label; nil leaves it untouched, an empty
	// string moves the VM out of any group.
	Group       *string `json:"group,omitempty"`
	LANAccess   *bool   `json:"lan_access"`
	NetworkMode *string `json:"network_mode"`
	BootMode    *string `json:"boot_mode"`
	// ClearStartBlock lifts the import-time start gate. The API is one-way
	// here: the gate can only be cleared, never set, through PATCH.
	ClearStartBlock bool `json:"clear_start_block"`
	// StartBlock exists only so a manual "block again" request is rejected
	// with an explicit 400 instead of being silently ignored as an unknown
	// field; no code path applies it.
	StartBlock       *bool `json:"start_block"`
	ResetUTMDefaults bool  `json:"reset_utm_defaults"`
}

// ScanResult is the POST /api/import/scan response.
type ScanResult struct {
	Root       string          `json:"root"`
	Scanned    int             `json:"scanned"`
	Unique     int             `json:"unique"`
	Candidates []ScanCandidate `json:"candidates"`
	Warnings   []string        `json:"warnings"`
	DurationMS int64           `json:"duration_ms"`
}

// ScanCandidate is one import-table row. It mirrors utm.Candidate but keeps
// every field present in JSON so the UI can rely on a stable shape.
type ScanCandidate struct {
	Kind            string   `json:"kind"`
	Path            string   `json:"path"`
	Name            string   `json:"name"`
	UUID            string   `json:"uuid"`
	Backend         string   `json:"backend"`
	Architecture    string   `json:"architecture"`
	MemoryMB        int      `json:"memory_mb"`
	CPUs            int      `json:"cpus"`
	DirectKernel    bool     `json:"direct_kernel"`
	HasTPM          bool     `json:"has_tpm"`
	NetworkMode     string   `json:"network_mode"`
	DiskCount       int      `json:"disk_count"`
	DiskBytes       int64    `json:"disk_bytes"`
	AlreadyImported bool     `json:"already_imported"`
	DuplicateOf     string   `json:"duplicate_of"`
	Warnings        []string `json:"warnings"`
	Error           string   `json:"error"`
}

// ImportResult is the POST /api/import response. Partial failures still return
// HTTP 200; each path is reported independently.
type ImportResult struct {
	Imported []VMView        `json:"imported"`
	Skipped  []ImportSkip    `json:"skipped"`
	Failed   []ImportFailure `json:"failed"`
}

// ImportSkip reports a duplicate that was deliberately not imported.
type ImportSkip struct {
	Path   string `json:"path"`
	UUID   string `json:"uuid"`
	Code   string `json:"code"`
	Reason string `json:"reason"`
}

// ImportFailure reports one path that could not be imported.
type ImportFailure struct {
	Path   string `json:"path"`
	Code   string `json:"code"`
	Reason string `json:"reason"`
}

// LogResult is the tail of run/<id>/qemu.log.
type LogResult struct {
	Path      string   `json:"path"`
	Lines     []string `json:"lines"`
	Truncated bool     `json:"truncated"`
	SizeBytes int64    `json:"size_bytes"`
}

// DisplayResult reports which viewer was launched for a running VM.
type DisplayResult struct {
	Launched bool   `json:"launched"`
	Focused  bool   `json:"focused"`
	Viewer   string `json:"viewer"`
	Fallback bool   `json:"fallback"`
	VNCURL   string `json:"vnc_url"`
}

// ISO is one discoverable installation image.
type ISO struct {
	Path      string    `json:"path"`
	Name      string    `json:"name"`
	SizeBytes int64     `json:"size_bytes"`
	MTime     time.Time `json:"mtime"`
}

// ClipboardInfo describes the text-clipboard path. The host side is always
// configured; status reports whether the guest has opened the virtio port.
// Values: open, agent_missing, unknown, stopped. open only proves that the port
// was opened (the agent normally does that, but UEFI firmware can too); only
// agent_missing reliably proves that no agent is running.
type ClipboardInfo struct {
	Enabled    bool     `json:"enabled"`
	Status     string   `json:"status"`
	GuestAgent string   `json:"guest_agent"`
	ConsoleURL string   `json:"console_url"`
	Commands   []string `json:"commands"`
	Note       string   `json:"note"`
}

// Health is the liveness payload; it deliberately does not probe QEMU.
type Health struct {
	OK      bool      `json:"ok"`
	Version string    `json:"version"`
	PID     int       `json:"pid"`
	UptimeS int64     `json:"uptime_s"`
	Time    time.Time `json:"time"`
}

// SystemTool is one external tool check.
type SystemTool struct {
	Path    string `json:"path"`
	Version string `json:"version,omitempty"`
	OK      bool   `json:"ok"`
	Error   string `json:"error"`
}

// FirmwareInfo is the UEFI code/vars availability check.
type FirmwareInfo struct {
	Code  string `json:"code"`
	Vars  string `json:"vars"`
	OK    bool   `json:"ok"`
	Error string `json:"error"`
}

// PathsInfo exposes the resolved directory layout.
type PathsInfo struct {
	State   string `json:"state"`
	VMs     string `json:"vms"`
	UTMRoot string `json:"utm_root"`
	Config  string `json:"config,omitempty"`
	Drivers string `json:"drivers,omitempty"`
}

// DiskInfo is the free/total space of the VM and state volumes.
type DiskInfo struct {
	VMsFreeBytes   int64 `json:"vms_free_bytes"`
	VMsTotalBytes  int64 `json:"vms_total_bytes"`
	StateFreeBytes int64 `json:"state_free_bytes"`
}

// PortsView is the allocator configuration as JSON arrays.
type PortsView struct {
	VNC      []int `json:"vnc"`
	SSH      []int `json:"ssh"`
	Serial   []int `json:"serial"`
	Reserved []int `json:"reserved"`
}

// SystemCounts is the VM summary used by /api/system.
type SystemCounts struct {
	VMs     int `json:"vms"`
	Running int `json:"running"`
	Blocked int `json:"blocked"`
}

// SystemInfo is the GET /api/system response.
type SystemInfo struct {
	Version   string       `json:"version"`
	Go        string       `json:"go"`
	Platform  string       `json:"platform"`
	PID       int          `json:"pid"`
	UptimeS   int64        `json:"uptime_s"`
	QEMU      SystemTool   `json:"qemu"`
	QEMUImg   SystemTool   `json:"qemu_img"`
	Firmware  FirmwareInfo `json:"firmware"`
	VNCViewer SystemTool   `json:"vncviewer"`
	Paths     PathsInfo    `json:"paths"`
	Disk      DiskInfo     `json:"disk"`
	Ports     PortsView    `json:"ports"`
	Counts    SystemCounts `json:"counts"`
}
