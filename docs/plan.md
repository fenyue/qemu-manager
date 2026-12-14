# QEMU Manager 首版实施拆分（coder A/B/C）

- 上游：`task/2026-12-10-立项.md`、`design.md` 1.0、`acceptance.md`
- 目标：把设计拆成 3 个 coder 的**文件所有权清晰、接口冻结、可并行**的任务包；架构代理不写生产代码。
- 总原则：
  1. **先冻结接口，再并行实现**；任何导出的 Go 签名变更必须先改 `design.md` 并通知主代理/B/C。
  2. **一个文件只有一个 owner**，避免 merge 冲突；跨包接口用 design 中的签名。
  3. 每个任务自带单测/自验命令；声称完成必须附命令+输出摘要。
  4. 标准库 + `coder/websocket`（noVNC WebSocket 代理，2026-12-10 引入）；`go.mod` 只由 coder A 修改。
  5. 不启动/停止 UTM；E2E 的 UTM 操作由 tester/验收人员手动执行。

---

## 0. 文件所有权（硬边界）

| Owner | 独占文件/目录 | 禁止触碰 |
|---|---|---|
| **coder A** | `go.mod`、`internal/config/**`、`internal/qmerr/**`、`internal/store/**`、`internal/utm/**`、`internal/qemu/**`、`internal/utm/testdata/**`、`internal/qemu/testdata/**` | `internal/app`、`internal/api`、`internal/launchd`、`cmd`、`web`、`scripts`、`deploy` |
| **coder B** | `internal/app/**`、`internal/api/**`、`web/**` | `internal/config/qmerr/store/utm/qemu`、`go.mod`、`cmd`、`scripts`、`deploy` |
| **coder C** | `cmd/**`、`internal/launchd/**`、`scripts/**`、`deploy/**`、`README.md` | `internal/config/qmerr/store/utm/qemu/app/api`、`web`、`go.mod` |

例外：

- 需要修对方 bug：先在报告里给出文件/行/复现，由主代理决定派回 owner；不直接改。
- `web/embed.go` 由 B 创建；C 不嵌入。
- `go.sum` 不产生（无第三方）。

---

## 1. 依赖图与里程碑

```
M0  A1: go.mod + qmerr + config + store 模型/存储
        │
        ├──────────────┬────────────────┐
        ▼              ▼                ▼
M1  A2: utm       A3: qemu args     B0: app/API 骨架（仅依赖 A1 类型）
        │              │                │
        └──────┬───────┘                │
               ▼                        ▼
M2  A4: qemu process/QMP/manager   B1: app service
               │                        │
               └──────────┬─────────────┘
                          ▼
M3  B2: api HTTP + token      B3: web UI（B2 路由冻结后并行）
                          │
                          ▼
M4  C1: cmd serve/dry-run       C2: launchd/build（C1 后）
                          │
                          ▼
M5  C3: README + E2E 辅助脚本 + 集成自验
                          │
                          ▼
M6  tester 按 acceptance.md 执行；reviewer 对照设计审查
```

- **M0 是硬前置**：A1 不完成，B/C 无法编译。
- A2 与 A3 可并行（不同目录，均依赖 A1）。
- A4 依赖 A3（`LaunchPlan`、`Process`、端口/占用）。
- B0 可在 A1 后开始：先定义 `app` DTO/Service 骨架与 `api.Backend`，用 fake Controller 编写 handler 测试；不要等 A4 全部完成。
- B1 依赖 A4 的 `qemu.Controller` 接口（A3/A4 期间保持签名稳定）。
- B2 与 B3 可并行：B2 先落地路由与 JSON 契约（design §9），B3 按契约开发；B 自己协调，不跨 owner。
- C1 依赖 B2 的 `app.New`/`api.New` 可编译；C2 在 C1 后；C3 最后。
- 真实 E2E 只在 M6 做，coder 阶段单测不得启动真 VM。

---

## 2. 接口冻结点

### 2.1 冻结提交

