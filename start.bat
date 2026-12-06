@echo off
setlocal EnableExtensions
chcp 65001 >nul
cd /d "%~dp0"

set "REPO_SLUG=danzeyanan/fluxgate-qwbg"
set "DATA_DIR=%~dp0data"
if not "%FG_DATA_DIR%"=="" set "DATA_DIR=%FG_DATA_DIR%"
if not exist "%DATA_DIR%" mkdir "%DATA_DIR%"

set "WIN_ARCH=amd64"
if /I "%PROCESSOR_ARCHITECTURE%"=="ARM64" set "WIN_ARCH=arm64"
if /I "%PROCESSOR_ARCHITEW6432%"=="ARM64" set "WIN_ARCH=arm64"

set "BIN_PATH="
if exist "%~dp0fluxgate.exe" set "BIN_PATH=%~dp0fluxgate.exe"
if not defined BIN_PATH if exist "%~dp0fluxgate-windows-%WIN_ARCH%.exe" set "BIN_PATH=%~dp0fluxgate-windows-%WIN_ARCH%.exe"
if not defined BIN_PATH if exist "%~dp0fluxgate-windows-amd64.exe" set "BIN_PATH=%~dp0fluxgate-windows-amd64.exe"
if defined BIN_PATH goto :check_wasm

where go >nul 2>&1
if errorlevel 1 goto :download_bin
echo [FluxGate] 正在编译 fluxgate.exe ...
set "CGO_ENABLED=0"
go build -trimpath -ldflags="-s -w" -o "%~dp0fluxgate.exe" ./cmd/fluxgate
if exist "%~dp0fluxgate.exe" set "BIN_PATH=%~dp0fluxgate.exe"
if defined BIN_PATH goto :check_wasm

:download_bin
set "FG_DL_URL=https://github.com/%REPO_SLUG%/releases/latest/download/fluxgate-windows-%WIN_ARCH%.exe"
set "FG_DL_OUT=%~dp0fluxgate.exe.tmp"
echo [FluxGate] 未检测到 Go，正在自动下载预编译版本 windows-%WIN_ARCH% ...

where curl.exe >nul 2>&1
if errorlevel 1 goto :download_bin_ps
curl.exe -fsSL -o "%FG_DL_OUT%" "%FG_DL_URL%"
if errorlevel 1 goto :download_bin_ps
move /y "%FG_DL_OUT%" "%~dp0fluxgate.exe" >nul
set "BIN_PATH=%~dp0fluxgate.exe"
goto :check_wasm

:download_bin_ps
if exist "%FG_DL_OUT%" del /f /q "%FG_DL_OUT%" >nul
powershell -NoProfile -Command "try { Invoke-WebRequest -UseBasicParsing -Uri $env:FG_DL_URL -OutFile $env:FG_DL_OUT; exit 0 } catch { exit 1 }" >nul 2>&1
if errorlevel 1 goto :bin_missing
move /y "%FG_DL_OUT%" "%~dp0fluxgate.exe" >nul
set "BIN_PATH=%~dp0fluxgate.exe"
goto :check_wasm

:bin_missing
if exist "%FG_DL_OUT%" del /f /q "%FG_DL_OUT%" >nul
echo [FluxGate] 未找到 fluxgate.exe，且自动下载预编译版失败。
echo [FluxGate] 请前往 https://github.com/%REPO_SLUG%/releases 下载 fluxgate-windows-%WIN_ARCH%.zip 解压使用，或先安装 Go。
pause
exit /b 1

:check_wasm
set "WASM_TARGET=%DATA_DIR%\qoder_auth_wasm_bg.wasm"
if exist "%WASM_TARGET%" goto :launch
if exist "%~dp0qoder_auth_wasm_bg.wasm" goto :launch

for %%R in ("%LOCALAPPDATA%\Programs\QwenWorkCN" "%LOCALAPPDATA%\QwenWorkCN" "%LOCALAPPDATA%\Programs\QwenWork" "%LOCALAPPDATA%\QwenWork" "%ProgramFiles%\QwenWorkCN" "%ProgramFiles%\QwenWork") do (
  if not exist "%WASM_TARGET%" if exist "%%~R\resources\qoder-auth-wasm\qoder_auth_wasm_bg.wasm" (
    copy /y "%%~R\resources\qoder-auth-wasm\qoder_auth_wasm_bg.wasm" "%WASM_TARGET%" >nul
    echo [FluxGate] 已从本机客户端自动复制签名组件到 %WASM_TARGET%
  )
)
if exist "%WASM_TARGET%" goto :launch

set "FG_WASM_URL=https://github.com/%REPO_SLUG%/releases/latest/download/qoder_auth_wasm_bg.wasm"
set "FG_WASM_OUT=%WASM_TARGET%.tmp"
echo [FluxGate] 未检测到签名组件，正在自动下载 qoder_auth_wasm_bg.wasm ...

where curl.exe >nul 2>&1
if errorlevel 1 goto :download_wasm_ps
curl.exe -fsSL -o "%FG_WASM_OUT%" "%FG_WASM_URL%"
if errorlevel 1 goto :download_wasm_ps
move /y "%FG_WASM_OUT%" "%WASM_TARGET%" >nul
echo [FluxGate] 已自动下载签名组件到 %WASM_TARGET%
goto :launch

:download_wasm_ps
if exist "%FG_WASM_OUT%" del /f /q "%FG_WASM_OUT%" >nul
powershell -NoProfile -Command "try { Invoke-WebRequest -UseBasicParsing -Uri $env:FG_WASM_URL -OutFile $env:FG_WASM_OUT; exit 0 } catch { exit 1 }" >nul 2>&1
if not errorlevel 1 (
  move /y "%FG_WASM_OUT%" "%WASM_TARGET%" >nul
  echo [FluxGate] 已自动下载签名组件到 %WASM_TARGET%
)
if exist "%FG_WASM_OUT%" del /f /q "%FG_WASM_OUT%" >nul

:launch
echo [FluxGate] 正在启动本地网关并自动打开控制台...
"%BIN_PATH%" serve --data "%DATA_DIR%" --open %*
set "EXIT_CODE=%ERRORLEVEL%"
if not "%EXIT_CODE%"=="0" (
  echo.
  echo [FluxGate] 进程退出，错误码: %EXIT_CODE%
  pause
)
exit /b %EXIT_CODE%
