@echo off
chcp 65001 >nul
setlocal EnableExtensions
cd /d "%~dp0"

REM One-click launcher: stop any running instance, start it, then open the panel.
REM All logic and Chinese output live in restart-xhx2api.ps1 (UTF-8 with BOM).

set "PS1=%~dp0restart-xhx2api.ps1"
if not exist "%PS1%" (
  echo Missing restart-xhx2api.ps1
  pause
  exit /b 1
)

powershell.exe -NoProfile -ExecutionPolicy Bypass -File "%PS1%" %*
set "RC=%ERRORLEVEL%"

if not "%RC%"=="0" (
  echo.
  echo [x] Failed with exit code %RC%. Press any key to close.
  pause >nul
)
endlocal & exit /b %RC%