A1+A3 完成后，coder A 提交一个明确的“core-api-frozen”点（commit message 如 `feat(core): freeze core interfaces for app/api`），并在报告中列出：

- `config.Config` 字段/默认值；
- `store.VM/Disk/Network/Display/Serial/Overrides/Store` 方法；
- `qemu.LaunchPlan/BuildPlan/Controller/Manager/RuntimeView`；
- `qemu.Allocator`；
- `utm.Bundle/Normalizer/Prober/Candidate`；
- `qmerr.Error`。

B、C 从此点开始编码；A 后续只改内部实现。若必须改签名：

1. 先改 `design.md` 的接口段；
2. 在任务报告里列出影响文件；
3. 主代理通知 B/C 后合入；
4. 不允许“先改代码再让 B 适配”。

### 2.2 不可变契约（跨 owner）

- API 路径/方法/JSON 字段以 `design.md` §9 为准；B2/B3 不得私自改名。
- `qemu.Controller` 与 `app.Backend` 方法集以 `design.md` §2.1 为准。
- 错误码/HTTP 状态以 `design.md` §9.1 为准；新增错误码需更新 design。
- 端口范围/保留端口以 `design.md` §8.1 为准；不得改范围。
- LaunchAgent Label `com.qemumanager.app`、plist 路径、日志路径固定。

---

## 3. Coder A：核心后端（config/utm/store/qemu）

### A1 模块、错误、配置、存储（M0）

**文件**

- `go.mod`
- `internal/qmerr/error.go`
- `internal/config/config.go`
- `internal/store/model.go`
- `internal/store/store.go`
- `internal/store/validate.go`
- 对应 `_test.go`

**实现要点**

- `go.mod`：`module qemu-manager`、`go 1.27.1`，无 `require`。
- `qmerr`：`Error{Code,Message,HTTPStatus,Details,Err}`、`New/Wrap/From/IsCode`；错误码常量按 design §9.1。
- `config`：`Default/Load/Validate/EnsureDirs/EnsureToken`；flags > env > default；`StateDir/VMsDir/UTMRoot/QEMUBin/QEMUImg/...`；端口范围/保留；`RunRoot/RunDir/VarsDir/VMDir/PIDFile/LogPath/QMPDir/QMPSocket/TokenPath/ManagerPort`；`Addr` 只允许 IPv4 loopback，且不得落入分配范围/保留端口。
- `store`：
  - `VM/Disk/Network/HostFwd/Display/Serial/Overrides/DB` 与 design §4.1 完全一致（JSON tag 不改）；
  - `Open`：不存在建空库；损坏先 `.bak` 再 `.tmp`，都失败返回 `store_corrupt`；
  - `List/Get` 深拷贝；`Create/Update/Delete` 原子写（tmp→bak→rename→dir sync），0600；
  - `UsedPorts` 聚合 VNC/SSH/serial；
  - `ValidateVM`：ID 大写 UUID、Name 唯一、内存/CPU/端口/MAC/磁盘枚举/ExtraArgs 成对；
  - `GenerateUUID`：crypto/rand v4，大写，碰撞重试。

**完成标准**

```bash
cd /Volumes/data/code/ai/qemumanager
gofmt -l internal/config internal/qmerr internal/store   # 空
go vet ./internal/config ./internal/qmerr ./internal/store
go test ./internal/config ./internal/qmerr ./internal/store
```

- 覆盖：原子写失败不破坏旧文件；`.bak` 恢复；损坏回退；深拷贝（修改 List 返回不污染 store）；名称/ID 唯一；端口聚合。
- 报告：逐项断言/期望/实际/退出码；长输出落 `tmp/A1-*.log` 报路径。

### A2 UTM 解析/扫描/归一（M1，可与 A3 并行）

**文件**

- `internal/utm/types.go`
- `internal/utm/parse.go`
- `internal/utm/scan.go`
- `internal/utm/probe.go`（接口与 qemu-img JSON 解析）
- `internal/utm/vars.go`
- `internal/utm/normalize.go`
- `internal/utm/testdata/*.json`（从真实 config 裁剪的小 fixture，≤20 KB/个）
- 对应 `_test.go`

