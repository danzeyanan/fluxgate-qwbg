@echo off
setlocal EnableDelayedExpansion
chcp 65001 >nul
cd /d "%~dp0"

set "DATA_DIR=%~dp0data"
if not "%FG_DATA_DIR%"=="" set "DATA_DIR=%FG_DATA_DIR%"
if not exist "%DATA_DIR%" mkdir "%DATA_DIR%"

set "BIN_PATH="
if exist "%~dp0fluxgate.exe" set "BIN_PATH=%~dp0fluxgate.exe"
if "%BIN_PATH%"=="" if exist "%~dp0fluxgate-windows-amd64.exe" set "BIN_PATH=%~dp0fluxgate-windows-amd64.exe"

if "%BIN_PATH%"=="" (
  where go >nul 2>&1
  if errorlevel 1 (
    echo [FluxGate] 未找到 fluxgate.exe，且当前系统未安装 Go。
    echo [FluxGate] 请安装 Go (https://go.dev/dl/^) 或从 GitHub Releases 下载 fluxgate-windows-amd64.exe 放到本目录。
    pause
    exit /b 1
  )
  echo [FluxGate] 正在编译 fluxgate.exe ...
  set "CGO_ENABLED=0"
  go build -trimpath -ldflags="-s -w" -o "%~dp0fluxgate.exe" ./cmd/fluxgate
  if errorlevel 1 (
    echo [FluxGate] 编译失败，请检查 Go 环境与网络连接。
    pause
    exit /b 1
  )
  set "BIN_PATH=%~dp0fluxgate.exe"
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

echo [FluxGate] 正在启动本地网关并自动打开控制台...
"%BIN_PATH%" serve --data "%DATA_DIR%" --open %*
set "EXIT_CODE=%ERRORLEVEL%"
if not "%EXIT_CODE%"=="0" (
  echo.
  echo [FluxGate] 进程退出，错误码: %EXIT_CODE%
  pause
)
exit /b %EXIT_CODE%
