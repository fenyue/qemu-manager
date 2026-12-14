#requires -version 3.0
[CmdletBinding()]
param(
    [switch]$AgentsOnly,
    [switch]$NoRestart
)

$ErrorActionPreference = 'Stop'
$scriptDir = Split-Path -Parent $MyInvocation.MyCommand.Path
$log = Join-Path $env:TEMP 'qm-guest-tools-install.log'
$burnLog = Join-Path $env:TEMP 'qm-guest-tools-burn.log'

function Write-Step([string]$message) {
    Write-Host "==> $message"
    try {
        Add-Content -Path $log -Value ("[{0}] {1}" -f (Get-Date -Format 's'), $message) -Encoding UTF8
    } catch {
        # 日志写不进去不影响安装
    }
}

function Fail([string]$message) {
    Write-Host "错误：$message" -ForegroundColor Red
    try {
        Add-Content -Path $log -Value ("[{0}] 错误：{1}" -f (Get-Date -Format 's'), $message) -Encoding UTF8
    } catch {
    }
    exit 1
}

$principal = New-Object Security.Principal.WindowsPrincipal([Security.Principal.WindowsIdentity]::GetCurrent())
if (-not $principal.IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)) {
    Fail '请用“以管理员身份运行”的 PowerShell 执行本脚本。'
}

if ($env:PROCESSOR_ARCHITECTURE -eq 'ARM64') {
    Fail '官方 virtio-win 安装器不包含 Windows ARM64 的 qemu-guest-agent，本工具盘暂不支持 ARM64 Windows 客户机。'
}

Write-Step '开始安装 QEMU 客户机工具'

if ($AgentsOnly) {
    if ([Environment]::Is64BitOperatingSystem) {
        $arch = 'x64'
    } else {
        $arch = 'x86'
    }
    $msiDir = Join-Path $scriptDir 'msi'
    $qga = Join-Path $msiDir "qemu-ga-$arch.msi"
    $spice = Join-Path $msiDir "spice-vdagent-$arch.msi"
    if (-not (Test-Path $qga) -or -not (Test-Path $spice)) {
        Fail "找不到 $msiDir 里的 MSI；请去掉 -AgentsOnly，用默认的 virtio-win-guest-tools.exe 安装。"
    }
    foreach ($msi in @($qga, $spice)) {
        Write-Step "安装 $(Split-Path -Leaf $msi)"
        $msiLog = Join-Path $env:TEMP ((Split-Path -Leaf $msi) + '.log')
        $arguments = @('/i', "`"$msi`"", '/qn', '/norestart', '/l*v', "`"$msiLog`"")
        $process = Start-Process -FilePath 'msiexec.exe' -ArgumentList $arguments -Wait -PassThru
        if ($process.ExitCode -ne 0 -and $process.ExitCode -ne 3010) {
            Fail "MSI 安装失败，退出码 $($process.ExitCode)，日志：$msiLog"
        }
    }
} else {
    $installer = Get-ChildItem -Path $scriptDir -Filter 'virtio-win-guest-tools*.exe' | Select-Object -First 1
    if (-not $installer) {
        Fail '找不到 virtio-win-guest-tools*.exe；工具盘不完整。'
    }
    Write-Step "运行 $($installer.Name)（静默，可能需要几分钟）"
    $arguments = @('/quiet', '/norestart', '/log', "`"$burnLog`"")
    $process = Start-Process -FilePath $installer.FullName -ArgumentList $arguments -Wait -PassThru
    if ($process.ExitCode -ne 0 -and $process.ExitCode -ne 3010) {
        Fail "安装器返回 $($process.ExitCode)，日志：$burnLog"
    }
}

foreach ($name in @('QEMU-GA', 'spice-vdagent')) {
    $service = Get-Service -Name $name -ErrorAction SilentlyContinue
    if ($service) {
        if ($service.Status -ne 'Running') {
            Start-Service -Name $name -ErrorAction SilentlyContinue
            $service = Get-Service -Name $name -ErrorAction SilentlyContinue
        }
        Write-Step "服务 $name：$($service.Status)"
    } else {
        Write-Host "提示：没有找到服务 $name；可能安装器没有包含该组件，或需要重启后再看。" -ForegroundColor Yellow
    }
}

Write-Step '安装完成'
Write-Host '建议重启客户机，让 virtio 驱动和两个代理完全生效。'
if (-not $NoRestart) {
    Write-Host '本脚本不会自动重启；请手动重启客户机。'
}
