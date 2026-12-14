// Package utm reads UTM QEMU bundles (.utm/config.plist) and normalizes them
// into store.VM records. Bundles are strictly read-only input.
package utm

import "context"

// plistConfig mirrors the subset of UTM's config.plist that the manager uses.
// UTM writes it as a binary plist; ParseBundle converts it with plutil.
type plistConfig struct {
	ConfigurationVersion int              `json:"ConfigurationVersion"`
	Backend              string           `json:"Backend"`
	Drive                []plistDrive     `json:"Drive"`
	Display              []plistDisplay   `json:"Display"`
	Sound                []plistSound     `json:"Sound"`
	QEMU                 plistQEMU        `json:"QEMU"`
	Information          plistInformation `json:"Information"`
	Sharing              *plistSharing    `json:"Sharing"`
	Network              []plistNetwork   `json:"Network"`
	Input                *plistInput      `json:"Input"`
	Serial               []plistSerial    `json:"Serial"`
	System               plistSystem      `json:"System"`
}

type plistDrive struct {
	Interface        string `json:"Interface"`
	Identifier       string `json:"Identifier"`
	InterfaceVersion int    `json:"InterfaceVersion"`
	ReadOnly         bool   `json:"ReadOnly"`
	ImageName        string `json:"ImageName"`
	ImageType        string `json:"ImageType"`
}

type plistDisplay struct {
	Hardware          string `json:"Hardware"`
	DynamicResolution bool   `json:"DynamicResolution"`
	NativeResolution  bool   `json:"NativeResolution"`
}

type plistSound struct {
	Hardware string `json:"Hardware"`
}

type plistQEMU struct {
	AdditionalArguments []string `json:"AdditionalArguments"`
	TPMDevice           bool     `json:"TPMDevice"`
	PS2Controller       bool     `json:"PS2Controller"`
	RNGDevice           bool     `json:"RNGDevice"`
	UEFIBoot            bool     `json:"UEFIBoot"`
	TSO                 bool     `json:"TSO"`
	DebugLog            bool     `json:"DebugLog"`
	Hypervisor          bool     `json:"Hypervisor"`
	RTCLocalTime        bool     `json:"RTCLocalTime"`
	BalloonDevice       bool     `json:"BalloonDevice"`
}

type plistInformation struct {
	Icon       string `json:"Icon"`
	Name       string `json:"Name"`
	UUID       string `json:"UUID"`
	IconCustom bool   `json:"IconCustom"`
}

type plistSharing struct {
	DirectoryShareReadOnly bool   `json:"DirectoryShareReadOnly"`
	ClipboardSharing       bool   `json:"ClipboardSharing"`
	DirectoryShareMode     string `json:"DirectoryShareMode"`
}

type plistNetwork struct {
	PortForward     []plistPortForward `json:"PortForward"`
	MacAddress      string             `json:"MacAddress"`
	Hardware        string             `json:"Hardware"`
	Mode            string             `json:"Mode"`
	BridgeInterface string             `json:"BridgeInterface"`
	IsolateFromHost bool               `json:"IsolateFromHost"`
}

type plistPortForward struct {
	Protocol    string `json:"Protocol"`
	GuestPort   int    `json:"GuestPort"`
	HostPort    int    `json:"HostPort"`
	HostAddress string `json:"HostAddress"`
}

type plistInput struct {
	UsbSharing      bool   `json:"UsbSharing"`
	UsbBusSupport   string `json:"UsbBusSupport"`
	MaximumUsbShare int    `json:"MaximumUsbShare"`
}

type plistSerial struct {
	WaitForConnection       bool   `json:"WaitForConnection"`
	Target                  string `json:"Target"`
	RemoteConnectionAllowed bool   `json:"RemoteConnectionAllowed"`
	Hardware                string `json:"Hardware"`
	Mode                    string `json:"Mode"`
	TcpPort                 int    `json:"TcpPort"`
}

type plistSystem struct {
	ForceMulticore bool     `json:"ForceMulticore"`
	CPU            string   `json:"CPU"`
	CPUCount       int      `json:"CPUCount"`
	CPUFlagsAdd    []string `json:"CPUFlagsAdd"`
	MemorySize     int      `json:"MemorySize"`
	Target         string   `json:"Target"`
	CPUFlagsRemove []string `json:"CPUFlagsRemove"`
	JITCacheSize   int      `json:"JITCacheSize"`
	Architecture   string   `json:"Architecture"`
}

// Bundle is a parsed .utm directory.
type Bundle struct {
	Path         string // absolute .utm path
	ConfigPath   string
	DataDir      string
	Config       plistConfig
	ConfigSHA256 string
}

// ImageInfo is the qemu-img view of one disk image.
type ImageInfo struct {
	Format      string // qcow2|raw|...
	VirtualSize int64
	ActualSize  int64
	Snapshots   []string
}

// Prober probes a disk image without taking the QEMU write lock.
type Prober interface {
	Info(ctx context.Context, path string) (ImageInfo, error)
}

// Candidate is one row of the import scan table.
type Candidate struct {
	Path         string   `json:"path"`
	Name         string   `json:"name"`
	UUID         string   `json:"uuid"`
	Backend      string   `json:"backend"`
	Architecture string   `json:"architecture"`
	MemoryMB     int      `json:"memory_mb"`
	CPUs         int      `json:"cpus"`
	DirectKernel bool     `json:"direct_kernel"`
	HasTPM       bool     `json:"has_tpm"`
	NetworkMode  string   `json:"network_mode"`
	DiskCount    int      `json:"disk_count"`
	DiskBytes    int64    `json:"disk_bytes"`
	DiskPaths    []string `json:"disk_paths,omitempty"`
	Warnings     []string `json:"warnings,omitempty"`
	Error        string   `json:"error,omitempty"`

	// Filled by app.Scan or MarkDuplicates.
	AlreadyImported bool   `json:"already_imported,omitempty"`
	DuplicateOf     string `json:"duplicate_of,omitempty"`
}

// EFIVarsSize is the expected pflash NVRAM virtual size (64 MiB).
const EFIVarsSize int64 = 67108864

// Scan candidate warnings use these stable prefixes where tests care.
const (
	warnTPM       = "需要 TPM (swtpm)，首版 Windows11 不可启动"
	warnGLDisplay = "显示设备需要 OpenGL（非 virtio-gpu-pci），首版不支持"
)