**实现要点**

- `ParseBundle` 执行 `/usr/bin/plutil -convert json -o - <path>`，10 s 超时；stderr 原文带回；`ParseConfigJSON` 纯函数供测试。
- `ScanBundles`：WalkDir、跳过 symlink、只收 `.utm` 目录 + `config.plist`、绝对路径去重、排序。
- `Normalize` 严格按 design §5.3-§5.7：
  - Backend/Arch/Target 校验；
  - CPUCount=0→4；CPU default→host/cortex-a72；Hypervisor→accel；
  - Drive 顺序/bootindex/空 CD 跳过/重排；LinuxKernel/Initrd；
  - `AdditionalArguments` 的 `-vnc` 剥离、`-append` 单元素剥引号、已知 device 归一、未知 `-device` 入 ExtraArgs、其它丢弃并警告；
  - Network Shared/Bridged/Emulated→user、MAC、SSH 22 hostfwd（无则自动补）、其它转发警告；
  - efi_vars：`qemu-img info -U` 探测；64 MiB qcow2/raw 原地引用；否则 fresh + warning；含 suspend 快照警告；
  - 生成 `Notes`/`StartBlocked`/`StartBlockReasons`。
- `Prober` 接口由 qemu 实现或 utm 内默认实现；单测用 fake `ImageInfo`，不跑 qemu-img。
- `EnsureVars` 只复制模板，不覆盖已有；校验 64 MiB。

**必须覆盖的测试**

- 2403-5902 fixture：Shared→NAT、自动 SSH、空 CD 跳过、bootindex 0、efi qcow2。
- 9000c fixture：direct kernel、`-append` 单元素、`-vnc :1088` 剥离、virtio 输入归一、serial。
- centos8.5 fixture：Hypervisor=false、cortex-a72、Bridged、2222→待分配。
- Windows11 fixture：TPM=true、GL display→blocked、CPUCount=0→4。
- kylin-v4_副本：同 UUID/同盘候选去重。
- 非 QEMU Backend / 非 aarch64：拒绝。
- ImageInfo fake：qcow2 64 MiB + suspend 快照；raw 64 MiB；异常尺寸。

**完成标准**

```bash
gofmt -l internal/utm
go vet ./internal/utm
go test -v ./internal/utm
```

- 所有 fixture 测试通过；`Normalize` 不访问真实 UTM（除 ParseBundle 测试允许读一个只读 fixture 路径，或全部用 ParseConfigJSON）。
- 禁止写 `.utm` 任何文件。

### A3 QEMU 参数/端口/占用检测（M1，可与 A2 并行）

**文件**

- `internal/qemu/args.go`
- `internal/qemu/vars.go`
- `internal/qemu/ports.go`
- `internal/qemu/locks.go`
- 对应 `_test.go`

**实现要点**

- `BuildPlan` 按 design §6 固定顺序；纯函数；校验 vars/kernel/disk 存在；VNC/SSH/serial 端口。
- UEFI pflash（code raw readonly locking off；vars qcow2/raw）；direct kernel 无 pflash；`-append` 单元素。
- 磁盘：VirtIO/NVMe/USB/CD、bootindex、只读 `file.locking=off`、可写 discard、NVMe serial 20 位。
- 网络 user NAT + hostfwd；显示 `virtio-gpu-pci,xres,yres`；输入 virtio/USB；serial chardev+pci-serial；RNG/balloon；音频默认关；ExtraArgs 白名单；**无 `-S`**。
- `EnsureVars`：fresh 复制模板；utm 源缺失报 `vars_missing`。
- `Allocator`：范围/保留/used/probe；`Assign` 填 0 端口；`Validate/Next`；单测注入 ProbeFunc。
- `CheckDisks`：lsof argv、`-Fpcf` 解析、`ps` 补命令；`Occupancy` TTL 5s；lsof 失败返回 warning 不阻断。
- `-S`/`-daemonize`/`-monitor` 等绝不生成。

