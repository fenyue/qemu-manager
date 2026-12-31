// Package store owns the persistent VM catalogue (vms.json) and its data model.
// Runtime state is deliberately absent: it lives in internal/qemu.
package store

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"strings"
	"time"
)

// Source identifies where a VM record came from.
type Source string

const (
	SourceUTM          Source = "utm"
	SourceNew          Source = "new"
	SourcePortable     Source = "portable"
	SourceVMwareRemote Source = "vmware-remote"
)

// Firmware selects the boot path.
type Firmware string

const (
	FirmwareUEFI   Firmware = "uefi"
	FirmwareKernel Firmware = "kernel"
)

// InputMode is the guest input device family.
type InputMode string

const (
	InputNone   InputMode = "none"
	InputVirtIO InputMode = "virtio"
	InputUSB    InputMode = "usb"
)

// Disk is one guest disk or CD-ROM.
type Disk struct {
	Path              string `json:"path"`
	Interface         string `json:"interface"` // virtio|nvme|usb
	Media             string `json:"media"`     // disk|cdrom
	Format            string `json:"format"`    // qcow2|raw
	ReadOnly          bool   `json:"read_only"`
	BootIndex         int    `json:"boot_index"`
	VirtualSizeBytes  int64  `json:"virtual_size_bytes"`
	ActualSizeBytes   int64  `json:"actual_size_bytes"`
	Missing           bool   `json:"missing"`
	OriginalInterface string `json:"original_interface,omitempty"`
}

// HostFwd is one user-mode NAT port forward.
type HostFwd struct {
	Protocol    string `json:"protocol"` // tcp
	HostAddress string `json:"host"`     // always 127.0.0.1 in MVP
	HostPort    int    `json:"host_port"`
	GuestPort   int    `json:"guest_port"`
}

// Network describes the single guest NIC. Mode is user (QEMU NAT) or bridged
// (macOS socket_vmnet); the UTM original is kept for display.
type Network struct {
	Mode         string `json:"mode"`
	OriginalMode string `json:"original_mode"`
	Hardware     string `json:"hardware"`
	MAC          string `json:"mac"`
	// Bridge is the macOS interface for bridged mode (en0, bridge0, ...).
	// Empty means the manager's configured default.
	Bridge  string    `json:"bridge,omitempty"`
	HostFwd []HostFwd `json:"hostfwd"`
	// LANAccess allows VNC/SSH to bind the host's LAN address. Nil means true
	// so records written before LAN support keep working.
	LANAccess *bool `json:"lan_access,omitempty"`
}

// LANAccessEnabled reports whether LAN-facing bindings are allowed. A nil
// Network has no LAN surface; a nil flag means on, the documented default for
// records written before the flag existed.
func (n *Network) LANAccessEnabled() bool {
	if n == nil {
		return false
	}
	return n.LANAccess == nil || *n.LANAccess
}

// Display is the virtio-gpu configuration.
type Display struct {
	XRes             int    `json:"xres"`
	YRes             int    `json:"yres"`
	VNCPort          int    `json:"vnc_port"`
	Hardware         string `json:"hardware"`
	OriginalHardware string `json:"original_hardware"`
}

// Serial is one TCP serial console.
type Serial struct {
	Hardware        string `json:"hardware"` // pci-serial
	Port            int    `json:"port"`
	OriginalTCPPort int    `json:"original_tcp_port,omitempty"`
}

// Overrides records user edits for imported VMs so "reset to UTM defaults" can
// re-normalize the bundle while keeping allocated ports.
type Overrides struct {
	Name        *string    `json:"name,omitempty"`
	MemoryMB    *int       `json:"memory_mb,omitempty"`
	CPUs        *int       `json:"cpus,omitempty"`
	CPUModel    *string    `json:"cpu_model,omitempty"`
	Accel       *string    `json:"accel,omitempty"`
	VNCPort     *int       `json:"vnc_port,omitempty"`
	SSHForward  *bool      `json:"ssh_forward,omitempty"`
	SSHHostPort *int       `json:"ssh_host_port,omitempty"`
	LANAccess   *bool      `json:"lan_access,omitempty"`
	XRes        *int       `json:"xres,omitempty"`
	YRes        *int       `json:"yres,omitempty"`
	Input       *InputMode `json:"input,omitempty"`
	Audio       *bool      `json:"audio,omitempty"`
	CDISO       *string    `json:"cd_iso,omitempty"` // "" removes the CD
	ExtraArgs   *[]string  `json:"extra_args,omitempty"`
}

