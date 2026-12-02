#!/usr/bin/env bash
set -euo pipefail

SCRIPT_DIR="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
cd "$SCRIPT_DIR"

BIN_PATH="$SCRIPT_DIR/fluxgate"
DATA_DIR="${FG_DATA_DIR:-$SCRIPT_DIR/data}"
PID_FILE="$DATA_DIR/fluxgate.pid"
LOG_FILE="$DATA_DIR/fluxgate.log"
PORT_NUM="${PORT:-4022}"
HOST_ADDR="${HOST:-127.0.0.1}"

print_help() {
  cat <<'EOF'
FluxGate 一键启动脚本

用法:
  ./start.sh                自动检查/构建二进制与 WASM 并前台启动网关
  ./start.sh --open         启动后自动在浏览器打开免密控制台引导页
  ./start.sh --bg           后台常驻启动网关（日志写入 data/fluxgate.log）
  ./start.sh --stop         停止后台运行中的网关
  ./start.sh --status       查看网关运行状态与健康检查
  ./start.sh --login        终端扫码授权千问办公账号
  ./start.sh --claude [...] 自动注入环境变量并启动 Claude Code
  ./start.sh --doctor       环境自检（WASM / 账号 / 令牌 / 端口）
  ./start.sh --build        强制重新编译静态二进制 ./fluxgate
EOF
}

REPO_SLUG="danzeyanan/fluxgate-qwbg"

detect_platform() {
  local os arch
  case "$(uname -s)" in
    Linux)  os="linux" ;;
    Darwin) os="darwin" ;;
    *)      return 1 ;;
  esac
  case "$(uname -m)" in
    x86_64|amd64)  arch="amd64" ;;
    arm64|aarch64) arch="arm64" ;;
    *)             return 1 ;;
  esac
  echo "${os}-${arch}"
}

download_release_binary() {
  local plat url tmpbin
  if ! plat="$(detect_platform)"; then
    return 1
  fi
  url="https://github.com/${REPO_SLUG}/releases/latest/download/fluxgate-${plat}"
  tmpbin="${BIN_PATH}.tmp"
  echo "[start.sh] 未检测到 Go，尝试下载预编译版本 (${plat}) ..."
  if command -v curl >/dev/null 2>&1; then
    if curl -fsSL "$url" -o "$tmpbin"; then
      mv -f "$tmpbin" "$BIN_PATH"
      chmod +x "$BIN_PATH"
      return 0
    fi
  elif command -v wget >/dev/null 2>&1; then
    if wget -qO "$tmpbin" "$url"; then
      mv -f "$tmpbin" "$BIN_PATH"
      chmod +x "$BIN_PATH"
      return 0
    fi
  fi
  rm -f "$tmpbin"
  return 1
}

ensure_binary() {
  local force="${1:-0}"
  if [[ "$force" == "1" || ! -x "$BIN_PATH" ]]; then
    if command -v go >/dev/null 2>&1; then
      echo "[start.sh] 正在编译静态二进制 ./fluxgate ..."
      CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o "$BIN_PATH" ./cmd/fluxgate
      return 0
    fi
    if [[ "$force" != "1" ]] && download_release_binary; then
      echo "[start.sh] 已下载预编译二进制到 ./fluxgate"
      return 0
    fi
    echo "[start.sh] 未找到 ./fluxgate 且自动下载/编译不可用。" >&2
    echo "[start.sh] 请安装 Go，或从 https://github.com/${REPO_SLUG}/releases 手动下载对应安装包。" >&2
    exit 1
  fi
}