**必须覆盖的测试**

- Golden argv：2403（UEFI）、9000c（direct kernel）、centos（TCG）、新建空盘（无 CD）。
- `-append` 是单个元素且含空格；无外层引号。
- 每个 argv 无 `-S`。
- VNC `127.0.0.1:<port-5900>`；QMP `/tmp/qm-...`；pidfile 路径。
- 只读盘/CD 有 `readonly=on,file.locking=off`；可写有 discard。
- 端口：0 自动、显式冲突、保留 2222/5901/5902/432x、范围外、used owner。
- lsof 解析 fake 输出（含多个 pid/file）；空输出。

**完成标准**

```bash
gofmt -l internal/qemu
go vet ./internal/qemu
go test -v ./internal/qemu -run 'Test(BuildPlan|Argv|Port|Locks)'
```

- Golden argv 逐元素断言；不允许“包含子串”代替顺序/单元素断言。

### A4 进程/QMP/Manager（M2）

**文件**

- `internal/qemu/process.go`
- `internal/qemu/qmp.go`
- `internal/qemu/manager.go`
- `internal/qemu/manager_test.go` / `qmp_test.go`
- 可加 `internal/qemu/testdata/fake-qemu.sh`（测试 helper，仅 chmod +x）

**实现要点**

- `Process`：`Setpgid`、stdout/stderr 直写 qemu.log（不接 pipe）、Wait goroutine、进程组信号、Alive。
- `QMP`：greeting、`qmp_capabilities`、id 关联、跳过 event、error、Quit 不等待、deadline。
- `Manager`：
  - `New/Reconcile/Start/Stop/Restart/Runtime/BuildPlan/Shutdown`；
  - Runtime map + 每 VM 锁 + 状态机；
  - 启动预检顺序：blocked→端口→vars→磁盘存在→lsof→bind probe→spawn→QMP；
  - 启动失败清理、日志 tail；
  - 停止升级 powerdown→quit→SIGTERM→SIGKILL；
  - Reconcile pidfile + ps 命令行校验 + QMP；不杀 VM；
  - 监控 2s；QMP 丢失仍可信号停止；
  - `/tmp/qm-<uid>` 0700 + socket 0600。
- 单元测试不启动真 QEMU：QMP 用临时 unix socket/fake server；Process 可用 `/bin/sh` helper 或 fake binary；Manager 的端口/lsof/spawn 可通过小接口/函数变量注入（不破坏公开签名）。

**完成标准**

```bash
gofmt -l internal/qemu
go vet ./internal/qemu
go test -v ./internal/qemu
```

- QMP 握手/事件插队/error/EOF；停止升级顺序；接管的 PID 校验拒绝伪 PID；状态机非法转换返回 409 对应错误。
- 不允许在测试中启动真实 qcow2/UTM VM。

### A5 核心自验与交接（M2 末）

```bash
cd /Volumes/data/code/ai/qemumanager
gofmt -l internal
go vet ./internal/...
go test ./internal/...
```

- 写一份 `tmp/A-report.md`（不提交）：逐验收项 断言/期望/实际/退出码；`go test -v` 长输出路径。
- 向主代理报告“core-api-frozen”点与任何与 design 的偏差。
- 禁止事项：不改 B/C 目录；不加第三方依赖；不启动真实 VM。

---

## 4. Coder B：编排、API、UI

### B0/B1 `internal/app` 编排层（M1→M2）

**文件**

- `internal/app/service.go`
- `internal/app/dto.go`
- `internal/app/ports.go`
- `internal/app/errors.go`
- 对应 `_test.go`

**实现要点**

