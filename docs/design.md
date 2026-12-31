# QEMU Manager 接口级设计（首版/MVP）

- 文档版本：1.0（2026-12-10）
- 上游依据：`task/2026-12-10-立项.md`（已批准）
- 定位：本文只定义接口、数据形状、进程/端口/状态机与验收契约，不包含生产代码。
- 实现约束：Go 1.27.1，标准库 + `coder/websocket`（noVNC 的 WebSocket 代理，见 `go.mod`）；UTM plist 通过系统 `/usr/bin/plutil -convert json` 转换；前端 `go:embed`，无 npm、无 CDN，除该库外无第三方 Go 依赖。

---

## 0. 结论先行的关键决策

| 决策点 | 结论 |
|---|---|
| 进程模型 | manager 是**监督者**，不是 daemonizer。QEMU 用 `Setpgid` 独立进程组，manager 退出/被 LaunchAgent 重启**不杀 VM**；靠 `-pidfile` + QMP 重新接管。LaunchAgent 必须写 `AbandonProcessGroup=true`。 |
| 端口分配 | **导入/新建时一次性分配并持久化，之后固定不变**（VNC/SSH 只有手动修改才会变）；启动/重启前按真实绑定地址探测，被外部程序占用返回 409（带占用者）；串口端口被占用时自动在同段另选空闲端口并写回。VNC `5910-5999`、SSH `2200-2299`、serial `4400-4499`；显式避让 `2222/5901/5902/4320-4329` 与 manager 自身端口。 |
| UTM 去重 | 以 **UTM UUID / bundle 绝对路径 / 磁盘绝对路径** 三键去重；同 UUID 或同盘直接拒绝并返回占用方，MAC 重复只警告。 |
| TCG | `QEMU.Hypervisor=false` → `-accel tcg,thread=multi,tb-size=N`，CPU 显式模型优先（centos8.5 的 `cortex-a72`），否则默认 `cortex-a72`；绝不无条件 `-accel hvf -cpu host`。 |
| `CPUCount=0` | 导入时归一为 **4 vCPU** 并写入警告；新建默认 2。 |
| direct kernel | `LinuxKernel`/`LinuxInitrd` Drive 解析为 `-kernel/-initrd`；`AdditionalArguments` 的 `-append` 值**剥一层外层引号后作为单个 argv**；无 UEFI pflash。 |
| efi_vars | 用 `qemu-img info -U` 探测：`qcow2` 且虚拟大小 64 MiB 就**原地以 `format=qcow2` 引用**（UTM 挂起快照会让实际文件 2-4 GB，但虚拟大小仍是 64 MiB）；`raw` 64 MiB 直接引用；其它尺寸才复制模板生成新 raw vars，绝不把 qcow2 当 raw。 |
| 网络 | 首版全部 `-netdev user`。Shared/Bridged/Emulated 都映射为 NAT，保留原模式到 `original_mode` 并警告；导入时若没有 guest 22 转发则自动补一条 SSH hostfwd。 |
| QMP socket | 放 `/tmp/qm-<uid>/<vm-id>.sock`（约 63 字节），规避 macOS `sun_path` 104 字节上限；pid/log 仍在 state 目录。 |
| Windows11 | 导入成功但 `blocked=true`，启动返回 409；原因包含 TPM/swtpm 与 GL 显示。首版不做 TPM/OpenGL。 |
| 停止 | QMP `system_powerdown`（默认 60 s，可配 5-120 s）→ `quit`（5 s）→ SIGTERM（5 s）→ SIGKILL（3 s）。强制停止跳过 powerdown。 |
| 安全 | 只绑 IPv4 loopback；写方法要求 `X-QM-Token`；校验 `Host`/`Origin`；QEMU 用 argv 启动，不经过 shell；路径/参数白名单。 |

---

## 1. 运行落位与目录

```
源码      /Volumes/data/code/ai/qemumanager/
二进制    /Users/example/apps/tools/qemu-manager/bin/qemu-manager
状态      ~/Library/Application Support/QemuManager/
            vms.json  vms.json.bak  token
            local-token                    # 本机管理口令，删除 VM 时使用
            run/<vm-id>/qemu.pid  run/<vm-id>/qemu.log
            vars/<vm-id>.fd              # 仅“需要新建 vars”的导入 VM
新 VM 盘  /Volumes/data/qemu-manager/vms/<vm-id>/
            disk0.qcow2  efi_vars.fd
QMP socket /tmp/qm-<uid>/<vm-id>.sock    # 短路径，见 §7.2
服务日志  ~/Library/Logs/qemu-manager.log  .err
LaunchAgent ~/Library/LaunchAgents/com.qemumanager.app.plist
```

约束：

- `.utm` 目录**只读**：`plutil` 只读 `config.plist`，不写、不复制 501 GB 磁盘、不改 mtime 之外的任何内容。
- 所有目录创建权限 `0700`，文件 `0600`（`vms.json`、token、local-token、pid、qemu.log、vars）。
- `/Volumes/data/qemu-manager/vms` 不存在时由 manager `MkdirAll`；`/Volumes/data` 不可用时服务仍可启动，但新建/启动返回明确错误，`/api/system` 显示磁盘状态。

---

## 2. 包结构与依赖

```
qemu-manager/
  go.mod                          module qemu-manager; go 1.27.1; 无 require
  cmd/qemu-manager/
    main.go                       main/run 分发
    serve.go                      serve 子命令
    service.go                    install-service/uninstall-service
    dryrun.go                     dry-run 子命令
  internal/
    config/       config.go       路径、默认值、端口范围、flags/env
    qmerr/        error.go        统一错误码 + HTTP 状态
    store/        model.go        数据模型
                  store.go        vms.json 原子读写/克隆/去重
                  validate.go     字段校验/UUID
    utm/          types.go        plist JSON 结构
                  parse.go        plutil/JSON 解析
                  normalize.go    UTM -> store.VM（参数、盘、网络、警告）
                  scan.go         递归扫描 .utm
                  probe.go        qemu-img info 探测
                  vars.go         efi_vars 解析/模板复制
    qemu/         args.go         纯参数构建 BuildPlan
                  vars.go         启动前 EnsureVars
                  process.go      spawn/信号/等待
                  qmp.go          QMP JSON 协议
                  ports.go        端口分配/校验
                  locks.go        lsof 磁盘占用 + 占用缓存
                  manager.go      生命周期/状态机/接管/监控
    app/          service.go      编排：CRUD/导入/动作/日志/system
                  dto.go          请求/响应/VMView
                  ports.go        端口分配编排
                  errors.go       错误映射
    api/          server.go       mux/中间件/静态页/token
                  handlers.go     各 endpoint
                  middleware.go   Host/Origin/token/recover
                  static.go       go:embed + token 注入
    launchd/      plist.go        生成/安装/卸载 LaunchAgent
  web/
    embed.go                      //go:embed index.html app.js api.js ui.js style.css
    index.html app.js api.js ui.js style.css
  scripts/build.sh install-launchd.sh
  deploy/com.qemumanager.app.plist.tmpl
```

依赖方向（单向，无环）：

```
cmd -> app -> {store, utm, qemu, config, qmerr}
api -> app (通过 Backend 接口) + web
qemu -> {store, config, qmerr}
utm  -> {store, qmerr}          # qemu-img 探测在 utm/probe.go，不反向依赖 qemu
store-> {qmerr}
```

`internal/app` 是编排层（立项书包列表之外唯一新增层）：API 不直接拼 store/utm/qemu，便于用 fake Backend 做 handler 单测，也避免 HTTP 逻辑散落到生命周期代码。

### 2.1 核心接口（coder 契约，签名冻结）

```go
// internal/app
type Service struct { /* cfg, store, mgr, ports, logger, importMu, assignMu */ }

func New(cfg config.Config, st *store.Store, mgr qemu.Controller, log *slog.Logger) *Service

func (s *Service) List(ctx context.Context) ([]VMView, error)
func (s *Service) Get(ctx context.Context, id string) (VMView, error)
func (s *Service) Create(ctx context.Context, req CreateRequest) (VMView, error)
func (s *Service) Patch(ctx context.Context, id string, req PatchRequest) (VMView, error)
func (s *Service) Delete(ctx context.Context, id string, deleteDisks bool) error
func (s *Service) Start(ctx context.Context, id string) (VMView, error)
func (s *Service) Stop(ctx context.Context, id string, force bool, timeout time.Duration) (VMView, error)
func (s *Service) Restart(ctx context.Context, id string, timeout time.Duration) (VMView, error)
func (s *Service) Display(ctx context.Context, id string) (DisplayResult, error)
func (s *Service) Logs(ctx context.Context, id string, tail int) (LogResult, error)
func (s *Service) Scan(ctx context.Context, root string) (ScanResult, error)
func (s *Service) Import(ctx context.Context, paths []string) (ImportResult, error)
func (s *Service) ISOs(ctx context.Context) ([]ISO, error)
func (s *Service) System(ctx context.Context) (SystemInfo, error)
func (s *Service) Health(ctx context.Context) Health

// internal/qemu：app 只依赖这个接口，便于 fake
type Controller interface {
    Reconcile(ctx context.Context) error
    Start(ctx context.Context, vm *store.VM) (RuntimeView, error)
    Stop(ctx context.Context, vm *store.VM, force bool, timeout time.Duration) error
    Restart(ctx context.Context, vm *store.VM, timeout time.Duration) error
    Runtime(id string) RuntimeView
    BuildPlan(vm *store.VM) (LaunchPlan, error)
    Shutdown()
}

// internal/api：HTTP 层只依赖 app 的能力，不依赖具体实现
type Backend interface {
    List(context.Context) ([]app.VMView, error)
    Get(context.Context, string) (app.VMView, error)
    Create(context.Context, app.CreateRequest) (app.VMView, error)
    Patch(context.Context, string, app.PatchRequest) (app.VMView, error)
    Delete(context.Context, string, bool) error
    Start(context.Context, string) (app.VMView, error)
    Stop(context.Context, string, bool, time.Duration) (app.VMView, error)
    Restart(context.Context, string, time.Duration) (app.VMView, error)
    Display(context.Context, string) (app.DisplayResult, error)
    Logs(context.Context, string, int) (app.LogResult, error)
    Scan(context.Context, string) (app.ScanResult, error)
    Import(context.Context, []string) (app.ImportResult, error)
    ISOs(context.Context) ([]app.ISO, error)
    System(context.Context) (app.SystemInfo, error)
    Health(context.Context) app.Health
}
```

`*qemu.Manager` 同时提供 `BuildPlan` 与 `Runtime`，但 app 只通过 `Controller` 使用；`dry-run` 直接持有 `*qemu.Manager`。`RuntimeView` 是 app 映射 `VMView` 的输入：`{State, PID, StartedAt, QMPOK, Adopted, LastError, Holders, Stats}`。

---

## 3. 配置与路径（`internal/config`）

```go
package config

type Range struct {
    Start int `json:"start"`
    End   int `json:"end"`
}

func (r Range) Contains(p int) bool
func (r Range) String() string

type Ports struct {
    VNC    Range `json:"vnc"`
    SSH    Range `json:"ssh"`
    Serial Range `json:"serial"`
}

type Config struct {
    Version string

    Addr string // 默认 127.0.0.1:8787；允许非回环（如 0.0.0.0:8787）并直接提供纯 HTTP（无需 TLS）

    StateDir  string
    VMsDir    string
    UTMRoot   string

    QEMUBin      string
    QEMUImg      string
    FirmwareCode string // edk2-aarch64-code.fd
    FirmwareVars string // edk2-arm-vars.fd
    VNCViewer    string
    Lsof         string
    Ps           string
    Plutil       string

    Ports         Ports
    ReservedPorts []int // 2222,5901,5902,4320..4329

    StopGrace      time.Duration // 默认 15s
    StartupTimeout time.Duration // QMP 等待，默认 10s
    LogTailDefault int           // 200
    LogTailMax     int           // 2000

    ISODirs []string
}

func Default() (Config, error)
func Load(args []string) (Config, error) // flags > env > default
func (c Config) Validate() error
func (c Config) EnsureDirs() error

func (c Config) RunRoot() string             // StateDir/run
func (c Config) RunDir(id string) string     // StateDir/run/<id>
func (c Config) VarsDir() string             // StateDir/vars
func (c Config) VMDir(id string) string      // VMsDir/<id>
func (c Config) QMPDir() string              // /tmp/qm-<uid>
func (c Config) QMPSocket(id string) string  // /tmp/qm-<uid>/<id>.sock
func (c Config) PIDFile(id string) string    // RunDir/<id>/qemu.pid
func (c Config) LogPath(id string) string    // RunDir/<id>/qemu.log
func (c Config) TokenPath() string           // StateDir/token
func (c Config) EnsureToken() (string, error) // 0600，32 字节 hex
func (c Config) ManagerPort() int            // Addr 的端口
```

默认值：

| 字段 | 默认 |
|---|---|
| `Addr` | `127.0.0.1:8787` |
| `StateDir` | `$HOME/Library/Application Support/QemuManager` |
| `VMsDir` | `/Volumes/data/qemu-manager/vms` |
| `UTMRoot` | `/Volumes/data/utm` |
| `QEMUBin` | `/opt/homebrew/bin/qemu-system-aarch64` |
| `QEMUImg` | `/opt/homebrew/bin/qemu-img` |
| `FirmwareCode` | `/opt/homebrew/share/qemu/edk2-aarch64-code.fd` |
| `FirmwareVars` | `/opt/homebrew/share/qemu/edk2-arm-vars.fd` |
| `VNCViewer` | `/Applications/TigerVNC.app/Contents/MacOS/vncviewer` |
| `Lsof` / `Ps` / `Plutil` | `/usr/sbin/lsof` / `/bin/ps` / `/usr/bin/plutil` |
| `Ports.VNC` | `5910-5999` |
| `Ports.SSH` | `2200-2299` |
| `Ports.Serial` | `4400-4499` |
| `ReservedPorts` | `2222,5901,5902,4320..4329` |
| `StopGrace` | 15 s |
| `StartupTimeout` | 10 s |
| `LogTailDefault/Max` | 200 / 2000 |
| `ISODirs` | `/Volumes/data/isos`、`/Volumes/data/utm`、`$HOME/Downloads` |

环境变量覆盖（主要给测试/排障）：`QM_ADDR`、`QM_STATE_DIR`、`QM_VMS_DIR`、`QM_UTM_ROOT`、`QM_QEMU_BIN`、`QM_QEMU_IMG`、`QM_FIRMWARE_CODE`、`QM_FIRMWARE_VARS`、`QM_VNCVIEWER`、`QM_STOP_GRACE`。

`Validate` 规则：

- `Addr` 必须 `net.SplitHostPort` 成功且端口 1-65535；默认 `127.0.0.1:8787`，允许非回环地址（如 `0.0.0.0:8787`、局域网 IP）直接提供纯 HTTP，无需 TLS 或证书；manager 端口不得落入三个分配范围或 `ReservedPorts`。`tls`/`--tls`/`QM_TLS` 等字段为已弃用兼容项，仍解析并校验语法但运行时忽略。
- 三个端口范围不重叠、均在 1024-65535；`ReservedPorts` 不得落入任何范围（SSH 范围含 2222，实际分配时跳过）。
- `StopGrace` 5-120 s；`StartupTimeout` 3-30 s；`LogTailMax <= 10000`。
- `StateDir/VMsDir` 必须是绝对路径；`UTMRoot` 必须绝对路径。

---

## 4. 数据模型（`internal/store`）

### 4.1 持久化结构

