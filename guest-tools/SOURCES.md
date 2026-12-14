# 工具盘来源与版本

本文件记录工具盘里每个二进制包的来源、版本和许可证。精确版本以最终生成的 `SHA256SUMS` 和各包组目录里的文件名/包元数据为准。

## Linux：qemu-guest-agent

- 上游：https://gitlab.com/qemu-project/qemu/-/tree/master/qga
- 许可证：GPL-2.0
- 发行版来源：
  - Ubuntu 16.04（xenial）：`http://ports.ubuntu.com/ubuntu-ports`（arm64）、`http://archive.ubuntu.com/ubuntu`（amd64）
  - Debian 10（buster）：`http://archive.debian.org/debian`、`http://archive.debian.org/debian-security`
  - Ubuntu 20.04（focal）：`http://ports.ubuntu.com/ubuntu-ports`（arm64）、`http://archive.ubuntu.com/ubuntu`（amd64）
  - Ubuntu 22.04（jammy）：同上
  - AlmaLinux 8/9：`https://repo.almalinux.org/almalinux/8/`、`https://repo.almalinux.org/almalinux/9/`
- 版本：由各包组目录里的 `*.deb` / `*.rpm` 文件名和 `packages.txt` 记录。

## Linux：spice-vdagent

- 上游：https://gitlab.freedesktop.org/spice/linux/vd_agent
- 许可证：GPL-3.0-or-later（Linux）
- 来源：同上各发行版仓库。
- 说明：Debian 10/Ubuntu 20.04/22.04 的发行版包硬依赖 GTK3；工具盘的精简包不包含 GTK3 及其图标/字体依赖，桌面系统通常已自带。无 GTK3 的服务器默认跳过剪贴板代理。

### 本次构建的代理版本（2026-12-13）

| 包组 | qemu-guest-agent | spice-vdagent |
|---|---|---|
| `deb/xenial-arm64` | 1:2.5+dfsg-5ubuntu10.51 | 0.15.0-1.3 |
| `deb/xenial-amd64` | 1:2.5+dfsg-5ubuntu10.51 | 0.15.0-1.3 |
| `deb/buster-arm64` | 1:3.1+dfsg-8+deb10u12 | 0.18.0-1 |
| `deb/buster-amd64` | 1:3.1+dfsg-8+deb10u12 | 0.18.0-1 |
| `deb/focal-arm64` | 1:4.2-3ubuntu6.30 | 0.19.0-2ubuntu0.2 |
| `deb/focal-amd64` | 1:4.2-3ubuntu6.30 | 0.19.0-2ubuntu0.2 |
| `deb/jammy-arm64` | 1:6.2+dfsg-2ubuntu6.32 | 0.22.1-1ubuntu0.1 |
| `deb/jammy-amd64` | 1:6.2+dfsg-2ubuntu6.32 | 0.22.1-1ubuntu0.1 |
| `rpm/el8-aarch64` | 6.2.0-53.module_el8.10.0+4110+4a319788.6 | 0.20.0-5.el8 |
| `rpm/el8-x86_64` | 6.2.0-53.module_el8.10.0+4110+4a319788.6 | 0.20.0-5.el8 |
| `rpm/el9-aarch64` | 10.1.0-24.el9_9.1.alma.1 | 0.21.0-5.el9 |
| `rpm/el9-x86_64` | 10.1.0-24.el9_9.1.alma.1 | 0.21.0-5.el9 |

Windows 的两个代理版本见下方 virtio-win 条目；Linux 依赖包的逐条版本在对应包组的 `packages.txt` 里。

> ISO 文件名限制：Joliet 单个文件名最多 64 个字符。EL8 的 `qemu-guest-agent` 上游 RPM 文件名有 69 个字符，工具盘里改名为 `qemu-guest-agent-6.2.0-53.el8.<arch>.rpm`；RPM 内部元数据不变，`SHA256SUMS` 对应改名后的文件。安装脚本按目录通配读取 RPM，不依赖文件名。

## Windows：virtio-win guest tools

- 来源：https://fedorapeople.org/groups/virt/virtio-win/direct-downloads/archive-virtio/virtio-win-0.1.302-1/
- 文件：`virtio-win-guest-tools.exe`
- 版本：0.1.302-1（构建日期 2026-08-27）
- 内容（cab 内）：Virtio 驱动安装器（x64/x86）、QXL 驱动（x64/x86）、Spice Agent 0.10.0-5（x64/x86）、QEMU guest agent（x64/x86，2026-08-13 构建）
- 许可证：virtio-win 驱动为 BSD/GPL 等自由许可证；Spice Agent 为 GPL-2.0-or-later；QEMU guest agent 为 GPL-2.0。分发时保留上游链接与许可证文本。
- 说明：`spice-guest-tools-latest.exe`（spice-space.org，2018 年）不含 qemu-guest-agent，因此不作为主安装器。

## macOS

不提供代理。QEMU 的 macOS 客户机没有官方 spice-vdagent；qemu-guest-agent 对 macOS 客户机也没有可用构建。

## 校验

每个包组下载完成后生成 `packages.txt`（包名、版本、架构）和 `SHA256SUMS`。装配 ISO 时把所有文件的校验和汇总到 ISO 根目录的 `SHA256SUMS`。校验方法：

```sh
shasum -a 256 -c SHA256SUMS
```