- `Service` 实现 design §2.1；构造函数 `New(cfg, store, qemu.Controller, logger)`。
- DTO 与 design §9 完全一致：`VMView/CreateRequest/PatchRequest/ScanResult/ImportResult/LogResult/SystemInfo/Health/DisplayResult/ISO`。
- `List/Get`：store + runtime + occupancy + 动态 warnings（UTM hash 变化、磁盘缺失、端口异常、blocked）。
- `Create`：校验→空间→qemu-img create→复制 vars→分配端口→store；失败清理新目录。
- `Patch`：运行态拒绝；端口/SSH/CD/ExtraArgs 校验；写 VM+Overrides；reset UTM 默认重解析并保留端口。
- `Delete`：运行态拒绝；导入 VM 删盘保护；新 VM 删目录前缀校验。
- `Start/Stop/Restart`：调用 Controller；先确保端口已分配并持久化。
- `Scan`：utm.ScanBundles + Parse + Candidate + already_imported/duplicate_of。
- `Import`：importMu 串行；逐路径 Normalize→去重（UUID/path/disk）→分配端口→EnsureVars→store；部分失败结果。
- `Logs`：固定路径 + tail 上限；`System`：qemu/qemu-img --version（3s 超时）、文件检查、Statfs、counts；`Health`。
- 错误映射：`qmerr.Error` 直接透传；非 qmerr 包 internal/500。

**测试**

- 真实 `store.Open(t.TempDir())` + fake `qemu.Controller`（记录调用/返回 RuntimeView）。
- fake `utm.Prober`/fake allocator probe；不跑 qemu-img。
- 覆盖：Create 清理、导入去重、端口持久化、PATCH running 409、Delete 导入保护、reset 保留端口、logs tail、system 失败项。

**完成标准**

```bash
gofmt -l internal/app
go vet ./internal/app
go test -v ./internal/app
```

### B2 `internal/api` HTTP 层（M3）

**文件**

- `internal/api/server.go`
- `internal/api/handlers.go`
- `internal/api/middleware.go`
- `internal/api/static.go`
- `internal/api/token.go`
- 对应 `_test.go`

**实现要点**

- `api.New(Options{Backend, Token, Addr, Version, Logger})`；`Handler()` 返回 `http.Handler`。
- Go 1.22+ `http.ServeMux` 方法+路径模式，全部路由按 design §9.2。
- 中间件：recover、访问日志、Host、Origin、安全头、写 token（constant-time）。
- token 通过 `config.EnsureToken()` 读取/创建（32 字节 hex，0600，原子创建），API 只接收 token 字符串。
- JSON helper：`MaxBytesReader 1MiB`、解码单值、错误统一 `qmerr`。
- 静态：`GET /` 注入 `__QM_TOKEN__` no-store；`/app.js` 等 embed；404；不用 FileServer。
- 安全头：CSP/nosniff/DENY/referrer。
- `GET logs` tail 校验；`POST import/scan` root 限制；`DELETE delete_disks` 解析。

**测试**

- `httptest` + fake Backend：
  - health 200；list JSON schema；
  - 写方法缺 token/错 token 401；Origin/Host 403；GET 不要求 token；
  - PATCH running 409 透传；DELETE 导入保护 400；
  - logs tail 5000→400；import scan 结果；
  - 静态 `/` 含 token meta；`/app.js` content-type；404；
  - 请求体超限/坏 JSON。
- `go test -race ./internal/api` 可选但推荐。

**完成标准**

```bash
gofmt -l internal/api
go vet ./internal/api
go test -v ./internal/api
```

### B3 `web/` UI（M3，与 B2 并行）

**文件**

- `web/embed.go`（`//go:embed index.html app.js api.js ui.js style.css`）
- `web/index.html`
- `web/api.js`
- `web/ui.js`
- `web/app.js`
- `web/style.css`

**实现要点**

- 严格按 design §10：单页、ES modules、无框架/无 CDN/npm、中文、明暗主题、2s 轮询、token meta。
- DOM：左侧列表 + 右侧详情 + 4 个 dialog + toasts；类名/结构按 design §10.2。
- 状态/渲染：keyed 更新、textContent、无 innerHTML 用户数据。
- 动作按钮可用性按 state/blocked/busy；错误 toast 含 code；连接断开提示。
- 设置表单五组字段；导入候选表；新建；删除确认（新 VM 删盘需输入名称）。
- 日志面板 2s 轮询，关闭即停；页面 hidden 暂停列表轮询。
- `api.js`：token 从 meta 读；写方法加 `X-QM-Token`；非 2xx 抛 `ApiError`；`cache:"no-store"`。