```go
package store

type Source string
const (
    SourceUTM Source = "utm"
    SourceNew Source = "new"
)

type Firmware string
const (
    FirmwareUEFI   Firmware = "uefi"
    FirmwareKernel Firmware = "kernel"
)

type InputMode string
const (
    InputNone   InputMode = "none"
    InputVirtIO InputMode = "virtio"
    InputUSB    InputMode = "usb"
)

type Disk struct {
    Path              string `json:"path"`
    Interface         string `json:"interface"`      // virtio|nvme|usb
    Media             string `json:"media"`          // disk|cdrom
    Format            string `json:"format"`         // qcow2|raw
    ReadOnly          bool   `json:"read_only"`
    BootIndex         int    `json:"boot_index"`
    VirtualSizeBytes  int64  `json:"virtual_size_bytes"`
    ActualSizeBytes   int64  `json:"actual_size_bytes"`
    Missing           bool   `json:"missing"`
    OriginalInterface string `json:"original_interface,omitempty"`
}

type HostFwd struct {
    Protocol   string `json:"protocol"`    // tcp|udp
    HostAddress string `json:"host"`       // 固定 127.0.0.1
    HostPort   int    `json:"host_port"`
    GuestPort  int    `json:"guest_port"`
}

type Network struct {
    Mode         string    `json:"mode"`          // 首版固定 user
    OriginalMode string    `json:"original_mode"` // Shared|Bridged|Emulated
    Hardware     string    `json:"hardware"`
    MAC          string    `json:"mac"`
    HostFwd      []HostFwd `json:"hostfwd"`
}

type Display struct {
    XRes             int    `json:"xres"`
    YRes             int    `json:"yres"`
    VNCPort          int    `json:"vnc_port"`
    Hardware         string `json:"hardware"`          // 输出统一 virtio-gpu-pci
    OriginalHardware string `json:"original_hardware"`
}

type Serial struct {
    Hardware        string `json:"hardware"` // pci-serial
    Port            int    `json:"port"`
    OriginalTCPPort int    `json:"original_tcp_port,omitempty"`
}

type Overrides struct {
    Name        *string    `json:"name,omitempty"`
    MemoryMB    *int       `json:"memory_mb,omitempty"`
    CPUs        *int       `json:"cpus,omitempty"`
    CPUModel    *string    `json:"cpu_model,omitempty"`
    Accel       *string    `json:"accel,omitempty"`
    VNCPort     *int       `json:"vnc_port,omitempty"`
    SSHForward  *bool      `json:"ssh_forward,omitempty"`
    SSHHostPort *int       `json:"ssh_host_port,omitempty"`
    XRes        *int       `json:"xres,omitempty"`
    YRes        *int       `json:"yres,omitempty"`
    Input       *InputMode `json:"input,omitempty"`
    Audio       *bool      `json:"audio,omitempty"`
    CDISO       *string    `json:"cd_iso,omitempty"` // "" = 移除 CD
    ExtraArgs   *[]string  `json:"extra_args,omitempty"`
}

type VM struct {
    ID       string `json:"id"`       // 导入=UTM UUID；新建=UUIDv4，统一大写
    Name     string `json:"name"`
    Source   Source `json:"source"`
    UTMPath  string `json:"utm_path,omitempty"`
    UTMUUID  string `json:"utm_uuid,omitempty"`
    UTMConfigSHA256 string `json:"utm_config_sha256,omitempty"`
    ImportedAt *time.Time `json:"imported_at,omitempty"`

    MemoryMB int    `json:"memory_mb"`
    CPUs     int    `json:"cpus"`
    CPUModel string `json:"cpu_model"`
    Accel    string `json:"accel"` // hvf|tcg
    TCGThreadMulti bool `json:"tcg_thread_multi"`
    TCGSizeMB      int  `json:"tcg_size_mb"`

    Firmware      Firmware `json:"firmware"`
    KernelPath    string   `json:"kernel_path,omitempty"`
    InitrdPath    string   `json:"initrd_path,omitempty"`
    KernelCmdline string   `json:"kernel_cmdline,omitempty"`

    Disks   []Disk   `json:"disks"`
    Network *Network `json:"network,omitempty"`
    Display Display  `json:"display"`
    Input   InputMode `json:"input"`
    Serial  []Serial `json:"serial,omitempty"`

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
    // Group 是用户在侧栏使用的分组名（纯管理器侧元数据，空串=未分组）。
    Group             string   `json:"group,omitempty"`
    StartBlocked      bool     `json:"start_blocked"`
    StartBlockReasons []string `json:"start_block_reasons,omitempty"`

    CreatedAt time.Time `json:"created_at"`
    UpdatedAt time.Time `json:"updated_at"`
}

type DB struct {
    Version int   `json:"version"` // 1
    VMs     []*VM `json:"vms"`
}
```

说明：

- 导入 VM 的“生效字段”直接存 `VM`；`Overrides` 记录被用户改过的字段，用于“恢复 UTM 默认”（重新解析 UTM 配置，保留已分配端口，清空 Overrides）。
- 新建 VM 的 `Source=new`、`UTMPath=""`、`Overrides` 为空。
- `StartBlocked` 在导入/重置时计算并持久化，启动前再次检查，防止旧记录绕过。
- `Group` 是用户经 PATCH `group` 维护的侧栏分组名（去首尾空白后 ≤40 字、不含 Unicode 控制字符）；空串=未分组，远程同步更新已有记录与“恢复 UTM 默认”时保留原值，不写入 `Overrides`。
- `VarsSource=utm` 表示原地引用 `.utm/Data/efi_vars.fd`；`fresh` 表示 `VarsPath` 是 manager 生成/复制的 raw 64 MiB 文件。

### 4.2 Store 接口

```go
type Store struct {
    dir  string
    path string
    mu   sync.RWMutex
    db   *DB
}

func Open(stateDir string) (*Store, error) // 不存在则建空库；损坏回退 .bak
func (s *Store) List() []*VM               // 深拷贝，调用方可随意读
func (s *Store) Get(id string) (*VM, bool) // 深拷贝
func (s *Store) Create(vm *VM) error
func (s *Store) Update(id string, fn func(*VM) error) (*VM, error)
func (s *Store) Delete(id string) (*VM, error)
func (s *Store) UsedPorts() map[int]string // port -> vm.ID
```

原子写：

1. `json.MarshalIndent(db, "", "  ")`。
2. 写 `vms.json.tmp`，`Chmod(0600)`，`Sync`。
3. 若 `vms.json` 存在，复制为 `vms.json.bak`（`0600`，`Sync`）。
4. `os.Rename(tmp, vms.json)`；打开父目录 `Sync`。
5. 任一步失败，旧 `vms.json` 保持可读；启动加载失败时先尝试 `.bak`，再尝试 `.tmp`，都失败则返回 `store_corrupt` 并拒绝启动（不覆盖现场）。

校验（`validate.go`）：

- ID：`^[0-9A-F]{8}-[0-9A-F]{4}-[0-9A-F]{4}-[0-9A-F]{4}-[0-9A-F]{12}$`（统一大写）。
- Name：1-64 字符，去掉首尾空白；同库唯一。
- Memory 512-65536 MiB；CPUs 1-16；TCGSizeMB 64-4096；Accel `hvf|tcg`；Firmware `uefi|kernel`。
- 磁盘路径绝对；Interface `virtio|nvme|usb`；Media `disk|cdrom`；Format `qcow2|raw`；BootIndex 连续从 0 开始（由 app/normalizer 保证）。
- MAC：`^([0-9A-Fa-f]{2}:){5}[0-9A-Fa-f]{2}$`。
- `ExtraNetworks`（主网卡之外的额外网卡）：Mode `user|bridged`（空按 `user`），MAC 非空且规范化后与主网卡及其它额外网卡不重复，Hardware 为空或 `virtio-net-pci|virtio-net-device|e1000e`；主网卡 + 额外网卡中 `bridged` 最多一块（socket_vmnet 单 fd 限制），超出返回 `invalid_argument`（detail `field=extra_networks`）。
- Display 640-3840 × 480-2160；VNC 端口 0 或范围 5910-5999。
- ExtraArgs 必须是偶数长度且每对以 `-device` 开头（见 §6.7）。
- `Update` 对克隆执行 `fn`，成功后整体替换；`fn` 返回错误时原对象不变。

---

## 5. UTM 导入（`internal/utm`）

### 5.1 实际 plist JSON 形状（已核对 14 个 bundle）

```json
{
  "ConfigurationVersion": 4,
  "Backend": "QEMU",
  "Drive": [
    {"Interface":"USB","Identifier":"...","ReadOnly":true,"ImageType":"CD"},
    {"Interface":"VirtIO","Identifier":"...","ReadOnly":false,
     "ImageName":"5F46...qcow2","ImageType":"Disk"}
  ],
  "Display": [{"Hardware":"virtio-gpu-pci","DynamicResolution":true,"NativeResolution":false}],
  "Sound": [{"Hardware":"intel-hda"}],
  "QEMU": {
    "AdditionalArguments": ["-vnc", ":2"],
    "TPMDevice": false, "RNGDevice": true, "UEFIBoot": true,
    "Hypervisor": true, "RTCLocalTime": false, "BalloonDevice": false
  },
  "Information": {"Name":"2403-5902","UUID":"D8FF9A09-2247-4EB9-B548-00380CDBB88E"},
  "Network": [{"Mode":"Shared","MacAddress":"FA:53:03:42:91:CF",
               "Hardware":"virtio-net-pci","PortForward":[]}],
  "Serial": [],
  "System": {"CPU":"default","CPUCount":2,"MemorySize":2048,
             "Architecture":"aarch64","Target":"virt"}
}
```

必须兼容的变体（全部已实测存在）：

- `Drive` 项可以没有 `ImageName`（空 CD 托盘），必须跳过。
- `Drive` 顺序即 boot 顺序；`ImageType` 还有 `LinuxKernel`、`LinuxInitrd`，`Interface=None`。
- `System.CPUCount=0`；`System.CPU="cortex-a72"`；`QEMU.Hypervisor=false`。
- `Network.Mode` 为 `Shared`、`Bridged`、`Emulated`；`PortForward` 可有 0/1 项，含 `HostAddress`。
- `Serial` 项 `Mode=TcpServer`、`TcpPort=4322/4312`。
- `AdditionalArguments` 中 `-vnc` 与 `:N` 是**两个数组元素**；`-append` 的值是**一个带字面双引号的字符串**。
- `Display.Hardware` 为 `virtio-gpu-pci` 或 `virtio-ramfb-gl`。

### 5.2 解析接口

```go
package utm

type Bundle struct {
    Path         string // .utm 绝对路径
    ConfigPath    string
    DataDir      string
    Config       plistConfig
    ConfigSHA256 string
}

type ImageInfo struct {
    Format      string   // qcow2|raw|...
    VirtualSize int64
    ActualSize  int64
    Snapshots   []string
}

type Prober interface {
    Info(ctx context.Context, path string) (ImageInfo, error)
}

func ParseBundle(ctx context.Context, bundlePath string) (*Bundle, error)
func ParseConfigJSON(data []byte, bundlePath string) (*Bundle, error) // 单测入口
func (b *Bundle) Candidate() Candidate

type Normalizer struct {
    Prober       Prober
    VarsDir      string // StateDir/vars
    VarsTemplate string // edk2-arm-vars.fd
}

func (n *Normalizer) Normalize(ctx context.Context, b *Bundle) (*store.VM, error)
func (n *Normalizer) EnsureVars(vm *store.VM) error

func ScanBundles(ctx context.Context, root string, maxDepth int) ([]*Bundle, error)
```

- `ParseBundle` 执行 `/usr/bin/plutil -convert json -o - <config.plist>`，超时 10 s，捕获 stderr；失败返回 `utm_parse_error` 并带 plutil 原文。
- `ParseConfigJSON` 不执行外部命令，供单测使用。
- `ScanBundles` 用 `filepath.WalkDir`，只收集目录名后缀 `.utm` 且含 `config.plist` 的路径；不跟随符号链接；按绝对路径去重；深度默认 6；结果排序。
- `Candidate` 为扫描表行：`path,name,uuid,backend,architecture,memory_mb,cpus,direct_kernel,has_tpm,network_mode,disk_count,disk_bytes,warnings,error`。

### 5.3 字段映射表

| UTM 字段 | `store.VM` | 规则 |
|---|---|---|
| `Information.UUID` | `ID` / `UTMUUID` | 大写；非法则拒绝导入 |
| `Information.Name` | `Name` | trim；与库内重名时追加 ` (2)`、` (3)` |
| `Backend` | — | 必须 `QEMU`，否则 `unsupported_backend`（Apple VZ 拒绝） |
| `System.Architecture/Target` | — | 必须 `aarch64`/`virt`，否则 `unsupported_arch` |
| `System.MemorySize` | `MemoryMB` | <512 拒绝 |
| `System.CPUCount` | `CPUs` | 0 → 4，警告；1-16 |
| `System.CPU` | `CPUModel` | `default` 时：HVF→`host`，TCG→`cortex-a72`；显式值保留 |
| `System.JITCacheSize` | `TCGSizeMB` | >0 时采用（clamp 64-4096），否则 512 |
| `System.ForceMulticore` | — | 忽略；始终 `sockets=1,cores=N,threads=1` |
| `QEMU.Hypervisor` | `Accel` | true→`hvf`，false→`tcg` |
| `QEMU.UEFIBoot` + kernel Drive | `Firmware` | 有 LinuxKernel→`kernel`；否则 UEFIBoot=true→`uefi`；否则 blocked“aarch64 virt 不支持 legacy BIOS” |
| `QEMU.RTCLocalTime` | `RTCLocalTime` | 原样 |
| `QEMU.RNGDevice` | `RNG` | 原样 |
| `QEMU.BalloonDevice` | `Balloon` | 原样 |
| `QEMU.TPMDevice` | `StartBlocked` | true 追加原因“需要 TPM (swtpm)” |
| `QEMU.AdditionalArguments` | `KernelCmdline/Input/ExtraArgs` | 见 §5.5 |
| `Drive` | `Disks` / `KernelPath` / `InitrdPath` | 见 §5.4 |
| `Network[0]` | `Network` | 见 §5.6；多于 1 个只取第一个并警告 |
| `Display[0].Hardware` | `Display.Hardware` | 只支持 `virtio-gpu-pci`；GL/其它→blocked |
| `Serial[]` | `Serial` | 只支持 `TcpServer`；端口 0，app 分配 |
| `Sound[]` | `Audio=false` | 首版默认关，仅记录原配置存在 |
| `Sharing.*` | `Notes` | VirtFS/WebDAV 共享目录、剪贴板首版不迁移 |
| `CPUFlagsAdd/Remove` | `Notes` | 非空时警告“CPU flags 未迁移” |

### 5.4 Drive → 磁盘/内核

按 `Drive` 数组顺序遍历：

1. `ImageType=LinuxKernel`：`KernelPath = resolve(DataDir, ImageName)`；`Firmware=kernel`；不占 bootindex。
2. `ImageType=LinuxInitrd`：`InitrdPath = resolve(...)`；不占 bootindex。
3. `ImageType=CD` 且 `ImageName == ""`：**空 CD 托盘，跳过**；不占 bootindex。
4. `ImageType=CD` 且有 `ImageName`：生成 USB CD，`Media=cdrom`、`ReadOnly=true`；占 bootindex。
5. `ImageType=Disk`：按 `Interface` 映射 `virtio|nvme|usb`；占 bootindex。
6. 其它/`Interface=None` 的非内核项：警告并跳过。

- `resolve`：`ImageName` 绝对路径直接用；相对路径 `filepath.Join(DataDir, ImageName)`，`filepath.Clean` 后必须仍在 `DataDir` 下，否则 `invalid_disk_path`。
- bootindex **重新连续编号**（0..n-1），空 CD 跳过后补位。例：`[空CD, Disk]` → 磁盘 `bootindex=0`。
- 每个磁盘调用 `Prober.Info`（`qemu-img info -U --output=json`）取 `format/virtual-size/actual-size`；缺失文件 `Missing=true` 并警告，不阻断导入（启动时再报错）。
- `actual_size > virtual_size` 时警告“磁盘文件大于虚拟容量，可能为预分配/异常”（实测 `kylinv10-2203`）。
- 磁盘接口大写归一为小写；`CD` 一律 USB（即使 UTM 写 VirtIO），并记 `OriginalInterface`。

