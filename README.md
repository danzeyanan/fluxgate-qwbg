# FluxGate

**FluxGate** 是一个基于 **Go + wazero（纯 Go 零 CGO AOT WebAssembly 引擎）** 从零构建的低延迟、自适应保活、高可观测、**原生三协议栈（`/v1/messages` + `/v1/responses` + `/v1/chat/completions`）与全自动防降智** 流式推理网关。

整个项目编译为 **单个 ~10 MB 自包含静态二进制文件**（内嵌实时网络遥测控制台、跨生态 Pro/Fast 模型路由自选台、客户端满血接入向导与 Prometheus 指标端点），无需 Node.js 运行时或外部数据库，**单端口零外部插件原生满血驱动编程御三家：Claude Code、Codex CLI、Pi CLI** 以及各类 OpenAI / Anthropic SDK 项目。

---

## 通用防降智、跨生态路由与三协议引擎（Tri-Stack & Anti-Degradation Layer）

针对现代 Coding Agent（Claude Code、Codex、Pi、Roo Code 等）在反代场景下常见的**静默关闭思考、硬编码外源模型名报错、后台 Haiku 消耗思考配额、多轮工具调用思考链断片、`finish_reason` 误判与上下文压缩 `400` 崩溃**，FluxGate 内置零外部依赖的全栈语义桥接与防降智引擎：

```mermaid
flowchart LR
    subgraph Clients["编程御三家与自研 SDK"]
        Claude["Claude Code (/v1/messages)"]
        Codex["Codex CLI (/v1/responses)"]
        Pi["Pi CLI (/v1/chat/completions)"]
        SDK["OpenAI / Anthropic SDK"]
    end

    subgraph Engine["FluxGate 三栈桥接与防降智层"]
        Router["跨生态 Pro/Fast 路由器 (Sonnet->Pro / Haiku->Fast:nothink)"]
        AnthIn["Anthropic 入站桥接 (internal/anthropic)"]
        RespIn["Responses 入站桥接 (internal/responses)"]
        Norm["请求归一化器 (6种思考方言 + 数组System + 孤立Tool容错)"]
        Vault["ReasoningVault (LRU 内存按 tool_call_id 回填思考链)"]
        Enh["流式出站增强器 (reasoning_content 统一 + finish_reason 纠偏)"]
        AnthOut["Anthropic SSE 合成器 (thinking_delta + signature_delta)"]
        RespOut["Responses SSE 合成器 (sequence_number 严格单调)"]
    end

    Upstream["千问办公上游 (wazero AOT 签名 + 15s 两阶段保活 + 三态熔断)"]

    Claude --> AnthIn --> Router
    Codex --> RespIn --> Router
    Pi --> Router
    SDK --> Router
    Router --> Norm
    Norm <--> Vault
    Norm --> Upstream
    Upstream --> Enh
    Enh --> AnthOut -->|"/v1/messages"| Claude
    Enh --> RespOut -->|"/v1/responses"| Codex
    Enh -->|"/v1/chat/completions"| Pi
    Enh -->|"/v1/*"| SDK
```

### 1. 默认开启推理 + 六合一思考方言归一化 + 模型后缀瞬时切档
- **防静默降智（Default-On Reasoning）**：受 `FG_DEFAULT_REASONING`（默认 `true`）控制，当客户端未显式传入思考开关参数时默认启用上游深度思考（`is_reasoning: true`），彻底消除未配 `reasoning_effort` 导致的隐形降智。
- **模型后缀零改码覆写（最高优先级）**：任何客户端无需修改请求体参数，直接在模型名后追加大小写无关后缀即可切换思考行为：
  - `deepseek-flash:nothink`（或 `:off` / `:none`）：显式关闭思考，获取极致首包响应速度；
  - `qwen3.8max:high`（或 `:low` / `:medium` / `:xhigh`）：强制启用指定档位深度推理。
