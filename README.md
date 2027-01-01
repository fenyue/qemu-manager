# QEMU Manager

本地 Web 管理面，用浏览器管理本机 QEMU/UTM 虚拟机：扫描任意目录导入现有虚拟机、列表与状态、启动/停止/重启、修改设置、选 ISO 新建、删除、日志、一键拉起本机 VNC 或浏览器内 noVNC 控制台。

- **全平台**：macOS（HVF）、Linux（KVM/TCG）、Windows（WHPX/TCG），源码同一套，`GOOS/GOARCH` 交叉编译通过；Linux/Windows 上“显示”直接打开内置 noVNC。
- **便携**：单个 Go 二进制（前端和 noVNC 已内嵌）+ 可选 `config.json` + `start.sh`/`start.cmd` + `qemu/` 子目录；`install-qemu` 可把本机 QEMU 打包成不依赖 Homebrew 的目录，或从 URL 解压。
- 默认只监听 `127.0.0.1:8787`，默认纯 HTTP；可用 `--listen 0.0.0.0:8787` 在局域网/路由器转发下直接通过 `http://<局域网IP>:8787` 访问，无需证书或自签；HTTP API、Web UI、noVNC WebSocket 全部同端口。旧的 `--tls`/`--tls-cert`/`--tls-key`/`--tls-host` 参数、`QM_TLS` 与 config 的 `tls` 字段仍可解析但已弃用，运行时忽略。
- 单 Go 二进制；唯一第三方依赖是 WebSocket 库 `github.com/coder/websocket`，noVNC 1.7.0 静态资源直接内嵌。
- 导入是**原地只读引用**：不复制现有磁盘，不修改 `.utm` 里的 `config.plist`。
- QMP 与串口只绑 loopback；VNC/SSH 默认绑本机私有 IPv4（导入与新建默认开启局域网访问），可在设置里关闭、改为只绑 loopback（不会绑 `0.0.0.0`）。对外只应开放 8787，QEMU 的 VNC/SSH 端口不直接暴露。

## 快速开始

| 方式 | 适合 | 最短步骤 |
|---|---|---|
| Docker | Linux 服务器/虚拟机，不想装 QEMU | 按 §14.1 的 `docker run` 命令复制运行；也可看仓库或 Release 包内 `部署说明.txt` |
| Linux 便携包 | Linux 桌面/服务器 | 解压后 `./start.sh`（宿主机需装 QEMU） |
| macOS 便携包 | macOS 桌面 | 解压后 `./start.sh`；带 QEMU 包离线可用，通用包在受支持的 macOS（Apple Silicon 14/15/26，Intel 14+）首次启动自动下载 QEMU 10.2.2 |

默认账号 `admin`、端口 `8787`（纯 HTTP），首次密码写在状态目录的 `initial-password.txt` 或由 `QM_PASSWORD` 初始化。每种部署方式的完整步骤、默认密码位置、升级与常见问题见仓库或 Release 包内 `部署说明.txt`；下文是完整的功能、开发与排障说明。

## 1. 目录与运行落位

> 下面的路径是本机开发/正式环境的示例；下载的便携包和 Docker 部署以 `部署说明.txt` 为准。

| 项 | 路径 |
|---|---|
| 源码 | `/Volumes/data/code/ai/qemumanager/` |
| 构建产物 | `<repo>/bin/qemu-manager`；六平台便携包在 `<repo>/dist/*.zip` |
| 驱动 | `<repo>/drivers/`（9000c/9000x 内核与 initrd，大文件不入 git） |
| 安装后二进制 | `/Users/example/apps/tools/qemu-manager/bin/qemu-manager` |
| 状态目录 | `~/Library/Application Support/QemuManager/`（`--data`） |
| 新 VM 磁盘 | `/Volumes/data/qemu-manager/vms/<vm-id>/` |
| 服务日志 | `~/Library/Logs/qemu-manager.log`、`~/Library/Logs/qemu-manager.err` |
| LaunchAgent | `~/Library/LaunchAgents/com.qemumanager.app.plist` |
| UTM 扫描根 | `/Volumes/data/utm`（`--utm-root`） |

仓库目录：

```
cmd/ internal/ web/     源码（Go 单二进制，内嵌 UI 与 noVNC）
drivers/                9000 机型内核、initrd、profiles
guest-tools/            客户机工具盘：qemu-guest-agent / spice-vdagent 离线包与安装脚本
scripts/ deploy/        构建/打包/安装脚本与 LaunchAgent 模板
docs/                   design.md 设计、acceptance.md 验收清单、plan.md 实施拆分、migration.md 迁移记录
task/                   历次任务计划
bin/ dist/ tmp/         本机构建产物、发行包、临时文件（均不入 git）
```

状态目录内：

```
vms.json  vms.json.bak  token
local-token                 # 本机管理口令（0600，删除虚拟机时使用）
auth.json                   # PBKDF2 登录凭据（账号 + 密码哈希，0600）
initial-password.txt        # 首次启动写入的账号/默认密码，改密后自动删除
tls/cert.pem  tls/key.pem   # 旧版自签证书遗留文件（当前已移除 HTTPS，不再生成或使用）
run/<vm-id>/qemu.pid  run/<vm-id>/qemu.log
vars/<vm-id>.fd          # 只有缺 efi_vars 或格式异常时才新建
```

QMP socket 在 `/tmp/qm-<uid>/<vm-id>.sock`，路径短是为了满足 macOS unix socket 104 字节上限；Windows 不支持 unix socket，改用 `tcp:127.0.0.1:<VNC端口+1000>`。

### 1.1 便携发行目录

本地 `scripts/build-dist.sh` 生成六个平台的压缩包（darwin/linux/windows × arm64/amd64），顶层目录为 `qemu-manager-<goos>-<goarch>/`（zip 同名），目录内结构：

```
qemu-manager-<goos>-<goarch>/ # 发行目录
  qemu-manager(.exe)          # 单二进制
  config.json                 # 便携配置（相对路径，指向 data/ 与 drivers/）
  config.example.json
  start.sh / start.cmd        # 启动脚本（macOS/Linux 用 start.sh，Windows 用 start.cmd）
  README.md                   # 本文件
  部署说明.txt                 # Linux/macOS 附带：部署方式快速上手、升级与常见问题
  enable-bridged-network.sh   # 仅 macOS：安装 socket_vmnet 桥接服务（可选）
  drivers/                    # 9000c/9000x profiles、说明与 SHA256SUMS（本机先运行 fetch 脚本才含内核/initrd）
  data/                       # 首次运行自动创建：state/ vms/ utm/
  isos/                       # 放 ISO 的默认目录
```

GitHub Releases 的便携包由 `.github/workflows/release.yml` 在 GitHub Actions 上在线构建，两个平台目录结构统一为 `qemu-manager/`：

- Linux：`qemu-manager-<版本>-linux-amd64.tar.gz`、`qemu-manager-<版本>-linux-arm64.tar.gz`，含二进制、`start.sh`、`config.json`、`config.example.json`、`README.md`、`部署说明.txt` 与 `drivers/`（profiles/说明）。
- macOS：`qemu-manager-<版本>-macos-universal.tar.gz`（arm64 + x86_64 通用二进制，不含 QEMU，在受支持的 macOS 上首次运行自动下载 10.2.2：Apple Silicon 为 macOS 14/15/26，Intel 为 macOS 14 及以上；其他版本需自备 QEMU 并在 config.json 指定 `qemu_bin`）与 `qemu-manager-<版本>-macos-arm64-with-qemu.tar.gz`（仅 Apple Silicon，内置 QEMU 10.2.2 离线目录 `qemu/`）；两者都含 `start.sh`、`config.json`、`config.example.json`、`README.md`、`部署说明.txt`、`enable-bridged-network.sh` 与 `drivers/`（profiles/说明）。
- 每个包都附 `.sha256` 校验文件。推送 `v*` 标签会自动跑 gofmt/vet/test、创建对应 Release 并把全部 10 个资产挂载上去；已有标签可在 Actions 里用 workflow_dispatch 补挂。

**关于 9000 机型驱动**：9000C/9000X 的预编译内核与 initrd 共约 150 MB，按 `drivers/.gitignore` 不进入公共仓库，所以 GitHub Release 的便携包和 Docker 镜像都不含内核文件：便携包里的 `drivers/` 只带 `profiles/`、`SHA256SUMS` 与 `drivers/README.md`，Docker 镜像则连 `drivers/` 都没有。使用便携包时把这四个文件按 `drivers/README.md` 的路径放入 `drivers/` 后即可使用（缺文件时机型下拉会标注不可用并拒绝创建）；本地先运行 `scripts/fetch-9000-drivers.sh` 再 `scripts/build-dist.sh` 生成的 zip 才包含内核。Docker 镜像如需 9000 机型，可把准备好的 `drivers/` 只读挂载到容器 `/app/drivers`（或设 `QM_DRIVERS_DIR` 指向挂载目录）。