### 5.5 `AdditionalArguments` 归一

输入是 `[]string`，按 token 顺序扫描，识别这些形态：

| 形态 | 处理 |
|---|---|
| `-vnc` + `:N` | 丢弃两者；VNC 由 manager 统一分配 |
| `-vnc=...` / `-vnc ...` 合并形式 | 丢弃 |
| `-append` + `"<cmdline>"` | 剥掉最外层一对 `"`，存 `KernelCmdline`，作为**一个** argv 元素保留 |
| `-append=<cmdline>` | 同上，去掉 `-append=` 前缀 |
| `-kernel` + path | 若 Drive 未提供，`KernelPath=resolve(path)`，丢弃；已有则以 Drive 为准 |
| `-initrd` + path | 同上 |
| `-device` + `virtio-keyboard-pci` / `virtio-tablet-pci` | `Input=virtio`，丢弃（避免重复） |
| `-device` + `usb-kbd` / `usb-mouse` / `usb-tablet` | `Input=usb`，丢弃 |
| `-device` + `virtio-gpu-pci` / `virtio-ramfb-gl` | 丢弃（显示由 manager 生成） |
| `-device` + `virtio-net-pci` | 丢弃（网络由 manager 生成） |
| `-device` + `virtio-rng-pci` | `RNG=true`，丢弃 |
| `-device` + `virtio-balloon-pci` | `Balloon=true`，丢弃 |
| `-device` + `intel-hda` / `hda-duplex` | 丢弃（音频默认关） |
| `-S` / `-daemonize` / `-monitor` / `-serial` / `-qmp` / `-pidfile` / `-display` / `-machine` / `-accel` / `-cpu` / `-smp` / `-m` / `-name` / `-uuid` / `-rtc` | 丢弃并计数警告 |
| 其它 `-device <model>` | 先按 §6.7 白名单过滤；允许的进入 `ExtraArgs`，denylist（usb-redir/virtfs/vfio 等）丢弃并警告 |
| 其它 token | 丢弃并记一条“已忽略 UTM 参数：<token>” |

- 剥引号只剥**一层**：`"\"a b\""` → `a b`；不按空格拆分。
- 若原 `AdditionalArguments` 已有 `-device virtio-keyboard-pci`，归一后 `Input=virtio`，builder 只生成一次。
- 无显式输入参数时：`Input.UsbBusSupport != "Disabled"` → `Input=usb`（匹配 UTM 默认 USB 输入）；`Disabled` → `virtio`。

### 5.6 Network 归一

- 只取 `Network[0]`；多于 1 个警告“仅迁移第一块网卡”。
- `Mode` 原样存 `OriginalMode`；生效 `Mode=user`。
- `MAC` 保留；非法/缺失则生成 `52:54:00:xx:xx:xx` 并警告。
- `PortForward`：
  - 找 `GuestPort==22` 的 TCP 项；有则生成 `HostFwd{Protocol:"tcp",HostAddress:"127.0.0.1",HostPort:0,GuestPort:22}`，`HostPort` 由 app 分配。
  - 没有则**自动补**一条 `22 → 自动端口`，并警告“已自动添加 SSH 转发（NAT 模式需要）”。
  - 其它 guest 端口的转发：首版不迁移，逐条写入 Notes。
  - 原 SSH 转发宿主端口（如 2222/2322）不复用，统一由 manager 在 2200-2299 重新分配；Notes 记录“原 SSH 宿主端口 N 已改为自动分配”。
- Shared/Bridged：追加警告“原网络模式 X 已映射为 user NAT；局域网入站需二期 socket_vmnet”。
- Emulated：无额外警告（本身就是 user NAT 语义）。
- 原 `HostAddress` 非 `127.0.0.1` 时警告，但统一绑定 `127.0.0.1`。

### 5.7 efi_vars 解析（重点）

`Normalize` 对 UEFI VM 执行：

1. `p := DataDir/efi_vars.fd`；不存在 → `VarsSource=fresh`，`VarsPath=StateDir/vars/<id>.fd`，`VarsFormat=raw`，警告。
2. `info := Prober.Info(p)`：
   - `format=qcow2` 且 `virtual_size == 67108864` → **原地引用**：`VarsPath=p`、`VarsFormat=qcow2`、`VarsSource=utm`。即使 `actual_size` 2-4 GB（UTM `suspend` 快照膨胀）也照用，因为 pflash 只看 64 MiB 虚拟大小；追加警告“含 UTM 挂起快照，首版不加载挂起状态；首次启动可能 fsck”。
   - `format=raw` 且 `virtual_size == 67108864` → 原地引用，`VarsFormat=raw`。
   - 其它尺寸/格式 → `fresh`，新 raw 64 MiB；警告“原 efi_vars 尺寸/格式异常，已新建 NVRAM，UEFI 启动项可能丢失”。
3. `EnsureVars` 只在 `VarsSource=fresh` 或文件缺失时，把 `FirmwareVars` 模板复制到 `VarsPath`（`0600`，校验 67108864 字节）；`utm` 源缺文件返回 `vars_missing`，不静默替换。
4. 绝不把 qcow2 的 `efi_vars.fd` 以 `format=raw` 传给 QEMU。

> 已实测：14 个 UTM 的 `efi_vars.fd` 顶层 `virtual-size` 都是 64 MiB；部分 `actual-size` 2-4 GB 且有 `suspend` 快照。`qemu-img info` 必须加 `-U`，否则运行中的 UTM 会因写锁失败。

### 5.8 扫描、去重、警告

- `ScanBundles` 返回 14 个唯一 bundle（含 `huawei9000` 下两个 direct kernel）。
- `app.Scan` 对每个 bundle 调 `ParseBundle` + `Candidate`，再标记：
  - `already_imported=true`：库内已有同 `UTMUUID` 或同 `UTMPath`。
  - `duplicate_of=<path>`：本次扫描中更早出现的同 UUID/同磁盘（`kylin-v4_副本`）。
  - `warnings`：解析阶段警告。
  - `error`：解析失败/不支持 Backend/Arch。
- `Import` 拒绝：
  - 同 UUID 已存在 → `duplicate_uuid`（409/跳过）。
  - 同磁盘路径已被其它 VM 占用 → `duplicate_disk`（409/跳过），即使 UUID 不同。
  - 同 MAC → 允许，追加警告。
  - 同名 → 显示名加 ` (2)`；ID 不变。
- 导入成功后 `UTMConfigSHA256` 记录；启动时若文件仍存在且 hash 变化，只追加警告“UTM 配置已变更”，不自动重读（用户可“恢复 UTM 默认”）。

---

## 6. QEMU 参数构建（`internal/qemu/args.go`）

### 6.1 接口

```go
type LaunchPlan struct {
    Argv        []string // [0] 是 cfg.QEMUBin
    QMPPath     string
    PIDPath     string
    LogPath     string
    VNCPort     int
    SSHHostPort int
    SerialPorts []int
    VarsPath    string
    Warnings    []string
}

func BuildPlan(cfg config.Config, vm *store.VM) (LaunchPlan, error)
```

- 纯函数：不启动进程、不创建文件、不探测端口、不修改 store（只 `os.Stat` 检查关键文件）。
- `Start` 前先 `EnsureVars`，再 `BuildPlan`；`dry-run` 只 `BuildPlan`。
- 所有参数用 `[]string` 传给 `exec.Command`，**不拼 shell、不手工转义**；含空格路径/`-append` 都是单元素。

### 6.2 固定顺序与逐项规则

```
-machine virt
-accel hvf | tcg[,thread=multi][,tb-size=N]
-cpu host | cortex-a72 | <显式模型>
-smp <N>,sockets=1,cores=<N>,threads=1
-m <MB>
-name <sanitized>
-uuid <id>
-nodefaults
-display none
-vnc 127.0.0.1:<port-5900>
-qmp unix:<QMPSocket>,server=on,wait=off
[-chardev socket,id=qga,<端点>,server=on,wait=off]
[-device virtserialport,chardev=qga,name=org.qemu.guest_agent.0]
-pidfile <RunDir/qemu.pid>
[-rtc base=localtime]
<firmware: pflash 或 kernel>
<disks>
<network>
<display device>
<input>
<serial>
[rng] [balloon] [audio]
<extra args>
```

规则：

1. `-accel`：
   - `hvf`：`-accel hvf`；`-cpu` 默认 `host`。
   - `tcg`：`-accel tcg` + `,thread=multi`（`TCGThreadMulti` 为 true 时）+ `,tb-size=<TCGSizeMB>`（默认 512）；`-cpu` 显式模型优先，否则 `cortex-a72`。
   - `CPUModel` 只允许 `^[A-Za-z0-9_.-]+$`，含逗号的 features 串拒绝（首版不支持）。
2. `-smp` 永远写全 `sockets/cores/threads`；`N=CPUs`（1-16）。
3. `-name`：只保留 `[A-Za-z0-9._-]`，其它替换 `_`，截断 64；空则用 ID 前 8 位。
4. `-uuid`：VM.ID（大写）。
5. `-vnc`：显式 `127.0.0.1:<display>`，`display = VNCPort - 5900`（5910→`:10`）；不写密码、不写 `,share`。`VNCPort` 必须在 5910-5999，否则 `invalid_port`。
6. `-qmp`：`unix:<cfg.QMPSocket(id)>,server=on,wait=off`。
7. `-pidfile`：`<cfg.RunDir(id)>/qemu.pid`。
8. `-rtc base=localtime` 仅 `RTCLocalTime=true`；否则不写（默认 UTC）。
9. **绝不生成 `-S`**；`ExtraArgs` 中的 `-S` 在导入时丢弃、builder 再次拒绝。
10. 不加 `-daemonize`；manager 自己持有进程并重定向日志。
11. **QGA 通道**（每台 VM 随启动接线，客户机侧是 `org.qemu.guest_agent.0` 串口）：
    - `-chardev socket,id=qga,<端点>,server=on,wait=off` + `-device virtserialport,chardev=qga,name=org.qemu.guest_agent.0`；与文本剪贴板的 `virtio-serial-pci` 复用同一存在性守卫，不重复发总线设备。端点非法 → 400 `invalid_argument`。
    - 端点 `QGAEndpoint(cfg, vm)`：unix 平台 `unix:<cfg.QGASocket(id)>`（`<QMPDir>/qga-<id>.sock`，与 QMP socket 同目录，manager 启动后 `chmod 0600`，路径超长守卫同 QMP）；Windows `tcp:127.0.0.1:<VNCPort+2000>`。
    - **Windows 为什么选回环 TCP 而不是命名管道**：Go 标准库 `net.Dialer` 拨不了 Windows 命名管道，而 `DialGuestAgent` 三平台共用同一个拨号器，走 TCP 客户端保持单一 `net.Conn` 语法，不为管道单开一条代码路径；且 QMP 在 Windows 已用“VNC 端口派生回环 TCP”（+1000）先例，端口稳定、manager 重启可接管。QGA 用 **+2000**（7910-7999）整体避开 QMP 的 +1000 带（6910-6999）——最初用过 +1001，两台 VNC 端口相邻的虚拟机会撞口：5910 那台的 QGA 6911 正是 5911 那台的 QMP 6911。客户机没装 agent 时该通道只是无人应答（`server=on,wait=off` 保证宿主侧永远连得上），不影响启动与其它设备。

### 6.3 UEFI / direct kernel

UEFI：

```
-drive if=pflash,format=raw,unit=0,file=<FirmwareCode>,readonly=on,file.locking=off
-drive if=pflash,format=<VarsFormat>,unit=1,file=<VarsPath>
```

- code 固定 Homebrew `edk2-aarch64-code.fd`（64 MiB raw），只读、`file.locking=off`，允许多 VM 共享。
- vars 的 `format` 取 `qcow2|raw`，与 §5.7 一致；文件必须存在，否则 `vars_missing`。
- `VarsPath` 不允许为空。

Direct kernel：

```
-kernel <KernelPath>
[-initrd <InitrdPath>]
[-append <KernelCmdline>]
```

- **不生成 pflash**。
- `KernelPath`/`InitrdPath` 必须存在，否则 `kernel_missing`。
- `KernelCmdline` 原样一个 argv；为空则不写 `-append`。
- 不再生成 UTM 的 `-vnc :N`，也不重复生成 UTM 已显式给过的 virtio 输入设备。

### 6.4 磁盘

按 `VM.Disks` 顺序，跳过 `Path==""` 的 CD；bootindex 连续从 0 开始。

| Media/接口 | 生成 |
|---|---|
| `media=disk`, `virtio` | `-drive if=none,id=drive<N>,file=<path>,format=<fmt>[,discard=unmap,detect-zeroes=unmap]` + `-device virtio-blk-pci,drive=drive<N>,bootindex=<idx>` |
| `media=disk`, `nvme` | 同上 drive + `-device nvme,drive=drive<N>,serial=<uuid前20位>`, `bootindex=<idx>` |
| `media=disk`, `usb` | drive + `-device usb-storage,drive=drive<N>,removable=on,bootindex=<idx>`；确保 `-device qemu-xhci,id=usb-bus` |
| `media=cdrom` | `-drive if=none,id=drive<N>,media=cdrom,readonly=on,file=<iso>,format=raw,file.locking=off` + `-device usb-storage,drive=drive<N>,removable=on,bootindex=<idx>`；确保 xhci |

- 只读磁盘（`ReadOnly=true`）：加 `readonly=on,file.locking=off`；不写 `discard`/`detect-zeroes`。
- 可写 qcow2 才写 `discard=unmap,detect-zeroes=unmap`；raw 不写。
- `file.locking=off` 只用于只读文件（code/ISO/只读盘），可写盘保持 QEMU 默认锁定，防止两个 VM/UTM 同盘。
- USB 总线只声明一次：`-device qemu-xhci,id=usb-bus`；USB 设备统一 `bus=usb-bus.0`。
- 所有 `-device` 在对应 `-drive` 之后；NVMe serial 取 `strings.ReplaceAll(ID,"-","")[:20]`。
- 磁盘文件缺失：`BuildPlan` 返回 `disk_missing`（HTTP 409），details 带 path。

### 6.5 网络

```
-device virtio-net-pci,mac=<MAC>,netdev=net0
-netdev user,id=net0[,hostfwd=tcp:127.0.0.1:<host>-:<guest>][,hostfwd=...]
```

- 主网卡为 `VM.Network`（`nil` 时不生成主网卡，新建默认有）；额外网卡存于 `VM.ExtraNetworks`（API 字段 `extra_networks`）。
- 多网卡：网卡列表 = 主网卡（若有）+ 额外网卡，netdev id 依次 `net0`、`net1`…；每块校验 MAC 非空且不重复、Hardware 白名单。额外网卡 `user` 模式只生成 `-netdev user,id=netN`，不处理 hostfwd；`bridged` 最多一块（主网卡或额外网卡其一），仍用 `socket_vmnet_client` 前置的 `fd=3` 通道（client 只前置一次）。`bridgeMAC(vm)` 扫描全部网卡返回桥接网卡的规范化 MAC。
- `HostFwd` 只允许 `tcp`（MVP）；host 固定 `127.0.0.1`；多个用逗号连接同一个 `-netdev`。
- 导入时只保留 SSH（guest 22）一条；其它转发不生成。
- 主机端口必须已分配且在 2200-2299（或用户显式设置后校验），否则 `invalid_port`。
- MAC 原样；新建 VM 用 `52:54:00` 前缀随机。
- Shared/Bridged 不改 QEMU 参数，只体现在 `OriginalMode` + 警告。

### 6.6 显示/输入/串口/其它

显示：