- **六种主流思考参数方言统一识别**：按优先级依次兼容模型后缀、OpenAI `reasoning_effort`、Responses / OpenRouter `reasoning: {effort, enabled}`、Anthropic / DeepSeek / GLM `thinking: {type, budget_tokens}`、Qwen / DashScope / vLLM `enable_thinking` + `thinking_budget` / `thinking_token_budget` / `thinking_budget_tokens`，以及 `chat_template_kwargs.enable_thinking`。

### 2. `ReasoningVault` 多轮工具调用思考链无感回填
- **纯内存环形 LRU + TTL 缓存**：网关内置并发安全的 `ReasoningVault`（默认容量 `512` 条，TTL `30 分钟`，**纯内存零磁盘写入**）。当模型输出包含思考文本并发起 `tool_calls` 时，自动按 `tool_call.id -> reasoning_content` 建立映射。
- **多轮断片自动修复**：下一轮 Agent 回传历史 `assistant` 消息若漏带 `reasoning_content`，网关自动通过 `tool_call.id` 查表无感补回原始思考链；对开启推理模式下更早的无思考历史消息自动补齐 `reasoning_content: ""` 并将 `content: null` 规整为 `""`，满足 DeepSeek / GLM 严格对话模板校验。
- **思考字段归口去重**：出站流实时将上游可能吐出的 `reasoning_text` / `reasoning` 统一归口为标准 `delta.reasoning_content` 并剥离重复同义键，避免客户端双倍渲染。

### 3. 结构化 `system` 保留、`finish_reason` 智能纠偏与上下文压缩容错
- **全格式 `system / developer` 提取**：将 `developer` 角色平滑映射为 `system`，同时完整提取纯字符串与 `[{"type": "text" | "input_text" | "output_text", ...}]` 结构化数组提示词拼入顶层 `system`，自动剥离上游不识别的 `cache_control` 与工具定义中的非标 `strict` 字段（并将 `custom` 语法工具平滑适配为标准 `function` 工具）。
- **`finish_reason="tool_calls"` 自动纠偏与工具 JSON 自愈**：流式追踪每个 `choice` 是否已下发 `tool_calls` 分片；若上游在流尾误标为 `finish_reason: "stop"`，网关自动修正为 `"tool_calls"`，防止 Pi 等严格状态机提前终止工具执行循环；同时在非流式聚合与 Responses `function_call_arguments.done` 阶段自动剥离多余 Markdown 代码围栏并补齐截断括号（`RepairToolArgumentsJSON`）。
- **滑动窗口压缩（Compaction）孤立 `tool` 容错**：当长对话经历上下文截断导致前排残留找不到前序 `assistant.tool_calls` 的孤立 `role: "tool"` 消息时，不再抛 `HTTP 400` 中断长任务，而是安全降级为 `[Tool Result]: ...` 上下文消息继续推理。

### 4. 编程御三家原生三协议栈（`/v1/messages` + `/v1/responses` + `/v1/chat/completions`）
- **Anthropic Messages API（Claude Code 原生直连）**：完整实现 `POST /v1/messages` 与零网络开销的 `POST /v1/messages/count_tokens`（同时自动容错 `/v1/v1/messages` 重复前缀，兼容 `x-api-key` 与 `Authorization: Bearer` 双鉴权）：
  - 入站无损转换顶层字符串/数组 `system`、`thinking`（`enabled` 预算映射 / `adaptive` / `output_config.effort`）、多模态 Base64/URL `image`、`tool_use` 与带 `is_error` 标记的 `tool_result`；
  - 出站流式输出标准 `message_start` → `content_block_start` → `thinking_delta` + **`signature_delta`（保留多轮思考签名块）** → `text_delta` / `input_json_delta`（空参工具自动保底输出 `{}` 防 `JSON.parse` 报错） → `message_delta (stop_reason: "tool_use")` → `message_stop`。