- 配置查找顺序：`--config` → 可执行文件同目录 `config.json` → 状态目录 `config.json`；优先级 **命令行 > 环境变量 > config.json > 平台默认**。
- 配置里的相对路径按 config.json 所在目录解析，所以整个目录可以整体拷走。
- QEMU 查找顺序：`--qemu-bin`/`QM_QEMU_BIN` → config.json → 可执行文件旁 `qemu/bin/` 或 `qemu/` → 平台常见安装目录 → `PATH`。固件先找 `qemu/share/qemu/`。
- QEMU 不存在时执行：

  ```bash
  ./qemu-manager install-qemu                  # macOS：从 Homebrew 打包（含 dylib 重写与重新签名）
  ./qemu-manager install-qemu --auto           # macOS：下载固定版本 QEMU 10.2.2（SHA256 校验）
  ./qemu-manager install-qemu --from /path/to/qemu-prefix   # 已安装前缀或带 lib/ 的自包含前缀；原始 bottle 解包目录请用 --url
  ./qemu-manager install-qemu --url https://.../qemu-<os>-<arch>.tar.gz
  ```

  打包后的 `qemu/bin/qemu-system-*` 不依赖 `/opt/homebrew` 绝对路径（`otool -L` 验证为 0 个绝对依赖），可随发行目录一起复制。
- **管理器自带 QEMU**：macOS 首次运行 `serve` 时，若可执行文件旁没有 `qemu/bin/qemu-system-<arch>`（或版本不是固定的 10.2.2），会自动把固定版本 **QEMU 10.2.2**（Homebrew bottle，下载后校验 SHA256）装到 `qemu/`，并把 `qemu_bin`/`qemu_img` 指向那里；之后启动的虚拟机都用这份 QEMU。首次启动会同步等待下载完成（几分钟），期间 Web 服务尚未监听；后续启动不再等待。自动下载受 macOS 版本限制：Apple Silicon 仅 macOS 14/15/26（Darwin 23/24/25），Intel 为 macOS 14 及以上；其他版本 `install-qemu --auto` 会报“没有适用的固定包”，需自行安装 QEMU 并指定 `qemu_bin` 或使用 Apple Silicon 带 QEMU 离线包。版本故意不跟最新：QEMU 11.x 的 HVF 会无条件 `hv_vm_unmap`，在 SIP/AMFI 被放宽的机器上会被内核直接 SIGKILL（`EXC_GUARD`）。
- `install-qemu --auto` 手动触发同一流程，与 `--from`/`--url` 互斥；只复制宿主架构的 `qemu-system-*` 和 `qemu-img`，`qemu/` 通常几百 MB。重签名会保留 `com.apple.security.hypervisor`（HVF 必需）。
- 自动下载会复用目标机器上已有的 Homebrew 依赖库（capstone、gnutls 等）。**完全没有 Homebrew/QEMU 的机器**建议直接下载带 QEMU 的离线包（`macos-arm64-with-qemu`）：解压后约 390 MB，不再需要网络或 Homebrew。
- 自动下载失败（没网、没有 Homebrew、系统版本没有对应 bottle、版本不符且重装失败）只打印告警，服务继续用现有 QEMU（系统 QEMU 或 `qemu/` 里的旧版本），不会阻断启动。
- **慢盘/外置盘冷启动探测失败不会触发重装**：`qemuVersionLine` 的超时是 15 秒；超时或执行失败只记一条“无法确认版本，继续使用现有文件”的告警，不会误判成版本不符去联网下载（只有探测成功且版本确实不符才重装）。
- **切回系统 QEMU**：在 `config.json` 写 `"qemu_bin": "/opt/homebrew/bin/qemu-system-aarch64"`（或设 `QM_QEMU_BIN`/`--qemu-bin`）即视为显式配置，自动安装不再接管，日志会提示“管理器自带 QEMU 未启用”；也可用 `"auto_install_qemu": false`、`QM_AUTO_QEMU=false` 或 `--no-auto-qemu` 只关闭自动下载。
- `start.sh` / `start.cmd` 只是 `serve` 的薄封装：没有 config.json 也能启动；传参追加在末尾，可临时覆盖。

## 2. 首次构建与前台运行

```bash
cd /Volumes/data/code/ai/qemumanager
./scripts/build.sh
./bin/qemu-manager serve
```

`scripts/build.sh` 依次执行 `gofmt -l`（输出非空即失败）、`go vet ./...`、`go test ./...`、`go build -trimpath -o bin/qemu-manager ./cmd/qemu-manager`。

前台运行后打开 Edge：

<http://127.0.0.1:8787>

停止前台服务用 `Ctrl-C`（SIGINT）或 `kill <pid>`（SIGTERM）。管理器退出时只关闭 HTTP 与 QMP 连接，**不会停止已启动的 QEMU**，下次启动会自动接管。

常用参数：

```bash
./bin/qemu-manager serve \
  --listen 127.0.0.1:8787 \
  --data "$HOME/Library/Application Support/QemuManager" \
  --utm-root /Volumes/data/utm \
  --qemu-bin /opt/homebrew/bin/qemu-system-aarch64 \
  --qemu-img /opt/homebrew/bin/qemu-img
```

`--manager-port 8899` 等价于 `--listen 127.0.0.1:8899`，不能与 `--listen`/`--addr` 同时使用。`--addr` 保留兼容，等同于 `--listen`。优先级：命令行 > 环境变量（`QM_LISTEN`/`QM_ADDR`、`QM_STATE_DIR`、`QM_UTM_ROOT`、`QM_ISO_DIRS`、`QM_DRIVERS_DIR` 等；`QM_TLS` 为已弃用兼容项，仍可设置但运行时忽略）> `config.json` > 平台默认值。`--iso-dir` 可重复，覆盖默认 ISO 目录。

## 3. 安装/停止 LaunchAgent

安装（先停掉前台 `serve`，否则新 Agent 会因 8787 被占用而反复重启）：

```bash
./scripts/install.sh --service
# 或只复制并安装服务：
/Users/example/apps/tools/qemu-manager/bin/qemu-manager install-service
```

安装过程：写 `com.qemumanager.app.plist` → `launchctl bootout`（旧实例，未加载时忽略）→ `bootstrap gui/<uid>` → `enable` → `kickstart -k`。可重复执行。

未显式指定监听地址时，`install-service` 按外部模式写入 `--listen 0.0.0.0:8787`（纯 HTTP，无需 TLS）。切回仅本机访问：

```bash
./bin/qemu-manager install-service --listen 127.0.0.1:8787
```

`--tls`、`--tls-cert`、`--tls-key`、`--tls-host` 为已弃用兼容参数：仍可解析但运行时忽略，不会写入 `ProgramArguments`；服务也不再生成或使用自签证书。

预演，不写文件、不执行 launchctl：

```bash
./bin/qemu-manager install-service --dry-run
./bin/qemu-manager install-service --dry-run --bin /Users/example/apps/tools/qemu-manager/bin/qemu-manager
```

查看与重启：

```bash
launchctl print gui/$(id -u)/com.qemumanager.app | head -30
launchctl kickstart -k gui/$(id -u)/com.qemumanager.app
```

停止/卸载：

```bash
launchctl bootout gui/$(id -u)/com.qemumanager.app
./scripts/uninstall.sh              # 或 .../qemu-manager uninstall-service
./scripts/uninstall.sh --dry-run    # 只打印命令
```

`uninstall-service` 只 bootout 并删除 plist，不删除状态目录、token、日志或任何 VM 磁盘。

LaunchAgent 关键字段：`RunAtLoad=true`、`KeepAlive=true`、`ThrottleInterval=10`、`AbandonProcessGroup=true`（配合 QEMU `Setpgid`，管理器重启不连带杀死 VM）、`PATH` 含 `/opt/homebrew/bin`。日志固定在 `~/Library/Logs`，不写 `/Volumes`。