```
-device virtio-gpu-pci,xres=<W>,yres=<H>
```

- 只支持 `virtio-gpu-pci`；`virtio-ramfb-gl` 等 GL 设备在导入时 `StartBlocked`，builder 对 blocked VM 返回 `vm_blocked`。
- `xres/yres` 默认 1280×800；X11 客户机改分辨率需重启。

输入：

- `virtio`：`-device virtio-keyboard-pci` + `-device virtio-tablet-pci`。
- `usb`：确保 xhci，然后 `-device usb-tablet,bus=usb-bus.0`、`-device usb-mouse,bus=usb-bus.0`、`-device usb-kbd,bus=usb-bus.0`。
- `none`：不生成。
- **不加 `usb-redir`**；不做 USB 直通。

串口：

```
-chardev socket,id=ser<i>,host=127.0.0.1,port=<p>,server=on,wait=off
-device pci-serial,chardev=ser<i>
```

- 每个 `Serial.Port` 必须在 4400-4499；0 表示未分配（启动前 app 必须补分配）。
- 只支持 `TcpServer`；其它模式导入时丢弃并警告。

RNG/balloon/音频：

- `RNG=true` → `-device virtio-rng-pci`。
- `Balloon=true` → `-device virtio-balloon-pci`。
- `Audio=true` → `-audiodev coreaudio,id=audio0` + `-device intel-hda` + `-device hda-duplex,audiodev=audio0`；默认 false，不生成任何音频设备。

### 6.7 `ExtraArgs` 白名单

- 只接受成对的 `-device <model[,props]>`；其它任何 token 在 PATCH/导入时拒绝（`unsupported_extra_arg`）。
- `model` 取第一个逗号前的部分；denylist：`usb-redir`、`usb-host`、`virtio-9p-*`、`virtiofs*`、`vfio-*`、`ivshmem*`、`vhost-user-*`、`vhost-vsock*`、`vhost-scsi*`、`scsi-generic`、`nvme`（NVMe 由磁盘管理）、`virtio-blk-pci`、`virtio-net-pci`、`virtio-gpu-pci`、`virtio-keyboard-pci`、`virtio-tablet-pci`、`virtio-mouse-pci`、`usb-kbd`、`usb-mouse`、`usb-tablet`、`usb-storage`、`qemu-xhci`、`intel-hda`、`hda-duplex`、`virtio-rng-pci`、`virtio-balloon-pci`、`pci-serial`。
- 允许示例：`-device virtio-serial`、`-device virtio-serial-pci`、`-device virtio-scsi-pci`、`-device e1000e`（若用户坚持第二网卡，仍只一块 netdev，可能不可用；首版不推荐）。
- 该白名单同时防御 UTM `AdditionalArguments` 中潜在的 `-virtfs`/`-chardev pipe` 等宿主访问参数。

### 6.8 三个 golden argv 摘要

**2403-5902（UEFI/VirtIO/Shared→NAT，导入后首次分配 5910/2200）**

```
qemu-system-aarch64
-machine virt -accel hvf -cpu host
-smp 2,sockets=1,cores=2,threads=1 -m 2048
-name 2403-5902 -uuid D8FF9A09-2247-4EB9-B548-00380CDBB88E
-nodefaults -display none -vnc 127.0.0.1:10
-qmp unix:/tmp/qm-501/D8FF9A09-2247-4EB9-B548-00380CDBB88E.sock,server=on,wait=off
-pidfile .../run/D8FF.../qemu.pid
-drive if=pflash,format=raw,unit=0,file=/opt/homebrew/share/qemu/edk2-aarch64-code.fd,readonly=on,file.locking=off
-drive if=pflash,format=qcow2,unit=1,file=/Volumes/data/utm/2403-5902.utm/Data/efi_vars.fd
-drive if=none,id=drive0,file=/Volumes/data/utm/2403-5902.utm/Data/5F46....qcow2,format=qcow2,discard=unmap,detect-zeroes=unmap
-device virtio-blk-pci,drive=drive0,bootindex=0
-device virtio-net-pci,mac=FA:53:03:42:91:CF,netdev=net0
-netdev user,id=net0,hostfwd=tcp:127.0.0.1:2200-:22
-device qemu-xhci,id=usb-bus
-device usb-tablet,bus=usb-bus.0
-device usb-mouse,bus=usb-bus.0
-device usb-kbd,bus=usb-bus.0
-device virtio-gpu-pci,xres=1280,yres=800
-device virtio-rng-pci
```

**9000c-2403（direct kernel/NVMe/serial）**

```
... -accel hvf -cpu host -smp 4,... -m 2048 -name 9000c-2403 -uuid F262...
-nodefaults -display none -vnc 127.0.0.1:<allocated display>
-qmp ... -pidfile ...
-kernel /Volumes/data/utm/huawei9000/9000c-2403/9000c-2403.utm/Data/vmlinuz-hvf
-initrd /Volumes/.../initrd-patched.gz
-append "selinux=0 kysec_status=0 ... initcall_blacklist=ffa_init,krp_set_init"   # 单个 argv，无外层引号
-drive if=none,id=drive0,file=.../pangux-scratch.qcow2,format=qcow2,discard=unmap,detect-zeroes=unmap
-device nvme,drive=drive0,serial=51335782908149ACADAA,bootindex=0
-device virtio-net-pci,mac=52:54:00:24:03:01,netdev=net0
-netdev user,id=net0,hostfwd=tcp:127.0.0.1:2200-:22
-device virtio-gpu-pci,xres=1280,yres=800
-device virtio-keyboard-pci -device virtio-tablet-pci
-chardev socket,id=ser0,host=127.0.0.1,port=4400,server=on,wait=off
-device pci-serial,chardev=ser0
-device virtio-rng-pci
```

**centos8.5（TCG）**

```
-accel tcg,thread=multi,tb-size=512 -cpu cortex-a72 ...
```

Windows11：`BuildPlan` 直接返回 `vm_blocked`，不产生 argv。

---

## 7. 进程模型、QMP 与生命周期（`internal/qemu`）

### 7.1 进程

```go
type Exit struct {
    Code int
    Err  error
    At   time.Time
}

type Process struct {
    PID    int
    LogPath string
    WaitCh chan Exit
}

func Spawn(cfg config.Config, argv []string, logPath string) (*Process, error)
func (p *Process) Signal(sig syscall.Signal) error // 优先进程组
func (p *Process) Alive() bool
```

- `exec.Command(argv[0], argv[1:]...)`；`cmd.Stdout/Stderr` 直接指向以 `O_APPEND|O_CREATE|O_WRONLY, 0600` 打开的 `qemu.log`，**不接 pipe**，避免 manager 退出后 QEMU 收到 SIGPIPE。
- `cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}`，QEMU 成为新进程组组长；manager 的 Ctrl-C / launchd 停止不会连带 QEMU。
- `Start()` 后父进程关闭自己的文件描述符（子进程已 dup）；后台 goroutine `cmd.Wait()` 向 `WaitCh` 发一次 `Exit` 并关闭 channel。
- `Signal`：若 `syscall.Getpgid(pid)==pid`，用 `kill(-pid, sig)`；否则 `kill(pid, sig)`。只对本 manager 启动/接管的 QEMU 使用，绝不 signal 外部 UTM 进程。
- 日志开头由 manager 追加：

```
=== qemu-manager start 2026-12-10T15:00:00+08:00 vm=<id> ===
<argv 以空格拼接的可读形式，仅日志展示>
```

### 7.2 QMP

```go
type Client struct {
    conn net.Conn
    r    *bufio.Reader
    mu   sync.Mutex
    next int
}

func Dial(ctx context.Context, socketPath string, timeout time.Duration) (*Client, error)
func (c *Client) Execute(ctx context.Context, cmd string, args any, out any) error
func (c *Client) Powerdown(ctx context.Context) error
func (c *Client) Quit(ctx context.Context) error
func (c *Client) Status(ctx context.Context) (string, error)
func (c *Client) Close() error
```

协议细节：

- 连接后先读 greeting `{"QMP":{...}}`；发送 `{"execute":"qmp_capabilities","id":1}`，等待同 id 的 `return`。
- 请求带自增 `id`；读取时跳过 `{"event":...}`，直到匹配 id 的 `return` 或 `error`。
- 每次请求设置 `SetDeadline`（默认 5 s）；`Quit` 只写请求后关闭，不等待响应（QEMU 会立即退出）。
- 错误映射：连接失败 `qmp_unavailable`；QMP `error` 返回 `qmp_error` + `class/desc`。
- QMP socket 路径：`/tmp/qm-<uid>/<vm-id>.sock`。
  - 原因：macOS `sockaddr_un.sun_path` 只有 104 字节；`~/Library/Application Support/QemuManager/run/<uuid>/qmp.sock` 恰好 103 字节，用户名/目录稍变就失败。
  - `/tmp/qm-<uid>` 由 manager 创建 `0700`；启动前 `Lstat` 校验“已存在且是目录、属主本人、非符号链接”，否则拒绝启动；socket 创建后 `chmod 0600`。
  - 停止/崩溃清理时只删除对应 VM 的 socket，且确认没有存活 QEMU 持有它。

### 7.3 状态机

```
                  start ok
stopped ──start──▶ starting ─────────▶ running
   ▲                  │ fail              │
   │                  ▼                   │ stop
   │                error ◀──crash──┐     ▼
   │                  │             │  stopping
   │                  └──start──────┘     │ exit
   └──────────────────────────────────────┘

blocked：不是 state，是 running 前置条件；启动返回 409
external：不是持久 state；由磁盘 holder 推导，展示用
```

- 运行态只存内存：`map[vmID]*Runtime`。`Runtime`：

```go
type State string
const (
    StateStopped  State = "stopped"
    StateStarting State = "starting"
    StateRunning  State = "running"
    StateStopping State = "stopping"
    StateError    State = "error"
    StateExternal State = "external"
)

type Runtime struct {
    State     State
    PID       int
    StartedAt time.Time
    QMPOK     bool
    Adopted   bool
    LastError string
    ExitCode  *int
}
```

- 并发：
  - `Manager.mu` 保护 runtime map（短临界区）。
  - 每个 VM 一把 `sync.Mutex`（`sync.Map` 缓存），**start/stop/restart 全程持有该 VM 锁**；不同 VM 可并发。
  - QMP client 自身有 mutex，但同一 VM 的动作已被 VM 锁串行化。
  - store 有独立 RWMutex；端口分配有全局 `assignMu`。
- 启动/停止动作是**同步**的（HTTP 请求等待完成）；上限：stop 120 s + 升级 13 s，HTTP `WriteTimeout=180s`。
- manager 收到 SIGINT/SIGTERM：关闭 HTTP、关闭 QMP 连接、停止监控，**不 signal QEMU**，退出码 0；LaunchAgent 会用 `AbandonProcessGroup=true` 保留 QEMU。

### 7.4 启动流程（`Manager.Start`）

1. 获取 VM 锁；`runtime.State` 必须是 `stopped/error`，否则 `vm_running`（409）。
2. `vm.StartBlocked` → `vm_blocked`（409），details 带 reasons。
3. 校验端口已分配且未被其它 VM 使用；`VNCPort/SSH/Serial` 在范围内。app 在调用 `Start` 前已完成自动端口重选（§8.2），这里保留归属校验作为最后一道防线。
4. `EnsureVars`（fresh 缺失则复制模板）。
5. 磁盘存在性 + `lsof` 占用检查（见 §7.6）；外部占用 → `external_busy`（409），details 带 holder PID/command。
6. `ProbeBindable` 对 QEMU 实际绑定的每个地址（`127.0.0.1` + 局域网访问开启时的 `cfg.LANIP`）逐个探测 VNC/SSH/serial；占用 → `port_in_use`（409），details 带 port/kind。只探回环会漏掉只绑局域网 IP 的占用。
7. `BuildPlan`；`MkdirAll(RunDir,0700)`、`MkdirAll(QMPDir,0700)`；删除 stale `qmp.sock`/`qemu.pid`（仅确认无存活 QEMU 时）。
8. `Spawn`；把 runtime 置 `starting`。
9. 300 ms 后检查进程仍存活；若已退出，读 `qemu.log` 最后 30 行，返回 `qemu_start_failed`（500，details.log_tail）。
10. 每 100 ms 尝试 QMP `Dial`，最长 `StartupTimeout`（10 s）；成功后 `chmod 0600` socket，`query-status`。
11. 等 `qemu.pid` 出现（最多 2 s）；内容应与 PID 一致；缺失则由 manager 写一份（fallback，保证重启可接管）。
12. runtime = running，`StartedAt=now`，`QMPOK=true`，启动监控；返回。
13. 任一步失败：若已 spawn，按 SIGTERM→SIGKILL 清理；runtime=error，`LastError` 写原因。

### 7.5 停止流程（`Manager.Stop`）

参数：`force bool`、`timeout time.Duration`（默认 `StopGrace`，上限 120 s）。

优雅停止：

1. 获取 VM 锁；runtime 必须是 running（含 adopted / QMPOK=false），否则 `vm_not_running`（409）。
2. state=stopping。
3. QMP 可用：`system_powerdown`；等待进程退出（每 100 ms 检查 `Alive`），最多 `timeout`。
4. 仍存活：QMP `quit`；等待 5 s。
5. 仍存活或 QMP 不可用：`SIGTERM` 到进程组；等待 5 s。
6. 仍存活：`SIGKILL`；等待 3 s。
7. 仍存活：state=error，返回 `qemu_stop_timeout`（500），details.pid。
8. 成功：关闭 QMP、清理 pid/socket（保留 qemu.log）、state=stopped。

强制停止（`force=true`）：跳过步骤 3，直接 `quit` → 3 s → SIGTERM → 5 s → SIGKILL → 3 s。

- `Restart` 在**同一 VM 锁**内执行 stop+start，避免中间被其它动作插入。app 的 `Restart` 需要“停止后按释放情况重选端口”，因此改为 app 层 `Stop → 重选并写回 → Start`，并用每 VM action 锁串行 app 的 start/restart；manager 的 `Restart` 仍保留给直接调用方。
- 若 QMP 不可用但 PID 存活（manager 重启后 socket 丢失），跳过 powerdown，直接 SIGTERM；日志记录 warning。
- 停止后不删除磁盘、不修改 UTM 配置。

### 7.6 磁盘占用检测（`locks.go`）

```go
type Holder struct {
    PID     int    `json:"pid"`
    Command string `json:"command"` // lsof c 字段 + ps 补充
}

func CheckDisks(ctx context.Context, lsof, ps string, paths []string) (map[string][]Holder, error)
```

- 执行 `/usr/sbin/lsof -nP -Fpcf -- <path1> <path2> ...`（argv，无 shell）。
- 解析 `p<pid>`、`c<command>`、`f<path>` 记录；按路径聚合。
- `ps -ww -p <pid> -o command=` 补充完整命令行（仅展示/错误详情用，超时 2 s）。
- 退出码 1 表示无占用；>1 视为 lsof 错误。
- manager 维护 `Occupancy` 缓存：TTL 5 s，`/api/vms` 使用缓存；`Start` 强制刷新。
- 判定：
  - holder PID == 当前 VM runtime.PID → 自己，忽略。
  - 其它任何 holder → `external_busy`；UI state=`external`，显示 holder。
  - `lsof` 不可用/报错 → 记 warning，继续启动；QEMU 自身的镜像锁仍是最终防线。
- 检查路径：所有 `Disks[].Path`（含 CD/ISO）+ `VarsPath`（若 `VarsSource=utm`）。
- UTM 正在运行的 VM 会持有 `efi_vars.fd` 与 qcow2；因此同 VM 启动会被拒绝并显示 `QEMULauncher`/PID。

### 7.7 重启接管（`Manager.Reconcile`）

服务启动时、开始监听前执行：