- **OpenAI Responses API（Codex CLI 原生直连）**：`POST /v1/responses` 支持 `instructions`、结构化 `input` 数组（`message`、`reasoning`、`function_call`、`custom_tool_call`、`function_call_output`、`configuration_update`）与扁平 `tools`，按严格单调递增 `sequence_number` 输出 `response.created` → `response.reasoning_summary_text.delta` → `response.function_call_arguments.delta` → `response.completed`。
- **底层基础设施 100% 共享**：三套协议栈统一复用 **wazero AOT 签名池、15s 两阶段自适应 `: fluxgate-keepalive` 心跳、有界通道背压、Token-Epoch 单账号 `401` Singleflight 续期与模型级三态熔断器**。

### 5. 跨生态模型路由自选引擎（Pro / Fast 智能分流）
- **免改客户端模型名**：在 Web 控制台 **「单号设备与令牌」** 页面可自由设定并持久化两档默认底座与自定义别名（`customAliases`）：
  - **主力模型（`defaultProModel`，默认 `qwen3.8max`）**：自动承接 `claude-sonnet-*`、`claude-opus-*`、`gpt-5*`、`o1`/`o3`/`o4`、`codex*` 主对话与复杂代码重构；
  - **轻量极速模型（`defaultFastModel`，默认 `deepseek-flash`）**：自动承接 `claude-haiku-*`、`gpt-*-mini`、`*-nano` 等后台会话标题生成与摘要请求，并支持勾选 **「轻量模型自动免思考秒回 (`:nothink`)」**，省去后台辅助调用的思考延迟与额度消耗。

---

## 核心网络与系统工程特性

### 1. 两阶段自适应 SSE 保活状态机（解决深度思考 504 且不丢 HTTP 429）
针对长上下文预填充与 `reasoning_effort: high` 动辄 60~120 秒不出首字节、极易被 Nginx / CDN / 家宽 NAT 掐断报 `504 Gateway Timeout` 的痛点，设计两阶段流式状态机：

```mermaid
stateDiagram-v2
    [*] --> Phase1_Buffering: 发起推理 (180s 首包总上限)
    Phase1_Buffering --> NativeHTTPError: 15s 内出现 401/429/5xx 或流内配额错误 (原样返回 HTTP 错误码)
    Phase1_Buffering --> Phase3_Streaming: 15s 内收到首个有效 Token (刷出 HTTP 200 + 首帧)
    Phase1_Buffering --> Phase2_Keepalive: 满 15s 仍在深度思考 (刷出 200 text/event-stream)
    Phase2_Keepalive --> Phase2_Keepalive: 每 15s 发送 ": fluxgate-keepalive\n\n" 刷新 NAT/反向代理超时表
    Phase2_Keepalive --> Phase3_Streaming: 收到首个有效 Token
    Phase3_Streaming --> Completed: 收到 finish_reason 与 [DONE]
    Phase3_Streaming --> Canceled: 下游断开 (Context 毫秒级级联取消上游流)
```

### 2. 有界通道背压传导（Backpressure）与零正则字节流帧解析
- **应用层到传输层背压传导**：上游读取协程与下游 `http.ResponseWriter` 之间通过深度为 `8` 的有界通道连接，配合 `http.ResponseController` 写超时保护。当下游处于弱网导致 TCP 接收窗口（`rwnd`）收缩、内核 socket 发送缓冲区写满时，网关自动暂停读取上游响应体，通过 HTTP/2 `WINDOW_UPDATE` / TCP 流控反向抑制上游流速，避免网关用户态内存暴涨（OOM）。
- **零正则游标式 SSE 状态机（`internal/netx/sse_scanner.go`）**：摒弃逐块字符串拼接与正则表达式切帧，直接基于 `[]byte` 偏移游标扫描 `\n` 边界并配合 `sync.Pool` 复用读缓冲，天然免疫极端 `1 Byte` TCP 拆包/粘包与跨包 UTF-8 多字节截断。