**自验**

```bash
cd /Volumes/data/code/ai/qemumanager
gofmt -l web
go build ./...
# 浏览器手工（或 C 的 serve）：
# 1) 列表/详情渲染；2) 新建/导入/设置/删除弹窗；3) 启停/显示/日志；4) 明暗主题；5) 控制台无错误；6) 窄屏不溢出
```

- 至少用真实 `serve` + fake/真实后端跑一次页面；证据：截图 + 浏览器 console 截图。
- 禁止：外链字体/CDN/`innerHTML` 拼接用户数据/引入 npm 产物。

### B4 B 自验与交接

```bash
gofmt -l internal/app internal/api web
go vet ./internal/app ./internal/api
go test ./internal/app ./internal/api
go build ./...
```

- 报告：API 冒烟矩阵（curl 命令/状态码/JSON 断言）；UI 截图路径；未实现/偏差。
- 接口变更必须已回写 design；否则 reviewer 直接打回。

---

## 5. Coder C：CLI、LaunchAgent、脚本、文档

### C1 `cmd` 入口（M4）

**文件**

- `cmd/qemu-manager/main.go`
- `cmd/qemu-manager/serve.go`
- `cmd/qemu-manager/dryrun.go`
- `cmd/qemu-manager/service.go`
- `cmd/qemu-manager/flags.go`（可选）
- 对应 `_test.go`

**实现要点**

- `main` → `run(args) error`，便于测试；错误写 stderr，退出码约定 0/1/2/3（design §11.1）。
- `serve`：`config.Load`→`EnsureDirs`→`store.Open`→token→`qemu.NewManager`→`Reconcile`→`app.New`→`api.New`→`net.Listen("tcp4")`→signal→Shutdown。
- `dry-run --vm <id> [--json] [--data]`：只 `BuildPlan`，不创建 vars/不探测端口/不启动；JSON 含 argv/qmp_socket/warnings。
- `install-service/uninstall-service`：调用 `internal/launchd`。
- `version`。
- 日志：slog 文本到 stderr；启动打印地址/state/接管数量。
- `serve` 的 `WriteTimeout=180s`、ReadHeaderTimeout=5s、Idle=120s。

**完成标准**

```bash
gofmt -l cmd
go vet ./cmd/...
go test ./cmd/...
go build -o /tmp/qemu-manager ./cmd/qemu-manager
```

- `serve` 能起、health 200、`dry-run` 输出合法 JSON；`--help` 清晰。
- 不启动真实 VM；C1 单测用 fake/minimal store。

### C2 LaunchAgent + 构建脚本（M4，C1 后）

**文件**

- `internal/launchd/plist.go`
- `internal/launchd/launchctl.go`
- `deploy/com.qemumanager.app.plist.tmpl`
- `scripts/build.sh`
- `scripts/install-launchd.sh`
- 对应 `_test.go`

**实现要点**

- plist 生成：Label/ProgramArguments/RunAtLoad/KeepAlive/ThrottleInterval=10/**AbandonProcessGroup=true**/PATH/WorkingDirectory/StandardOutPath/StandardErrorPath；XML 转义（`encoding/xml` 或 `xml.EscapeText`）。
- 安装：建 `~/Library/LaunchAgents`、`~/Library/Logs`；若已加载先 `bootout`；写 0644；`bootstrap gui/$UID`；`enable`；`kickstart -k`。
- 卸载：`bootout`（忽略未加载）；删 plist；不删 state/VM。
- 路径检查：二进制拒绝 `/Volumes/...`；`--addr` 必须 loopback；8787 被前台占用时提示。
- `scripts/build.sh`：`CGO_ENABLED=0`、`-trimpath`、输出 `/Users/example/apps/tools/qemu-manager/bin/qemu-manager`；版本可用 `-X main.version`。
- `scripts/install-launchd.sh`：检查二进制后调用 `install-service`。