1. 遍历 store 中所有 VM，读 `run/<id>/qemu.pid`。
2. `syscall.Kill(pid, 0)` 判断存活（EPERM 视为存活）。
3. `ps -ww -p <pid> -o command=` 校验命令行同时包含：
   - `-uuid <vm.ID>` 或 `-qmp unix:<cfg.QMPSocket(id)>`；且
   - `qemu-system-aarch64`（或配置的 QEMU 路径）。
   用于防止 PID 复用误接管。
4. 校验通过：尝试 QMP `Dial` + `query-status`；成功 → running，`Adopted=true`，`QMPOK=true`；失败但 PID 存活 → running，`QMPOK=false`，warning。
5. 校验失败/PID 不存在：删除 stale pid/socket（仅此情况），保持 stopped；**不杀进程**。
6. 启动监控 goroutine：每 2 s 检查 running 的 PID；退出则 state=stopped/error，关闭 QMP，清理 pid/socket。

- manager 重启不杀 VM；QEMU 的 `-pidfile` 与 QMP socket 是接管依据。
- 若 QEMU 被外部杀死，监控在 2 s 内发现并更新状态。

### 7.8 客户机 IP（QGA 客户端 + QEMU 用户网络兜底，5 s 缓存）

- 背景：QMP 没有 `guest-*` 命令（QEMU 11.1.0 实测 240 条命令中 0 条 `guest-*`），客户机 IP 首选 §6.2 规则 11 的自建 QGA chardev 通道。客户机没装/没运行 agent 时，管理器再用 QEMU 用户网络的宿主侧观测兜底（HMP `info usernet` + hostfwd 的 SSH banner）。
- 协议：QGA 是行分隔 JSON，形似 QMP 但**无 greeting、无 `qmp_capabilities` 握手**，首条请求即命令，应答同 `{"return":...}`/`{"error":...}` 信封。客户端独立于 QMP Client（`GuestAgent`），同一 VM 复用一条长连接；查询超时保留连接，只有传输断链才重拨（见 `task/2026-12-13-QGA长连接修复.md`）。
- 超时：拨号 ≤1 s、单请求 ≤2 s（完整往返 ≤3 s，小于 5 s 刷新周期，坏 socket 拖不垮循环）。
- 查询：`guest-network-get-interfaces` → 过滤回环（127/8、::1）与 IPv6 链路本地（fe80::/10）；保留 IPv4 169.254/16（无 DHCP 客户机的真实接口地址）；去重后 IPv4 排前。
- 八态（`Manager.GuestIPs` 返回的 state，进 API 的 `network.ip_state`）：
  - `ok`：agent 应答（列表可能为空 = 客户机只有回环地址）。
  - `unavailable`：请求已送达 chardev 但超时无应答（`ErrAgentUnavailable`）——`server=on,wait=off` 下宿主 socket 永远可连，“连得上但没人应”正是客户机没装 agent 的特征。
  - `no_channel`：running 但没有 QGA chardev（旧版本启动/外部启动）。
  - `channel_down`：有 QGA 端点但拨号失败（socket 缺失/拒绝）。
  - `user_net`：QGA 没给出有效地址，改由 QEMU 用户网络观测到的地址。来源有两类：`info usernet` 非 HOST_FORWARD 行里客户机发包的源地址（10.0.2.0/24，排除 .0/.2/.3/.255，且目的地不在该网段），或 guest 22 端口 hostfwd 返回 `SSH-` banner 后验证的默认 NAT 地址 10.0.2.15。该地址不是客户机自报，可能滞后；装了 agent 后以 `ok` 为准。
  - `arp`：网络模式为 `bridged` 且 QGA 没给出有效地址时，由宿主机 ARP 表按 VM 的 MAC 精确解析出的客户机局域网地址（macOS `/usr/sbin/arp -an`，1 秒超时；MAC 统一大写并补零到 6 组比较，忽略 incomplete/全零/全 F/组播）。只用于桥接 VM，user NAT 绝不走 ARP；桥接 VM 不查 slirp 用户网络/hostfwd（ARP 未命中后直接进入 probing/QGA 状态判断）；ARP 表未命中时宿主机会发一次广播 ping 让局域网设备进入 ARP 缓存（≥10 秒节流，2 秒超时，失败静默忽略）再按 MAC 匹配；ARP 表暂时查不到时保留上一轮 `arp` 结果，不闪烁。
  - `probing`：running 后 90 秒内 QGA 和兜底都没有结论；界面显示“正在探测”，不要提前断言没装 agent。
  - `unknown`：停止态/外部虚拟机/查询失败且无兜底结论；视图层对 unknown 不下发 `guest_ips`/`ip_state` 两字段（见 §9.3）。
- 缓存：manager 独立 goroutine 每 5 s 查所有 running VM；`GuestIPs` 先读缓存，再按通道给 `no_channel`/`unknown`；VM 停止或重启即清空缓存与探测状态。SSH banner 探测限速（前 5 分钟每 10 s，之后每 60 s），中途轮次保留上一轮 `user_net` 或 `arp` 结果（直到 QGA 或新的兜底成功），避免界面闪烁。
- 安全边界：SSH 探测只读一行 banner，不发送认证数据，读完立即关闭；不安装/注入任何客户机程序，不改 QEMU 参数。

---

## 8. 端口分配（`internal/qemu/ports.go`）

### 8.1 范围与保留

| 用途 | 范围 | 说明 |
|---|---|---|
| VNC | 5910-5999 | display = port-5900（:10-:99） |
| SSH hostfwd | 2200-2299 | guest 22，TCP，绑 127.0.0.1 |
| serial | 4400-4499 | `-chardev socket` TCP server |
| 保留 | 2222、5901、5902、4320-4329、8787 | UTM VNC/SSH/monitor/serial 与 manager 自身 |

- 2222 落在 SSH 范围内，分配时显式跳过。
- 任何用户请求的端口若在保留集合/范围外/已被其它 VM 占用 → 400/409，不静默改。

### 8.2 分配语义

```go
type Kind string
const (
    PortVNC    Kind = "vnc"
    PortSSH    Kind = "ssh"
    PortSerial Kind = "serial"
)

type ProbeFunc func(port int) error

type Allocator struct { cfg config.Config; probe ProbeFunc; mu sync.Mutex }

func NewAllocator(cfg config.Config) *Allocator
func NewAllocatorWithProbe(cfg config.Config, probe ProbeFunc) *Allocator

func (a *Allocator) Assign(vm *store.VM, used map[int]string) error
func (a *Allocator) Validate(kind Kind, port int, used map[int]string) error
func (a *Allocator) Next(kind Kind, used map[int]string) (int, error)

func ProbePortOn(ip string, port int) error
func BindAddrs(cfg config.Config, vm *store.VM) []string
func ProbeBindable(cfg config.Config, vm *store.VM, port int) error
func PortHolder(port int) string
```

- `Assign`：
  - VNC `0` → 范围内第一个未用且能 `Listen` 的端口；写入 `Display.VNCPort`。
  - SSH：若 `Network.HostFwd` 有 guest 22 且 `HostPort=0` → 分配；若 `HostPort>0` 校验。没有 SSH forward 则不分配。
  - 每个 `Serial.Port=0` → 分配 4400+。
  - 已分配的非 0 端口只校验，不重排。
- `ProbeFunc` 默认 `net.Listen("tcp4","127.0.0.1:<p>")` 后立即关闭；单测注入假函数。
- `BindAddrs` 返回 QEMU 实际绑定地址：永远是 `127.0.0.1`，局域网访问开启且 `cfg.LANIP` 是合法 IPv4 时再加该地址；`ProbeBindable` 逐地址试绑，任一失败即忙。
- `PortHolder` 用 `lsof -nP -iTCP:<port> -sTCP:LISTEN -Fpc` 查监听进程，返回 `PID <pid>（<command>）`；lsof 不可用/查不到返回空串，不影响启动。
- 分配在 **导入/新建时** 执行并立即 `store.Update` 持久化；启动/重启时若端口被外部程序占用，由 `app.reassignBusyPorts` 重选并写回：
  - 自动模式（`Overrides.VNCPort == nil` / `Overrides.SSHHostPort == nil`；串口永远自动）：先做 store 归属校验，再 `ProbeBindable`；忙则置 0 并用分配器在“排除本机”的占用表上取同段下一个空闲端口，记录 `PortChange{kind, old, new, holder}`，全部选完后一次 `store.Update` 写回；写回失败不启动。
  - 手动模式（对应用户在设置/连接地址里显式选过端口，Overrides 标记非 nil）：不自动改；忙则返回 409 `port_in_use`，details 带 `port/kind/holder/pinned=true`，文案提示用户去连接地址或设置改端口。
  - 被管理器内另一台虚拟机持有的端口：无论自动/手动都原样返回 409，不抢。
  - 整段无空闲端口：返回原有的“端口范围已无可用端口”409，记录不变。
  - 端口分配与 store 保存用 `app.assignMu` 串行，避免并发导入/启动拿到同一端口。

### 8.3 端口冲突详情

`port_in_use` details：

```json
{"port":5910,"kind":"vnc","owner":"D8FF...","holder":"PID 12345（qemu-system-aarch64）","pinned":true}
```

- owner：store 中占用该端口的 VM ID；外部进程用 `PortHolder`（lsof）查 holder。
- VNC/SSH 端口固定不变：外部占用返回 409（`pinned=true`），文案提示去连接地址或设置手动改端口；只有串口端口仍会在外部占用时重选并写回，响应里通过 `port_changes` 告知原端口/新端口/占用者。
- UI toast 显示“端口 5910 被 PID 12345（…）占用，已自动改用 5912”或手动模式的改端口提示。

---

## 9. HTTP API（`internal/api`）

### 9.1 通用约定

- Base URL：`http://127.0.0.1:8787`；只绑 IPv4 loopback。
- 请求/响应均 `application/json; charset=utf-8`；`GET /` 返回 HTML。
- 时间 RFC3339；字节数整数；布尔明确。
- 写方法：`POST`/`PATCH`/`DELETE`/`PUT`，必须带 `X-QM-Token: <64 hex>`。
- `DELETE /api/vms/{id}` 还要额外带 `X-QM-Local-Token: <本机管理口令>`，且请求必须被判为本机访问（见 §9.6）。
- `Host` 必须是 `127.0.0.1:8787` 或 `localhost:8787`；`Origin`（若有）必须是 `http://127.0.0.1:8787` 或 `http://localhost:8787`。否则 403。
- 请求体上限 1 MiB；`Content-Type: application/json`（无 body 的 action 可省略）。
- 统一错误：

```json
{
  "error": "人类可读中文消息",
  "code": "vm_running",
  "details": {"id": "D8FF..."}
}
```

- 错误码/状态表：

| code | HTTP | 含义 |
|---|---|---|
| `invalid_json` | 400 | JSON 解析失败/尾随内容 |
| `invalid_argument` | 400 | 字段校验失败，details.field |
| `unsupported_extra_arg` | 400 | ExtraArgs 非 `-device` 对/禁用模型 |
| `unsupported_network_mode` | 400 | 请求非 user NAT |
| `log_tail_too_large` | 400 | tail > 2000 |
| `token_missing` / `token_invalid` | 401 | 写请求 token 缺失/错误 |
| `invalid_credentials` | 401 | 改密时旧密码不正确（不触发前端登录跳转） |
| `too_many_requests` | 429 | 登录或改密连续失败锁定，Retry-After 给出等待秒数 |
| `origin_forbidden` / `host_forbidden` | 403 | CSRF/DNS rebinding 防护 |
| `not_found` | 404 | VM/资源不存在 |
| `delete_forbidden` | 403 | 删除不是本机来源，或缺少/错误本机管理口令 |
| `name_conflict` | 409 | 名称重复 |
| `vm_running` | 409 | 运行中不允许该操作 |
| `vm_not_running` | 409 | 停止/显示要求运行 |
| `vm_blocked` | 409 | Windows11/TPM/GL 等禁止启动 |
| `external_busy` | 409 | 磁盘被外部进程/UTM 占用 |
| `duplicate_uuid` / `duplicate_disk` | 409 | 导入去重 |
| `port_in_use` / `port_reserved` | 409 | 端口冲突/保留 |
| `vm_broken` | 409 | 磁盘/内核/vars 缺失 |
| `imported_disks_protected` | 400 | 历史保留码，删除链路已改按来源删盘，不再触发 |
| `disk_path_guard` | 400 | 删盘路径防护：utm bundle 缺失/磁盘越界，portable 磁盘路径是目录 |
| `qemu_not_found` | 503 | QEMU 二进制缺失 |
| `firmware_missing` | 503 | 固件缺失 |
| `qemu_start_failed` | 500 | QEMU 启动失败，details.log_tail |
| `qemu_stop_timeout` | 500 | 停止超时 |
| `qmp_unavailable` | 500 | QMP 连接/命令失败 |
| `display_failed` | 500 | TigerVNC/open 均失败 |
| `disk_space` | 507 | 新建磁盘空间不足 |
| `internal` | 500 | 未分类错误 |

### 9.2 端点总表

| 方法 | 路径 | 说明 | 写 token |
|---|---|---|---|
| GET | `/api/health` | 存活 | 否 |
| GET | `/api/system` | QEMU/固件/路径/磁盘/端口/计数 | 否 |
| GET | `/api/vms` | VM 列表 + 状态 | 否 |
| POST | `/api/vms` | 新建 | 是 |
| GET | `/api/vms/{id}` | 单 VM | 否 |
| PATCH | `/api/vms/{id}` | 修改设置/解除启动禁用（仅停止） | 是 |
| POST | `/api/vms/{id}/disks` | 新增一块硬盘（`{size_gb,interface}`，1..2048 GiB，默认 virtio，仅停止的本地 VM） | 是 |
| POST | `/api/vms/{id}/networks` | 新增一块额外网卡（`{mode}` = user\|bridged，自动生成唯一 MAC，至多一块桥接） | 是 |
| DELETE | `/api/vms/{id}/networks/{index}` | 删除一块额外网卡（index 为 `extra_networks` 下标） | 是 |
| DELETE | `/api/vms/{id}?delete_disks=0\|1` | 删除记录/按来源删磁盘（仅本机 + `X-QM-Local-Token`） | 是 |
| POST | `/api/vms/{id}/start` | 启动 | 是 |
| POST | `/api/vms/{id}/stop` | 优雅停止 | 是 |
| POST | `/api/vms/{id}/force-stop` | 强制停止 | 是 |
| POST | `/api/vms/{id}/restart` | 停止+启动 | 是 |
| POST | `/api/vms/{id}/display` | 拉起 TigerVNC | 是 |
| GET | `/api/vms/{id}/logs?tail=200` | tail qemu.log | 否 |
| POST | `/api/import/scan` | 扫描 .utm | 是 |
| POST | `/api/import` | 导入 | 是 |
| GET | `/api/remotes/setup-info` | 远程准备信息：本机公钥候选、脚本清单与下载 URL、Windows 准备步骤 | 否 |
| GET | `/api/remotes/scripts/{name}` | 下载白名单脚本原文（`qm_vm_probe.ps1` / `qm_vm_op.ps1`，attachment） | 否 |
| GET | `/api/isos` | 扫描 ISO 目录 | 否 |

### 9.3 `GET /api/vms`

响应：