### 3. 上游连接池调优、用户态 DNS 缓存与 `httptrace` 微秒级瀑布探针
- **防 `ECONNRESET` 长连接池**：强制启用 HTTP/2 多路复用（`ForceAttemptHTTP2`）与 TLS 1.3 会话票据缓存（`ClientSessionCache`）；将 `IdleConnTimeout` 设为 `55s`（略低于常见上游网关 `60s` 空闲回收阈值），消除经典的 Keep-Alive 复用撞上服务端 `FIN` 竞态；开启 L4 **TCP Keepalive**（`Idle=30s, Interval=10s, Count=3`）主动清理半开死连接。
- **用户态 DNS 缓存（`internal/netx/dnscache.go`）**：支持 TTL 缓存、并发缓存未命中请求合并（Coalescing）以及上游 DNS 抖动时的 **Stale-on-Error** 陈旧记录兜底。
- **全阶段网络耗时拆解（`internal/netx/trace.go`）**：基于 `net/http/httptrace` 实时采集每次请求的 `WASM 签名`、`DNS 解析`、`TCP 握手`、`TLS 握手`、`上游首字节 (TTFB)`、`首 Token 延迟 (TTFT)` 与 `单 Token 间隔 (TPOT)`。

### 4. 模型级三态熔断器、EWMA 平滑延迟与防风控流量治理
- **单设备防风控准则**：持久化唯一 `machineId` 与对齐客户端规范的平台画像（`x64_linux` 等）；单账号遇 `429 / 5xx` **绝不盲目重试撞击上游**，仅在 `401` 时通过泛型 **`Singleflight`** 将并发刷新合并为 **1 次** 上游续期请求，并并发拉取账户上下文与额度信息（3 次串行 RTT 压缩至 1 RTT）。
- **按模型隔离三态熔断（`Closed -> Open -> Half-Open`）**：单模型触发 `429` 仅熔断该模型档位（指数退避 + `±10%` 随机抖动防重试风暴），冷却期满进入 `Half-Open` 仅放行单次探测请求，同账号下其余模型正常可用。
- **EWMA 延迟追踪与下游令牌桶**：借鉴 TCP 平滑 RTT（SRTT）算法维护各模型 `EWMA TTFT / TPOT`（`α = 0.2`）；入口采用连续时间 **Token Bucket** 突发限流并返回标准 `X-RateLimit-*` 与 `Retry-After` 响应头。

### 5. 零热路径磁盘 I/O 与内嵌高保真控制台
- **内存环形缓冲日志（`RingLogger`）**：请求热路径仅写入固定容量内存环形队列（O(1) 无阻塞），后台协程按 2 秒周期批量落盘并自动原子截断；收到 `SIGINT / SIGTERM` 时优雅排空在途 SSE 连接并刷盘退出。
- **协商缓存与压缩**：`go:embed` 内嵌零外链监控台，启动时预计算 `SHA-256 ETag` 与最佳等级 `Gzip` 字节流，支持 `304 Not Modified` 与内容编码协商。

---

## 实测基准性能（Benchmark）

测试环境：`Linux amd64 · 13th Gen Intel(R) Core(TM) i7-13650HX (20 Threads) · Go 1.26 (CGO_ENABLED=0)`

| 基准测试项 | 实测吞吐 / 延迟 | 内存分配 | 说明 |
| :--- | :--- | :--- | :--- |
| **`BenchmarkSSEScannerThroughput`** | **1,368.89 MB/s** (`11.0 µs` / 128 帧) | `30.9 KB/op` | 零正则字节游标解析器，平均单帧解析仅 **~86 ns** |
| **`BenchmarkPoolPrepareInfer`** | **244.8 µs/op** (`0.24 ms`) | `14.9 KB/op` | 纯 Go `wazero` AOT 实例池并发完成完整请求加密与签名 |
| **`BenchmarkEndToEndSSEProxyOverhead`** | **189.4 µs/op** (`0.19 ms`, ~5,280 RPS) | `114.7 KB/op` | 完整 HTTP 网关端到端流式转发附加开销（含鉴权/限流/熔断/解包/重写/探针） |
| **二进制体积 / 空载常驻内存 (RSS)** | **~10.4 MB** 单文件 | **~18 MB RSS** | 对比传统 Node.js + PM2 方案节省约 70% 常驻内存 |

