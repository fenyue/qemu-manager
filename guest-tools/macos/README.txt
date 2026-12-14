macOS 客户机说明

QEMU 的 macOS 客户机没有官方 spice-vdagent，也没有可用的 qemu-guest-agent 构建，
所以这张工具盘不提供 macOS 代理。

macOS 客户机的文件传输请用 SSH/SCP；剪贴板请用 macOS 自带的通用剪贴板、
屏幕共享或其他远程工具，不能通过 QEMU 的 qemu-vdagent 通道同步。