**首次由 LaunchAgent 或便携包启动必须授予“可移除宗卷”权限**：macOS 会在第一次启动 VM 或读取外置磁盘时弹出“qemu-manager 想访问可移除宗卷上的文件”，点“允许”。未授权时 QEMU 的 `open()` 会被系统挂起，表现为启动请求约 10 秒后返回 `qemu_start_failed`/“QMP 未就绪”，而 `run/<id>/qemu.log` 里没有 QEMU 报错——这不是 QEMU 或磁盘故障。授权记录与二进制签名/路径绑定；替换部署目录里的 `qemu-manager`（例如 `~/apps/qemumanager/bin/qemu-manager`）后若再次弹窗，重新允许即可。也可以在“系统设置 → 隐私与安全性 → 完全磁盘访问”里把该二进制加入。便携包从浏览器下载带隔离属性的，若提示“无法验证开发者”，在解压目录执行 `xattr -dr com.apple.quarantine .` 后再运行。

## 4. 扫描并导入虚拟机

前置：**先在 UTM 界面把该 VM 正常关机/停止**，不要留挂起状态。同一 qcow2 不能被 UTM 和 manager 同时打开。

1. Edge 打开页面，点“导入”，输入任意绝对目录（默认 `/Volumes/data/utm`）后扫描。
2. 扫描器识别两类目标，只读、不跟随符号链接、深度 6：
   - `*.utm`：含 `config.plist` 的 UTM bundle；
   - 含 `vm.json` 的便携 VM 目录（manager 新建的 VM 会自动写一份）。
3. 勾选目标，确认导入。
4. 导入后 ID 使用原 UUID；磁盘与 `efi_vars.fd` 原地引用，不复制、不写 UTM 配置。便携目录导入同样只引用，不修改源目录。

验证 UTM 配置未被修改：

```bash
shasum -a 256 '/Volumes/data/utm/2403-5902.utm/config.plist'
stat -f '%m %z %N' '/Volumes/data/utm/2403-5902.utm/config.plist'
```

导入前后应完全一致。需要回退时直接继续用 UTM，不需要撤销导入。

## 5. 日常操作

- **列表/状态**：页面每 2 秒轮询；状态含 stopped/running/external/error。左侧列表与右侧详情之间的分隔线可以左右拖动调整侧栏宽度（220–560px，双击恢复默认，宽度记在浏览器里；窄屏布局隐藏分隔线）。
- **分组**：在虚拟机设置里填写或修改“分组”，保存后立即生效（运行中也能改），刷新页面后保持；侧栏按分组折叠显示（未分组的归入“未分组”），所有虚拟机都没有分组时保持原来的平铺列表。
- **资源占用**：详情页“资源占用”卡是一张原生 canvas 折线图（CPU、磁盘读、磁盘写三条线，无第三方图表库），页面打开即随 2 秒轮询开始采集绘制；图上方的图例写着每条线的名称、当前值、峰值和单位。三块小图各自独立刻度：CPU 默认 0–100%，峰值超过 90.9% 时自动扩量程（例如峰值 120% 时量程到 132%）并画虚线 100% 参考线；磁盘读写按各自可见窗口的峰值自适应，空闲时量程下限 1 KiB/s。刻度带单位（B/s、KiB/s、MiB/s），横轴显示最近 5 分钟的时间刻度，最新点有圆点。CPU 是宿主 QEMU 进程口径，100% 表示占满一个核，多核可以超过 100%；磁盘数是 QEMU 块设备层的读写量。采样点只存在浏览器内存里（每台上限 2 万点，超过即丢最旧），不落任何持久化存储，刷新页面即清零；虚拟机停止后仍按 2 秒一条记录“无数据”断点，图表只画最近 5 分钟，超过 5 分钟没有数据就显示“最近 5 分钟无采样数据”，不会拿旧曲线冒充当前状态。内存只显示设定的“已分配”值，不显示客户机内部实际已用；网络流量不显示（原因见 §6）。
- **启动/停止/重启/强制停止**：启动成功后不再自动拉起 TigerVNC / 控制台窗口，需要画面时手动点“显示”或“网页控制台”。停止先走 QMP `system_powerdown`，15 秒内未退出就升级到 `quit`、SIGTERM、SIGKILL；“强制停止”跳过等待立即走升级路径。VNC 与 SSH 端口分配后固定不变，只有手动修改才会变；启动或重启前若被别的程序占用，返回 409 并提示占用者，需要自己改端口。串口端口被占用时会自动换到同段空闲端口、写回记录并在页面提示“原端口 → 新端口、占用者”；被管理器内另一台虚拟机占用的端口始终返回 409。
- **显示（仅 macOS 用本地 TigerVNC 窗口）**：点“显示”时若该地址已有 TigerVNC 窗口，不再开第二个，而是把原窗口置前；没有才启动：

  ```bash
  /Applications/TigerVNC.app/Contents/MacOS/vncviewer <bind-host>:<vnc-port>
  ```

  VNC 端口是 5910-5999，对应显示号 `:10`-`:99`（QEMU 的 `-vnc <bind-host>:<port-5900>`）。`bind-host` 在允许局域网访问且探测到私有 IPv4 时为私有 IPv4，否则为 `127.0.0.1`。Linux/Windows 不启动本地 viewer，点“显示”直接在默认浏览器新标签页打开网页控制台 `/console/<id>`，不做窗口复用。
