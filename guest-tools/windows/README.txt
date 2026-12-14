Windows 客户机使用方法

1. 在管理器里把这张 ISO 挂到 Windows 虚拟机，打开客户机里的光盘目录。
2. 以“管理员身份”打开 PowerShell，进入光盘的 windows 目录，运行：

   powershell -ExecutionPolicy Bypass -File .\install.ps1

   脚本会静默运行 virtio-win-guest-tools.exe，安装：
   - QEMU guest agent（服务名 QEMU-GA）
   - Spice Agent（服务名 spice-vdagent）
   - virtio 串口等驱动

3. 安装完成后重启一次客户机。回到管理器刷新，IP 应显示为客户机代理上报；
   在 VNC 控制台里复制文字，到 Windows 里粘贴试试剪贴板。

如果只想装两个代理、不装驱动：

   powershell -ExecutionPolicy Bypass -File .\install.ps1 -AgentsOnly

这需要 windows\msi\ 目录里有 qemu-ga-x64.msi、spice-vdagent-x64.msi（或 x86 版本）。

注意事项：
- 必须是管理员 PowerShell，否则驱动装不上。
- 安装器来自 virtio-win 官方 0.1.302-1，内含 Spice Agent 0.10.0 和 QEMU guest agent。
- 这张盘不包含 Windows ARM64 的 qemu-guest-agent，ARM64 Windows 客户机暂不支持。
- 装完后如果服务没起来，先重启；仍不行就看 %TEMP%\qm-guest-tools-burn.log。