**完成标准**

```bash
bash -n scripts/build.sh scripts/install-launchd.sh
gofmt -l internal/launchd cmd
go test ./internal/launchd ./cmd/...
./scripts/build.sh
```

- 生成 plist 用 `plutil -lint` 通过。
- 在测试环境实际 `install-service` → `launchctl print` → health → `uninstall-service`（tester 也可复核）；证据落 `tmp/`。
- 安装后 QEMU 用 `AbandonProcessGroup` + `Setpgid` 不被 launchd 连带杀（E2E J3 验证）。

### C3 README + E2E 辅助脚本（M5）

**文件**

- `README.md`
- `scripts/e2e-2403.sh`（可选辅助，不替代 acceptance.md）
- `scripts/collect-evidence.sh`（可选）
- `tmp/` 仅运行产物，不提交

**README 必含**

- 架构/落位/端口/目录；
- 首次构建、前台运行、安装/卸载 LaunchAgent；
- 导入 UTM 的步骤与“先停 UTM”；
- 新建/删除/日志/显示；
- 安全模型（loopback/token）；
- 已知限制（NAT、Windows11、TPM/GL、快照、共享目录、二期）；
- 故障排查（8787 占用、QEMU 退出看 qemu.log、UTM 磁盘占用、LaunchAgent 日志）；
- 验收命令入口（指向 acceptance.md）。

**E2E 辅助脚本要求**

- 只调用公开 HTTP API/CLI；不直接操作 UTM；
- 不硬编码 2403 的 VNC/SSH 端口（从 import 响应读）；
- 失败即非 0 退出，输出证据目录；
- 不删除导入 VM 的 UTM 数据。

**完成标准**

```bash
bash -n scripts/*.sh
# 干跑/帮助
./scripts/e2e-2403.sh --help 2>/dev/null || true
```

- README 中所有命令可复制执行；路径与实际一致；无过期端口/路径。

### C4 C 自验与集成（M5）

```bash
cd /Volumes/data/code/ai/qemumanager
gofmt -l .
go vet ./...
go test ./...
go build ./...
```

- 报告：CLI 冒烟输出、plist 内容、launchctl print 摘要、build 产物路径、README 链接。
- 把 `acceptance.md` 的 Gate A/C/J 作为 C 的自验；D-M 交 tester。

---

## 6. 并行与集成顺序（主代理执行）

### 6.1 推荐顺序（严格依赖）

1. **A1**（M0）→ 主代理检查接口/模型，确认 design 一致。
2. **A2 ∥ A3**（M1）；B 可在 A1 后启动 B0 骨架（DTO/Service/fake）。
3. **A4**（M2）；B1 在 A3 签名稳定后并行；A2/A3 完成后 A 发 core-api-frozen。
4. **B2**（M3）→ **B3**（可与 B2 后半并行）；B 做 UI 冒烟。
5. **C1**（M4）→ **C2**（M4）；C 构建二进制 + LaunchAgent。
6. **C3**（M5）→ 集成冒烟。
7. **tester** 按 `acceptance.md` 全量 E2E；**reviewer** 对照 design/acceptance 审完整性。

### 6.2 可并行但禁止共享文件

- A2/A3：不同目录，可并行；都改 `go.mod` 吗？**不**，go.mod 只在 A1 完成。
- B2/B3：B2 冻结路由/JSON 后 B3 并行；`web/embed.go` 只 B 写。
- C2/C3：C2 先出 plist/build，C3 写 README/E2E；可并行但 C3 不碰 launchd 实现。
- tester 与 reviewer 在 M6 可并行：tester 跑 E2E，reviewer 静态审查；发现的问题由主代理归因派回 owner。

### 6.3 集成检查点

