# qm_vm_probe.ps1 —— qemu-manager 远程 VMware 清单探针（由 Mac 端经 SSH 调用）。
# 输出：全部虚拟机清单 JSON 数组（displayName/guestOS/memMB/cpus/vmxPath/
# running/vncEnabled/vncPort/diskCount/totalMB/diskUsedBytes/diskTotalBytes）。
# 运行态判定用 vmrun list 精确路径比对。不用 lck 目录：VMware 崩溃会残留
# .lck 目录造成恒久误报（实测 kylin2019/404 两台残留）。
[Console]::OutputEncoding = [Text.Encoding]::UTF8
$ErrorActionPreference = "Continue"

# 运行集合：vmrun list 一次拿全（大小写规整后精确匹配）。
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
$runningSet = @{}
$vmrun = Find-Vmrun
if ($vmrun) {
    foreach ($line in (& $vmrun list 2>$null)) {
        if ($line -like "*.vmx") { $runningSet[$line.Trim().ToLowerInvariant()] = $true }
    }
}
function Test-VMRunning([string]$vmxPath) {
    return $runningSet.ContainsKey($vmxPath.ToLowerInvariant())
}

# vmx 文本解码：VMware Workstation 按系统 ANSI 代码页写 vmx（简体中文 Windows
# 即 GBK，实测含中文的 vmx 不是合法 UTF-8）。先按严格 UTF-8 解，失败回退 ANSI；
# 一律按 UTF-8 读会把中文 displayName/disk 路径变成替换符（列表名字乱码）。
# 逐行返回（去掉行尾回车）。
$strictUtf8 = New-Object Text.UTF8Encoding($false, $true)
function Read-VMXText([string]$path) {
    $bytes = [IO.File]::ReadAllBytes($path)
    $text = $null
    try { $text = $strictUtf8.GetString($bytes) }
    catch [System.Text.DecoderFallbackException] { $text = [Text.Encoding]::Default.GetString($bytes) }
    foreach ($line in ($text -split "`n")) { $line.TrimEnd("`r") }
}

# 扫描根：E:\vmware 与 F:\vmware（已实测覆盖全部虚拟机目录）。
$roots = @("E:\vmware", "F:\vmware") | Where-Object { Test-Path -LiteralPath $_ }
$vmxFiles = @()
foreach ($r in $roots) {
    $vmxFiles += @(Get-ChildItem -Path $r -Filter *.vmx -Recurse -Depth 4 -ErrorAction SilentlyContinue)
}
# -Filter *.vmx 会经 8.3 短名误命中 .vmxf，按扩展名二次过滤。
$vmxFiles = @($vmxFiles | Where-Object { $_.Extension -eq ".vmx" })