```json
{
  "vms": [
    {
      "id": "D8FF9A09-2247-4EB9-B548-00380CDBB88E",
      "name": "2403-5902",
      "source": "utm",
      "state": "running",
      "pid": 12345,
      "uptime_s": 321,
      "blocked": false,
      "blocked_reasons": [],
      "memory_mb": 2048,
      "cpus": 2,
      "cpu_model": "host",
      "accel": "hvf",
      "firmware": "uefi",
      "rtc_local_time": false,
      "disks": [
        {
          "path": "/Volumes/data/utm/2403-5902.utm/Data/5F46....qcow2",
          "interface": "virtio",
          "media": "disk",
          "format": "qcow2",
          "read_only": false,
          "boot_index": 0,
          "virtual_size_bytes": 83876380672,
          "actual_size_bytes": 83876380672,
          "missing": false
        }
      ],
      "network": {
        "mode": "user",
        "original_mode": "Shared",
        "mac": "FA:53:03:42:91:CF",
        "hostfwd": [
          {"protocol":"tcp","host":"127.0.0.1","host_port":2200,"guest_port":22}
        ],
        "ssh_port_auto": true,
        "guest_ips": ["192.168.64.3"],
        "ip_state": "ok"
      },
      "display": {
        "xres": 1280, "yres": 800,
        "vnc_port": 5910, "vnc_display": 10,
        "hardware": "virtio-gpu-pci",
        "vnc_port_auto": true
      },
      "input": "usb",
      "audio": false,
      "serial": [],
      "rng": true,
      "balloon": false,
      "extra_args": [],
      "notes": ["网络模式 Shared 已映射为 user NAT", "含 UTM 挂起快照，首版不加载"],
      "group": "工作",
      "warnings": [],
      "utm_path": "/Volumes/data/utm/2403-5902.utm",
      "utm_uuid": "D8FF9A09-2247-4EB9-B548-00380CDBB88E",
      "utm_config_sha256": "…",
      "last_error": "",
      "qmp_ok": true,
      "stats": {
        "cpu_pct": 12.5,
        "disk_read_bps": 10240.0,
        "disk_write_bps": 0.0,
        "sampled_at": "2026-12-10T15:00:04+08:00"
      },
      "created_at": "2026-12-10T14:00:00+08:00",
      "updated_at": "2026-12-10T15:00:00+08:00"
    }
  ],
  "counts": {"total": 1, "running": 1, "blocked": 0},
  "server_time": "2026-12-10T15:00:05+08:00"
}
```

- `state` 取 `stopped|starting|running|stopping|error|external`；`external` 由磁盘 holder 推导。
- `stats` 由后台每 2 秒采样一次，读内存不触发 IO，字段可能整体省略：
  - `cpu_pct` 是宿主机 QEMU 进程的累计 CPU 时间差分，100 = 占满一个核，多核可超过 100；刚启动、采样不足两次或进程时间读不到时省略。
  - `disk_read_bps` / `disk_write_bps` 来自 QMP `query-blockstats` 的累计字节差分，只统计 `drive<数字>` 顶层设备（CD、pflash 与 parent 节点不计）；无 QMP 通道或查询失败时省略。
  - `sampled_at` 是这些值最近一次成功采样的时间；超过 10 秒没有新样本即视为过期、不再返回。
- `network.guest_ips` / `network.ip_state` 是客户机 IP 状态（协议与缓存见 §7.8）：`ip_state=ok` 为 QGA 上报；`user_net` 为 QEMU 用户网络侧观测（不是客户机自报）；`arp` 为桥接客户机 IP 由宿主机 ARP 表按 MAC 解析；`probing` 为启动后 90 秒内尚无结论；`unavailable` / `no_channel` / `channel_down` 为代理或通道状态。`guest_ips` 仅在过滤后有可用地址时出现（IPv4 在前；客户机只报回环地址时省略）；`unknown`（停止态/外部虚拟机/查询失败且无兜底结论）两字段都不下发，前端不显示客户机 IP 行。
- `warnings` 是动态的（UTM config 变化、磁盘缺失、端口被占等）；`notes` 是持久化备注：导入时的迁移说明加用户经 PATCH `notes` 字段维护的内容（契约见 §9.5），PATCH 后 GET 即回显。`group` 是用户经 PATCH `group` 维护的侧栏分组名（空串省略，表示未分组）。
- `display.vnc_port_auto` / `network.ssh_port_auto` 表示端口是否处于自动分配模式；false 表示用户手动钉死，启动时不会被自动改。
- `port_changes` 只在 `POST /start`、`POST /restart` 的响应里出现（`omitempty`）：`[{"kind":"vnc","old":5910,"new":5912,"holder":"PID 27045（qemu-system-aarch64）"}]`，表示本次启动前自动重选过端口。
- `disks[].virtual_size_bytes` 缺失/未探测时为 0。

### 9.4 `POST /api/vms`

请求：

```json
{
  "name": "test-8g",
  "memory_mb": 2048,
  "cpus": 2,
  "disk_gb": 8,
  "iso_path": "",
  "uefi": true,
  "ssh_forward": true,
  "vnc_port": 0
}
```

- 缺省：`memory_mb=2048`、`cpus=2`、`disk_gb=40`、`uefi=true`、`ssh_forward=true`、`vnc_port=0`（自动）。
- `uefi=false` → 400（aarch64 首版只支持 UEFI）。
- 校验：名称、范围、`disk_gb` 8-2048、`iso_path` 存在且是文件、VNC 端口（0 或范围）。
- 空间：`free_bytes >= disk_gb*1.05 + 1GiB`，否则 507。
- 动作：
  1. `MkdirAll(VMDir,0700)`。
  2. `qemu-img create -f qcow2 <VMDir>/disk0.qcow2 <disk_gb>G`。
  3. 复制 `FirmwareVars` 到 `<VMDir>/efi_vars.fd`（raw 64 MiB，0600）。
  4. 若 ISO：`Disks=[CD(iso, boot 0), disk(boot 1)]`；否则 `[disk(boot 0)]`。
  5. 分配端口、生成 UUID/MAC、写 store。
  6. 任一步失败：删除本次创建的 VMDir（仅新目录）并返回错误。
- 返回 201 + `VMView`。

### 9.5 `PATCH /api/vms/{id}`

请求（全部可选）：

```json
{
  "name": "2403-5902",
  "memory_mb": 1536,
  "cpus": 2,
  "cpu_model": "host",
  "accel": "hvf",
  "vnc_port": 5910,
  "ssh_forward": true,
  "ssh_host_port": 2200,
  "xres": 1280,
  "yres": 800,
  "input": "usb",
  "audio": false,
  "cd_iso": "/Volumes/data/isos/foo.iso",
  "extra_args": ["-device", "virtio-serial"],
  "notes": ["安装完成，已装驱动"],
  "group": "工作",
  "clear_start_block": false,
  "reset_utm_defaults": false
}
```

语义：

- 常规设置仅 `state=stopped|error`（blocked 但停止也算）可改；运行/启动/停止中 → 409 `vm_running`。例外：只包含 `vnc_port` / `ssh_host_port` / `notes` / `group` 的 PATCH 允许在运行中执行（连接地址卡的行内编辑、备注与分组编辑）：都只改记录、不动运行中的 QEMU（端口下一次启动生效；notes/group 是纯元数据、即时生效）。
- `reset_utm_defaults=true`：不能与其它字段同时出现；仅 `source=utm`；重新 `ParseBundle+Normalize`，保留当前 ID/端口/`VarsPath`（若 fresh），清空 Overrides，重新计算 blocked/warnings；UTM 文件不存在 → 409 `utm_missing`。
- `clear_start_block=true`：清除 `start_blocked` 与 `start_block_reasons`（`UpdatedAt` 随保存自动刷新）；单向解除，可单独调用也可与其它字段同请求。导入归一器是唯一把 blocked 写 true 的一方。
- `start_block` 字段只拒不放：请求给出 `start_block=true` → 400 `invalid_argument`（`field=start_block`），不支持 API 手动加禁。
- `vnc_port=0` → 改回自动分配：清掉 `Overrides.VNCPort` 手动标记，保留当前端口号作为当前值（当前值缺失/失效才立即分配）；>0 校验范围/保留/占用，并写入 `Overrides.VNCPort` 钉死，启动时不再自动换。
- `ssh_forward=false` → 删除 guest 22 的 HostFwd；`true` → 确保存在，host 端口取 `ssh_host_port`（>0）或现有/自动。
- `ssh_host_port` 单独给出 >0 → 设置并隐含启用，同时写入 `Overrides.SSHHostPort` 钉死；=0 → 改回自动分配：保留当前端口并清掉标记（不删除转发；删除转发用 `ssh_forward=false`）。
- `cd_iso`：
  - 非空：替换第一个 `media=cdrom`；没有则在 `Disks` 最前插入 CD（boot 0），其它磁盘 bootindex 顺延。
  - `""`：删除所有 CD。
  - 文件必须存在且是普通文件。
- `extra_args`：整表替换，按 §6.7 校验。
- `notes`：整表替换（用户备注与导入迁移说明共用一份）；每条 trim、去空行，最多 20 条、单条 ≤200 字、合计 ≤2000 字，超限 400 `invalid_argument`（field=notes）；空数组=清空；运行中也可改（备注不进 QEMU 命令行，属管理器侧元数据，对齐 PVE）；不写 `Overrides`，只更新 `VM.Notes`，PATCH 后 GET/列表即时回显。
- `group`：去首尾空白后按 rune 计 ≤40 字、不含 Unicode 控制字符（`unicode.IsControl`，覆盖 ASCII C0/DEL 与 C1），非法返回 400 `invalid_argument`（field=group）；空串=移出分组；运行中也可改（纯管理器侧元数据，不进 QEMU 命令行）；远程 VM 同样允许修改，远程同步更新已有记录时保留原分组；不写 `Overrides`，PATCH 后 GET/列表即时回显。
- 修改只写 `VM` + `Overrides`，**不写 UTM config**；下一次启动生效。
- 返回 200 + `VMView`。

### 9.6 `DELETE /api/vms/{id}`

门禁（先于一切业务处理，任一不满足 → 403 `delete_forbidden`）：

- 必须被判为本机访问（`isLoopbackRequest`：TCP 来源回环且 Host 为回环）。不满足时错误为“只有本机可以删除虚拟机”，不比较口令、不透露口令是否正确。
- 必须带 `X-QM-Local-Token`，与本机管理口令常量时间比较。不满足时错误为“本机管理口令不正确”。
- 口令：`crypto/rand` 32 字节 hex，存 `StateDir/local-token`（0600），首次 `serve` 时生成；损坏即报错，不静默重建。只能在本机用 `qemu-manager local-token` 读取，不经任何 HTTP 响应/页面/URL/日志暴露。
- 仅靠地址判定不可靠：ssh 隧道、反向代理、内网穿透、虚拟机内程序转发都能满足回环判定（已实测），所以必须叠加口令。

业务语义（门禁通过后）：

- 运行/停止中 → 409 `vm_running`。
- `delete_disks=1`（按来源删盘）：
  - `source=new` → 删除 `cfg.VMDir(id)`（`RemoveAll`，不跟随符号链接），再删记录。
  - `source=utm` → 校验 `UTMPath` 是存在的目录且全部 `Disk.Path` 都在其内，任一不满足 → 400 `disk_path_guard`（一个都不删）；通过则 `RemoveAll(UTMPath)`，再删记录。
  - `source=portable` → 逐个 `os.Remove` 引用的磁盘文件（`vmDiskPaths` 语义：磁盘路径 + utm 来源的 vars 文件）；文件已缺失跳过；路径是目录 → 400 `disk_path_guard`；不递归删任何目录。
  - `imported_disks_protected` 保留为历史码，当前链路不再触发。
- 默认 `delete_disks=0`：只删记录，任何来源的磁盘文件都不动。
- 成功 204。

### 9.7 动作端点

`POST /api/vms/{id}/start`
- 无 body；成功 200 + `VMView`（state=running）；失败按错误表。
- 同步等待 QMP 就绪（≤10 s）。

`POST /api/vms/{id}/stop`
```json
{"timeout_s": 60}
```
- 缺省 60，范围 5-120；成功 200 + `VMView`（stopped）。
- 超时升级后仍失败 → 500 `qemu_stop_timeout`。

`POST /api/vms/{id}/force-stop`
- 无 body；成功 200 + `VMView`。

`POST /api/vms/{id}/restart`
```json
{"timeout_s": 60}
```
- stop+start；成功 200 + `VMView`。

`POST /api/vms/{id}/display`
- 要求 running；否则 409。
- 服务端尝试：
  1. `exec.Command(cfg.VNCViewer, "127.0.0.1:<port>")`，`Setpgid=true`，stdout/stderr→`os.DevNull`，`Start` 后 `Release`。
  2. 失败 → `/usr/bin/open vnc://127.0.0.1:<port>`。
  3. 都失败 → 500 `display_failed`。
- 响应：

```json
{"launched": true, "viewer": "tigervnc", "fallback": false,
 "vnc_url": "vnc://127.0.0.1:5910"}
```

### 9.8 日志

`GET /api/vms/{id}/logs?tail=200`

```json
{
  "path": "/Users/example/Library/Application Support/QemuManager/run/D8FF.../qemu.log",
  "lines": ["..."],
  "truncated": false,
  "size_bytes": 12345
}
```

- `tail` 默认 200，最大 2000；超过 → 400 `log_tail_too_large`。
- 只读该 VM 的固定路径；文件不存在 → `lines=[]`。
- 实现：从文件尾读最多 256 KiB，按行切，取最后 N 行；`truncated` 表示窗口被截断。
- 不返回 UTM `.utm` 内文件；不返回 manager 服务日志（服务日志由 LaunchAgent 文件提供）。

### 9.9 导入扫描/导入

`POST /api/import/scan`

```json
{"root": "/Volumes/data/utm"}
```

- `root` 省略用 `cfg.UTMRoot`；必须是该目录本身或其子目录，否则 400。
- 响应：

```json
{
  "root": "/Volumes/data/utm",
  "scanned": 16,
  "unique": 14,
  "candidates": [
    {
      "path": "/Volumes/data/utm/2403-5902.utm",
      "name": "2403-5902",
      "uuid": "D8FF9A09-2247-4EB9-B548-00380CDBB88E",
      "backend": "QEMU",
      "architecture": "aarch64",
      "memory_mb": 2048,
      "cpus": 2,
      "direct_kernel": false,
      "has_tpm": false,
      "network_mode": "Shared",
      "disk_count": 1,
      "disk_bytes": 83876380672,
      "already_imported": false,
      "duplicate_of": "",
      "warnings": ["网络模式 Shared 将映射为 user NAT"],
      "error": ""
    }
  ],
  "duration_ms": 42
}
```

`POST /api/import`

```json
{"paths": ["/Volumes/data/utm/2403-5902.utm"]}
```

- 也支持 `{"uuids":["D8FF..."]}`（内部先扫描 root 匹配）。
- 每个路径独立处理，串行（`importMu`）；部分失败仍返回 200：

```json
{
  "imported": [/* VMView */],
  "skipped": [{"path":"...","uuid":"...","code":"duplicate_uuid","reason":"..."}],
  "failed":  [{"path":"...","code":"utm_parse_error","reason":"..."}]
}
```

### 9.10 ISO / system / health

`GET /api/isos`

```json
{"isos":[{"path":"/Volumes/data/isos/a.iso","name":"a.iso","size_bytes":123,"mtime":"..."}]}
```

- 扫描 `cfg.ISODirs`，递归深度 3，最多 500 条，按 mtime 降序；跳过符号链接；仅 `.iso` 普通文件。
- 不做写入。

`GET /api/system`

```json
{
  "version": "0.2.0",
  "go": "go1.27.1",
  "platform": "darwin/arm64",
  "pid": 123,
  "uptime_s": 100,
  "qemu": {"path": "/opt/homebrew/bin/qemu-system-aarch64", "version": "11.1.0", "ok": true, "error": ""},
  "qemu_img": {"path": "...", "version": "11.1.0", "ok": true},
  "firmware": {"code": "...", "vars": "...", "ok": true, "error": ""},
  "vncviewer": {"path": "...", "ok": true},
  "paths": {"state": "...", "vms": "...", "utm_root": "..."},
  "disk": {"vms_free_bytes": 77309411328, "vms_total_bytes": 1000000000000, "state_free_bytes": 0},
  "ports": {
    "vnc": [5910, 5999], "ssh": [2200, 2299], "serial": [4400, 4499],
    "reserved": [2222, 5901, 5902, 4320, 4321, 4322, 4323, 4324, 4325, 4326, 4327, 4328, 4329]
  },
  "counts": {"vms": 14, "running": 0, "blocked": 1}
}
```