ensure_wasm() {
  mkdir -p "$DATA_DIR"
  chmod 700 "$DATA_DIR" 2>/dev/null || true

  local target="$DATA_DIR/qoder_auth_wasm_bg.wasm"
  if [[ -n "${FG_WASM_PATH:-}" && -f "${FG_WASM_PATH}" ]] || [[ -n "${QWENWORK_WASM_PATH:-}" && -f "${QWENWORK_WASM_PATH:-}" ]] || [[ -f "$target" ]] || [[ -f "$SCRIPT_DIR/qoder_auth_wasm_bg.wasm" ]]; then
    return 0
  fi

  local sys_candidates=(
    "/opt/apps/QwenWorkCN/resources/qoder-auth-wasm/qoder_auth_wasm_bg.wasm"
    "/opt/QwenWorkCN/resources/qoder-auth-wasm/qoder_auth_wasm_bg.wasm"
    "/opt/qwenworkcn/resources/qoder-auth-wasm/qoder_auth_wasm_bg.wasm"
    "/opt/QwenWork/resources/qoder-auth-wasm/qoder_auth_wasm_bg.wasm"
    "${HOME:-}/.local/share/qwenworkcn/resources/qoder-auth-wasm/qoder_auth_wasm_bg.wasm"
    "${HOME:-}/.config/fluxgate/qoder_auth_wasm_bg.wasm"
  )
  for c in "${sys_candidates[@]}"; do
    if [[ -n "$c" && -f "$c" ]]; then
      cp -f "$c" "$target"
      echo "[start.sh] 已从本机客户端自动同步签名组件到 $target"
      return 0
    fi
  done

  local wasm_url="https://github.com/${REPO_SLUG}/releases/latest/download/qoder_auth_wasm_bg.wasm"
  if command -v curl >/dev/null 2>&1; then
    echo "[start.sh] 正在从 Release 下载签名组件 qoder_auth_wasm_bg.wasm ..."
    if curl -fsSL "$wasm_url" -o "${target}.tmp" && [[ -s "${target}.tmp" ]]; then
      mv -f "${target}.tmp" "$target"
      echo "[start.sh] 已下载签名组件到 $target"
      return 0
    fi
    rm -f "${target}.tmp"
  elif command -v wget >/dev/null 2>&1; then
    echo "[start.sh] 正在从 Release 下载签名组件 qoder_auth_wasm_bg.wasm ..."
    if wget -qO "${target}.tmp" "$wasm_url" && [[ -s "${target}.tmp" ]]; then
      mv -f "${target}.tmp" "$target"
      echo "[start.sh] 已下载签名组件到 $target"
      return 0
    fi
    rm -f "${target}.tmp"
  fi

  if [[ -t 0 ]] && command -v curl >/dev/null 2>&1 && command -v dpkg-deb >/dev/null 2>&1; then
    echo "[start.sh] 未检测到签名组件 $target"
    read -r -p "是否自动从官方 Linux 安装包下载并提取 qoder_auth_wasm_bg.wasm？[Y/n] " ans
    if [[ -z "$ans" || "$ans" =~ ^[Yy]$ ]]; then
      local tmpdir
      tmpdir="$(mktemp -d)"
      trap 'rm -rf "$tmpdir"' RETURN
      echo "[start.sh] 正在下载最新官方安装包提取 WASM ..."
      if curl -fsSL "https://assets.qwenwork.cn/release/latest/qwenworkcn-linux-amd64.deb" -o "$tmpdir/qw.deb" \
        && dpkg-deb -x "$tmpdir/qw.deb" "$tmpdir/unpack" \
        && [[ -f "$tmpdir/unpack/opt/apps/QwenWorkCN/resources/qoder-auth-wasm/qoder_auth_wasm_bg.wasm" ]]; then
        cp -f "$tmpdir/unpack/opt/apps/QwenWorkCN/resources/qoder-auth-wasm/qoder_auth_wasm_bg.wasm" "$target"
        echo "[start.sh] 已提取签名组件到 $target"
        return 0
      fi
      echo "[start.sh] 自动提取失败，服务仍可启动，请手动将 qoder_auth_wasm_bg.wasm 放入 $DATA_DIR/" >&2
    fi
  else
    echo "[start.sh] 提示: 未找到 qoder_auth_wasm_bg.wasm，请将其放入 $DATA_DIR/ 后生效。"
  fi
}

is_running() {
  if [[ -f "$PID_FILE" ]]; then
    local pid
    pid="$(cat "$PID_FILE" 2>/dev/null || true)"
    if [[ -n "$pid" ]] && kill -0 "$pid" 2>/dev/null; then
      echo "$pid"
      return 0
    fi
  fi
  return 1
}