- **网页控制台（noVNC）**：详情工具栏的“网页控制台”在 VM 运行时可用，新标签页打开 `/console/<id>`，实际页面是内嵌的 noVNC 1.7.0，通过同源 `/ws/vnc/<id>` 连接 QEMU VNC。无需本机装 TigerVNC，局域网/外网访问时只要 8787 可达即可；纯 HTTP 下 WebSocket 使用 `ws://`。VM 停止后 WS 断开，重连按钮可恢复。QEMU 以 `share=ignore` 启动，本机 TigerVNC 与网页控制台可同时连接互不踢线；同时开启 `lossy=on`，网页控制台的 Quality 滑块才会对频繁变化区域启用有损压缩以节省外网带宽。网页控制台带自动恢复：画面静默 12 秒会发一个 1 像素探针，6 秒没回应或渲染卡住超过 10 秒就自动重连（几秒内恢复），空闲 2 分钟还会整屏刷新一次修补残影——用于绕过 QEMU 11.1.x 的一个上游缺陷（VNC 显示切换时可能永久丢失某客户端的更新，见 `docs/design.md` §9.12；修复提交 `b444a702a8` 仅在 QEMU master，11.1.4 未含）。代理侧每 20 秒心跳一次，及时回收半开连接。
- **连接地址**：概览卡显示 SSH/VNC 的 `host:port`，每行可一键复制，也可以直接在行内改端口（主机部分保持不变，只取冒号后的数字；端口固定不变，只有手动改才变）。保存后下一次启动生效，运行中的虚拟机也可以改。导入与新建默认开启“允许局域网访问”，显示本机私有 IPv4；关闭后为 `127.0.0.1`（可用 `QM_LAN_IP` 覆盖探测结果，探测不到私有 IPv4 时也退回 `127.0.0.1`）。
- **客户机 IP**：详情页“网络”卡优先显示客户机自己上报的 IP（过滤回环与 IPv6 链路本地，IPv4 排前）。数据来自随启动接进客户机的 qemu-guest-agent 通道（`org.qemu.guest_agent.0` 串口）：macOS/Linux 是 unix socket（`qga-<id>.sock`，与 QMP socket 同目录，0600），Windows 是回环 TCP（端口 = VNC 端口 +2000，落在 7910-7999，与 QMP 的 6910-6999 不相交）。管理器每 5 秒查询一次并缓存，页面轮询只读缓存、不触发现查。客户机没装/没运行 `qemu-guest-agent` 时：桥接模式的虚拟机由宿主机 ARP 表按 MAC 解析局域网 IP（状态 `arp`，user NAT 不走 ARP）；user NAT 则由管理器从 QEMU 用户网络侧兜底：读取 QEMU 连接表里客户机发包的源地址，或通过 SSH 转发端口读到 `SSH-` banner 来验证默认 NAT 地址 `10.0.2.15`；这类 IP 标注“由 QEMU 用户网络探测得到，不是客户机代理上报的”，可能滞后，装好 agent 后自动以客户机自报为准。虚拟机刚启动的 90 秒内显示“正在探测客户机 IP…”，停止后不再探测；停止态/外部虚拟机/查询失败则不显示这一行。Windows 的 QGA 通道本轮只完成编译与跨平台静态检查，运行时未实测。
- **文本剪贴板**：通过 SPICE agent 实现，宿主机侧已固定加 `qemu-vdagent`；客户机必须安装并运行 `spice-vdagent`。工具栏“剪贴板”会给出各系统安装命令；文件传输暂不支持。未安装时 noVNC 仍可显示画面和键鼠，只是文本剪贴板不同步。详情里的状态分四种：`open`（客户机打开了剪贴板端口，通常是代理在运行，但 UEFI 固件也可能打开它，不能证明代理一定在运行）、`agent_missing`（虚拟机在运行、查询成功但端口没被打开，可确定客户机没有运行代理）、`unknown`（没有 QMP 通道或查询失败）、`stopped`（虚拟机未运行）。`open` 时能否真的复制粘贴，请在网页控制台里试一次。
- **局域网访问**：设置 → 网络里的“允许局域网访问 VNC/SSH”只影响下一次启动。VNC 没有密码，`-vnc` 只绑私有 IPv4，不会绑 `0.0.0.0`，请只在可信局域网开启。
- **设置**：常规设置仅停止时可改（备注和分组随时可改）；连接地址卡里的 VNC/SSH 端口可随时改，运行中修改只影响下一次启动。内存/vCPU/CPU 型号/加速器/分辨率/VNC/SSH 端口/输入设备都是下拉选择，另有“自定义”选项保留已有值。端口下拉默认选中当前端口（分配后固定不变，只有手动改才变），启动遇到外部占用会返回 409 并提示占用者，需要自己改。导入 VM 的端口修改保存在 `vms.json` 的 overrides 中，不回写 UTM；可“恢复 UTM 默认”（保留当前端口号和分组）。
- **备注**：编辑弹窗可按行维护备注，通过 `PATCH /api/vms/{id}` 的 `notes` 字段整表替换（不传=不改、空数组=清空）；每行去掉首尾空白、跳过空行，最多 20 条、单条 ≤200 字、合计 ≤2000 字，超限返回 400。运行中也可改（和端口一样只改记录，不影响正在运行的虚拟机）；导入 UTM 时留下的迁移说明（如“Shared 已映射为 user NAT”）也在同一份备注里，可自由增删。
- **允许启动（解除禁用）**：导入时检测到设备可能不受支持（TPM、非 virtio-gpu 显示）的虚拟机会被“禁用启动”，列表与详情副标题显示“已禁用启动”和原因。详情页对停止中的禁用虚拟机提供“允许启动”按钮：弹窗列明原禁用原因并提示风险，确认后清除禁用（只解除不加深，没有“设为禁用”入口）；成功后启动按钮恢复可用。导入时的自动判定保留，“恢复 UTM 默认”会重新计算禁用状态。
- **新建**：机型、内存、vCPU、磁盘容量、磁盘总线（virtio/NVMe）、VNC、网络（user NAT/桥接/无网卡）、ISO 目录与镜像、SSH 客户机端口、局域网访问均为下拉/预设；默认 2048 MiB、2 vCPU、40 GiB qcow2、UEFI、user NAT + SSH 转发。磁盘位于 `VMS_DIR/<id>/`。
- **新增硬盘/网卡**：设置 → 磁盘可新增一块 1-2048 GiB 的 qcow2 硬盘（接口 virtio 或 nvme，文件名为 `data-N.qcow2`，不覆盖已有磁盘）；设置 → 网络可新增 user 或 bridged 网卡并删除额外网卡（自动生成不冲突的 `52:54:00:xx:xx:xx` MAC）。两者都只在虚拟机停止时允许，运行中返回 409；同一虚拟机最多一块桥接网卡（socket_vmnet 一次只能提供一条桥接通道）。额外网卡不支持端口转发，SSH 转发仍只属于主网卡。
- **远程 VMware 准备信息**：`GET /api/remotes/setup-info` 返回本机 `~/.ssh/*.pub` 公钥候选、两个自动上传脚本（`qm_vm_probe.ps1`、`qm_vm_op.ps1`）的下载地址与用途，以及 Windows 主机准备步骤；`GET /api/remotes/scripts/{name}` 只允许下载这两个脚本，未知名称返回 404。
- **选 ISO**：创建对话框可直接扫描任意 ISO 目录（`GET /api/isos?root=`），也可手填路径；ISO 作为只读 CD，`bootindex=0`，数据盘 `bootindex=1`。
- **9000 机型**：机型下拉选“华为 9000C / 麒麟 2403”或“华为 9000X / UOS 1070”，自动带内核、initrd、安装(live)命令行、`virt,highmem=on`、NVMe/virtio 磁盘、对应网卡与 pci-serial；选择 ISO 即可装，装好后可在高级设置改运行模式。驱动缺失时下拉会标注并拒绝创建。
- **删除**：只有本机（浏览器通过 `127.0.0.1`/`localhost` 访问）才能删除虚拟机，并且要在删除弹窗里输入本机管理口令。口令是状态目录里 `local-token` 文件的内容（0600），在本机终端执行 `qemu-manager local-token --data <状态目录>` 获取；勾选“在本浏览器记住”后下次会自动带出。经隧道、反向代理或虚拟机内程序转发进来的请求会被拒绝（403 `delete_forbidden`），也不显示删除按钮。所有来源都可勾选“同时删除虚拟机磁盘”：新建 VM 删除其管理器磁盘目录；UTM 导入 VM 删除整个 bundle 目录（删除前校验全部磁盘路径都在 bundle 内，任一在外即整体拒绝，400 `disk_path_guard`）；便携导入 VM 只逐个删除引用的磁盘文件（目录保留）。不勾选时只移除管理器记录。
- **日志**：每 VM `run/<id>/qemu.log`，页面 tail 最多 2000 行。

## 6. 支持与不支持

支持：

- UTM 4.6.x 的 QEMU/aarch64/virt bundle 导入（原地只读）。
- UEFI（pflash code/vars）与 direct kernel boot（`-kernel/-initrd/-append`）。
- VirtIO / NVMe / USB 磁盘与 CD；只读盘/CD。
- user NAT（默认）、macOS 桥接（socket_vmnet）、SSH hostfwd（回环 + 可选局域网双绑定）、串口 TCP server、RNG、balloon、virtio/USB 输入（USB 仅 tablet+keyboard）。
- 文本剪贴板（`qemu-vdagent` + 客户机 `spice-vdagent`）。
- 网页内 noVNC 控制台（8787 同端口 WebSocket 代理，纯 HTTP 下使用 `ws://`）。
- 单端口外部访问：纯 HTTP + 登录密码 + cookie 会话，回环访问免登录，无需证书。
- HVF、KVM、WHPX 与 TCG（按平台自动选择；UTM 的 `Hypervisor=false` 仍用 TCG）。
- macOS/Linux/Windows 三平台源码与交叉编译；Linux/Windows 的“显示”直接打开内置 noVNC。
- 机型 profile：9000C（NVMe/麒麟 2403）与 9000X（virtio/UOS 1070）的 profile 随发行包提供；对应预编译内核/initrd 因体积与许可不随公共 Release 包分发（见 §1.1 与 `drivers/README.md`，缺文件时下拉会标注不可用并拒绝创建）。
- 任意目录扫描：`*.utm` 与便携 `vm.json`。
- 远程 VMware 虚拟机（Windows 主机，经 SSH 接入）：同步列表、启动/停止/重启、运行状态与磁盘占用（每 30 秒后台刷新），详见下文「远程 VMware 主机（Windows）」。
- 多 VM 并发、端口统一分配、磁盘占用检测、UTM 运行中同盘启动拒绝。
- 运行中虚拟机的资源占用折线图：宿主进程 CPU 占用 + QMP 磁盘读写速率，仅内存缓冲不持久化（内存已用与网络流量不提供，见下）。
- 客户机 IP 显示：QGA 通道 + QEMU 用户网络兜底（桥接虚拟机为宿主机 ARP 表按 MAC 解析）+ 每 5 秒查询缓存（装 `qemu-guest-agent` 时最准确；未装时尝试从 QEMU 网络侧或 ARP 表探测；Windows 通道运行时未实测）。
- 管理器重启接管已有 QEMU（PID + 命令行 + QMP 校验；Windows 缺 `ps` 时不做接管）。

### 远程 VMware 主机（Windows）

管理器可以通过 SSH 接入一台运行 VMware Workstation 的 Windows 主机，把上面的虚拟机列表同步到左侧列表（带「远程」标记），并支持启动/停止/重启、查看运行状态与磁盘占用（每 30 秒后台刷新，页面打开时也会刷新）。远程虚拟机的磁盘留在 Windows 主机上，不会复制或改动。

