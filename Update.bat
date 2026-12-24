@echo off
rem Builds Quipped from the "source" folder, then starts it.
rem If the build fails, the copy you already have keeps running untouched.
setlocal
title Quipped update
cd /d "%~dp0"

set "GO=%USERPROFILE%\go-portable\go\bin\go.exe"
if not exist "%GO%" set "GO=%ProgramFiles%\Go\bin\go.exe"
if not exist "%GO%" (
  echo Go wasn't found. Install it from https://go.dev/dl/ and run this again.
  pause
  exit /b 1
)

echo Building...
cd source
"%GO%" build -trimpath -ldflags "-H windowsgui -s -w" -o "%~dp0Quipped.new.exe" .
if errorlevel 1 (
  echo.
  echo The build failed. Nothing was changed. The reason is above.
  pause
  exit /b 1
)

cd /d "%~dp0"
echo Starting Quipped...
rem ClipBack is what the app used to be called.
taskkill /IM Quipped.exe >nul 2>&1
taskkill /IM ClipBack.exe >nul 2>&1
ping -n 3 127.0.0.1 >nul
taskkill /F /IM Quipped.exe >nul 2>&1
taskkill /F /IM ClipBack.exe >nul 2>&1

set TRIES=0
:swap
move /y Quipped.new.exe Quipped.exe >nul 2>&1
if not exist Quipped.new.exe goto done
set /a TRIES+=1
if %TRIES% geq 10 (
  echo Quipped.exe is still in use. Quit it from the tray icon, then run this again.
  pause
  exit /b 1
)
ping -n 2 127.0.0.1 >nul
goto swap

:done
if exist ClipBack.exe del ClipBack.exe
start "" "%~dp0Quipped.exe"
