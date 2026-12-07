#Requires -Version 5.1
<#
    xhx2api 一键重启并打开面板

    流程：
      1. 找到在跑的实例（pid 文件 + 端口两种线索，且必须核对可执行文件路径）
      2. 停掉它，等进程真的消失
      3. 重新拉起：双击场景直接起；从 dsh 会话里调用则转交计划任务（否则服务会被
         dsh 的 taskkill /T 连带收走）
      4. 轮询 /healthz 直到 200
      5. 用默认浏览器打开面板

    退出码：0 成功；1 启动或就绪失败；2 端口被别的程序占用。

    注意：本文件必须存成 UTF-8 with BOM。powershell.exe 5.1 在无 BOM 时按 ANSI
    读文件，中文会把行结构搞坏（2026-12-07 的 watchdog 就是这么死的）。
#>
[CmdletBinding()]
param(
    [switch]$NoBrowser,
    [int]$WaitSeconds = 40,
    [string]$TaskName = 'xhx2api-start'
)

$ErrorActionPreference = 'Stop'
$root = Split-Path -Parent $MyInvocation.MyCommand.Path
Set-Location $root

$exePath = Join-Path $root 'xhx2api.exe'
$pidFile = Join-Path $root 'xhx2api.pid'
$errLog  = Join-Path $root 'data\server.err.log'
$outLog  = Join-Path $root 'data\server.out.log'

function Write-Step([string]$msg) { Write-Host "==> $msg" -ForegroundColor Cyan }
function Write-Ok([string]$msg)   { Write-Host "  OK  $msg" -ForegroundColor Green }
function Write-Warn([string]$msg) { Write-Host "  !!  $msg" -ForegroundColor Yellow }

# 沿父链找 dsh 的 runner：命中就必须走计划任务
function Get-DshAncestor {
    $cur = $PID
    for ($i = 0; $i -lt 12; $i++) {
        $p = Get-CimInstance Win32_Process -Filter "ProcessId=$cur" -ErrorAction SilentlyContinue
        if (-not $p) { break }
        $parentId = [int]$p.ParentProcessId
        if ($parentId -le 0) { break }
        $pp = Get-CimInstance Win32_Process -Filter "ProcessId=$parentId" -ErrorAction SilentlyContinue
        if (-not $pp) { break }
        if ($pp.Name -ieq 'node.exe' -and $pp.CommandLine -match 'dsh[\\/].*(bin\.js|subprocess-local)') {
            return "PID $($pp.ProcessId)"
        }
        $cur = $parentId
    }
    return $null
}

# ---- 端口：从 config.json 的 listen 里取，取不到退回 7867 ----
$port = 7867
try {
    $cfgPath = Join-Path $root 'config.json'
    if (Test-Path $cfgPath) {
        $cfgText = Get-Content $cfgPath -Raw -Encoding UTF8
        $m = [regex]::Match($cfgText, '"listen"\s*:\s*"([^"]+)"')
        if ($m.Success -and $m.Groups[1].Value -match ':(\d+)\s*$') { $port = [int]$Matches[1] }
    }
} catch { }
$healthUrl = "http://127.0.0.1:$port/healthz"
$panelUrl  = "http://127.0.0.1:$port/panel/"

Write-Step "目标目录 $root"
Write-Step "监听端口 $port"

if (-not (Test-Path $exePath)) {
    Write-Warn "缺少 xhx2api.exe，先编译：go build -o xhx2api.exe ./cmd/server"
    exit 1
}

# ---- 1. 停止旧实例 ----
$candidates = New-Object System.Collections.Generic.List[int]

if (Test-Path $pidFile) {
    $raw = Get-Content $pidFile -Raw -ErrorAction SilentlyContinue
    if ($raw -and $raw.Trim() -match '^\d+$') { [void]$candidates.Add([int]$raw.Trim()) }
}

try {
    Get-NetTCPConnection -LocalPort $port -State Listen -ErrorAction SilentlyContinue |
        ForEach-Object { [void]$candidates.Add([int]$_.OwningProcess) }
} catch { }

