# QEMU 虚拟机工具盘

这张工具盘解决两件事：

1. **在客户机里装上 qemu-guest-agent**：管理器就能从客户机内部读到 IP，而不是只靠 QEMU 用户网络的间接推测。
2. **在客户机里装上 spice-vdagent**：noVNC / VNC 控制台里的文字剪贴板可以双向复制粘贴。

它不能做文件复制粘贴（QEMU 的 `qemu-vdagent` 只实现文字剪贴板，不支持文件传输），也不能在挂上光盘后自动运行——客户机不会自动执行光盘里的程序，必须手动跑一次安装脚本。

## 工具盘里有什么

```
linux/install.sh                   Linux 客户机的一键安装脚本
linux/uninstall.sh                 卸载脚本
linux/packages/deb/<包组>/          Debian/Ubuntu 系离线包
linux/packages/rpm/<包组>/         CentOS/RHEL/麒麟服务器版离线包
windows/install.ps1                Windows 客户机的静默安装脚本
windows/virtio-win-guest-tools.exe Windows 官方工具安装器（含两个代理和驱动）
macos/README.txt                   macOS 客户机说明（没有对应代理）
SHA256SUMS                         所有文件的校验和
SOURCES.md                         每个包的来源、版本、许可证
```

### Linux 包组怎么选

安装脚本会自动识别，不需要手工挑。对应关系如下：

| 包组 | 适用系统 | 系统底层 |
|---|---|---|
| `deb/xenial-arm64` / `xenial-amd64` | 银河麒麟 V4、麒麟 V10 原版、Ubuntu 16.04 | Ubuntu 16.04，glibc 2.23 |
| `deb/buster-arm64` / `buster-amd64` | 统信 UOS 20 的 1050/1060/1070、Debian 10 | Debian 10，glibc 2.28 |
| `deb/focal-arm64` / `focal-amd64` | 麒麟 V10 SP1、麒麟 2503、Ubuntu 20.04 | Ubuntu 20.04，glibc 2.31 |
| `deb/jammy-arm64` / `jammy-amd64` | Ubuntu 22.04 及以上、麒麟 V11 | Ubuntu 22.04，glibc 2.35 |
| `rpm/el8-aarch64` / `el8-x86_64` | CentOS 8.5、麒麟服务器版 V10、openEuler 20.03 | EL8，glibc 2.28 |
| `rpm/el9-aarch64` / `el9-x86_64` | RHEL 9 系、较新的麒麟服务器版 | EL9，glibc 2.34 |

> 麒麟 V10 原版和 V10 SP1 的版本号都写 `V10`，但底层差一代：原版是 Ubuntu 16.04（glibc 2.23），SP1 是 Ubuntu 20.04（glibc 2.31）。脚本会结合 `PRETTY_NAME`、`PROJECT_CODENAME` 和 glibc 版本判断，不只看 `VERSION_ID`。

## Linux 客户机怎么用

1. 在管理器里给虚拟机挂上这张 ISO（或在虚拟机设置里把光盘指向它），启动客户机。
2. 在客户机里找到光盘挂载点。桌面环境通常会自动挂到 `/media/<用户名>/QM-GUEST-TOOLS`；服务器版可以手动挂：
   ```sh
   sudo mkdir -p /mnt/cdrom
   sudo mount -o ro /dev/sr0 /mnt/cdrom
   ```
3. 先空跑一次，确认它认出的系统和包组：
   ```sh
   sudo bash /mnt/cdrom/linux/install.sh --dry-run
   ```
4. 确认无误后安装：
   ```sh
   sudo bash /mnt/cdrom/linux/install.sh
   ```
5. 安装完成后回到管理器刷新页面。客户机 IP 应显示为代理上报；在 VNC 控制台里复制一段文字，到客户机里粘贴试试剪贴板。

常用选项：

```sh
sudo bash install.sh --qga-only      # 只装 qemu-guest-agent（服务器/无桌面）
sudo bash install.sh --with-spice    # 即使没检测到 GTK3 也尝试装剪贴板代理
sudo bash install.sh --bundle focal-arm64  # 手工指定包组（排障用）
```

卸载：

```sh
sudo bash /mnt/cdrom/linux/uninstall.sh
```

## Windows 客户机怎么用

1. 挂上 ISO，在客户机里打开光盘目录。
2. 用**管理员** PowerShell 运行：
   ```powershell
   powershell -ExecutionPolicy Bypass -File .\windows\install.ps1
   ```
3. 脚本会静默运行 `virtio-win-guest-tools.exe`，安装 Spice Agent、QEMU guest agent 和 virtio 驱动。装完可能需要重启一次。
4. 如果只想装两个代理、不装驱动，可以加 `-AgentsOnly`（需要 `windows/msi/` 目录里的 MSI；如果这张盘没有该目录，就用默认方式）。

## 安装后仍然不通，先看这两个通道

代理装好后，客户机里应该出现两个 virtio 串口设备：

```sh
ls /dev/virtio-ports/
# org.qemu.guest_agent.0   给 qemu-guest-agent 用
# com.redhat.spice.0       给 spice-vdagent 用
```

如果只有设备文件、没有对应的端口，说明**虚拟机启动时没有带上这条通道**。本管理器启动虚拟机时会自动加这两条通道；如果这台虚拟机是从 UTM 直接启动的，或者是在管理器升级前就运行的，需要回到管理器里停止再启动一次（不是重启客户机，是让 QEMU 重新带参数启动）。安装脚本检测不到端口时也会打印同样的提示。

另外，`spice-vdagent` 需要图形桌面和 GTK3。服务器版、最小化安装的系统没有 GTK3，脚本默认跳过剪贴板代理，只装 `qemu-guest-agent`，这是正常的；服务器上没有图形界面，文字剪贴板也用不上。

## macOS 客户机

QEMU 的 macOS 客户机没有官方 `spice-vdagent`，这张盘不提供 macOS 代理。macOS 客户机的剪贴板请用系统自带的共享/远程方案，或直接用 SSH/SCP 传文件。

## 重新生成工具盘

离线包不提交到 git（体积大），由脚本从发行版官方仓库重新拉取：

```sh
# 需要 Docker（OrbStack / Docker Desktop 均可）
bash guest-tools/scripts/fetch-deb.sh xenial arm64
bash guest-tools/scripts/fetch-deb.sh buster arm64
bash guest-tools/scripts/fetch-deb.sh focal arm64
bash guest-tools/scripts/fetch-deb.sh jammy arm64
# amd64 同理；RPM：
bash guest-tools/scripts/fetch-rpm.sh 8 aarch64
bash guest-tools/scripts/fetch-rpm.sh 9 aarch64
# Windows：
bash guest-tools/scripts/fetch-windows.sh
# 装配 ISO：
bash guest-tools/scripts/build-iso.sh
```

产物在 `dist/qemu-manager-guest-tools-<日期>.iso`。每个文件下载后都会写入 `SHA256SUMS`，`SOURCES.md` 记录版本和来源。

## 许可证

`qemu-guest-agent` 是 GPLv2；Linux 的 `spice-vdagent` 是 GPLv3+；Windows 的 Spice Agent 与 virtio-win 驱动是 GPLv2+/BSD 等自由许可证。工具盘里附了 `licenses/GPL-2.0.txt`、`licenses/GPL-3.0.txt` 和 `SOURCES.md`，分发时请保留这些文件与来源链接。