stop_bg() {
  if pid="$(is_running)"; then
    echo "[start.sh] 正在停止后台 FluxGate (PID=$pid) ..."
    kill "$pid" 2>/dev/null || true
    for _ in $(seq 1 20); do
      if ! kill -0 "$pid" 2>/dev/null; then
        rm -f "$PID_FILE"
        echo "[start.sh] 已停止"
        return 0
      fi
      sleep 0.25
    done
    kill -9 "$pid" 2>/dev/null || true
    rm -f "$PID_FILE"
    echo "[start.sh] 已强制停止"
  else
    rm -f "$PID_FILE"
    echo "[start.sh] 当前没有通过 start.sh 启动的后台进程"
  fi
}

status_bg() {
  local health_url="http://${HOST_ADDR}:${PORT_NUM}/health"
  if pid="$(is_running)"; then
    echo "[start.sh] 后台进程运行中 (PID=$pid, 日志: $LOG_FILE)"
  else
    echo "[start.sh] 未发现后台 PID 记录 ($PID_FILE)"
  fi
  if command -v curl >/dev/null 2>&1; then
    local resp
    if resp="$(curl -fsS --max-time 1.5 "$health_url" 2>/dev/null)"; then
      echo "[start.sh] 健康检查通过 ($health_url): $resp"
      return 0
    fi
  fi
  echo "[start.sh] 网关当前未监听 $health_url"
  return 1
}

start_bg() {
  if pid="$(is_running)"; then
    echo "[start.sh] FluxGate 已在后台运行 (PID=$pid)，控制台: http://${HOST_ADDR}:${PORT_NUM}/admin"
    return 0
  fi
  mkdir -p "$DATA_DIR"
  : > "$LOG_FILE"
  nohup "$BIN_PATH" serve --data "$DATA_DIR" "$@" >>"$LOG_FILE" 2>&1 &
  local pid=$!
  echo "$pid" > "$PID_FILE"

  local health_url="http://${HOST_ADDR}:${PORT_NUM}/health"
  for _ in $(seq 1 25); do
    if ! kill -0 "$pid" 2>/dev/null; then
      echo "[start.sh] 后台启动失败，最近日志：" >&2
      tail -n 20 "$LOG_FILE" >&2 || true
      rm -f "$PID_FILE"
      exit 1
    fi
    if command -v curl >/dev/null 2>&1 && curl -fsS --max-time 1 "$health_url" >/dev/null 2>&1; then
      break
    fi
    sleep 0.2
  done

  echo "[start.sh] FluxGate 已后台启动 (PID=$pid)"
  echo "[start.sh] 日志文件: $LOG_FILE"
  grep -E 'listening|console|一次性免密|首次启动|wasm AOT|尚未绑定' "$LOG_FILE" || true
}

MODE="fg"
EXTRA_ARGS=()

if [[ $# -gt 0 ]]; then
  case "$1" in
    -h|--help|help)
      print_help
      exit 0
      ;;
    --build)
      ensure_binary 1
      exit 0
      ;;
    --stop|stop)
      stop_bg
      exit 0
      ;;
    --status|status)
      status_bg
      exit $?
      ;;
    --bg|bg)
      MODE="bg"
      shift
      EXTRA_ARGS=("$@")
      ;;
    --login|login)
      MODE="login"
      shift
      EXTRA_ARGS=("$@")
      ;;
    --doctor|doctor)
      MODE="doctor"
      shift
      EXTRA_ARGS=("$@")
      ;;
    --claude|claude)
      MODE="claude"
      shift
      EXTRA_ARGS=("$@")
      ;;
    *)
      EXTRA_ARGS=("$@")
      ;;
  esac
fi

ensure_binary 0
ensure_wasm

case "$MODE" in
  bg)
    start_bg "${EXTRA_ARGS[@]}"
    ;;
  login)
    exec "$BIN_PATH" login --data "$DATA_DIR" --open "${EXTRA_ARGS[@]}"
    ;;
  doctor)
    exec "$BIN_PATH" doctor --data "$DATA_DIR" "${EXTRA_ARGS[@]}"
    ;;
  claude)
    exec "$BIN_PATH" claude "${EXTRA_ARGS[@]}"
    ;;
  fg)
    exec "$BIN_PATH" serve --data "$DATA_DIR" "${EXTRA_ARGS[@]}"
    ;;
esac