准备 Windows 主机：

1. 启用 OpenSSH 服务器，并在防火墙放行 SSH 端口（默认 22）。
2. 把本机 `~/.ssh/*.pub` 公钥加入 Windows：管理员账户写入 `C:\ProgramData\ssh\administrators_authorized_keys`，普通用户写入 `C:\Users\<用户名>\.ssh\authorized_keys`。
3. 确认已安装 VMware Workstation，`vmrun` 可用（常见路径 `C:\Program Files (x86)\VMware\VMware Workstation\vmrun.exe`）。

在管理器页面点「同步 VMware」，按弹出页填写主机地址、SSH 端口和用户名；`qm_vm_probe.ps1`、`qm_vm_op.ps1` 两个脚本在同步时自动上传到 Windows 用户目录，无需手工安装。启动/停止前会先检测主机的 22 端口连通性，不通则拒绝并给出中文提示；远程虚拟机在 vmx 里开启 VNC（`RemoteDisplay.vnc`）时，网页控制台经服务端转发直接连接远程 VNC 端口。删除远程虚拟机只移出本地列表，不触碰远程磁盘。

### macOS 本地网络权限（user NAT 访问局域网）

macOS 15 起，LaunchAgent 启动的第三方 QEMU 访问局域网会被“本地网络隐私”拦截：客户机在 `10.0.2.0/24` 时，连宿主机自己的地址可以，连路由器或其他局域网机器会超时。管理器提供 `setup-local-network`：自动检测当前物理网卡的 IPv4 网段（不写死，`192.168.x`、`10.x` 都适用），合并进 `com.apple.network.local-network` 的 `AllowedEthernetLocalNetworkAddresses` / `AllowedWiFiLocalNetworkAddresses`；已有条目保留，已覆盖时静默跳过；需要 root 时，有终端就用终端 `sudo` 提示，没有终端就弹 macOS 管理员授权框（可用 `--gui`/`--terminal` 强制）。

`start.sh`（macOS）和 `install-service`（macOS）会自动调用；设置 `QM_SKIP_LOCAL_NETWORK=1` 或给 `install-service` 加 `--skip-local-network` 可跳过。手动检查/配置：

```bash
./qemu-manager setup-local-network --dry-run   # 只看检测到的网段和将执行的命令
./qemu-manager setup-local-network --print     # 只打印 sudo 命令
./qemu-manager setup-local-network --gui       # 弹管理员授权框
./qemu-manager setup-local-network             # 自动选择授权方式并写入
```

写入后必须重启 macOS 才生效；重启前 NAT 客户机仍无法访问局域网。这两个系统键从 macOS 15.5 起提供；更早的 15.x 请升级系统，或在“系统设置 → 隐私与安全性 → 本地网络”里手动允许。系统级放行会让所有程序都能访问该网段，请只写实际局域网网段，不要写 `0.0.0.0/0`。Linux/Windows 没有这个限制，命令只打印说明并以 0 退出。桥接模式走 socket_vmnet 的 root 守护进程，不受此限制。

### macOS 桥接网络（socket_vmnet）

默认仍是 user NAT：客户机在 `10.0.2.0/24`，macOS 上先按上一节放行本地网络后，可以出站访问局域网/互联网；局域网不能主动连客户机，入站要靠 hostfwd。需要客户机直接拥有局域网 IP 时：

1. 运行 `scripts/enable-bridged-network.sh en0`（把 `en0` 换成实际网卡）；脚本用 Homebrew 安装 `socket_vmnet`，写一个 root launchd 服务并启动。需要输入 sudo 密码。
2. 在虚拟机“设置 → 网络 → 模式”选“桥接”，保存后启动；客户机通过 macOS vmnet 的 DHCP 获取 `en0` 所在局域网的 IP。
3. 桥接模式不使用 hostfwd：SSH 直接连客户机 `IP:22`，VNC 仍走宿主机端口；客户机 IP 优先由 qemu-guest-agent 上报，未装 agent 时由宿主机 ARP 表按 MAC 解析（状态 `arp`，详情页显示解析到的局域网 IP）；ARP 表未命中时宿主机会发一次广播 ping 让局域网设备进入 ARP 缓存（≥10 秒节流）再按 MAC 匹配。
4. 可配置项：`bridge_if`（默认 `en0`）、`socket_vmnet_client`、`socket_vmnet_socket`；环境变量 `QM_BRIDGE_IF`、`QM_SOCKET_VMNET_CLIENT`、`QM_SOCKET_VMNET_SOCKET`。
5. 为什么不用 QEMU 自带 `-netdev vmnet-bridged`：它需要 Apple 限制性 entitlement `com.apple.vm.networking`，ad-hoc 签名拿不到；socket_vmnet 用 root 守护进程绕开这一点，QEMU 本身仍以普通用户运行。管理器不会自动提权或安装守护进程，缺失时启动前会报错并提示安装脚本。

首版不支持（UI 会标“暂不支持”或直接拒绝）：

- Windows/Linux 的桥接：socket_vmnet 只提供 macOS vmnet；这两个平台仍用 user NAT + hostfwd。
- Windows 11 启动：缺 `swtpm`/TPM，且 GL 显示设备不支持；导入后 `blocked`。
- 文件拖放/共享目录、USB 直通、SPICE 音频。
- 客户机内部的实际内存占用：没有免代理、跨平台的现成来源；概览只显示已分配的配置值。
- 虚拟机网络流量：QMP 没有字节计数；macOS 的 nettop 无法把远程桌面画面流量从 QEMU 进程里分开，Linux/Windows 也没有对应来源。
- 快照/克隆、恢复 UTM 挂起状态（`loadvm`）。
- Apple VZ（`Backend=Apple`）和非 aarch64/virt 架构（x86 上新建 VM 使用 q35）。
- 本机没有 `plutil` 时无法解析 UTM 二进制 plist；Linux/Windows 请用便携 `vm.json` 目录导入。

### 已知问题

- **“本机免登录”的判定可以被本机转发冒充**：免登录（以及页面上的“本机”标记）只看 TCP 来源是否回环、Host 是否 `127.0.0.1`，经 ssh 隧道、内网穿透、反向代理或虚拟机内程序转发进来的请求会被当成本机，从而免登录启停虚拟机、修改配置。删除虚拟机已加本机管理口令挡住这条路；免登录本身本次未处理，后续单独排期。

## 7. 端口

| 用途 | 范围/默认 | 说明 |
|---|---|---|
| 管理器 HTTP | `127.0.0.1:8787` 或 `0.0.0.0:8787` | 默认仅本机、纯 HTTP；外部模式直接 `--listen 0.0.0.0:8787` 即可（无需 TLS），同端口承载 UI/API/noVNC WS |
| VNC | `5910-5999` | 默认（允许局域网访问）绑私有 IPv4；关闭或探测不到私有 IPv4 时绑 `127.0.0.1`，显示号 = 端口-5900 |
| SSH hostfwd | `2200-2299` | 同一端口同时转发到回环与可选私有 IPv4 |
| 串口 | `4400-4499` | TCP server，loopback |
| QGA 客户机代理通道 | Windows：回环 TCP `VNC 端口+2000`（7910-7999；QMP 用 +1000，6910-6999，两段不相交） | macOS/Linux 为 unix socket `qga-<id>.sock`，不占 TCP 端口；宿主侧查客户机 IP 用 |
| 保留 | `2222, 5901, 5902, 4320-4329` | 避让 UTM 默认端口 |

端口冲突时 API 返回 `port_in_use`/`port_reserved`。VNC/SSH 端口分配后固定不变，启动/重启前按 QEMU 实际绑定地址（回环 + 可选局域网 IPv4）探测，被外部程序占用返回 409（文案与 details 带占用者 `holder`、`pinned=true`），只有手动改端口才会变；串口端口被占用时自动换同段空闲端口。被管理器内另一台虚拟机占用的端口始终 409，不会被抢。

## 8. 外部访问（8787 纯 HTTP + 登录）

目标拓扑：路由器只把 TCP 8787 转发到 `192.168.1.51:8787`，QEMU 的 VNC/SSH 端口不对外。

```bash
# 前台外部模式（纯 HTTP；首次启动写入默认登录凭据）
./bin/qemu-manager serve \
  --listen 0.0.0.0:8787 \
  --data "$HOME/Library/Application Support/QemuManager" \
  --utm-root /Volumes/data/utm
```