$candidates = @($candidates | Where-Object { $_ -gt 0 } | Select-Object -Unique)
$stoppedAny = $false
$foreignOwner = $null

foreach ($procId in $candidates) {
    $p = Get-CimInstance Win32_Process -Filter "ProcessId=$procId" -ErrorAction SilentlyContinue
    if (-not $p) { continue }
    $pPath = $p.ExecutablePath
    if ($pPath -and ($pPath -ieq $exePath)) {
        Write-Step "停止旧进程 PID=$procId"
        Stop-Process -Id $procId -Force -ErrorAction SilentlyContinue
        $stoppedAny = $true
    } else {
        if ($candidates.Count -eq 1 -and $pPath) { $foreignOwner = $pPath }
        Write-Warn "跳过 PID=$procId：不是本目录的程序（$pPath）"
    }
}

if ($stoppedAny) {
    $deadline = (Get-Date).AddSeconds(10)
    while ((Get-Date) -lt $deadline) {
        $alive = @($candidates | Where-Object { Get-Process -Id $_ -ErrorAction SilentlyContinue })
        if ($alive.Count -eq 0) { break }
        Start-Sleep -Milliseconds 200
    }
    $stillAlive = @($candidates | Where-Object { Get-Process -Id $_ -ErrorAction SilentlyContinue })
    if ($stillAlive.Count -gt 0) {
        Write-Warn "进程 $($stillAlive -join ',') 在 10 秒内没有退出"
        exit 1
    }
    Write-Ok '旧进程已退出'
    if (Test-Path $pidFile) { Remove-Item $pidFile -Force -ErrorAction SilentlyContinue }
} else {
    Write-Step '没有发现运行中的实例，直接启动'
}

if ($foreignOwner) {
    Write-Warn "端口 $port 被别的程序占用：$foreignOwner"
    exit 2
}

# ---- 1.5 二进制落后于源码就先重建 ----
# 反例（2026-12-07）：config.json 已写入 official_shape，而 xhx2api.exe 还是改动
# 之前的构建，启动即报 unknown field "official_shape" 并退出，脚本只显示「未就绪」。
$goCmd = Get-Command go -ErrorAction SilentlyContinue
if ($goCmd) {
    $newestSrc = [datetime]::MinValue
    foreach ($dir in @('cmd', 'internal')) {
        $d = Join-Path $root $dir
        if (-not (Test-Path $d)) { continue }
        # 面板的 css/js/html 是 go:embed 进二进制的（internal/panel/panel.go），
        # 只比 *.go 会漏掉「改样式但二进制没变」——2026-12-07 配置页加留白就踩过。
        Get-ChildItem -Path $d -Recurse -File -ErrorAction SilentlyContinue |
            Where-Object { $_.Extension -in '.go', '.js', '.css', '.html' } |
            ForEach-Object { if ($_.LastWriteTime -gt $newestSrc) { $newestSrc = $_.LastWriteTime } }
    }
    $exeInfo = Get-Item $exePath -ErrorAction SilentlyContinue
    if ($exeInfo -and $newestSrc -gt $exeInfo.LastWriteTime) {
        Write-Warn "源码比 xhx2api.exe 新（exe $($exeInfo.LastWriteTime.ToString('HH:mm:ss')) < 源码 $($newestSrc.ToString('HH:mm:ss'))），先重建"
        Push-Location $root
        & $goCmd.Source build -o $exePath ./cmd/server
        $buildCode = $LASTEXITCODE
        Pop-Location
        if ($buildCode -ne 0) {
            Write-Warn "重建失败（退出码 $buildCode），继续用旧二进制"
        } else {
            Write-Ok '已重建 xhx2api.exe'
        }
    }
}
# ---- 2. 启动 ----
$dshAncestor = Get-DshAncestor

