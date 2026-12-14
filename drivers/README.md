# 9000C / 9000X 内置驱动

本目录让程序可以直接创建华为 9000C（麒麟 2403-pangux）和 9000X（UOS 1070）
两台 ARM 虚拟机。预编译内核与 initrd 来自本机 `huawei9000` 项目：

- `/Volumes/data/utm/huawei9000/9000c-2403/prebuilt/`
  - `vmlinuz-hvf`、`initrd-patched.gz`
- `/Volumes/data/utm/huawei9000/uos1070-9000x/prebuilt/`
  - `vmlinuz-patched`、`initrd-patched.img`

## 为什么需要专门的内核/initrd

这两台机器的 OEM 内核缺少 QEMU 环境下的 PCI host bridge / PCI console 支持，
直接启动会看不到磁盘和串口控制台。项目在 initrd 里注入了：

- `qemu-virt-pci.ko`：PCI host bridge
- `qemu-pci-console.ko`：`ttyQ0` 串口控制台
- virtio / nvme / gpu / input 等模块

所以只能使用配套的 patched 内核 + initrd，不能用发行版通用内核。

## 文件获取

仓库不提交 150 MB 的二进制，克隆后运行一次：

```bash
./scripts/fetch-9000-drivers.sh
# 或指定源目录
./scripts/fetch-9000-drivers.sh /path/to/huawei9000
```

脚本会复制四个文件并生成 `drivers/SHA256SUMS`。发行包 `scripts/build-dist.sh`
会连同 `drivers/` 一起打包。

## 机型配置

`drivers/profiles/*.json` 定义机器类型、内核/initrd 相对路径、安装(live)与
已安装(run)两套内核命令行、磁盘总线、网卡型号和串口。创建时选机型即可；
`GET /api/profiles` 会返回每个机型的驱动是否齐全。

## 许可与重建

内核来自对应发行版（GPLv2）以及 huawei9000 项目的补丁；分发时请一并附上
上游项目的 LICENSE/源码获取说明。重建方法见：

- `huawei9000/9000c-2403/docs/`
- `huawei9000/uos1070-9000x/docs/`

自动化在线编译需要目标内核头文件与交叉工具链，本版本不做；当前使用预编译
产物，保证功能优先。