服务始终提供纯 HTTP：局域网设备直接访问 `http://192.168.1.51:8787`（换成实际局域网 IP），无需证书或自签，也不会再收到 308 跳转到 `https://`。登录密码、cookie 会话、写 token 与同源校验仍然生效。

旧的 `--tls`/`--tls-cert`/`--tls-key`/`--tls-host` 参数、环境变量 `QM_TLS`、config.json 里的 `tls`/`tls_cert`/`tls_key`/`tls_hosts` 字段为已弃用兼容项：仍可解析/加载，旧配置里的 `tls: true` 或旧 plist 里的 `--tls` 能照常启动，但运行时忽略 TLS 并以纯 HTTP 服务（启动日志会打一条警告）。如果浏览器缓存过旧版的 HSTS，可能仍会自动跳转 `https://`，清理该站点的 HSTS 记录或换用新端口/主机名访问即可。

首次启动后：

1. 默认账号 `admin`，默认密码 `changeme-please`；同样内容以两行写入 `state/initial-password.txt`（0600），服务日志只打印文件路径。
2. 浏览器打开 `http://192.168.1.51:8787/login`，输入账号 `admin` 和默认密码。
3. 支持多台设备/多个浏览器同时登录，各自持有独立会话；退出其中一个不影响其它会话。
4. 首次登录后建议立即改密，并删除明文初始凭据文件：

   ```bash
   printf '你的新密码\n' | ./bin/qemu-manager set-password \
     --data "$HOME/Library/Application Support/QemuManager"
   ```

   然后重启服务（LaunchAgent 会自动拉起）。`set-password` 会保留账号名、写 `auth.json` 并删除 `initial-password.txt`；改密后所有旧会话失效，需要重新登录。

也可以首次用环境变量初始化，避免生成密码文件：

```bash
QM_PASSWORD='建议至少8位的密码' ./bin/qemu-manager serve --listen 0.0.0.0:8787
```

登录与会话规则：

- 账号默认 `admin`，可在 `auth.json` 里看到当前账号名；`set-password` 只改密码，不改账号。
- 会话 cookie `qm_session_v2`：HttpOnly、SameSite=Strict、路径 `/`、12 小时过期；当前纯 HTTP 服务不设置 Secure（否则浏览器不会在 HTTP 下回传）；服务重启后全部失效。
- 同一账号允许多端同时登录：每次登录发独立随机 token，互不顶替；`set-password` 才会清空全部会话。
- 同一来源 IP 连续 5 次账号或密码错误锁定 5 分钟。
- 回环访问（TCP 来源是 loopback **且** Host 是 `127.0.0.1`/`localhost`/`[::1]`）免登录；用 `http://192.168.1.51:8787` 访问即使在本机也必须登录。
- 非回环监听不需要 TLS，配置校验默认允许；回环模式继续用 `http://127.0.0.1:8787`。
- 外部模式下 Host 允许任意非空值（便于直接用域名访问），但 `Origin` 必须与请求 Host 同源；写接口仍要求 `X-QM-Token`。
- 服务已移除 HTTPS 与自签证书；旧版的 `--tls-cert`/`--tls-key`/`--tls-host` 与 config 中 tls 相关字段仍被解析/校验但不生效。

## 9. 安全模型

- 默认管理面只绑 `127.0.0.1`；外部模式用 `--listen <非回环>` 直接提供纯 HTTP（无需 TLS），配置层允许非回环监听；访问控制依赖登录密码 + 会话 + 写 token。
- VNC/SSH 默认（导入与新建默认开启局域网访问）绑本机私有 IPv4，关闭后只绑回环（不绑 `0.0.0.0`）。VNC 无密码，但外部访问只经过 8787 的 noVNC WebSocket（需登录会话），不要另行转发 5910-5999/2200-2299。
- 首次启动生成 64 位十六进制 token，存 `~/Library/Application Support/QemuManager/token`（0600），只注入 `GET /` 的 meta；登录密码用 PBKDF2-HMAC-SHA256（210000 次）存 `auth.json`（0600），账号名同文件保存。
- 写请求必须带 `X-QM-Token`，服务端常量时间比较；登录态用内存会话 + `qm_session_v2` cookie（HttpOnly/SameSite=Strict，纯 HTTP 下不设 Secure）；多端会话彼此独立。
- 删除额外要求“本机来源 + 本机管理口令”：`DELETE /api/vms/{id}` 必须同时满足回环来源/Host 判定，并带 `X-QM-Local-Token`（状态目录 `local-token`，32 字节随机数，0600，仅 `qemu-manager local-token` 可从本机读取）。口令不出现在任何 HTTP 响应、页面、URL 或日志里，比较用常量时间；两项任一不满足一律 403 `delete_forbidden`。`delete_disks=1` 时按来源删盘：`new` 删除管理器磁盘目录；`utm` 校验全部磁盘路径都在 bundle 内后删除整个 bundle 目录（越界或目录缺失 → 400 `disk_path_guard`）；`portable` 逐个删除引用的磁盘文件（文件已缺失跳过，不删目录）。
- `Origin` 必须同源；回环模式 Host 只接受 `127.0.0.1:<port>` 与 `localhost:<port>`，外部模式允许任意非空 Host（配合域名访问）。无 CORS。
- 纯 HTTP 服务不发送 `Strict-Transport-Security`；CSP 默认严格，只有 `/novnc/` 为 noVNC 放宽 `unsafe-inline` 与 `ws:`/`wss:`。登录页单独用 `Referrer-Policy: same-origin`（其余路由 `no-referrer`），否则 Chrome/Edge 的表单 POST 会发 `Origin: null` 被同源校验拒绝。
- 所有外部命令走 argv，不经过 shell；ExtraArgs 只允许 `-device` 且拒绝管理器自管设备。
- 服务当前为纯 HTTP，请只在可信局域网或受信网络中直接暴露 8787；如需加密应在前置反向代理终止 HTTPS。若前面有反向代理，需由代理改写 Host/Origin 并通过回环转发，否则同源校验会拒绝。本模型不防同用户恶意进程（它们本来就能读 token、auth.json 和状态目录）。

## 10. 排障

| 现象 | 处理 |
|---|---|
| 启动报 `external_busy` | 同一 qcow2 已被 UTM/外部 QEMU 打开；先停 UTM。用 `lsof -nP -- <disk.qcow2>` 查持有 PID。 |
| 启动报 `vm_blocked` | 查看 `blocked_reasons`：Windows11 需要 TPM/GL；首版不支持。 |
| 启动报 `vars_missing`/`kernel_missing`/`disk_missing` | 对应文件被移动或删除；检查导入路径是否仍挂载。 |
| `efi_vars.fd` 疑似异常 | UTM 的 vars 常是 **qcow2（64 MiB 虚拟）**；管理器用 `qemu-img info -U` 探测并显式传 `format=qcow2`，不要手工当 raw 处理。 |
| 虚拟机很慢 | 详情页确认加速器：`tcg` 是软件模拟（例如 macOS 上 UTM 设为 `Hypervisor=false`，或 Docker 没挂 /dev/kvm、Linux 宿主没有 KVM）。要提速按平台改用 HVF/KVM/WHPX（见设置与 §14 Docker）。 |
| X11 客户机分辨率只有一种 | 客户机只暴露首选分辨率；在设置里改 `xres/yres` 后重启生效。 |
| 8787 被占用 | 先停前台 `serve`；`lsof -nP -iTCP:8787 -sTCP:LISTEN`。 |
| LaunchAgent 反复重启 | 看 `~/Library/Logs/qemu-manager.err`；常见原因是端口占用或状态目录权限。 |
| QEMU 启动即退出 | 看 `~/Library/Application Support/QemuManager/run/<id>/qemu.log`。若详情里带 `signal=SIGKILL/SIGBUS`，多为 macOS HVF 内核 guard：查看 `~/Library/Logs/DiagnosticReports` 下 qemu-system 的报告，并运行 `install-qemu --auto` 使用管理器自带的 QEMU 10.2.2。 |
| 启动约 10 秒后报 `QMP 未就绪`，`qemu.log` 无报错 | 多半是 macOS 的“可移除宗卷”授权弹窗未处理；点“允许”，或把管理器二进制加入“完全磁盘访问”。见第 3 节。 |
| vms.json 损坏 | 服务会回退 `vms.json.bak`；两者都坏时返回 `store_corrupt`，先备份再人工处理，不会覆盖。 |
| 删了 token | 停止服务后删除 `state/token`，下次启动自动生成；页面刷新即可。 |
| 外部访问被重定向到 `/login` | 属预期：只有回环来源 + 回环 Host 免登录。用 `127.0.0.1:8787` 本机打开，或登录后继续。 |
| 忘记登录密码 | 停服务后删除 `state/auth.json`，重启恢复默认账号 `admin` / 默认密码 `changeme-please`；或直接 `printf 'new-password\n' \| qemu-manager set-password --data ...` 覆盖（保留账号名）。 |
| 启动日志提示忽略 TLS | 属预期：HTTPS 已移除，旧配置 `tls: true` 或旧 plist 的 `--tls` 仅保留兼容解析，服务按纯 HTTP 启动。 |
| 浏览器仍自动跳到 `https://` | 多为旧版 HSTS 缓存；清理该站点的 HSTS 记录，或换用新端口/主机名访问（当前服务不发送 HSTS，也不做 308 跳转）。 |
| noVNC 黑屏/连不上 | 确认 VM 处于 running 且 VNC 端口已分配；看服务日志里的 `vnc websocket closed reason` 与 `run/<id>/qemu.log`。剪贴板不同步是客户机缺 `spice-vdagent`，不影响画面。 |