if ($dshAncestor) {
    Write-Warn "本次调用在 dsh 会话进程树内（$dshAncestor）"
    Write-Step "改由计划任务 $TaskName 拉起，避免服务随会话结束被 taskkill /T 收走"
    $task = Get-ScheduledTask -TaskName $TaskName -ErrorAction SilentlyContinue
    if (-not $task) {
        Write-Warn "计划任务 $TaskName 不存在，回退为直接启动（本次实例会挂在 dsh 进程树下）"
        $dshAncestor = $null
    } else {
        Start-ScheduledTask -TaskName $TaskName
        Write-Ok '已触发计划任务'
    }
}

if (-not $dshAncestor) {
    Write-Step '启动 xhx2api'
    $starter = Join-Path $root 'start-xhx2api.cmd'

    $launch = $null
    try {
        # No -Wait and no -RedirectStandard*: with them PowerShell waits for every
        # child that inherits the pipe, and xhx2api.exe (long-lived) keeps it open,
        # so the launcher hung at 'start' and never reached the health check. cmd's
        # /c quote rule also mangles "<batch>" > file, so no redirection here:
        # the readiness probe below reports the real outcome.
        $launch = Start-Process -FilePath 'cmd.exe' `
            -ArgumentList '/c', "`"$starter`"" `
            -WorkingDirectory $root -WindowStyle Hidden -PassThru -ErrorAction Stop
        $null = $launch.WaitForExit(60000)
        $launch.Refresh()
    } catch {
        Write-Warn "调用启动脚本失败：$($_.Exception.Message)"
        exit 1
    }

    if ($launch -and $launch.HasExited -and $launch.ExitCode -ne 0) {
        Write-Warn "start-xhx2api.cmd 退出码 $($launch.ExitCode)"
        exit 1
    }
}

# ---- 3. 等就绪 ----
Write-Step "等待服务就绪（最多 $WaitSeconds 秒）$healthUrl"
$ready = $false
$sw = [Diagnostics.Stopwatch]::StartNew()
while ($sw.Elapsed.TotalSeconds -lt $WaitSeconds) {
    try {
        $r = Invoke-WebRequest -Uri $healthUrl -UseBasicParsing -TimeoutSec 2
        if ($r.StatusCode -eq 200) { $ready = $true; break }
    } catch { }
    Start-Sleep -Milliseconds 400
}

if (-not $ready) {
    Write-Warn "服务在 $WaitSeconds 秒内没有就绪"
    foreach ($logPath in @($errLog, $outLog)) {
        if (Test-Path $logPath) {
            Write-Host "--- $logPath 尾部 ---" -ForegroundColor DarkGray
            Get-Content $logPath -Tail 20 -Encoding UTF8 | ForEach-Object { Write-Host "    $_" }
        }
    }
    $errRaw = ''
    if (Test-Path $errLog) { $errRaw = (Get-Content $errLog -Raw -Encoding UTF8) }
    if ($errRaw -match 'unknown field "([^"]+)"') {
        Write-Warn "配置里有该二进制不认识的键：$($Matches[1])。通常是配置文件已升级、xhx2api.exe 还是旧的——重建二进制，或先把该键从 config.json 删掉"
    }
    exit 1
}

$newPid = '?'
if (Test-Path $pidFile) {
    $rawPid = Get-Content $pidFile -Raw -ErrorAction SilentlyContinue
    if ($rawPid) { $newPid = $rawPid.Trim() }
}
Write-Ok "服务就绪 PID=$newPid 端口=$port 用时 $([math]::Round($sw.Elapsed.TotalSeconds,1))s"

# ---- 4. 打开面板 ----
# explorer.exe 把 URL 转交给已运行的资源管理器，新进程立刻退出，不会挂在调用方进程树里
if ($NoBrowser) {
    Write-Step "跳过打开浏览器（-NoBrowser），面板地址：$panelUrl"
} else {
    Write-Step "打开面板 $panelUrl"
    Start-Process -FilePath 'explorer.exe' -ArgumentList "`"$panelUrl`"" -ErrorAction SilentlyContinue | Out-Null
}

exit 0