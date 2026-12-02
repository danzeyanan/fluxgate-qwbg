# FluxGate

把**千问办公（QwenWork）**账号变成标准的本地 AI 接口，直接拿来驱动 **Claude Code、Codex CLI、Pi CLI** 和各类常见客户端。

整个项目编译后只有一个约 10 MB 的独立程序（外加一个从官方客户端提取的签名文件），不用装 Node.js，不用配数据库，自带中文网页控制台。

---

## 最快上手（3 步跑通）

### 第 1 步：拿到程序（不用装 Go 也能直接用）

- **没装 Go（推荐直接下成品）**：去 GitHub 的 **[Releases 页面](https://github.com/danzeyanan/fluxgate-qwbg/releases/latest)** 下载对应系统的压缩包并解压（Windows 下 `.zip`，Linux / macOS 下 `.tar.gz`）。
- **或者克隆仓库 / 下载源码 ZIP**（没装 Go 时启动脚本也会自动去下载对应平台的预编译程序）：

```bash
git clone https://github.com/danzeyanan/fluxgate-qwbg.git
cd fluxgate-qwbg
```

> 关于唯一依赖的签名文件 `qoder_auth_wasm_bg.wasm`：
> - 如果电脑上**装过官方「千问办公」桌面端**，启动脚本和程序会自动找到并复制，不用你管；
> - Linux 如果没装过桌面端，运行 `./start.sh` 时按提示回车即可自动从官方安装包提取；
> - 其他系统也可以从千问办公安装目录里找到 `qoder_auth_wasm_bg.wasm`，放进项目的 `data/` 文件夹。

### 第 2 步：一键启动并完成一次授权

- **Windows 用户**：直接双击仓库根目录的 **`start.bat`**（会自动编译或查找 `fluxgate.exe`，并弹出浏览器打开控制台）。
- **Linux / macOS 用户**：

```bash
./start.sh --open     # 前台启动并自动打开浏览器控制台
# 或者后台常驻启动：
./start.sh --bg
```

启动后终端会打印一个 **15 分钟内单次有效的免密链接**（`http://127.0.0.1:4022/admin?boot=...`），打开网页后：
1. 按顶部 **3 步引导卡片** 点 **「去授权千问账号」→「打开千问办公授权页」**；
2. 在网页里登录你的千问办公账号并确认授权（这一步只用做一次，之后会自动续期）。

> 纯命令行 / SSH 远程服务器不方便开本机浏览器？执行 `./start.sh --login`，把终端打印的链接复制到任意设备浏览器点确认就行。

### 第 3 步：接入客户端开始写代码

#### 方式 A：一行命令直连 Claude Code（最省事）

不用改任何配置文件，直接跑：

```bash
# Linux / macOS
./start.sh --claude

# Windows（在仓库目录打开终端）
fluxgate.exe claude
```

#### 方式 B：在网页端复制现成配置（Claude Code / Codex / Pi / SDK）

首次启动时，程序已经**自动帮你生成好了一把默认令牌**（`sk-fg-...`）。  
打开控制台 `http://127.0.0.1:4022/admin` → **「单号设备与令牌」**，下面各客户端的配置框里会自动填入当前网关地址和你的真实密钥，点 **「一键复制当前配置」** 按提示粘贴保存即可。

---

## 常用命令速查

| 你想做什么 | Linux / macOS | 二进制直接跑 |
| :--- | :--- | :--- |
| 后台启动服务 | `./start.sh --bg` | `./fluxgate serve` |
| 查看运行状态 | `./start.sh --status` | `./fluxgate doctor` |
| 停止后台服务 | `./start.sh --stop` | `Ctrl+C` |
| 终端扫码登录千问账号 | `./start.sh --login` | `./fluxgate login --open` |
| 一键直连启动 Claude Code | `./start.sh --claude` | `./fluxgate claude` |
| 导出环境变量命令 | — | `./fluxgate env` |
| 换个端口跑（比如 4021） | `PORT=4021 ./start.sh --bg` | `./fluxgate -p 4021` |

如果手动编译：

```bash
CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o fluxgate ./cmd/fluxgate
```

---

## 它帮你解决了哪些实际问题？

1. **三个主流编程工具都能直接用，不用套转接器**  
   同一个端口同时提供三套原生接口：
   - Claude Code 用 `/v1/messages`（支持 `thinking_delta` + `signature_delta` 和本地 `count_tokens`）
   - Codex CLI 用 `/v1/responses`
   - Pi CLI / 通用客户端用 `/v1/chat/completions`

2. **主力任务和后台杂活自动分流（网页里可直接选模型）**  
   在控制台可以分别指定「主力模型」（默认 `qwen3.8max`）和「轻量模型」（默认 `deepseek-flash`）：
   - 客户端发来的 `claude-sonnet`、`claude-opus`、`gpt-5`、`codex` 自动走主力模型深度思考；
   - `claude-haiku`、`mini`、`nano` 这类标题生成、摘要小请求自动切到轻量模型并开启 `:nothink` 秒回，省时也省额度。

3. **深度思考久了不断连、多轮调用工具不报错**
   - **默认开启思考**：不传思考参数时也保持深度推理（不想开可以在模型名后面加 `:nothink`，例如 `deepseek-flash:nothink`；想拉满就加 `:high`）。
   - **思考链自动记忆**：多轮调用工具时，网关会在内存里按 `tool_call_id` 暂存上一轮思考过程（`ReasoningVault`，仅内存不落盘），下一轮客户端回传历史漏掉时自动补齐。
   - **防断流心跳**：请求前 15 秒如果上游报错（401 / 429 / 5xx）直接原样返回错误；超过 15 秒还在思考才切换流式响应并定期发保活心跳，减少代理或网关超时报 504。

4. **单账号防风控保护**
   - 本地持久化固定设备指纹（`machineId`），对齐官方客户端版本与系统平台。
   - 某个模型遇到 429 限流时只暂时冷却这一个模型，不影响同账号下其他模型继续用；Token 过期遇到并发请求也只合并刷新一次（Singleflight），不会盲目重试撞风控。

---

## 各客户端手工配置示例

> 下面示例里的 `sk-fg-your_api_key` 请替换成你控制台里的真实令牌（网页端会帮你自动填好）。

<details>
<summary>1. Claude Code（环境变量或 ~/.claude/settings.json）</summary>

终端临时使用：

```bash
export ANTHROPIC_BASE_URL="http://127.0.0.1:4022"
export ANTHROPIC_API_KEY="sk-fg-your_api_key"
claude
```

或写入 `~/.claude/settings.json` 长期生效：

```json
{
  "env": {
    "ANTHROPIC_BASE_URL": "http://127.0.0.1:4022",
    "ANTHROPIC_API_KEY": "sk-fg-your_api_key"
  }
}
```

</details>

<details>
<summary>2. Codex CLI（~/.codex/config.toml）</summary>

```toml
model = "qwen3.8max"
model_provider = "fluxgate"
model_reasoning_effort = "high"

[model_providers.fluxgate]
name = "FluxGate"
base_url = "http://127.0.0.1:4022/v1"
env_key = "FLUXGATE_API_KEY"
wire_api = "responses"
```

启动前设置令牌环境变量：

```bash
export FLUXGATE_API_KEY="sk-fg-your_api_key"
codex
```

</details>

<details>
<summary>3. Pi CLI（~/.pi/agent/models.json）</summary>

```json
{
  "$schema": "https://pi.dev/schemas/models.schema.json",
  "providers": {
    "fluxgate": {
      "name": "FluxGate",
      "baseUrl": "http://127.0.0.1:4022/v1",
      "api": "openai-completions",
      "apiKey": "sk-fg-your_api_key",
      "compat": {
        "supportsDeveloperRole": true,
        "supportsReasoningEffort": true,
        "requiresReasoningContentOnAssistantMessages": true
      },
      "models": [
        { "id": "deepseek-flash", "name": "DeepSeek Flash", "reasoning": true, "input": ["text", "image"], "contextWindow": 131072, "maxTokens": 16384 },
        { "id": "glm-5.4", "name": "GLM-5.4", "reasoning": true, "input": ["text", "image"], "contextWindow": 131072, "maxTokens": 16384 },
        { "id": "qwen3.8max", "name": "Qwen3.8-Max", "reasoning": true, "input": ["text", "image"], "contextWindow": 131072, "maxTokens": 16384 },
        { "id": "qwen4-max", "name": "Qwen4-Max", "reasoning": true, "input": ["text", "image"], "contextWindow": 131072, "maxTokens": 16384 }
      ]
    }
  }
}
```

</details>

<details>
<summary>4. Python / TypeScript / Go SDK 调用与思考后缀用法</summary>

任何客户端只要支持填模型名，直接在后面加后缀就能切换思考模式，不用改 SDK 参数：
- `:nothink` / `:off` / `:none`：关闭思考，适合追求快速响应
- `:low` / `:medium` / `:high` / `:xhigh`：指定思考深度

```python
from openai import OpenAI

client = OpenAI(
    base_url="http://127.0.0.1:4022/v1",
    api_key="sk-fg-your_api_key",
)

# 不思考极速回复
fast = client.chat.completions.create(
    model="deepseek-flash:nothink",
    messages=[{"role": "user", "content": "用一句话解释什么是连接池"}],
)

# 强制深度思考 + Responses 接口
resp = client.responses.create(
    model="qwen3.8max:high",
    input="对比 epoll 和 kqueue 的事件通知差异",
    stream=True,
)
```

Anthropic SDK（Python）：

```python
import anthropic

client = anthropic.Anthropic(
    base_url="http://127.0.0.1:4022",
    api_key="sk-fg-your_api_key",
)

msg = client.messages.create(
    model="claude-sonnet-4-5",
    max_tokens=4096,
    thinking={"type": "enabled", "budget_tokens": 16000},
    messages=[{"role": "user", "content": "解释 B+ 树分裂时的并发加锁方式"}],
)
```

</details>

---

## 环境变量说明（一般用默认值即可）

| 变量名 | 默认值 | 用途 |
| :--- | :--- | :--- |
| `HOST` / `PORT` | `127.0.0.1` / `4022` | 监听地址和端口（想直接替换旧版可设 `PORT=4021`） |
| `FG_DATA_DIR` | 自动探测 | 存放状态和日志的目录（优先当前/程序旁 `data/`，否则系统配置目录） |
| `FG_WASM_PATH` | 自动探测 | 指定 `qoder_auth_wasm_bg.wasm` 路径 |
| `PANEL_PASSWORD` | 首次随机生成 | 预设控制台登录密码（`scrypt` 哈希保存） |
| `FG_DEFAULT_REASONING` | `true` | 未传思考参数时是否默认开启深度思考 |
| `FG_REASONING_VAULT_SIZE` | `512` | 内存思考链回填缓存条目数（TTL 30m，不落盘） |
| `FG_EARLY_KEEPALIVE_MS` | `15000` | 超过多少毫秒不出首字后开始发 SSE 心跳 |
| `FG_KEEPALIVE_INTERVAL_MS` | `15000` | SSE 保活心跳发送间隔 |
| `FG_HEADER_TIMEOUT_MS` | `180000` | 等待首包响应的总超时上限 |
| `FG_STREAM_IDLE_MS` | `120000` | 流式传输相邻数据块的最大空闲超时 |
| `FG_MODEL_COOLDOWN_MS` | `60000` | 单模型触发 429 后的基础冷却时间 |
| `FG_RATELIMIT_RPS` / `FG_RATELIMIT_BURST` | `20` / `40` | 单个 API Key 的限流速率与突发容量 |
| `FG_WASM_POOL_SIZE` | `min(max(GOMAXPROCS,2),8)` | 预编译 WASM 签名实例池并发数 |

---

## 开发与基准测试（给贡献者看）

运行全部单元测试与混沌端到端测试：

```bash
go test -v ./...
```

基准测试（测试环境：`Linux amd64 · i7-13650HX · Go 1.26 CGO_ENABLED=0`）：

| 测试项 | 结果 | 内存分配 | 说明 |
| :--- | :--- | :--- | :--- |
| `BenchmarkSSEScannerThroughput` | **1,368.89 MB/s** (`11.0 µs` / 128 帧) | `30.9 KB/op` | 零正则字节游标 SSE 解析 |
| `BenchmarkPoolPrepareInfer` | **244.8 µs/op** (`0.24 ms`) | `14.9 KB/op` | `wazero` AOT 签名实例池 |
| `BenchmarkEndToEndSSEProxyOverhead` | **189.4 µs/op** (`~5,280 RPS`) | `114.7 KB/op` | 全链路网关流式转发开销 |

<details>
<summary>目录结构</summary>

```text
fluxgate-qwbg/
├── start.sh                      # Linux / macOS 一键启动、后台管理与 WASM 自动准备脚本
├── start.bat                     # Windows 双击一键启动脚本
├── cmd/fluxgate/main.go          # CLI 入口（serve / login / claude / env / doctor）
├── internal/
│   ├── config/                   # 环境参数加载与跨平台数据/WASM 路径探测
│   ├── protocol/                 # 思考参数归一化、ReasoningVault 回填、流式纠偏与工具 JSON 自愈
│   ├── responses/                # OpenAI Responses API (/v1/responses) 双向桥接
│   ├── anthropic/                # Anthropic Messages API (/v1/messages) 双向桥接
│   ├── netx/                     # 连接池、DNS 缓存、httptrace 探针、SSE 解析与两阶段保活
│   ├── traffic/                  # 模型级三态熔断器、EWMA 延迟统计、令牌桶限流与 Singleflight
│   ├── wasm/                     # wazero 纯 Go WASM 宿主实现与实例池
│   ├── upstream/                 # PKCE 扫码、Pro/Fast 路由、三协议流转发与报错归因
│   ├── telemetry/                # 内存环形日志与 Prometheus 指标导出
│   ├── store/                    # 固定设备指纹、API Key 与控制台会话/一次性直达凭证管理
│   ├── server/                   # HTTP 路由、防 DNS Rebinding 校验、Gzip/ETag 静态资源服务
│   └── web/                      # 内嵌网页控制台（引导向导、瀑布图、路由与接入配置）
└── test/chaos_bench_test.go      # 弱网混沌、三协议端到端、熔断隔离与基准压测套件
```

</details>