$seen = @{}
$vms = New-Object System.Collections.Generic.List[object]
foreach ($f in $vmxFiles) {
    $vmx = $f.FullName
    $key = $vmx.ToLowerInvariant()
    if ($seen.ContainsKey($key)) { continue }
    $seen[$key] = $true
    if (-not (Test-Path -LiteralPath $vmx)) { continue }

    # vmx 键名含冒号（如 scsi0:0.filename），正则字符类必须包含冒号。
    $kv = @{}
    Read-VMXText $vmx | ForEach-Object {
        if ($_ -match '^\s*([A-Za-z0-9_.:]+)\s*=\s*"?(.*?)"?\s*$') { $kv[$Matches[1].ToLower()] = $Matches[2] }
    }

    # 磁盘：所有 <controller>:<n>.filename 且指向 .vmdk 的键。
    $diskFiles = @()
    foreach ($k in $kv.Keys) {
        if ($k -match ':\d+\.filename$' -and $kv[$k] -match '\.vmdk$') {
            $p = $kv[$k]
            if (-not [IO.Path]::IsPathRooted($p)) { $p = Join-Path $f.DirectoryName $p }
            $diskFiles += $p
        }
    }
    $totalMB = 0
    foreach ($p in $diskFiles) {
        if (Test-Path -LiteralPath $p) {
            $totalMB += [math]::Round((Get-Item -LiteralPath $p).Length / 1MB)
        }
    }

    # 磁盘已用：按 vmx 引用 vmdk 的主干前缀过滤同目录文件。快照增量
    # （xxx-000001.vmdk）与分片（xxx-s001..s016.vmdk）都在同目录且同前缀；
    # 只按目录累加会误计同目录其它虚拟机，故去掉 -sNNN / -NNNNNN 后缀得到
    # 主干前缀，只累加 <前缀>.vmdk 与 <前缀>-*.vmdk；每个文件只计一次。
    $diskUsedBytes = 0L
    $diskPrefixes = @{}
    foreach ($p in $diskFiles) {
        $dir = [IO.Path]::GetDirectoryName($p)
        if (-not $dir) { continue }
        $base = [IO.Path]::GetFileNameWithoutExtension($p)
        $prefix = $base -replace '-s\d{3}$', '' -replace '-\d{6}$', ''
        if (-not $prefix) { continue }
        $key = $dir.ToLowerInvariant() + '|' + $prefix.ToLowerInvariant()
        if (-not $diskPrefixes.ContainsKey($key)) {
            $diskPrefixes[$key] = @{ Dir = $dir; Prefix = $prefix }
        }
    }
    $usedSeen = @{}
    foreach ($entry in $diskPrefixes.Values) {
        if (-not (Test-Path -LiteralPath $entry.Dir)) { continue }
        $prefix = $entry.Prefix
        foreach ($vf in @(Get-ChildItem -LiteralPath $entry.Dir -Filter *.vmdk -File -ErrorAction SilentlyContinue)) {
            # -Filter 会经 8.3 短名误命中，按扩展名二次过滤。
            if ($vf.Extension -ne ".vmdk") { continue }
            if ($vf.Name -ne ($prefix + ".vmdk") -and -not $vf.Name.StartsWith($prefix + "-", [StringComparison]::OrdinalIgnoreCase)) { continue }
            $fk = $vf.FullName.ToLowerInvariant()
            if ($usedSeen.ContainsKey($fk)) { continue }
            $usedSeen[$fk] = $true
            $diskUsedBytes += $vf.Length
        }
    }

    # 磁盘总容量：vmdk 描述符（前 2KB ASCII）里的 RW/RDONLY 行扇区数×512。
    # 按字节只读前 2048 字节并立即关闭，避免占用报错；解析不到记 0。
    $diskTotalBytes = 0L
    $totalSeen = @{}
    foreach ($p in $diskFiles) {
        $pk = $p.ToLowerInvariant()
        if ($totalSeen.ContainsKey($pk)) { continue }
        $totalSeen[$pk] = $true
        if (-not (Test-Path -LiteralPath $p)) { continue }
        $stream = $null
        try {
            $stream = [IO.File]::Open($p, [IO.FileMode]::Open, [IO.FileAccess]::Read, [IO.FileShare]::ReadWrite)
            $buf = New-Object byte[] 2048
            $read = $stream.Read($buf, 0, 2048)
            if ($read -gt 0) {
                $text = [Text.Encoding]::ASCII.GetString($buf, 0, $read)
                foreach ($m in [regex]::Matches($text, '(?m)^(RW|RDONLY)\s+(\d+)\s+')) {
                    $sectors = [int64]0
                    if ([int64]::TryParse($m.Groups[2].Value, [ref]$sectors)) {
                        $diskTotalBytes += $sectors * 512
                    }
                }
            }
        } catch {
            # 被占用/不可读：记 0，不让单台虚拟机拖垮整批探测。
        } finally {
            if ($stream) { $stream.Close() }
        }
    }

    $name = $f.BaseName
    if ($kv.ContainsKey("displayname") -and $kv["displayname"]) { $name = $kv["displayname"] }
    $guestOS = ""
    if ($kv.ContainsKey("guestos")) { $guestOS = $kv["guestos"] }
    $memMB = 0
    if ($kv.ContainsKey("memsize")) { [void][int]::TryParse($kv["memsize"], [ref]$memMB) }
    $cpus = 0
    if ($kv.ContainsKey("numvcpus")) { [void][int]::TryParse($kv["numvcpus"], [ref]$cpus) }
    $vncPort = 0
    if ($kv.ContainsKey("remotedisplay.vnc.port")) {
        [void][int]::TryParse($kv["remotedisplay.vnc.port"], [ref]$vncPort)
    }
    $vncEnabled = $false
    # -match 默认大小写不敏感，TRUE/true/True 均视为开启。
    if ($kv.ContainsKey("remotedisplay.vnc.enabled") -and $kv["remotedisplay.vnc.enabled"] -match '^\s*true\s*$') {
        $vncEnabled = $true
    }

    $vms.Add([pscustomobject]@{
        displayName = $name
        guestOS     = $guestOS
        memMB       = $memMB
        cpus        = $cpus
        vmxPath     = $vmx
        running     = (Test-VMRunning $vmx)
        vncEnabled  = $vncEnabled
        vncPort     = $vncPort
        diskCount      = $diskFiles.Count
        totalMB        = $totalMB
        diskUsedBytes  = $diskUsedBytes
        diskTotalBytes = $diskTotalBytes
    })
}
# -InputObject 强制按数组序列化：0 台时输出 []，1 台时不退化成对象。
# 注意必须先 ToArray()：PS5.1 的 -InputObject 对 List[object] 会抛「参数类型不匹配」。
ConvertTo-Json -InputObject @($vms.ToArray()) -Depth 5 -Compress