复现全部单元测试、弱网混沌测试（1 字节极限拆包、客户端断连级联取消、16 并发 `401` Singleflight 合并、模型级 `429` 熔断隔离）与基准压测：

```bash
go test -v ./...
go test -run='^$' -bench=. -benchmem ./internal/wasm ./internal/netx ./internal/protocol ./internal/responses ./internal/anthropic ./test
```

---

## 快速启动（开箱即用）

### 方式一：一键脚本启动（最简单）

- **Windows 用户**：直接双击仓库里的 **`start.bat`**（自动识别/编译 `fluxgate.exe`、探测本机桌面端签名组件，并自动弹出默认浏览器免密进入控制台）。
- **Linux / macOS 用户**：

```bash
./start.sh --open        # 自动编译、探测/提取 WASM 并在浏览器打开免密引导页
./start.sh --bg          # 后台常驻运行（日志写入 data/fluxgate.log，./start.sh --stop 可停止）
./start.sh --claude      # 一键注入环境变量并直接启动 Claude Code
```

### 方式二：手动运行单文件二进制

```bash
go build -trimpath -ldflags="-s -w" -o fluxgate ./cmd/fluxgate

# 任意目录直接运行（自动识别 ./data、可执行文件旁 data/ 或 ~/.config/fluxgate）
./fluxgate --open

# 常用子命令
./fluxgate login --open  # 终端完成千问办公扫码授权
./fluxgate claude        # 一键直连启动 Claude Code（若网关未开会自动临时拉起）
./fluxgate env           # 打印环境变量导出命令
./fluxgate doctor        # 环境与健康状态自检
```

3. **访问端点**：
   - **Web 监控、模型路由与授权控制台**：`http://127.0.0.1:4022/admin`（首次启动终端会打印随机初始密码与 **15 分钟一次性免密直达链接**；自动创建默认 API 令牌，支持 3 步快速就绪向导、可视化配置 Pro/Fast 底座路由与三协议实时探针）
   - **Anthropic Messages 接口（Claude Code）**：`POST http://127.0.0.1:4022/v1/messages`（含 `/v1/messages/count_tokens` 及 `/v1/v1/messages` 容错别名）
   - **OpenAI Responses 接口（Codex CLI）**：`POST http://127.0.0.1:4022/v1/responses`
   - **OpenAI Chat Completions 接口（Pi / 通用 SDK）**：`POST http://127.0.0.1:4022/v1/chat/completions`
   - **模型列表（同时支持 `Bearer` 与 `x-api-key`）**：`GET http://127.0.0.1:4022/v1/models`
   - **Prometheus 监控指标**：`http://127.0.0.1:4022/metrics`
   - **健康检查**：`http://127.0.0.1:4022/health`

---

## 编程御三家与自研 SDK 满血接入指南

> 提示：登录 `http://127.0.0.1:4022/admin` → **「单号设备与令牌」** 页面即可自定义 **主力 / 轻量底座模型**，并一键复制自动填入当前网关地址与新令牌的完整配置片段。

### 1. Claude Code (`/v1/messages`)

无需任何第三方协议转换器，`claude-sonnet-*` / `claude-opus-*` 自动路由至控制台选定的 **主力模型**（默认 `qwen3.8max` 深度思考），后台 `claude-haiku-*` 自动路由至 **轻量极速模型**（默认 `deepseek-flash:nothink` 秒回）：

**方式一：终端环境变量一键启动**

```bash
export ANTHROPIC_BASE_URL="http://127.0.0.1:4022"
export ANTHROPIC_API_KEY="sk-fg-your_api_key"
claude
```

**方式二：写入 `~/.claude/settings.json` 持久化生效**

```json
{
  "env": {
    "ANTHROPIC_BASE_URL": "http://127.0.0.1:4022",
    "ANTHROPIC_API_KEY": "sk-fg-your_api_key"
  }
}
```