// RemoteInfo describes a VMware VM that lives on a remote Windows host and is
// driven over SSH. It is only set when Source == vmware-remote; such records
// keep Disks empty and never own a local QEMU process.
type RemoteInfo struct {
	Host        string `json:"host"`
	Port        int    `json:"port,omitempty"` // SSH port; 0 means the default 22
	User        string `json:"user"`
	VMXPath     string `json:"vmx_path"`
	DisplayName string `json:"display_name,omitempty"`
	GuestOS     string `json:"guest_os,omitempty"`
	VNCPort     int    `json:"vnc_port,omitempty"`
	VNCEnabled  bool   `json:"vnc_enabled"`
	LastRunning bool   `json:"last_running"`
	LastSyncAt  string `json:"last_sync_at,omitempty"` // RFC3339, UTC
	// Disk usage measured by the remote probe: used bytes over every *.vmdk in
	// the vmx directory, total capacity from the descriptor's RW sector count,
	// and the number of disks referenced by the vmx.
	DiskUsedBytes  int64 `json:"disk_used_bytes,omitempty"`
	DiskTotalBytes int64 `json:"disk_total_bytes,omitempty"`
	DiskCount      int   `json:"disk_count,omitempty"`
}

// SSHPort returns the configured SSH port, defaulting to 22 when unset.
func (r *RemoteInfo) SSHPort() int {
	if r == nil || r.Port <= 0 {
		return 22
	}
	return r.Port
}

// VM is the persisted record. Effective fields are stored directly; Overrides
// only tracks which values the user changed.
type VM struct {
	ID              string      `json:"id"`
	Name            string      `json:"name"`
	Source          Source      `json:"source"`
	UTMPath         string      `json:"utm_path,omitempty"`
	UTMUUID         string      `json:"utm_uuid,omitempty"`
	PortablePath    string      `json:"portable_path,omitempty"`
	Remote          *RemoteInfo `json:"remote,omitempty"`
	Profile         string      `json:"profile,omitempty"`
	UTMConfigSHA256 string      `json:"utm_config_sha256,omitempty"`
	ImportedAt      *time.Time  `json:"imported_at,omitempty"`

	MemoryMB       int    `json:"memory_mb"`
	CPUs           int    `json:"cpus"`
	CPUModel       string `json:"cpu_model"`
	Machine        string `json:"machine,omitempty"`
	Accel          string `json:"accel"` // hvf|kvm|whpx|tcg
	TCGThreadMulti bool   `json:"tcg_thread_multi"`
	TCGSizeMB      int    `json:"tcg_size_mb"`

	Firmware      Firmware `json:"firmware"`
	KernelPath    string   `json:"kernel_path,omitempty"`
	InitrdPath    string   `json:"initrd_path,omitempty"`
	KernelCmdline string   `json:"kernel_cmdline,omitempty"`

	Disks   []Disk   `json:"disks"`
	Network *Network `json:"network,omitempty"`
	// ExtraNetworks holds additional NICs beyond the primary Network. The
	// primary NIC keeps its SSH/hostfwd semantics; extras are user or bridged
	// only and never carry port forwards.
	ExtraNetworks []Network `json:"extra_networks,omitempty"`
	Display       Display   `json:"display"`
	Input         InputMode `json:"input"`
	Serial        []Serial  `json:"serial,omitempty"`

	RTCLocalTime bool `json:"rtc_local_time"`
	RNG          bool `json:"rng"`
	Balloon      bool `json:"balloon"`
	Audio        bool `json:"audio"`

	ExtraArgs []string `json:"extra_args,omitempty"`

	VarsPath   string `json:"vars_path,omitempty"`
	VarsFormat string `json:"vars_format,omitempty"` // qcow2|raw
	VarsSource string `json:"vars_source,omitempty"` // utm|fresh

	Overrides Overrides `json:"overrides"`

	Notes []string `json:"notes,omitempty"`
	// Group is the user-assigned sidebar group label; empty means ungrouped.
	// Manager-owned, never derived from UTM/remote metadata.
	Group             string   `json:"group,omitempty"`
	StartBlocked      bool     `json:"start_blocked"`
	StartBlockReasons []string `json:"start_block_reasons,omitempty"`

	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// DB is the on-disk document.
type DB struct {
	Version int   `json:"version"`
	VMs     []*VM `json:"vms"`
}

// DBVersion is the only supported schema version.
const DBVersion = 1

// GenerateUUID returns an uppercase RFC 4122 version-4 UUID.
func GenerateUUID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("generate uuid: %w", err)
	}
	b[6] = (b[6] & 0x0f) | 0x40 // version 4
	b[8] = (b[8] & 0x3f) | 0x80 // RFC 4122 variant
	s := hex.EncodeToString(b[:])
	return strings.ToUpper(s[0:8] + "-" + s[8:12] + "-" + s[12:16] + "-" + s[16:20] + "-" + s[20:]), nil
}

