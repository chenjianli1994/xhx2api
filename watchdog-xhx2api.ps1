# xhx2api watchdog entry -- invoked every 5 minutes by scheduled task xhx2api-start.
# Call chain: Task Scheduler -> wscript.exe -> run-hidden.vbs -> this script -> start-xhx2api.cmd
# Parent is Task Scheduler, so the process tree does NOT hang under a dsh session
# (dsh runs `taskkill /PID <pid> /T /F` when a command ends, which would take the whole subtree).
#
# KEEP THIS FILE ASCII-ONLY. powershell.exe (5.1) reads a BOM-less file with the system
# ANSI codepage; non-ASCII bytes then corrupt line structure and variables end up $null.
$ErrorActionPreference = 'Stop'
$root = 'E:\codex_pro\chajian_hub\xhx2api'
Set-Location $root

$health = 'http://127.0.0.1:7867/healthz'
$log = Join-Path $root 'data\watchdog.log'

function Test-Alive {
    try {
        $r = Invoke-WebRequest $health -TimeoutSec 5 -UseBasicParsing
        return ($r.StatusCode -eq 200)
    } catch {
        return $false
    }
}

# Fast path: alive means do nothing at all.
if (Test-Alive) { return }

# Not alive: clear a stale pid file (pid exists but is not this directory's xhx2api.exe).
$pidFile = Join-Path $root 'xhx2api.pid'
if (Test-Path -LiteralPath $pidFile) {
    $old = (Get-Content -LiteralPath $pidFile -ErrorAction SilentlyContinue | Select-Object -First 1)
    $stale = $true
    if ($old -match '^\d+$') {
        $p = Get-Process -Id ([int]$old) -ErrorAction SilentlyContinue
        if ($p -and $p.Path -eq (Join-Path $root 'xhx2api.exe')) { $stale = $false }
    }
    if ($stale) { Remove-Item -LiteralPath $pidFile -Force -ErrorAction SilentlyContinue }
}

if (-not (Test-Path -LiteralPath (Join-Path $root 'data'))) {
    New-Item -ItemType Directory -Path (Join-Path $root 'data') | Out-Null
}

$stamp = (Get-Date -Format 'yyyy/MM/dd HH:mm:ss')
Add-Content -Path $log -Value ("{0} watchdog: healthz on 7867 failed, calling start-xhx2api.cmd" -f $stamp)

# Do not pipe cmd output: Start-Process inherits the pipe write handle and the caller
# blocks waiting for EOF when it does not drain fast enough.
& cmd.exe /c "`"$(Join-Path $root 'start-xhx2api.cmd')`""

Start-Sleep -Seconds 10
$ok = Test-Alive
$pidNow = ''
if (Test-Path -LiteralPath $pidFile) { $pidNow = (Get-Content -LiteralPath $pidFile -ErrorAction SilentlyContinue | Select-Object -First 1) }
Add-Content -Path $log -Value ("{0} watchdog: pid={1} healthz={2}" -f (Get-Date -Format 'yyyy/MM/dd HH:mm:ss'), $pidNow, $(if ($ok) { 'OK' } else { 'FAILED' }))