- 外部命令带 3 s 超时；失败不 500，`ok:false` + `error`。
- `disk` 用 `syscall.Statfs`（`Bavail*Bsize`）。

`GET /api/health`

```json
{"ok": true, "version": "0.2.0", "pid": 123, "uptime_s": 100, "time": "..."}
```

- 不检查 QEMU；liveness only。

### 9.11 静态页

- `GET /` 与 `GET /login`：保持 `Cache-Control: no-store`，并由服务端注入版本化资源 URL。`index.html` 模板占位 `__QM_STYLE_CSS__` / `__QM_APP_JS__`，服务端替换为 `/v/<assetVersion>/style.css` / `/v/<assetVersion>/app.js`，再把 `__QM_TOKEN__` 替换为 token；`login.html` 用 `{{.StyleHref}}` 注入 `/v/<assetVersion>/style.css`。CSP/安全头不变。
- 版本化静态资源 `GET /v/<assetVersion>/<file>`：`assetVersion` 为 5 个嵌入资源（`app.js`、`api.js`、`chart.js`、`ui.js`、`style.css`，固定顺序）按「名字 + `\0` + 内容」拼接后 sha256 的前 16 位十六进制。仅白名单内文件名且版本匹配才返回 200（否则 404），响应 `Cache-Control: public, max-age=31536000, immutable`；ETag 与 gzip 在启动时预计算，304/`Accept-Encoding`（含 q=0）语义同旧路由。相对 import 自动落在同一版本前缀下，无需改写 JS。
- 旧路由 `GET /app.js`、`/chart.js`、`/api.js`、`/ui.js`、`/style.css` 保留，`Cache-Control: no-cache`，正确 MIME；其它路径 404；**不使用 `http.FileServer` 指向磁盘**，无目录穿越面。
- 未登录豁免仅限 `/login`、`/logout`、`/style.css` 与当前版本的 `/v/<assetVersion>/style.css`；JS 模块仍需登录。
- 安全头：`X-Content-Type-Options: nosniff`、`X-Frame-Options: DENY`、`Referrer-Policy: no-referrer`、`Content-Security-Policy: default-src 'self'; img-src 'self' data:; style-src 'self'; script-src 'self'; frame-ancestors 'none'`。

### 9.12 网页控制台 WebSocket 代理与自愈

- `GET /ws/vnc/{id}`（`internal/api/ws.go`）：先校验 VM 运行且 VNC 端口就绪（否则 409），再独立 dial 一条 QEMU VNC TCP（失败 502），随后升级 WebSocket；每个浏览器 tab 一条上游连接，不共享、不分发。连接元数据用于列表徽标（网页/远程桌面人数）。
- 心跳：每 20s `ws.Ping`，pong 等待 10s；超时或任一方向退出即统一关闭两端。关闭日志在原有 `vm`/`remote`/`reason` 之外追加 `trigger`（browser/upstream/heartbeat）、`duration`、`bytes_browser_to_qemu`、`bytes_qemu_to_browser`，用于区分「用户关页」与「上游断开/心跳失败」。
- 客户端看门狗（`web/novnc/app/qm-watchdog.js`，由 `vnc.html` 引入）：
  - 静默 ≥12s 发 1×1 非增量 `FramebufferUpdateRequest`（走 noVNC 自己的 `RFB.messages.fbUpdateRequest` 与 `_sock` 队列；QEMU 会强制重脏该像素并回包）；6s 无回包或渲染队列 `pending()` 连续 ≥10s 判定卡死，关闭 socket 让 noVNC 按 `reconnect=1` 在 5s 后自动重连（新 VncState 必然全量刷新）。
  - 静默 ≥120s 且距上次整屏刷新 ≥120s 时发一次整屏强制刷新，修补上游丢掉的脏区域（残影）。探针与真实内容合并到同一帧时按「完成帧」统一计为探针答复，代价是整屏刷新最多提前一个探针周期，不会连续刷屏。
- 自愈时延：判定在 5s tick 上进行，最坏约 30s（≤15s 静默判定 + 探针等待按 tick 实际约 10s + noVNC 5s 重连延迟）；冻结时若已有探针在途会更快。
  - 页面隐藏时监听 `visibilitychange` 统一 reset：后台标签页的定时器可能被浏览器冻结或节流，恢复可见时不能带着隐藏前的未决探针/renderPendingSince 去判定，否则会误重连。重连会产生新的 RFB 实例，看门狗按实例重新绑定。
- 上游缺陷背景：QEMU 11.1.x `ui/vnc.c` 的 `vnc_abort_display_jobs()` 在显示切换（pageflip）中止在飞更新 job 时，只在 `vs->update == VNC_STATE_UPDATE_NONE` 时回收 `job_update`，且不重脏已清的 dirty 位——客户端表现为残影；若中止窗口内客户端有新请求在途，`job_update` 永久悬挂，后续所有更新被 `vnc_should_update()` 拒绝（永久不更新，重连才恢复）。上游修复 commit `b444a702a8` 仅在 master；v11.1.4 与 v11.1.0 的该文件相同，升级无效。多客户端会放大该竞态（后连接者丢得更多），`share=ignore` 让 TigerVNC 与网页端并存正是触发条件之一。
- 禁令：不得在 Go 代理层向上游字节流注入 RFB 消息。noVNC 的 `websock.sQpushBytes` 会在发送缓冲区边界把单条 RFB 消息拆到多个 WebSocket 帧，盲注入会撕裂客户端消息；探针必须走页面侧 noVNC 的发送通道。

---

## 10. 前端设计（`web/`）

### 10.1 约束

- 单页、无框架、原生 ES modules；`index.html` + `app.js` + `api.js` + `ui.js` + `style.css`。
- 无 CDN、无外链字体/图标；不引入 npm/Node。
- 中文界面，`<html lang="zh-CN">`。
- token 从 `<meta name="qm-token" content="__QM_TOKEN__">` 读取。
- 2 s 轮询列表；日志面板打开时 2 s 轮询日志；避免重叠请求。
- 明/暗主题，CSS 变量；默认跟随系统，手动选择存 `localStorage`。
- 所有用户数据用 `textContent`/属性赋值渲染，禁止 `innerHTML` 拼接 VM 名/路径（防 XSS）。

### 10.2 DOM 骨架

```html
<body>
  <header class="appbar">
    <div class="brand">QEMU Manager</div>
    <div class="appbar-actions">
      <span id="conn-status" class="conn ok">已连接</span>
      <button id="theme-toggle" class="icon-btn" title="切换主题" aria-label="切换主题">◐</button>
    </div>
  </header>

  <div class="layout">
    <aside class="sidebar">
      <div class="sidebar-toolbar">
        <input id="search" type="search" placeholder="搜索虚拟机" aria-label="搜索虚拟机">
        <button id="btn-create" class="primary">新建</button>
        <button id="btn-import">导入</button>
      </div>
      <ul id="vm-list" class="vm-list" role="listbox" aria-label="虚拟机列表"></ul>
      <div id="list-empty" class="empty" hidden>暂无虚拟机</div>
    </aside>

    <main class="detail">
      <div id="detail-empty" class="empty">选择左侧虚拟机查看详情</div>
      <section id="detail-content" hidden>
        <div class="detail-head">
          <div>
            <h1 id="vm-name"></h1>
            <div id="vm-subtitle" class="muted"></div>
          </div>
        </div>

        <div class="toolbar" role="toolbar" aria-label="虚拟机操作">
          <button data-action="start">启动</button>
          <button data-action="unblock" hidden>允许启动</button>
          <button data-action="stop">停止</button>
          <button data-action="force-stop" class="subtle">强制停止</button>
          <button data-action="restart">重启</button>
          <button data-action="display">显示</button>
          <button data-action="settings">设置</button>
          <button data-action="logs">日志</button>
          <button data-action="delete" class="danger">删除</button>
        </div>

        <div id="vm-warnings" class="warnings" hidden></div>
        <section id="overview" class="cards" aria-label="概览"></section>

        <section id="log-panel" class="log-panel" hidden>
          <div class="log-head">
            <span>QEMU 日志（最后 200 行）</span>
            <button id="log-refresh">刷新</button>
            <button id="log-close">关闭</button>
          </div>
          <pre id="log-content"></pre>
        </section>
      </section>
    </main>
  </div>

  <dialog id="dlg-create" class="modal">…</dialog>
  <dialog id="dlg-import" class="modal">…</dialog>
  <dialog id="dlg-settings" class="modal">…</dialog>
  <dialog id="dlg-delete" class="modal">…</dialog>
  <dialog id="dlg-unblock" class="modal">…</dialog>
  <div id="toasts" class="toasts" aria-live="polite" aria-atomic="false"></div>

  <!-- 模板占位 __QM_APP_JS__ 由服务端渲染时替换为 /v/<assetVersion>/app.js -->
  <script type="module" src="/v/<assetVersion>/app.js"></script>
</body>
```

详情概览卡片（6 张，`renderOverview`）：

1. 状态与硬件：状态（六态色点+文案，含运行时长/PID）、来源（UTM 路径 / 新建；UTM 配置 hash 简短）、CPU（vCPU 数/模型/加速器）、内存、QMP 连接、最近错误。
2. 资源占用：原生 canvas 折线图（`web/chart.js`，零依赖；CPU/磁盘读/磁盘写三条线，改成三块独立小面板：每块左侧 64px 刻度槽 + 绘图区、各自独立量程与单位，底部共享一条最近 5 分钟的时间轴，最新点画圆点）+ 图例 DOM（`.chart-legend`，每项色点/名称/当前值/峰值/单位）与 `.chart-hint`；CPU 默认 0–100%，峰值超过 90.9% 时按 1.1 倍扩量程并画虚线 100% 参考线；磁盘读写按各自可见窗口峰值自适应，峰值全 0 时量程下限 1 KiB/s；单位统一 B/s、KiB/s、MiB/s、GiB/s（与 `ui.js` 的 `formatBytes` 同口径）。每 VM 独立内存缓冲、2 s 追加一次、上限 2 万点（超出丢最旧）；缺失 stats 时追加 null 采样、断线不补零；只绘制窗口内的点，无任何持久化，页面刷新即清零。
3. 磁盘（数量、虚拟总量、每块路径可展开）。
4. 网络（NAT、客户机 IP 状态行（§9.3）、MAC、SSH 端口、原 UTM 模式、局域网访问）。
5. 显示与设备（VNC `127.0.0.1:<port>`、分辨率、输入类型、RNG/balloon/audio、serial 端口、额外参数）。
6. 连接地址（SSH/VNC `host:port` 一键复制；地址输入框可直接改端口并保存，主机保持不变；留空或 0 改为自动分配；行下方显示保存错误；运行中修改提示下次启动生效；显示端口模式与局域网访问、剪贴板状态）。

### 10.3 前端状态

```js
const state = {
  vms: [],                 // GET /api/vms 的 vms
  counts: {total:0, running:0, blocked:0},
  selectedId: null,
  search: "",
  listLoading: false,
  connOk: true,
  busy: new Set(),         // 正在执行动作的 vm id
  logOpen: false,
  logLines: [],
  logLoading: false,
  importCandidates: [],
  importSelected: new Set(),
  settingsDraft: null,
  system: null,
  theme: "system",
};
```

- `selectedId` 变化只重渲染详情，不重新请求列表。
- 动作按钮：`busy.has(id)` 时全部禁用；根据 `state`/`blocked` 决定可用：
  - stopped/error：启动可用；停止/重启/显示不可用；设置/删除可用。
  - running：停止/重启/显示/日志可用；启动/设置不可用。
  - external：启动禁用，提示 holder；停止/设置可用（停止对非托管进程无效，需明确 toast“外部进程不受管理”）。
  - blocked：启动禁用，副标题显示“已禁用启动”+原因；停止态显示“允许启动”按钮（弹窗列原因，确认后 PATCH `clear_start_block`）。
- 轮询失败：`conn-status` 变红“连接断开”，toast 只提示一次，恢复后变绿。

### 10.4 API 调用表

| UI 动作 | 调用 | 备注 |
|---|---|---|
| 页面加载 | `GET /api/health`、`GET /api/system`、`GET /api/vms` | 并行 |
| 列表轮询 | `GET /api/vms` | 2 s；`document.hidden` 时跳过 |
| 搜索 | 本地过滤 `state.vms` | 不请求 |
| 选中 | 本地 | 从 `vms` 取 |
| 启动 | `POST /api/vms/{id}/start` | 同步返回 VMView |
| 停止 | `POST /api/vms/{id}/stop` `{"timeout_s":60}` | 可弹确认；显示“正在停止…” |
| 强制停止 | `POST /api/vms/{id}/force-stop` | 二次确认 |
| 重启 | `POST /api/vms/{id}/restart` `{"timeout_s":60}` | 二次确认 |
| 显示 | `POST /api/vms/{id}/display` | toast 成功/失败 |
| 设置打开 | 本地 + `GET /api/isos` | 表单预填当前 VM |
| 设置保存 | `PATCH /api/vms/{id}` | 409 时 toast |
| 允许启动 | `PATCH /api/vms/{id}` `{"clear_start_block":true}` | 仅停止态且 blocked 显示入口；确认弹窗列原禁用原因，成功后刷新 |
| 日志打开 | `GET /api/vms/{id}/logs?tail=200` | 打开时立即 + 每 2 s |
| 日志刷新 | 同日志 | 手动 |
| 删除打开 | 本地；工具栏仅 `local_access=true` 时显示 | “删除磁盘”勾选对所有来源显示，勾选后列出将删除的路径 |
| 删除提交 | `DELETE /api/vms/{id}?delete_disks=0\|1` + `X-QM-Local-Token` | 删盘需输入名称确认；403 保持弹窗 |
| 新建打开 | `GET /api/isos`、`GET /api/system` | 显示剩余空间 |
| 新建提交 | `POST /api/vms` | 成功后选中新 VM |
| 导入打开 | `POST /api/import/scan` | 显示候选表 |
| 导入提交 | `POST /api/import` `{"paths":[...]}` | 显示 imported/skipped/failed |
| 主题 | 本地 | `localStorage["qm-theme"]` |

### 10.5 弹窗字段

**新建向导**：

- 名称（必填，1-64）
- 内存 MiB（默认 2048，512-65536）
- vCPU（默认 2，1-16）
- 磁盘 GiB（默认 40，8-2048；显示 `/api/system.disk.vms_free_bytes`）
- ISO（可选；`GET /api/isos` 下拉 + 手动路径输入）
- SSH 转发（默认勾选）
- VNC 端口（默认“自动”，0）
- 提示：首版仅 UEFI、user NAT、virtio 磁盘。

**导入弹窗**：

- 扫描根目录（默认 `/Volumes/data/utm`）
- “扫描”按钮 → 候选表：选择、名称、UUID、内存、vCPU、网络、磁盘数、状态（可导入/已导入/重复/错误）、警告
- 已导入/重复默认禁用；错误行展开显示 `error`
- “导入选中”按钮 → 结果分区显示成功/跳过/失败。

**设置弹窗**（Tab）：

1. 基本：名称、内存、vCPU、CPU 模型、加速器（hvf/tcg）、RTC 本地时间。
2. 显示：xres、yres、VNC 端口（自动模式显示“自动分配（当前 N）”并选中；手动选定数字即钉死）、输入（none/virtio/usb）、音频开关。
3. 磁盘：只读磁盘列表（路径、接口、虚拟/实际大小、只读、bootindex）、CD/ISO 选择/清除；注明“磁盘扩容/新增磁盘二期”。
4. 网络：模式固定 `user (NAT)`（禁用）、原 UTM 模式只读、MAC 只读、SSH 转发开关 + host 端口（自动模式同上）、其它转发说明。
5. 高级：`extra_args` 文本域（每行一个 token，成对 `-device`；危险提示）、恢复 UTM 默认按钮（仅导入 VM）、当前 warnings。

