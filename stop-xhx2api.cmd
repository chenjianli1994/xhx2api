@echo off
setlocal EnableDelayedExpansion
cd /d "%~dp0"
set "XHX_EXE=%CD%\xhx2api.exe"
set "XHX_PID_FILE=%CD%\xhx2api.pid"

if not exist "%XHX_PID_FILE%" (
  echo No pid file. xhx2api not running?
  exit /b 0
)
set /p XHX_PID=<"%XHX_PID_FILE%"
echo Target PID=%XHX_PID%
powershell -NoProfile -Command "$id=[int]$env:XHX_PID; $p=Get-Process -Id $id -ErrorAction SilentlyContinue; if(-not $p){ Write-Output 'process gone'; exit 0 }; if([IO.Path]::GetFullPath($p.Path) -ne [IO.Path]::GetFullPath($env:XHX_EXE)){ Write-Output ('REFUSE: pid '+$id+' is '+$p.Path); exit 2 }; Stop-Process -Id $id -Force; Write-Output ('stopped '+$id)"
if errorlevel 2 exit /b 2
del /q "%XHX_PID_FILE%" >nul 2>&1
echo done.
endlocal
