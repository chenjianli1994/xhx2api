@echo off
setlocal
powershell.exe -NoLogo -NoProfile -ExecutionPolicy Bypass -File "%~dp0tools\sync-magpie-raccoon-auth.ps1" %*
set "RC=%ERRORLEVEL%"
echo.
if "%RC%"=="0" (
    echo [OK] xhx2api credentials have been synced to Magpie.
) else if "%RC%"=="2" (
    echo [PARTIAL] Some files were skipped. See the yellow warnings above.
) else (
    echo [FAILED] Exit code %RC%. See the error above.
)
echo.
pause
exit /b %RC%
