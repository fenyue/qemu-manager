# qm_vm_op.ps1 —— qemu-manager 远程 VMware 操作脚本（由 Mac 端经 SSH 调用）。
# 参数：-Arg <base64(UTF8 JSON)>，JSON 形如 {"action":"start","vmx":"D:\\x\\a.vmx"}。
#       vmx 路径与动作只经 base64 进入，绝不拼进命令行（防注入）。
# action: start | stop-soft | stop-hard | reset-soft | probe-one。
# 输出：{ok, error, running}（probe-one 时含 running，按 lck 目录判定）。
param([string]$Arg = "")

[Console]::OutputEncoding = [Text.Encoding]::UTF8
$ErrorActionPreference = "Continue"

# 运行中判定：vmrun list 精确路径比对。不用 lck 目录：VMware 崩溃会残留
# .lck 目录造成恒久误报（实测两台残留）。
function Test-VMRunning([string]$vmrunExe, [string]$vmxPath) {
    foreach ($line in (& $vmrunExe list 2>$null)) {
        if ($line -like "*.vmx" -and $line.Trim().ToLowerInvariant() -eq $vmxPath.ToLowerInvariant()) {
            return $true
        }
    }
    return $false
}

function Find-Vmrun {
    $candidates = @(
        "C:\Program Files (x86)\VMware\VMware Workstation\vmrun.exe",
        "C:\Program Files\VMware\VMware Workstation\vmrun.exe"
    )
    foreach ($c in $candidates) {
        if (Test-Path -LiteralPath $c) { return $c }
    }
    $cmd = Get-Command vmrun -ErrorAction SilentlyContinue
    if ($cmd) { return $cmd.Source }
    return $null
}

$result = [ordered]@{ ok = $false; error = ""; running = $false }
try {
    if ([string]::IsNullOrWhiteSpace($Arg)) { throw "缺少 -Arg base64 参数" }
    $json = [Text.Encoding]::UTF8.GetString([Convert]::FromBase64String($Arg))
    $req = $json | ConvertFrom-Json
    $action = [string]$req.action
    $vmx = [string]$req.vmx
    if (-not $vmx) { throw "缺少 vmx 路径" }
    if (-not (Test-Path -LiteralPath $vmx)) { throw "vmx 文件不存在：$vmx" }

    if ($action -eq "probe-one") {
        $vmrun = Find-Vmrun
        if (-not $vmrun) { throw "未找到 vmrun.exe，请确认 VMware Workstation 已安装" }
        $result.ok = $true
        $result.running = Test-VMRunning $vmrun $vmx
    } else {
        $vmrun = Find-Vmrun
        if (-not $vmrun) { throw "未找到 vmrun.exe，请确认 VMware Workstation 已安装" }

        # start / reset 必须经 WMI 启动：SSH 直启的 vmrun 子进程留在 SSH 会话的
        # job object 里，通道断开时 VMX 会被级联杀掉（实测两台 VM 同模式复现；
        # WMI Win32_Process Create 由服务启动、完全脱离父作业）。启动后轮询
        # vmrun list 出现确认真正开机（WMI 异步，不能靠 vmrun 退出码）。
        if ($action -eq "start" -or $action -eq "reset-soft") {
            $sub = switch ($action) {
                "start"      { "start `"$vmx`" nogui" }
                "reset-soft" { "reset `"$vmx`" soft" }
            }
            $r = Invoke-CimMethod -ClassName Win32_Process -MethodName Create -Arguments @{ CommandLine = "`"$vmrun`" $sub" }
            if ($r.ReturnValue -ne 0) { throw "WMI 启动 vmrun 失败（返回码 $($r.ReturnValue)）" }
            if ($action -eq "reset-soft") {
                # reset 由运行中的 VMX 自行处理，vmrun 发出指令即可，不做长等。
                Start-Sleep -Seconds 3
                $result.ok = $true
            } else {
                $deadline = (Get-Date).AddSeconds(75)
                $started = $false
                while ((Get-Date) -lt $deadline) {
                    if (Test-VMRunning $vmrun $vmx) { $started = $true; break }
                    Start-Sleep -Seconds 3
                }
                if (-not $started) { throw "启动轮询超时（75 秒内未出现在 vmrun list），请到 Win 机器用 VMware 界面确认该虚拟机状态" }
                $result.ok = $true
            }
            ConvertTo-Json -InputObject ([pscustomobject]$result) -Compress
            return
        }

        # stop 为同步短操作，vmrun 发出停机指令即返回，保留直调。
        $out = switch ($action) {
            "stop-soft"  { & $vmrun stop $vmx soft 2>&1 }
            "stop-hard"  { & $vmrun stop $vmx hard 2>&1 }
            default      { throw "未知操作：$action" }
        }
        if ($LASTEXITCODE -ne 0) {
            $detail = ($out | ForEach-Object { $_.ToString() }) -join ' '
            throw "vmrun $action 失败（退出码 $LASTEXITCODE）：$detail"
        }
        $result.ok = $true
    }
} catch {
    $result.ok = $false
    $result.error = $_.Exception.Message
}
ConvertTo-Json -InputObject ([pscustomobject]$result) -Compress