| 检查点 | 触发 | 主代理检查 |
|---|---|---|
| CP1 | A1 完成 | `go test ./internal/config ./internal/store`；模型/JSON tag 与 design 一致 |
| CP2 | A2/A3 完成 | golden argv、UTM fixture、端口/保留；core-api-frozen |
| CP3 | A4 完成 | QMP/进程/接管单测；状态机/锁；无真实 VM 测试 |
| CP4 | B1/B2 完成 | API 冒烟矩阵；token/Origin/Host；错误码 |
| CP5 | B3 完成 | 浏览器 UI 清单/截图；无 CDN/innerHTML |
| CP6 | C1/C2 完成 | build/serve/dry-run/launchd 安装卸载 |
| CP7 | 全量 | acceptance.md A-M + Z；UTM hash；恢复 UTM |

---

## 7. 每个 coder 的交付报告格式（强制）

每个任务结束，报告必须是一行一个验收项：

```
[A3-1] golden 2403 argv | 期望: 无 -S 且 -vnc 127.0.0.1:10 | 实际: 通过 | exit=0 | 证据: tmp/A3-args.log
[A3-2] 端口保留 2222 | 期望: 分配跳过 | 实际: 通过 | exit=0 | 证据: tmp/A3-ports.log
```

- 长输出落 `tmp/<task>-*.log`，报告只给路径+摘要。
- 未跑的命令不得写“已通过”；未实现项明确写“未实现/阻塞”。
- 发现跨 owner 问题：写 `[BLOCKER] 文件:行 现象 复现命令 建议`，不直接改对方文件。
- 任何与 design 的偏差：`[DEVIATION] 设计条款 实际做法 原因 影响`，由主代理决定是否回写 design。

---

## 8. 风险与回退

| 风险 | 影响 | 预防/回退 |
|---|---|---|
| A4 接管/停止升级不严 | 孤儿 QEMU / 误杀 | PID 命令行校验 + 只用进程组；单测 fake；E2E J3 |
| launchd 杀 QEMU | manager 重启导致 VM 死 | plist `AbandonProcessGroup=true` + Setpgid；E2E J3 必测 |
| efi_vars 当 raw | UEFI 启动失败/损坏 | `qemu-img info -U` 探测 + `format=` 显式；A2 单测 |
| 端口与 UTM 冲突 | 启动失败 | 保留 2222/5901/5902/432x；启动 bind probe；E2E I1 |
| UTM 未停就启动 | 磁盘锁/数据风险 | Start 前 lsof + QEMU 镜像锁；E2E D1/I1；**绝不自动停 UTM** |
| `-append` 被拆分 | 内核 cmdline 错 | 单 argv 断言；H2 |
| 同 UUID/同盘重复导入 | 两 VM 抢盘 | 三键去重；I3 |
| LaunchAgent 端口占用 | 崩溃循环 | install 检查/提示；ThrottleInterval=10 |
| 前端 XSS/CSRF | 本地服务被网页利用 | token+Origin+Host+CSP+textContent；K1/K2 |
| 测试真启 VM 污染数据 | 磁盘损坏 | coder 单测禁止真 QEMU；E2E 只在 tester 阶段 |
| `/Volumes` 不可用 | 新建/启动失败 | `EnsureDirs` 非致命；system 报告；新建 507 |

---

## 9. 任务边界一句话版

- **coder A**：只做“不碰 HTTP/UI”的核心——config/qmerr/store/utm/qemu（参数、进程、QMP、端口、占用、生命周期），交付可单测的 `core-api-frozen`。
- **coder B**：只做“把核心编排成 Web 产品”——app Service/DTO、api HTTP/token/静态、web 单页 UI，交付 API 冒烟矩阵和 UI 截图。
- **coder C**：只做“把产品装到机器上”——cmd serve/dry-run/install-service/uninstall-service、launchd plist、build/install 脚本、README/E2E 辅助，交付二进制与 LaunchAgent 证据。
- **tester**：按 `acceptance.md` A-M + Z 真跑，负责 UTM 手动停/启与证据；**reviewer**：对照 design/acceptance 审完整性、安全、资源释放、报告-证据一致性。
