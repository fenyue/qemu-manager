# 9000C / 9000X 内置驱动

本目录让程序可以创建华为 9000C（麒麟 2403-pangux）和 9000X（UOS 1070）
两台 ARM 虚拟机。预编译内核与 initrd 来自 huawei9000 项目。

## 为什么需要专门的内核/initrd

这两台机器的 OEM 内核缺少 QEMU 环境下的 PCI host bridge / PCI console 支持，
直接启动会看不到磁盘和串口控制台。项目在 initrd 里注入了：

- `qemu-virt-pci.ko`：PCI host bridge
- `qemu-pci-console.ko`：`ttyQ0` 串口控制台
- virtio / nvme / gpu / input 等模块

所以只能使用配套的 patched 内核 + initrd，不能用发行版通用内核。

## 文件获取

四个二进制文件共约 150 MB，未提交到公共 Git 仓库，因此 **GitHub Release 的
便携包和 Docker 镜像不包含它们**；发行包里的 `drivers/` 只有 `profiles/`、
`SHA256SUMS` 和本说明。想让 9000 机型可用，把下面四个文件按相对路径放进
本目录（解压后的便携包目录或部署目录里的 `drivers/` 均可）：

```
9000c/vmlinuz-hvf
9000c/initrd-patched.gz
9000x/vmlinuz-patched
9000x/initrd-patched.img
```

然后用校验文件核对（Linux 与 macOS 的校验命令二选一）：

```bash
cd drivers && sha256sum -c SHA256SUMS            # Linux
```

```bash
cd drivers && shasum -a 256 -c SHA256SUMS        # macOS 及没有 sha256sum 的系统
```

Docker 镜像默认不含本目录。如需在容器里支持 9000 机型，把准备好的
`drivers/`（含 `profiles/` 和四个内核文件）只读挂载到容器 `/app/drivers`：
`-v "$PWD/drivers:/app/drivers:ro"`；或设置 `QM_DRIVERS_DIR=/data/drivers`
并把目录挂到 `/data/drivers`。

在源码仓库克隆里，可用脚本从 huawei9000 目录一次复制四个文件并重写
`drivers/SHA256SUMS`（需自备 `huawei9000` 源码/产物目录）：

```bash
./scripts/fetch-9000-drivers.sh /path/to/huawei9000
```

本地 `scripts/build-dist.sh` 会把当前 `drivers/` 一起打进 `dist/*.zip`；
GitHub Actions 自动构建的公共 Release 包则只带 Git 跟踪的文件（不含内核）。
缺少内核/initrd 时，网页新建虚拟机的机型下拉会把对应机型标为不可用并拒绝
创建，不会影响其他机型。

## 机型配置

`drivers/profiles/*.json` 定义机器类型、内核/initrd 相对路径、安装(live)与
已安装(run)两套内核命令行、磁盘总线、网卡型号和串口。创建时选机型即可；
`GET /api/profiles` 会返回每个机型的驱动是否齐全（`missing` 列出缺少的
`kernel` / `initrd` 项，具体路径在 `kernel_path` / `initrd_path` 字段）。

## 许可与重建

内核来自对应发行版（GPLv2）以及 huawei9000 项目的补丁；对外分发这些文件时
请一并附上上游项目的 LICENSE 与源码获取说明。重建方法见 huawei9000 项目
对应机型的 docs 目录：

- `huawei9000/9000c-2403/docs/`
- `huawei9000/uos1070-9000x/docs/`

自动化在线编译需要目标内核头文件与交叉工具链，本版本不做；当前使用预编译
产物，保证功能优先。
