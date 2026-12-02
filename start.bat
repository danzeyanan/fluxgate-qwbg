@echo off
setlocal EnableDelayedExpansion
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
if "%BIN_PATH%"=="" if exist "%~dp0fluxgate-windows-%WIN_ARCH%.exe" set "BIN_PATH=%~dp0fluxgate-windows-%WIN_ARCH%.exe"
if "%BIN_PATH%"=="" if exist "%~dp0fluxgate-windows-amd64.exe" set "BIN_PATH=%~dp0fluxgate-windows-amd64.exe"

if "%BIN_PATH%"=="" (
  where go >nul 2>&1
  if not errorlevel 1 (
    echo [FluxGate] 正在编译 fluxgate.exe ...
    set "CGO_ENABLED=0"
    go build -trimpath -ldflags="-s -w" -o "%~dp0fluxgate.exe" ./cmd/fluxgate
    if not errorlevel 1 set "BIN_PATH=%~dp0fluxgate.exe"
  )
)

if "%BIN_PATH%"=="" (
  set "DL_URL=https://github.com/%REPO_SLUG%/releases/latest/download/fluxgate-windows-%WIN_ARCH%.exe"
  echo [FluxGate] 未检测到 Go，正在自动下载预编译版本 ^(windows-%WIN_ARCH%^)...
  where curl.exe >nul 2>&1
  if not errorlevel 1 (
    curl.exe -fsSL -o "%~dp0fluxgate.exe.tmp" "!DL_URL!"
    if not errorlevel 1 (
      move /y "%~dp0fluxgate.exe.tmp" "%~dp0fluxgate.exe" >nul
      set "BIN_PATH=%~dp0fluxgate.exe"
    ) else (
      if exist "%~dp0fluxgate.exe.tmp" del /f /q "%~dp0fluxgate.exe.tmp" >nul
    )
  )
  if "%BIN_PATH%"=="" (
    powershell -NoProfile -Command "try { Invoke-WebRequest -UseBasicParsing -Uri '!DL_URL!' -OutFile '%~dp0fluxgate.exe.tmp'; exit 0 } catch { exit 1 }" >nul 2>&1
    if not errorlevel 1 (
      move /y "%~dp0fluxgate.exe.tmp" "%~dp0fluxgate.exe" >nul
      set "BIN_PATH=%~dp0fluxgate.exe"
    ) else (
      if exist "%~dp0fluxgate.exe.tmp" del /f /q "%~dp0fluxgate.exe.tmp" >nul
    )
  )
)

if "%BIN_PATH%"=="" (
  echo [FluxGate] 未找到 fluxgate.exe，且自动下载预编译版失败。
  echo [FluxGate] 请前往 https://github.com/%REPO_SLUG%/releases 下载 fluxgate-windows-%WIN_ARCH%.zip 解压使用，或先安装 Go。
  pause
  exit /b 1
)

set "WASM_TARGET=%DATA_DIR%\qoder_auth_wasm_bg.wasm"
if not exist "%WASM_TARGET%" if not exist "%~dp0qoder_auth_wasm_bg.wasm" (
  for %%R in ("%LOCALAPPDATA%\Programs\QwenWorkCN" "%LOCALAPPDATA%\QwenWorkCN" "%LOCALAPPDATA%\Programs\QwenWork" "%LOCALAPPDATA%\QwenWork" "%ProgramFiles%\QwenWorkCN" "%ProgramFiles%\QwenWork") do (
    if not exist "%WASM_TARGET%" if exist "%%~R\resources\qoder-auth-wasm\qoder_auth_wasm_bg.wasm" (
      copy /y "%%~R\resources\qoder-auth-wasm\qoder_auth_wasm_bg.wasm" "%WASM_TARGET%" >nul
      echo [FluxGate] 已从本机客户端自动复制签名组件到 %WASM_TARGET%
    )
  )
)

if not exist "%WASM_TARGET%" if not exist "%~dp0qoder_auth_wasm_bg.wasm" (
  set "WASM_URL=https://github.com/%REPO_SLUG%/releases/latest/download/qoder_auth_wasm_bg.wasm"
  echo [FluxGate] 未检测到签名组件，正在自动下载 qoder_auth_wasm_bg.wasm ...
  where curl.exe >nul 2>&1
  if not errorlevel 1 (
    curl.exe -fsSL -o "%WASM_TARGET%.tmp" "!WASM_URL!"
    if not errorlevel 1 (
      move /y "%WASM_TARGET%.tmp" "%WASM_TARGET%" >nul
      echo [FluxGate] 已自动下载签名组件到 %WASM_TARGET%
    ) else (
      if exist "%WASM_TARGET%.tmp" del /f /q "%WASM_TARGET%.tmp" >nul
    )
  )
  if not exist "%WASM_TARGET%" (
    powershell -NoProfile -Command "try { Invoke-WebRequest -UseBasicParsing -Uri '!WASM_URL!' -OutFile '%WASM_TARGET%.tmp'; exit 0 } catch { exit 1 }" >nul 2>&1
    if not errorlevel 1 (
      move /y "%WASM_TARGET%.tmp" "%WASM_TARGET%" >nul
      echo [FluxGate] 已自动下载签名组件到 %WASM_TARGET%
    ) else (
      if exist "%WASM_TARGET%.tmp" del /f /q "%WASM_TARGET%.tmp" >nul
    )
  )
)

echo [FluxGate] 正在启动本地网关并自动打开控制台...
"%BIN_PATH%" serve --data "%DATA_DIR%" --open %*
set "EXIT_CODE=%ERRORLEVEL%"
if not "%EXIT_CODE%"=="0" (
  echo.
  echo [FluxGate] 进程退出，错误码: %EXIT_CODE%
  pause
)
exit /b %EXIT_CODE%
