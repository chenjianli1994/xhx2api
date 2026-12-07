@echo off
setlocal EnableDelayedExpansion
cd /d "%~dp0"

REM Idempotent launcher for xhx2api (Go single binary).
REM Called by watchdog-xhx2api.ps1 from the scheduled task, so the process tree
REM hangs off Task Scheduler and survives dsh restarts (dsh kills its own subtree).

if not exist "xhx2api.exe" (
  echo Missing xhx2api.exe. Build it with: go build -o xhx2api.exe ./cmd/server
  exit /b 1
)
if not exist "config.json" (
  echo Missing config.json. Copy config.example.json and set api_key first.
  exit /b 1
)

set "XHX_ROOT=%CD%"
set "XHX_EXE=%CD%\xhx2api.exe"
set "XHX_PID_FILE=%CD%\xhx2api.pid"

if exist "%XHX_PID_FILE%" (
  set /p XHX_PID=<"%XHX_PID_FILE%"
  powershell -NoProfile -Command "try { $p=Get-Process -Id ([int]$env:XHX_PID) -ErrorAction Stop; if ([IO.Path]::GetFullPath($p.Path) -eq [IO.Path]::GetFullPath($env:XHX_EXE)) { exit 0 } } catch {}; exit 1"
  if not errorlevel 1 (
    echo xhx2api is already running. PID=!XHX_PID!
    exit /b 0
  )
  del /q "%XHX_PID_FILE%" >nul 2>&1
)

if not exist "data" mkdir "data"

REM Rotate previous logs: Start-Process -RedirectStandardOutput truncates.
powershell -NoProfile -Command "$d=Join-Path $env:XHX_ROOT 'data'; $l=Join-Path $d 'logs'; New-Item -ItemType Directory -Force $l | Out-Null; foreach($n in 'server.out.log','server.err.log'){ $s=Join-Path $d $n; if(-not (Test-Path $s)){continue}; if((Get-Item $s).Length -eq 0){Remove-Item $s -Force;continue}; $b=[IO.Path]::GetFileNameWithoutExtension($n); $t=(Get-Item $s).LastWriteTime.ToString('yyyyMMdd-HHmmss'); $dest=Join-Path $l ($b+'.'+$t+'.log'); $k=1; while(Test-Path $dest){$dest=Join-Path $l ($b+'.'+$t+'-'+$k+'.log');$k++}; Move-Item $s $dest -Force -ErrorAction SilentlyContinue }; Get-ChildItem $l -Filter '*.log' -File -ErrorAction SilentlyContinue | Sort-Object LastWriteTime -Descending | Select-Object -Skip 30 | Remove-Item -Force -ErrorAction SilentlyContinue"
if errorlevel 1 echo WARN: log rotation failed, starting anyway.

powershell -NoProfile -Command "$p=Start-Process -FilePath $env:XHX_EXE -ArgumentList '-config','config.json' -WorkingDirectory $env:XHX_ROOT -WindowStyle Hidden -RedirectStandardOutput (Join-Path $env:XHX_ROOT 'data\server.out.log') -RedirectStandardError (Join-Path $env:XHX_ROOT 'data\server.err.log') -PassThru; [IO.File]::WriteAllText($env:XHX_PID_FILE, [string]$p.Id)"
if errorlevel 1 exit /b 1

set /p XHX_PID=<"%XHX_PID_FILE%"
echo xhx2api started. PID=%XHX_PID%
endlocal