注意：UTM 与 manager 不能同时打开同一 qcow2。管理器不会自动停止 UTM，也不会在退出时杀 VM；并发保护依赖 lsof/QEMU 镜像锁，最稳妥仍是先停 UTM 再在页面启动。

## 11. CLI 速查

```bash
qemu-manager serve [--config config.json] [--listen ...] [--data ...]   # 默认纯 HTTP；--tls/--tls-cert/--tls-key/--tls-host 已弃用，仅兼容解析
qemu-manager dry-run --vm <id> [--json] [--data ...]
qemu-manager dry-run --utm /path/to/vm.utm [--json]
qemu-manager install-service [--dry-run] [--bin <path>] [--listen ...] [--skip-local-network]   # 旧 --tls 参数仍可传但被忽略，不再写入 plist
qemu-manager uninstall-service [--dry-run]
printf 'new-password\n' | qemu-manager set-password [--data <state-dir>]
qemu-manager local-token [--data <state-dir>]   # 打印本机管理口令（删除 VM 用）
qemu-manager install-qemu [--auto|--from <prefix>|--url <zip|tar.gz>] [--dest <dir>] [--force]
qemu-manager setup-local-network [--dry-run|--print] [--gui|--terminal] [--subnet <cidr>]
qemu-manager version
```

`install-service` 在 macOS 写 LaunchAgent；Linux 写 `~/.config/systemd/user/qemu-manager.service` 并 `systemctl --user enable --now`；Windows 写登录启动目录的 `qemu-manager.cmd`。不想装服务就直接用 `start.sh`/`start.cmd`。macOS 真实安装后会调用 `setup-local-network` 自动放行当前局域网（需要管理员授权，重启生效）；不需要时加 `--skip-local-network`。

`dry-run` 只做 UTM 解析、端口内存填充和 argv 构建，不创建 vars、不探测端口、不启动 QEMU：

```bash
./bin/qemu-manager dry-run --utm /Volumes/data/utm/2403-5902.utm
./bin/qemu-manager dry-run --vm F2623B06-F1C5-4694-9885-F49063AF88BB --json
```

输出包含 `argv`、`ports`、`qmp_socket`、`warnings`、`blocked`。退出码：0 成功，1 参数/IO 错误，2 VM 不存在，3 blocked/broken。

## 12. 性能与资源

- 加速器按平台自动选：macOS `hvf`、Linux `/dev/kvm` 存在且可读写时 `kvm`（打不开则退回 `tcg`）、Windows `whpx`；都没有才退回 `tcg,thread=multi`。新建 VM 会写入实际加速器，设置里可改。
- QEMU 固定 `-nodefaults -no-user-config -display none`，只生成显式设备；不加载用户级 QEMU 配置，减少启动解析与默认设备。
- qcow2 数据盘带 `discard=unmap`，客户机 fstrim 能回收空洞；`detect-zeroes=unmap` 保持稀疏但会略增写入 CPU，可按需在高级设置去掉（当前默认保留）。
- 9000 机型用 `virt,highmem=on` + virtio/NVMe，避免 e1000e 在 TCG 下的高额 MMIO 模拟；9000X 默认 virtio 磁盘与 e1000e 是上游脚本实测组合。
- 管理器自身只做 2 秒一次的轻量状态轮询，不做画面截屏；noVNC 只在打开控制台时建立一条 WebSocket。
- 实测参考：同条件 2 vCPU/2 GB/2560×1369，直启 QEMU 空闲 CPU 约 15%，UTM 约 57%；开机时间都约 31.5 秒（瓶颈在客户机服务，不在 QEMU 参数）。

## 13. 开发与验收

```bash
gofmt -l cmd internal web
go vet ./...
go test ./...
go build ./...
GOOS=windows GOARCH=amd64 go build ./...
GOOS=linux  GOARCH=arm64 go build ./...
deno check --no-lock web/app.js web/api.js
bash -n scripts/*.sh
./scripts/fetch-9000-drivers.sh     # 首次：复制 9000c/9000x 预编译内核与 initrd
./scripts/build-dist.sh             # 六个平台便携包（dist/*.zip）
```

`scripts/build-dist.sh` 设置 `BUNDLE_HOST_QEMU=1` 时会给宿主平台包内置一份可搬迁 QEMU（解压后约 390 MB）；macOS 宿主走 `install-qemu --auto`，固定打包 10.2.2 而不是开发机 Homebrew 里的版本；否则解压后运行 `install-qemu`。

发布自动化：推送 `v*` 标签（或手动 workflow_dispatch 指定已有标签）后，`.github/workflows/release.yml` 自动完成 gofmt/vet/test、创建对应 GitHub Release，并在 ubuntu 上构建 `linux/amd64`、`linux/arm64` 便携包、在 macos-latest 上构建 macOS 全资产（`qemu-manager-<版本>-macos-universal.tar.gz`、`qemu-manager-<版本>-macos-arm64-with-qemu.tar.gz`、`qemu-10.2.2-darwin-arm64.zip` 及各自 `.sha256`），全部挂载到该 Release（同名资产覆盖）与 workflow artifacts，不再手工上传；便携包目录结构与随包文档见 §1.1。同时 `.github/workflows/docker.yml` 自动构建推送 `linux/amd64`、`linux/arm64`、`linux/arm/v7` 三架构 GHCR 镜像：标签 `v*` 推送版本号、主次版本、`latest`，手动在分支上 dispatch 只推送 `dev` 标签（不会覆盖 `latest`），并把版本号、commit、构建时间写入镜像内 `qemu-manager version` 输出。

完整端到端验收（UTM 手动停止/恢复、导入、启停、改内存、新建/删除、hash 不变、LaunchAgent）见 `docs/acceptance.md`（设计与实施拆分在 `docs/design.md`、`docs/plan.md`）。编码阶段不会真实执行 `install-service`/`uninstall-service`，也不会启动 QEMU。

代码结构：`cmd/qemu-manager`（CLI/install-qemu/服务安装）、`internal/config`（配置/平台路径/config.json/token）、`internal/auth`（PBKDF2 密码/会话/限速）、`internal/utm`（plist 解析/归一）、`internal/store`（vms.json）、`internal/qemu`（argv/进程/QMP/端口/锁，含 Windows 进程与 QMP TCP）、`internal/app`（编排/扫描/便携导入/机型 profile/剪贴板）、`internal/api`（HTTP/静态页/noVNC/WS 代理）、`internal/launchd`（LaunchAgent）、`web`（内嵌 UI 与 noVNC）、`drivers`（9000 机型内核/initrd/profiles）、`deploy`（plist 模板）、`scripts`（构建/打包/驱动复制）。

## 14. Docker 部署

镜像：`ghcr.io/fenyue/qemu-manager:latest`（同时有版本号如 `0.2.9` 和 `0.2` 标签），多架构 `linux/amd64`、`linux/arm64`、`linux/arm/v7`，由 `.github/workflows/docker.yml` 在推 `v*` 标签（或手动 dispatch）时构建推送 GHCR；在分支上手动 dispatch 只推 `dev` 标签，不会覆盖 `latest`。运行层 `debian:bookworm-slim` 自带发行版 QEMU 7.2（qemu-system-x86/arm、qemu-utils）、iputils-ping 与对应架构的 EDK2 UEFI 固件，宿主机无需安装 QEMU；镜像内不含 9000 机型 profiles 与内核（需要时可把准备好的 `drivers/` 只读挂载到 `/app/drivers` 或设 `QM_DRIVERS_DIR`）。仓库根另有 `docker-compose.yml` 示例；随包 `部署说明.txt` 第一章有同样可复制的步骤和常见问题。