### 2. Pi CLI (`~/.pi/agent/models.json`)

开启 `supportsDeveloperRole`、`supportsReasoningEffort` 与 `requiresReasoningContentOnAssistantMessages`（`"api"` 亦支持改为 `"openai-responses"` 走原生 `/v1/responses`）：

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

### 3. Codex CLI (`~/.codex/config.toml`)

通过原生 `wire_api = "responses"` 接入 `POST /v1/responses` 语义流（亦支持直接填 `gpt-5` / `codex` 自动映射至主力模型）：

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

启动前导出网关创建的令牌：

```bash
export FLUXGATE_API_KEY="sk-fg-your_api_key"
codex
```

### 4. OpenAI / Anthropic SDK（Python / TypeScript / Go）与模型后缀速查

#### Python (`openai`)

```python
from openai import OpenAI

client = OpenAI(
    base_url="http://127.0.0.1:4022/v1",
    api_key="sk-fg-your_api_key",
)

# 极速非思考模式：追加 :nothink 显式关闭推理
fast = client.chat.completions.create(
    model="deepseek-flash:nothink",
    messages=[{"role": "user", "content": "用一句话概括 Raft 任期机制"}],
)

# 强制深度推理模式：追加 :high 无需额外 SDK 扩展字段
deep = client.chat.completions.create(
    model="qwen3.8max:high",
    messages=[{"role": "user", "content": "推导无锁 MPSC 队列的内存序约束"}],
    stream=True,
)

# 原生 Responses API (/v1/responses)
resp = client.responses.create(
    model="glm-5.4",
    instructions="你是一名系统性能工程师。",
    input="定位高并发 Go HTTP/2 连接池的队头阻塞点",
    reasoning={"effort": "high"},
)
```

#### Python (`anthropic` · 原生 `/v1/messages`)

```python
import anthropic

client = anthropic.Anthropic(
    base_url="http://127.0.0.1:4022",
    api_key="sk-fg-your_api_key",
)

msg = client.messages.create(
    model="claude-sonnet-4-5",  # 自动路由至控制台选定的主力底座（如 qwen3.8max）
    max_tokens=4096,
    thinking={"type": "enabled", "budget_tokens": 16000},
    messages=[{"role": "user", "content": "解释 B+ 树页分裂时的 Latch Crabbing 并发协议"}],
)
```

#### TypeScript (`openai`)

```ts
import OpenAI from "openai";

const client = new OpenAI({
  baseURL: "http://127.0.0.1:4022/v1",
  apiKey: process.env.FLUXGATE_API_KEY ?? "sk-fg-your_api_key",
});

// 原生流式 Responses API
const stream = await client.responses.create({
  model: "qwen3.8max:high",
  input: "实现一个带 TTL 与容量上限的并发安全 LRU 缓存",
  stream: true,
});

for await (const event of stream) {
  if (event.type === "response.output_text.delta") {
    process.stdout.write(event.delta);
  }
}
```

#### Go (`openai-go`)

```go
package main

import (
	"context"
	"fmt"

	"github.com/openai/openai-go"
	"github.com/openai/openai-go/option"
)

func main() {
	client := openai.NewClient(
		option.WithBaseURL("http://127.0.0.1:4022/v1"),
		option.WithAPIKey("sk-fg-your_api_key"),
	)

	chat, err := client.Chat.Completions.New(context.Background(), openai.ChatCompletionNewParams{
		Model: "qwen4-max:high", // 默认开启思考；支持 :nothink / :low / :medium / :high 后缀覆写
		Messages: []openai.ChatCompletionMessageParamUnion{
			openai.UserMessage("分析 epoll 惊群效应与 SO_REUSEPORT 的内核调度差异"),
		},
	})
	if err != nil {
		panic(err)
	}
	fmt.Println(chat.Choices[0].Message.Content)
}
```

---

## 环境变量配置