// GenerateUUID returns a UUID not present in the catalogue, retrying random
// collisions a bounded number of times.
func (s *Store) GenerateUUID() (string, error) {
	const attempts = 8
	for i := 0; i < attempts; i++ {
		id, err := GenerateUUID()
		if err != nil {
			return "", err
		}
		s.mu.RLock()
		exists := false
		for _, vm := range s.db.VMs {
			if vm.ID == id {
				exists = true
				break
			}
		}
		s.mu.RUnlock()
		if !exists {
			return id, nil
		}
	}
	return "", fmt.Errorf("could not generate a unique VM UUID after %d attempts", attempts)
}

func cloneVM(v *VM) *VM {
	if v == nil {
		return nil
	}
	c := *v
	if v.Remote != nil {
		r := *v.Remote
		c.Remote = &r
	}
	c.Disks = append([]Disk(nil), v.Disks...)
	c.Serial = append([]Serial(nil), v.Serial...)
	c.ExtraArgs = append([]string(nil), v.ExtraArgs...)
	c.Notes = append([]string(nil), v.Notes...)
	c.StartBlockReasons = append([]string(nil), v.StartBlockReasons...)
	if v.Network != nil {
		n := *v.Network
		n.HostFwd = append([]HostFwd(nil), v.Network.HostFwd...)
		if v.Network.LANAccess != nil {
			flag := *v.Network.LANAccess
			n.LANAccess = &flag
		}
		c.Network = &n
	}
	if len(v.ExtraNetworks) > 0 {
		c.ExtraNetworks = make([]Network, len(v.ExtraNetworks))
		for i := range v.ExtraNetworks {
			n := v.ExtraNetworks[i]
			n.HostFwd = append([]HostFwd(nil), n.HostFwd...)
			if n.LANAccess != nil {
				flag := *n.LANAccess
				n.LANAccess = &flag
			}
			c.ExtraNetworks[i] = n
		}
	}
	if v.ImportedAt != nil {
		t := *v.ImportedAt
		c.ImportedAt = &t
	}
	c.Overrides = cloneOverrides(v.Overrides)
	return &c
}

func cloneOverrides(o Overrides) Overrides {
	r := o
	if o.Name != nil {
		v := *o.Name
		r.Name = &v
	}
	if o.MemoryMB != nil {
		v := *o.MemoryMB
		r.MemoryMB = &v
	}
	if o.CPUs != nil {
		v := *o.CPUs
		r.CPUs = &v
	}
	if o.CPUModel != nil {
		v := *o.CPUModel
		r.CPUModel = &v
	}
	if o.Accel != nil {
		v := *o.Accel
		r.Accel = &v
	}
	if o.VNCPort != nil {
		v := *o.VNCPort
		r.VNCPort = &v
	}
	if o.SSHForward != nil {
		v := *o.SSHForward
		r.SSHForward = &v
	}
	if o.SSHHostPort != nil {
		v := *o.SSHHostPort
		r.SSHHostPort = &v
	}
	if o.LANAccess != nil {
		v := *o.LANAccess
		r.LANAccess = &v
	}
	if o.XRes != nil {
		v := *o.XRes
		r.XRes = &v
	}
	if o.YRes != nil {
		v := *o.YRes
		r.YRes = &v
	}
	if o.Input != nil {
		v := *o.Input
		r.Input = &v
	}
	if o.Audio != nil {
		v := *o.Audio
		r.Audio = &v
	}
	if o.CDISO != nil {
		v := *o.CDISO
		r.CDISO = &v
	}
	if o.ExtraArgs != nil {
		v := append([]string(nil), (*o.ExtraArgs)...)
		r.ExtraArgs = &v
	}
	return r
}