### 14.1 docker run 启动

```bash
mkdir -p data/state data/vms data/isos data/utm
sudo chown -R 1000:1000 data   # 容器以 uid 1000 运行，bind 挂载目录需可写
docker run -d --name qemu-manager --restart unless-stopped \
  -p 38787:8787 \
  -v "$PWD/data/state:/data/state" \
  -v "$PWD/data/vms:/data/vms" \
  -v "$PWD/data/isos:/data/isos" \
  -v "$PWD/data/utm:/data/utm" \
  -e QM_PASSWORD='建议至少8位的密码' \
  ghcr.io/fenyue/qemu-manager:latest
# 浏览器访问 http://<宿主IP>:38787
```

Linux 宿主机有 `/dev/kvm` 时可启用硬件加速；容器进程是 uid 1000，必须同时加入宿主 kvm 组才能打开设备。把下面命令替换上面的 `docker run`（先查好 KVM 组号）：

```bash
KVM_GID="$(getent group kvm | cut -d: -f3)"   # 常见是 108
docker run -d --name qemu-manager --restart unless-stopped \
  -p 38787:8787 \
  -v "$PWD/data/state:/data/state" \
  -v "$PWD/data/vms:/data/vms" \
  -v "$PWD/data/isos:/data/isos" \
  -v "$PWD/data/utm:/data/utm" \
  --device /dev/kvm --group-add "$KVM_GID" \
  -e QM_PASSWORD='建议至少8位的密码' \
  ghcr.io/fenyue/qemu-manager:latest
```

没有 `/dev/kvm` 或打不开设备（权限不足）时，新建虚拟机会自动使用 `tcg` 软件模拟（慢但可用）；已有虚拟机若加速器写的是 kvm，仍需设备可用。macOS/Windows 宿主没有 KVM，始终 tcg。

### 14.2 docker compose 启动

```bash
mkdir -p data/state data/vms data/isos data/utm && sudo chown -R 1000:1000 data
docker compose up -d
```

compose 示例含：卷挂载、`/dev/kvm` 与 `group_add`（注释模板，GID 用 `getent group kvm | cut -d: -f3` 查）、`network_mode: host`（注释模板，Linux 宿主）、`QM_PASSWORD`（注释模板）、`restart: unless-stopped`；把 `image` 行换成 `build: .` 即本地构建。升级：`docker compose pull && docker compose up -d`（或 docker pull 后用原参数重建容器），数据都在挂载目录里不受影响。

### 14.3 卷清单与首次配置

| 容器内路径 | 内容 |
|---|---|
| `/data/state` | config.json、token、密码文件、VM 状态等 |
| `/data/vms` | VM 目录与磁盘镜像 |
| `/data/isos` | ISO 镜像（也可在设置页另加目录） |
| `/data/utm` | UTM 导入根（`.utm` 包的扫描/导入目录） |

首次启动 entrypoint 自动生成 `/data/state/config.json`（listen `0.0.0.0:8787`、目录均为容器内绝对路径、`auto_install_qemu=false`、固件路径按镜像内实际文件写入）；文件已存在则不覆盖，可直接挂入自己改好的配置。唯一例外：已存在的 config.json 里固件 code/vars 指向的文件在本镜像不存在时（如换架构复用同一数据卷），entrypoint 启动时会探测当前镜像的实际固件路径并原地改写这两个字段，其余字段不动。

首次登录账号默认 `admin`。推荐用 `QM_PASSWORD` 环境变量初始化密码；不设则按裸机逻辑在 `/data/state/initial-password.txt` 写入默认凭据（0600）——首次登录后立即改密并删除该文件。

### 14.4 host 网络与客户机端口

默认端口映射只需要一个 `38787→8787`：网页、API、noVNC 网页控制台都走它，客户机自己的 VNC/SSH/串口端口留在容器网络内。如果要从宿主机直接 SSH 客户机（hostfwd 端口直接落在宿主上），Linux 宿主可改用 `network_mode: host`：跳过端口映射，服务直接监听宿主 `0.0.0.0:8787`，hostfwd 端口也直接开在宿主网络上；macOS/Windows 的 Docker Desktop 的 host 网络语义不同，不建议。设置页现在管理的是 SSH 主机列表（多台客户机的 IP 与凭据），不再提供网段扫描配置；桥接客户机的 IP 优先由 qemu-guest-agent 上报，未装 agent 时由宿主机 ARP 表按 MAC 解析（详见上文“客户机 IP”），NAT 客户机（10.0.2.x 虚拟网段）不进宿主 ARP 表，改由 QEMU 用户网络侧探测。

### 14.5 安全边界（重要）

- **容器内删除功能（默认端口映射下）不可用，属预期行为**：删除 VM 要求「TCP 回环来源 + Host 为 localhost + 本机管理口令」多重门（回环安全边界，无豁免开关）。默认端口映射下 Web 请求经网桥进入，来源不是回环，`DELETE /api/vms/{id}` 一律 403 `delete_forbidden`。需要删除时按下面步骤操作（Linux 宿主，数据卷不变）：
- **禁止把 5910-5999（VNC）与 4400-4499（串口）映射到公网**：VNC 无密码，外部访问必须且只经 8787 的 noVNC 代理（有登录会话与写 token 保护）。SSH 端口转发（2200-2299）也只在可信局域网内按需映射，不要把 2200-2299 暴露到公网；默认单端口方案不需要映射它们。

删除虚拟机步骤：

```bash
docker rm -f qemu-manager
docker run -d --name qemu-manager --network host --restart unless-stopped \
  -v "$PWD/data/state:/data/state" \
  -v "$PWD/data/vms:/data/vms" \
  -v "$PWD/data/isos:/data/isos" \
  -v "$PWD/data/utm:/data/utm" \
  ghcr.io/fenyue/qemu-manager:latest
docker exec qemu-manager /app/qemu-manager local-token --data /data/state
```

在宿主机浏览器打开 `http://127.0.0.1:8787`，删除弹窗里填入上一步打印的口令；删完可用原来的端口映射参数重新启动容器。只有从宿主机本机用 `127.0.0.1` 访问并带该口令时才按回环规则放行。
- 设置页的「测试连接」（SSH 凭据校验）当前**不校验主机密钥**（实现用 `ssh.InsecureIgnoreHostKey`，防不了中间人）：建议仅在可信局域网使用；后续可加 known_hosts 校验。
- **SSH 凭据加密边界**：SSH 主机的密码/私钥/口令以 AES-256-GCM 加密存放在 `/data/state/settings.json`（0600），加密密钥为同目录同卷的 `/data/state/settings.key`（32 字节随机，0600）。这是静态存储保护（防明文落盘与备份泄漏）：备份或迁移 Docker 卷时 `settings.json` 与 `settings.key` 必须同时带走，缺 key 时旧密文无法解密（按未配置凭据处理）；不防同一系统用户下的进程读取（它们本来就能读状态目录与密钥文件）。
- 8787 是纯 HTTP：只暴露在可信局域网；需要公网加密请前置反向代理终止 HTTPS。

### 14.6 架构与固件差异

| 镜像架构 | QEMU 模拟器 | UEFI 固件（客户机） |
|---|---|---|
| linux/amd64 | x86_64/i386 | OVMF（`/usr/share/OVMF/OVMF_CODE_4M.fd`） |
| linux/arm64 | aarch64/arm | AAVMF（`/usr/share/AAVMF/AAVMF_CODE.fd`） |
| linux/arm/v7 | arm/aarch64 | AAVMF32（`/usr/share/AAVMF/AAVMF32_CODE.fd`，来自 qemu-efi-arm） |

每个镜像只带本架构客户机固件：arm 镜像里 x86 客户机仍可用 BIOS 启动（qemu-system-x86 已装），但 x86 UEFI 启动不可用（未装 ovmf）；跨架构 TCG 模拟本身也极慢，一般不要这样用。arm/v7 的固件包 qemu-efi-arm 为 Debian arch:all 包，提供 AAVMF32 固件，arm/v7 的 UEFI 客户机不受限。容器内没有 9000C/9000X 的 profiles 与内核；需要时把准备好的 `drivers/`（含 `profiles/` 与四个内核/initrd，见 `drivers/README.md`）只读挂载到 `/app/drivers`，或设 `QM_DRIVERS_DIR=/data/drivers` 并挂载到该路径。