| 变量名 | 默认值 | 说明 |
| :--- | :--- | :--- |
| `HOST` / `PORT` | `127.0.0.1` / `4022` | 监听地址与端口（如需直接替换旧版可设 `PORT=4021`） |
| `FG_DATA_DIR` | `./data` | 状态、会话哈希与异步日志存储目录（自动设为 `0700`） |
| `FG_WASM_PATH` | `./data/qoder_auth_wasm_bg.wasm` | 本地签名 WASM 文件路径 |
| `PANEL_PASSWORD` | 首次随机生成 | 初始控制台登录密码（`scrypt` 哈希持久化） |
| `FG_DEFAULT_REASONING` | `true` | 客户端未传思考参数时是否默认启用深度思考（设为 `false`/`0`/`off` 可关闭） |
| `FG_REASONING_VAULT_SIZE` | `512` | 进程内多轮工具调用 `reasoning_content` 回填 LRU 缓存容量（TTL 30m，零落盘） |
| `FG_EARLY_KEEPALIVE_MS` | `15000` | 阶段 1 保错缓冲窗口（满 15s 切入 SSE 心跳穿透模式） |
| `FG_KEEPALIVE_INTERVAL_MS` | `15000` | 阶段 2 `: fluxgate-keepalive` 发送间隔 |
| `FG_HEADER_TIMEOUT_MS` | `180000` | 等待首个有效模型 Token 的总超时上限（180s） |
| `FG_STREAM_IDLE_MS` | `120000` | 流式传输相邻分片最大空闲超时（120s） |
| `FG_MODEL_COOLDOWN_MS` | `60000` | 模型触发 429 时的基础熔断冷却时长（支持指数退避与抖动） |
| `FG_RATELIMIT_RPS` / `FG_RATELIMIT_BURST` | `20` / `40` | 单 API Key 令牌桶每秒补充速率与突发容量 |
| `FG_WASM_POOL_SIZE` | `min(max(GOMAXPROCS,2),8)` | 预编译 AOT WASM 签名实例池大小 |

---

## 目录结构

```text
fluxgate/
├── cmd/fluxgate/main.go          # 启动编排与 SIGINT/SIGTERM 优雅停机排空
├── internal/
│   ├── config/                   # 环境变量加载、默认思考策略与跨平台架构归一化
│   ├── protocol/                 # 6 种思考方言归一化、数组 System 提取、ReasoningVault 回填、流式纠偏与工具 JSON 自愈
│   ├── responses/                # 原生 OpenAI Responses API (/v1/responses) 双向协议与语义 SSE 状态机
│   ├── anthropic/                # 原生 Anthropic Messages API (/v1/messages & count_tokens) 双向协议与思考签名状态机
│   ├── netx/                     # HTTP/2 连接池、DNS 缓存、httptrace 瀑布探针、零正则 SSE 解析、两阶段保活状态机
│   ├── traffic/                  # 模型级三态熔断器、EWMA 延迟追踪、令牌桶限流、泛型 Singleflight
│   ├── wasm/                     # 纯 Go wazero 宿主桥接与 AOT 预编译实例池
│   ├── upstream/                 # OAuth PKCE 扫码、跨生态 Pro/Fast 模型路由、三协议流执行器与单趟 SSE 信封解包
│   ├── telemetry/                # 内存环形缓冲异步日志 (RingLogger 含三栈协议标签) 与 Prometheus 指标导出
│   ├── store/                    # 单机固定指纹、Pro/Fast 路由配置持久化与 x-api-key/Bearer 恒定时间鉴权
│   ├── server/                   # Claude/Responses/Chat 三栈路由、三协议探针、防 DNS Rebinding、Gzip/ETag 协商缓存
│   └── web/                      # go:embed 零外部依赖暗色遥测控制台、Pro/Fast 路由自选台与御三家接入向导
└── test/chaos_bench_test.go      # 三协议端到端、Claude Code 多轮工具+思考签名、ReasoningVault、并发 401 与微基准压测套件
```