**删除弹窗**：

- 显示名称/ID/来源。
- “同时删除虚拟机磁盘”复选框对所有来源显示；勾选后列出将删除的具体路径（utm：bundle 目录及其内磁盘；portable：引用的磁盘文件；new：管理器磁盘目录下的磁盘），并要求输入 VM 名称确认。
- 不勾选时仅移除管理器记录，UTM/便携数据不动。
- 本机管理口令输入框（password）+ “在本浏览器记住这个口令”复选框（存 `localStorage["qm-local-token"]`）；提示用 `qemu-manager local-token` 获取。口令只放在 `X-QM-Local-Token` 请求头里，不进 URL。403 时用 toast 显示后端消息并保持弹窗打开。
- 列表响应的 `local_access=false` 时工具栏不渲染删除按钮（不是仅禁用）。

**允许启动弹窗**（`dlg-unblock`）：

- 仅停止态且 `blocked=true` 的虚拟机显示“允许启动”工具栏按钮。
- 显示名称/ID 与 `blocked_reasons` 列表（导入判定写明的原因；未写明时提示“导入记录未写明具体原因”）。
- 风险提示：设备可能不受支持，解除后启动可能失败或行为异常。
- 确认 → `PATCH {"clear_start_block":true}`；成功 toast 并刷新详情，按钮消失、副标题不再显示“已禁用启动”。

### 10.6 视觉/主题/可用性

- CSS 变量：

```css
:root { --bg:#f6f7f9; --panel:#fff; --text:#1c2430; --muted:#667085;
        --border:#d9dee7; --accent:#2563eb; --danger:#dc2626;
        --ok:#16a34a; --warn:#d97706; }
html[data-theme="dark"] { --bg:#11151c; --panel:#171d26; --text:#e6edf3;
        --muted:#9aa7b4; --border:#2a3441; --accent:#4f8cff;
        --danger:#f87171; --ok:#4ade80; --warn:#fbbf24; }
```

- 左侧列表项：状态点（stopped 灰/running 绿/starting-stopping 黄/error 红/external 橙/blocked 斜纹）、名称、`<ID 前 8 位>`、内存/vCPU、lock 图标（外部占用）。
- 状态文案：`已停止/启动中/运行中/停止中/错误/外部占用/已禁用`。
- 详情副标题：状态段复用列表六态色板（`status-dot` 同款 class）；右侧独立状态 pill（`#vm-status`）已删，避免与副标题重复。
- 资源占用卡：原生 canvas 折线图（`web/chart.js`，零依赖）；仅内存缓冲（2 万点上限，超出丢最旧），无任何持久化（localStorage/后端都不落），页面刷新即清零；null 采样断线不补零。
- 2 s 轮询不闪烁：列表用 keyed DOM 更新（按 `id` 复用节点）。
- Toast：`success` 5 s、`error` 8 s（带 code）、`info` 4 s；最多 5 条。
- 键盘：Esc 关弹窗；Enter 提交；按钮 `aria-label`；`<dialog>` 焦点管理。
- 无外部图标库；状态点/箭头用 CSS/Unicode。

---

## 11. 服务化（`cmd` + `internal/launchd`）

### 11.1 CLI

```text
qemu-manager serve [--addr 127.0.0.1:8787] [--data <state-dir>]
                   [--vms-dir <dir>] [--utm-root <dir>]
                   [--qemu-bin <path>] [--qemu-img <path>]
qemu-manager install-service [--bin <path>] [--addr 127.0.0.1:8787] [--data <state-dir>]
qemu-manager uninstall-service
qemu-manager dry-run --vm <id> [--json] [--data <state-dir>]
qemu-manager version
```

- `serve` 前台运行；`--data` 是 `--state-dir` 的别名。
- 默认纯 HTTP；旧 `--tls`/`--tls-cert`/`--tls-key`/`--tls-host`、`QM_TLS` 与 config.json 的 `tls` 字段仍可解析但已弃用，运行时忽略，服务始终按 HTTP 提供（旧配置/旧 plist 可照常启动）。
- `dry-run` 加载 store、`qemu.BuildPlan`，输出：
  - 默认人类可读：每行一个 argv；
  - `--json`：

```json
{
  "vm_id": "F2623B06-F1C5-4694-9885-F49063AF88BB",
  "name": "9000c-2403",
  "argv": ["/opt/homebrew/bin/qemu-system-aarch64", "-machine", "virt", "..."],
  "warnings": [],
  "qmp_socket": "/tmp/qm-501/F262....sock"
}
```

- `dry-run` 不创建 vars、不探测端口、不启动进程；missing vars 只写 warning。
- 退出码：0 成功；1 参数/IO 错误；2 VM 不存在；3 `vm_blocked`/`vm_broken`（便于验收脚本判断）。

### 11.2 `serve` 启动顺序

1. `config.Load` + `Validate` + `EnsureDirs`。
2. `store.Open`（损坏/版本不符 → 退出，不覆盖）。
3. `cfg.EnsureToken()`（32 字节 hex，0600；等价于 API 层的 token 加载）；`api.EnsureLocalToken(cfg.StateDir)`（本机管理口令，`state/local-token` 0600；失败则启动退出，绝不降级为不需要口令）。
4. `qemu.NewManager`；`mgr.Reconcile`（接管已有 QEMU）。
5. `app.New`。
6. `api.New`（TLS 固定 false）；`net.Listen("tcp", cfg.ListenAddr)`；失败退出。
7. 打印监听地址（scheme 固定 `http`）、状态目录、接管数量；纯 HTTP `http.Server`（ReadHeaderTimeout 5 s、IdleTimeout 120 s、WriteTimeout 不设以支持长连接 WebSocket）。不再生成自签证书，也不启用 TLS/308 跳转/同端口嗅探；旧配置 `tls: true` 或 `--tls` 仅打警告并忽略。
8. `signal.Notify(SIGINT,SIGTERM)`；收到后 `Shutdown(10s)`、`mgr.Shutdown()`（只关 QMP，不杀 VM）、退出 0。

### 11.3 LaunchAgent

文件：`~/Library/LaunchAgents/com.qemumanager.app.plist`（0644）。

```xml
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN"
  "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key><string>com.qemumanager.app</string>
  <key>ProgramArguments</key>
  <array>
    <string>/Users/example/apps/tools/qemu-manager/bin/qemu-manager</string>
    <string>serve</string>
    <string>--addr</string><string>127.0.0.1:8787</string>
  </array>
  <key>RunAtLoad</key><true/>
  <key>KeepAlive</key><true/>
  <key>ThrottleInterval</key><integer>10</integer>
  <key>AbandonProcessGroup</key><true/>
  <key>EnvironmentVariables</key>
  <dict>
    <key>PATH</key>
    <string>/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin</string>
  </dict>
  <key>WorkingDirectory</key>
  <string>/Users/example/Library/Application Support/QemuManager</string>
  <key>StandardOutPath</key>
  <string>/Users/example/Library/Logs/qemu-manager.log</string>
  <key>StandardErrorPath</key>
  <string>/Users/example/Library/Logs/qemu-manager.err</string>
</dict>
</plist>
```

关键字段：

- `RunAtLoad=true`：登录即启动。
- `KeepAlive=true`：manager 崩溃/退出后重启（QEMU 不退出）。
- `ThrottleInterval=10`：防止崩溃循环刷日志。
- `AbandonProcessGroup=true`：**必需**。否则 launchd 在 job 退出时可能清理同 job 进程组，把 QEMU 一并杀掉；配合 QEMU `Setpgid` 实现“manager 重启不杀 VM”。
- `PATH` 含 `/opt/homebrew/bin`（launchd 默认 PATH 找不到 qemu）。
- 日志在 `~/Library/Logs`，不放 `/Volumes`（外置盘 TCC/EX_CONFIG 风险）。
- `WorkingDirectory` 用 state 目录（无空格问题由 plist 字符串处理）。

安装：

```bash
$BIN install-service
# 内部：
# 1) 创建 LaunchAgents/Logs 目录
# 2) 若已加载：launchctl bootout gui/$UID/com.qemumanager.app
# 3) 写 plist（xml.EscapeText 处理路径）
# 4) launchctl bootstrap gui/$UID <plist>
# 5) launchctl enable gui/$UID/com.qemumanager.app
# 6) launchctl kickstart -k gui/$UID/com.qemumanager.app
```

卸载：

```bash
$BIN uninstall-service
# launchctl bootout（忽略未加载），删除 plist；不删 state、不删 VM 磁盘
```

安装前检查：

- 二进制必须在 `/Users/example/apps/tools/qemu-manager/bin/` 或 `--bin` 指定；**拒绝** `/Volumes/...` 下的路径（TCC/EX_CONFIG 风险）。
- `--addr`/`--listen` 默认外部模式为 `0.0.0.0:8787`（纯 HTTP，无需 TLS）；也允许回环地址；plist 不再渲染 `--tls`。
- 若 8787 已有前台 `serve`，安装后 LaunchAgent 会因端口占用崩溃循环；`install-service` 提示先停止前台实例。

`scripts/build.sh`：

```bash
#!/usr/bin/env bash
set -euo pipefail
ROOT="$(cd "$(dirname "$0")/.." && pwd)"
OUT="${QM_BIN_DIR:-/Users/example/apps/tools/qemu-manager/bin}"
mkdir -p "$OUT"
cd "$ROOT"
CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=${QM_VERSION:-dev}" \
  -o "$OUT/qemu-manager" ./cmd/qemu-manager
```

`scripts/install-launchd.sh`：检查二进制存在后执行 `"$BIN" install-service`。

---

## 12. 安全模型

威胁模型：本机同用户进程、恶意网页（CSRF/DNS rebinding）、误操作。**不防**同用户 root/恶意本地进程（同用户可读 state/token）。

1. **监听与访问控制**：默认只绑 `127.0.0.1:8787`；局域网外部模式用 `--listen 0.0.0.0:8787` 直接提供纯 HTTP，无需证书或自签（HTTPS 已移除），配置层允许非回环监听。访问控制仍依赖登录密码 + cookie 会话 + 写 token（回环访问免登录）。`--tls`/`QM_TLS`/config `tls` 为已弃用兼容项，运行时忽略。
2. **写 token**：首次 `crypto/rand` 32 字节 hex，存 `state/token` 0600；写方法用 `crypto/subtle.ConstantTimeCompare`；token 只注入 `GET /` 的 meta，不写日志。
3. **本机管理口令**：`crypto/rand` 32 字节 hex，存 `state/local-token` 0600，首次 serve 生成；`DELETE` 同时要求本机来源与 `X-QM-Local-Token` 常量时间匹配，任一不满足 403 `delete_forbidden`（非本机请求不透露口令是否正确）。口令只经本机 CLI `qemu-manager local-token` 读取，不出现在任何 HTTP 响应、页面、URL 或日志中。理由是地址判定可被本机 TCP 转发满足（已实测），不能单独作为删除依据。
4. **Origin/Host**：
   - Host 只允许 `127.0.0.1:<port>`、`localhost:<port>`；防 DNS rebinding。
   - Origin 若存在只允许 `http://127.0.0.1:<port>`、`http://localhost:<port>`；跨站表单/脚本 403。
   - 无 CORS 头；OPTIONS 直接 403/405。
4. **无 shell**：所有外部命令 `exec.Command` + argv；UTM 路径/参数不经过 shell。
5. **路径**：
   - UTM 相对 `ImageName` 必须落在 `Data/` 下；
   - 新 VM 路径固定 `VMsDir/<id>`；
   - 删除只允许 `source=new` 且路径前缀校验；
   - 日志路径固定；静态资源来自 embed，无文件服务器。
6. **参数白名单**：`ExtraArgs` 只允许 `-device` 对且拒绝宿主共享/直通/重定向设备（§6.7）。
7. **文件权限**：state/run/vars 0700，token/local-token/vms.json/pid/log/socket 0600；QMP `/tmp/qm-<uid>` 0700。
8. **不杀外部进程**：只对自己启动/接管的 PID 发信号；UTM 进程只检测不走 kill。
9. **前端 XSS**：不用 `innerHTML` 渲染用户数据；CSP 禁止内联脚本/外部源。
10. **错误信息**：不回显 token 或本机管理口令；QMP/命令 stderr 截断后回传；路径可显示（本机单用户）。

---

## 13. 错误、日志与可观测性

- `internal/qmerr`：

```go
type Error struct {
    Code       string         `json:"code"`
    Message    string         `json:"error"`
    HTTPStatus int            `json:"-"`
    Details    map[string]any `json:"details,omitempty"`
    Err        error          `json:"-"`
}
func New(code string, status int, msg string) *Error
func Wrap(code string, status int, msg string, err error) *Error
func From(err error) *Error // 非 qmerr -> internal/500
func IsCode(err error, code string) bool
```

- 日志：`log/slog` 文本 handler 到 stderr（LaunchAgent `.err`）；每条含 `vm=<id>`、`action`、`pid`、`duration`。不记录 token。
- QEMU 日志：`run/<id>/qemu.log`，manager 追加启动头 + QEMU stdout/stderr；`GET logs` tail。
- 关键事件：import、start、stop、adopt、external busy、port conflict、QMP error、stop escalation、request 5xx。
- `GET /api/system` 的 `checks` 便于 UI 显示环境问题（qemu/firmware/vncviewer/disk）。

---

## 14. 测试策略

- 单元测试不依赖真实 QEMU/UTM：
  - `utm`：用内嵌 JSON fixture（从真实配置裁剪）+ `ParseConfigJSON`；`Prober` 用 fake 返回 qcow2/raw/尺寸/快照。
  - `qemu/args`：golden `[]string`，逐元素断言；重点 `-append` 单元素、无 `-S`、VNC 显式 loopback、TCG、NVMe/USB/CD、只读、音频默认关。
  - `ports`：注入 `ProbeFunc`；表驱动覆盖范围、保留、占用、0 自动、显式冲突。
  - `store`：`t.TempDir` + 原子写/备份/损坏回退/深拷贝/端口聚合。
  - `qmp`：`net.Pipe` 或临时 unix socket 假服务器，覆盖 greeting、capabilities、事件插队、error、EOF。
  - `api`：`httptest` + fake `Backend`，覆盖 token/Origin/Host、各状态码、PATCH running、DELETE 保护、logs tail、import 结果。
  - `app`：真实 store + fake `VMController`（`qemu.Manager` 的接口）+ fake allocator/prober，覆盖 create/import 去重/端口/删除。
- 集成/E2E 真 QEMU：`QM_E2E=1` 才跑（默认跳过），由 tester 按 `acceptance.md` 执行；不在 `go test ./...` 默认路径里启动 VM。
- 断言原则：错误必须 `errors.Is`/`qmerr.IsCode`；不睡眠等异步，使用 channel/poll helper（上限明确）。

---

## 15. 二期边界（明确不做）

首版不做，UI 标“暂不支持”：

- `socket_vmnet` 的 Shared/Bridged 原网段、局域网入站。
- `swtpm`/TPM、Windows11 启动、Secure Boot 完整支持。
- 9p/virtiofs/WebDAV 共享目录、剪贴板、SPICE 动态分辨率。
- USB 直通/`usb-redir`、USB 共享。
- qcow2 内部快照/克隆/`loadvm`（UTM suspend 快照不加载）。
- noVNC 网页内显示、SPICE 客户端。
- 多网卡、非 SSH 端口转发、IPv6、UDP 转发。
- 磁盘扩容/新增磁盘/迁移、Apple VZ。
- 音频默认开启（保留开关，coreaudio 可用性未验收）。
- TCG 高级调优（tb-size 以外的 JIT/CPU flags）。
