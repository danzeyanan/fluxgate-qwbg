package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/danzeyanan/fluxgate-qwbg/internal/config"
	"github.com/danzeyanan/fluxgate-qwbg/internal/netx"
	"github.com/danzeyanan/fluxgate-qwbg/internal/server"
	"github.com/danzeyanan/fluxgate-qwbg/internal/store"
	"github.com/danzeyanan/fluxgate-qwbg/internal/telemetry"
	"github.com/danzeyanan/fluxgate-qwbg/internal/upstream"
	"github.com/danzeyanan/fluxgate-qwbg/internal/wasm"
	"github.com/danzeyanan/fluxgate-qwbg/internal/web"
)

const version = "0.2.2"

type missingSigner struct {
	wasmPath string
	errMsg   string
}

func (m missingSigner) PrepareInfer(_ context.Context, _ wasm.InferSignInput) (wasm.InferSignOutput, error) {
	return wasm.InferSignOutput{}, errors.New(m.errMsg)
}

func (m missingSigner) Info() wasm.Info {
	return wasm.Info{OK: false, WasmPath: m.wasmPath, Error: m.errMsg}
}

func (m missingSigner) TotalCalls() uint64 { return 0 }

func (m missingSigner) Close(_ context.Context) error { return nil }

type cliOptions struct {
	cmd      string
	host     string
	port     int
	dataDir  string
	wasmPath string
	open     bool
	restArgs []string
}

func main() {
	opts := parseCLI(os.Args[1:])
	if runtime.GOOS == "windows" && len(os.Args) <= 1 {
		opts.open = true
	}
	cfg := applyOverrides(config.Load(), opts)

	switch opts.cmd {
	case "version":
		fmt.Printf("fluxgate v%s (%s/%s)\n", version, runtime.GOOS, runtime.GOARCH)
	case "help":
		printUsage()
	case "login":
		os.Exit(runLogin(cfg, opts.open))
	case "doctor":
		os.Exit(runDoctor(cfg))
	case "env":
		os.Exit(runEnv(cfg))
	case "claude":
		os.Exit(runClaude(cfg, opts.restArgs))
	case "serve":
		runServe(cfg, opts.open)
	default:
		fmt.Fprintf(os.Stderr, "未知子命令: %s\n\n", opts.cmd)
		printUsage()
		os.Exit(2)
	}
}

func parseCLI(args []string) cliOptions {
	opts := cliOptions{cmd: "serve"}
	var flagArgs []string

	i := 0
	if i < len(args) && !strings.HasPrefix(args[i], "-") {
		opts.cmd = args[i]
		i++
	}
	if opts.cmd == "claude" {
		opts.restArgs = args[i:]
		return opts
	}
	if opts.cmd == "-v" || opts.cmd == "--version" {
		opts.cmd = "version"
		return opts
	}
	if opts.cmd == "-h" || opts.cmd == "--help" {
		opts.cmd = "help"
		return opts
	}

	flagArgs = args[i:]
	fs := flag.NewFlagSet("fluxgate", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	fs.StringVar(&opts.host, "host", "", "listen host")
	fs.IntVar(&opts.port, "port", 0, "listen port")
	fs.IntVar(&opts.port, "p", 0, "listen port")
	fs.StringVar(&opts.dataDir, "data", "", "data directory")
	fs.StringVar(&opts.wasmPath, "wasm", "", "path to qoder_auth_wasm_bg.wasm")
	fs.BoolVar(&opts.open, "open", false, "open browser automatically")
	showHelp := fs.Bool("help", false, "show help")
	showHelpShort := fs.Bool("h", false, "show help")
	showVer := fs.Bool("version", false, "show version")
	showVerShort := fs.Bool("v", false, "show version")

	if err := fs.Parse(flagArgs); err != nil {
		os.Exit(2)
	}
	if *showHelp || *showHelpShort {
		opts.cmd = "help"
		return opts
	}
	if *showVer || *showVerShort {
		opts.cmd = "version"
		return opts
	}
	opts.restArgs = fs.Args()
	return opts
}

func applyOverrides(cfg config.Config, opts cliOptions) config.Config {
	if opts.host != "" {
		cfg.Host = opts.host
	}
	if opts.port > 0 {
		cfg.Port = opts.port
	}
	if opts.dataDir != "" {
		cfg.DataDir = opts.dataDir
		if os.Getenv("FG_WASM_PATH") == "" && os.Getenv("QWENWORK_WASM_PATH") == "" {
			cwd, _ := os.Getwd()
			exeDir := ""
			if exe, err := os.Executable(); err == nil {
				exeDir = filepath.Dir(exe)
			}
			_, cfg.WasmPath = config.ResolvePaths(cwd, exeDir, "", opts.dataDir)
		}
	}
	if opts.wasmPath != "" {
		cfg.WasmPath = opts.wasmPath
	}
	return cfg
}

func printUsage() {
	fmt.Print(`FluxGate — 千问办公单文件流式网关 (Claude Code / Codex / OpenAI 三协议栈)

用法:
  fluxgate [serve] [选项]        启动网关服务（默认）
  fluxgate login [--open]        终端完成千问办公设备扫码授权
  fluxgate claude [claude参数...]  一键注入环境并拉起 Claude Code（未运行网关时自动临时拉起）
  fluxgate env                   打印当前网关的环境变量导出片段
  fluxgate doctor                检查 WASM 签名组件、账号状态、令牌与端口健康度
  fluxgate version               打印版本信息

常用选项:
  -p, --port <端口>              指定监听端口（默认 4022，亦可用 PORT 环境变量）
      --host <地址>              指定监听地址（默认 127.0.0.1）
      --data <目录>              指定状态与日志目录（默认自动识别 ./data 或 ~/.config/fluxgate）
      --wasm <路径>              指定 qoder_auth_wasm_bg.wasm 路径
      --open                     自动在默认浏览器打开控制台免密引导页 / 授权页
  -h, --help                     显示帮助
`)
}

func initSigner(ctx context.Context, cfg config.Config) wasm.Signer {
	pool, err := wasm.NewPool(ctx, cfg.WasmPath, cfg.WasmPoolSize)
	if err != nil {
		return missingSigner{wasmPath: cfg.WasmPath, errMsg: err.Error()}
	}
	return pool
}

func localBaseURL(cfg config.Config) string {
	host := strings.TrimSpace(cfg.Host)
	if host == "" || host == "0.0.0.0" || host == "::" || host == "[::]" {
		host = "127.0.0.1"
	}
	return fmt.Sprintf("http://%s:%d", host, cfg.Port)
}

func runServe(cfg config.Config, openBrowser bool) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	stateStore, err := store.NewStateStore(cfg.DataDir, cfg.MachineID, cfg.AdminToken)
	if err != nil {
		fatalServeExit("[fluxgate] 初始化状态存储失败: %v", err)
	}
	panelAuth, err := store.NewPanelAuth(cfg.DataDir, cfg.PanelPassword)
	if err != nil {
		fatalServeExit("[fluxgate] 初始化控制台鉴权失败: %v", err)
	}
	defaultKey, keyCreated, err := stateStore.EnsureDefaultKey("default")
	if err != nil {
		log.Printf("[fluxgate] 自动生成默认令牌失败: %v", err)
	}

	signer := initSigner(ctx, cfg)
	ringLog := telemetry.NewRingLogger(cfg.DataDir, cfg.RingLogCapacity, cfg.LogFlushInterval)
	tb := netx.NewTransportBundle(cfg.DNSCacheTTL)
	upClient := upstream.NewClient(cfg, tb, signer, stateStore)
	srv := server.New(cfg, tb, upClient, stateStore, panelAuth, ringLog, web.Assets)

	addr := net.JoinHostPort(cfg.Host, strconv.Itoa(cfg.Port))
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		fatalServeExit("[fluxgate] 监听 %s 失败: %v（可用 -p 指定其他端口，或检查是否已有实例正在运行）", addr, err)
	}

	httpServer := &http.Server{
		Addr:              addr,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 15 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	baseURL := localBaseURL(cfg)
	_, hasAcc := stateStore.GetAccount()
	info := signer.Info()

	log.Printf("[fluxgate] listening   %s/v1  (data=%s)", baseURL, cfg.DataDir)
	log.Printf("[fluxgate] console     %s/admin", baseURL)
	log.Printf("[fluxgate] metrics     %s/metrics", baseURL)
	if info.OK {
		log.Printf("[fluxgate] wasm AOT    OK (pool=%d, sha256=%s, bytes=%d)", info.PoolSize, info.SHA256[:16], info.Bytes)
	} else {
		log.Printf("[fluxgate] wasm AOT    MISSING (%s)", info.Error)
		log.Printf("[fluxgate] 提示: 请将 qoder_auth_wasm_bg.wasm 放入 %s/ 或运行 ./start.sh 自动提取", cfg.DataDir)
	}
	if panelAuth.GeneratedPassword != "" {
		log.Printf("[fluxgate] 首次启动随机控制台密码: %s （请登录后按需修改）", panelAuth.GeneratedPassword)
	}
	if keyCreated && defaultKey.Key != "" {
		log.Printf("[fluxgate] 首次启动已生成默认 API Key: %s", defaultKey.Key)
	}
	if panelAuth.GeneratedPassword != "" || !hasAcc || openBrowser {
		bootTok := panelAuth.IssueBootToken()
		bootURL := baseURL + "/admin?boot=" + bootTok
		log.Printf("[fluxgate] 一次性免密直达控制台 (15分钟内单次有效): %s", bootURL)
		if openBrowser {
			go openBrowserURL(bootURL)
		}
	}
	if !hasAcc {
		log.Printf("[fluxgate] 尚未绑定千问办公账号，请在控制台点击「扫码授权登录」或运行: fluxgate login")
	}

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)

	errCh := make(chan error, 1)
	go func() {
		if serveErr := httpServer.Serve(ln); serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			errCh <- serveErr
		}
		close(errCh)
	}()

	select {
	case sig := <-sigCh:
		log.Printf("[fluxgate] 收到信号 %v，正在优雅排空在途 SSE 连接并刷盘…", sig)
	case serveErr := <-errCh:
		if serveErr != nil {
			fatalServeExit("[fluxgate] HTTP 服务异常退出: %v", serveErr)
		}
	}

	shutCtx, shutCancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer shutCancel()

	_ = httpServer.Shutdown(shutCtx)
	tb.Transport.CloseIdleConnections()
	ringLog.Close()
	_ = stateStore.Flush()
	_ = signer.Close(shutCtx)
	log.Printf("[fluxgate] 已安全退出")
}

func runLogin(cfg config.Config, openBrowser bool) int {
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	stateStore, err := store.NewStateStore(cfg.DataDir, cfg.MachineID, cfg.AdminToken)
	if err != nil {
		fmt.Fprintf(os.Stderr, "[fluxgate] 初始化状态存储失败: %v\n", err)
		return 1
	}
	_, _, _ = stateStore.EnsureDefaultKey("default")

	tb := netx.NewTransportBundle(cfg.DNSCacheTTL)
	defer tb.Transport.CloseIdleConnections()
	upClient := upstream.NewClient(cfg, tb, missingSigner{}, stateStore)

	flow := upstream.StartPKCELogin(cfg, stateStore.MachineID())
	fmt.Println("请在浏览器打开以下链接完成千问办公账号授权：")
	fmt.Println()
	fmt.Println(" ", flow.URL)
	fmt.Println()
	if openBrowser {
		openBrowserURL(flow.URL)
	}
	fmt.Println("正在等待授权完成（按 Ctrl+C 取消）…")

	deadline := time.Now().Add(5 * time.Minute)
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()

	for time.Now().Before(deadline) {
		acc, done, pollErr := upClient.PollPKCELogin(ctx, flow)
		if pollErr != nil {
			if ctx.Err() != nil {
				fmt.Fprintln(os.Stderr, "\n已取消授权")
				return 130
			}
			fmt.Fprintf(os.Stderr, "\n轮询失败: %v\n", pollErr)
			return 1
		}
		if done && acc != nil {
			if err := stateStore.SetAccount(*acc); err != nil {
				fmt.Fprintf(os.Stderr, "保存账号失败: %v\n", err)
				return 1
			}
			label := acc.Email
			if label == "" {
				label = acc.UID
			}
			fmt.Printf("✓ 授权成功！账号: %s (套餐: %s, 状态: %s)\n", label, acc.Plan, acc.Status)
			if acc.Quota != nil && acc.Quota.Remaining != nil {
				fmt.Printf("  当前配额余量: %.0f\n", *acc.Quota.Remaining)
			}
			return 0
		}
		select {
		case <-ctx.Done():
			fmt.Fprintln(os.Stderr, "\n已取消授权")
			return 130
		case <-ticker.C:
		}
	}

	fmt.Fprintln(os.Stderr, "授权超时（5 分钟未完成），请重新运行 fluxgate login")
	return 1
}

func runDoctor(cfg config.Config) int {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	fmt.Printf("FluxGate v%s 环境自检\n", version)
	fmt.Printf("  数据目录: %s\n", cfg.DataDir)
	fmt.Printf("  WASM路径: %s\n", cfg.WasmPath)

	signer := initSigner(ctx, cfg)
	defer signer.Close(ctx)
	info := signer.Info()
	if info.OK {
		fmt.Printf("  [OK]     WASM 签名池就绪 (pool=%d, sha256=%s, bytes=%d)\n", info.PoolSize, info.SHA256[:16], info.Bytes)
	} else {
		fmt.Printf("  [缺失]   WASM 不可用: %s\n", info.Error)
	}

	stateStore, err := store.NewStateStore(cfg.DataDir, cfg.MachineID, cfg.AdminToken)
	if err != nil {
		fmt.Printf("  [失败]   读取状态文件失败: %v\n", err)
		return 1
	}

	if acc, ok := stateStore.GetAccount(); ok {
		label := acc.Email
		if label == "" {
			label = acc.UID
		}
		expIn := time.Until(time.UnixMilli(acc.AccessExpires)).Round(time.Second)
		fmt.Printf("  [OK]     千问账号: %s (status=%s, access剩余=%s, hasRefresh=%v)\n", label, acc.Status, expIn, acc.Refresh != "")
	} else {
		fmt.Printf("  [未绑定] 千问账号尚未授权（运行 ./fluxgate login 或在 Web 控制台扫码）\n")
	}

	keys := stateStore.ListKeys(true)
	activeCount := 0
	for _, k := range keys {
		if !k.Disabled {
			activeCount++
		}
	}
	if activeCount > 0 {
		fmt.Printf("  [OK]     API 令牌: %d 个启用 (%s)\n", activeCount, keys[0].Key)
	} else {
		fmt.Printf("  [警告]   当前无启用中的 API 令牌\n")
	}

	healthURL := localBaseURL(cfg) + "/health"
	if ok, msg := probeHealth(healthURL); ok {
		fmt.Printf("  [运行中] 网关已在线: %s (%s)\n", localBaseURL(cfg), msg)
	} else {
		addr := net.JoinHostPort(cfg.Host, strconv.Itoa(cfg.Port))
		if ln, lErr := net.Listen("tcp", addr); lErr == nil {
			_ = ln.Close()
			fmt.Printf("  [空闲]   端口 %s 可用（未启动服务）\n", addr)
		} else {
			fmt.Printf("  [占用]   端口 %s 已被其他进程占用: %v\n", addr, lErr)
		}
	}
	return 0
}

func runEnv(cfg config.Config) int {
	stateStore, err := store.NewStateStore(cfg.DataDir, cfg.MachineID, cfg.AdminToken)
	if err != nil {
		fmt.Fprintf(os.Stderr, "[fluxgate] 读取状态失败: %v\n", err)
		return 1
	}
	key, created, err := stateStore.EnsureDefaultKey("default")
	if err != nil {
		fmt.Fprintf(os.Stderr, "[fluxgate] 生成默认令牌失败: %v\n", err)
		return 1
	}
	if created {
		fmt.Fprintf(os.Stderr, "# 已自动生成默认令牌 (%s)\n", key.Name)
	}
	base := localBaseURL(cfg)
	fmt.Printf("export ANTHROPIC_BASE_URL=%q\n", base)
	fmt.Printf("export ANTHROPIC_API_KEY=%q\n", key.Key)
	fmt.Printf("export FLUXGATE_API_KEY=%q\n", key.Key)
	return 0
}

func runClaude(cfg config.Config, claudeArgs []string) int {
	claudeBin, err := exec.LookPath("claude")
	if err != nil {
		fmt.Fprintln(os.Stderr, "[fluxgate] 未在 PATH 中找到 `claude` CLI，请先安装 Claude Code")
		return 1
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	stateStore, err := store.NewStateStore(cfg.DataDir, cfg.MachineID, cfg.AdminToken)
	if err != nil {
		fmt.Fprintf(os.Stderr, "[fluxgate] 初始化状态失败: %v\n", err)
		return 1
	}
	key, created, err := stateStore.EnsureDefaultKey("default")
	if err != nil {
		fmt.Fprintf(os.Stderr, "[fluxgate] 生成默认令牌失败: %v\n", err)
		return 1
	}
	if key.Disabled {
		fmt.Fprintln(os.Stderr, "[fluxgate] 当前没有启用中的 API 令牌，请在控制台启用或新建后再试")
		return 1
	}
	if created {
		fmt.Fprintf(os.Stderr, "[fluxgate] 已自动创建默认令牌: %s\n", key.Key)
	}
	if _, hasAcc := stateStore.GetAccount(); !hasAcc {
		fmt.Fprintln(os.Stderr, "[fluxgate] 尚未绑定千问办公账号，请先运行: ./fluxgate login")
		return 1
	}

	baseURL := localBaseURL(cfg)
	var cleanup func()

	if ok, _ := probeHealth(baseURL + "/health"); !ok {
		panelAuth, pErr := store.NewPanelAuth(cfg.DataDir, cfg.PanelPassword)
		if pErr != nil {
			fmt.Fprintf(os.Stderr, "[fluxgate] 初始化控制台鉴权失败: %v\n", pErr)
			return 1
		}
		signer := initSigner(ctx, cfg)
		if !signer.Info().OK {
			fmt.Fprintf(os.Stderr, "[fluxgate] 缺失签名组件 %s: %s\n", cfg.WasmPath, signer.Info().Error)
			return 1
		}
		ringLog := telemetry.NewRingLogger(cfg.DataDir, cfg.RingLogCapacity, cfg.LogFlushInterval)
		tb := netx.NewTransportBundle(cfg.DNSCacheTTL)
		upClient := upstream.NewClient(cfg, tb, signer, stateStore)
		srv := server.New(cfg, tb, upClient, stateStore, panelAuth, ringLog, web.Assets)

		addr := net.JoinHostPort(cfg.Host, strconv.Itoa(cfg.Port))
		ln, lErr := net.Listen("tcp", addr)
		if lErr != nil {
			fmt.Fprintf(os.Stderr, "[fluxgate] 临时启动网关失败 (%s): %v\n", addr, lErr)
			return 1
		}
		httpServer := &http.Server{
			Addr:              addr,
			Handler:           srv.Handler(),
			ReadHeaderTimeout: 15 * time.Second,
			IdleTimeout:       120 * time.Second,
		}
		go func() { _ = httpServer.Serve(ln) }()
		fmt.Fprintf(os.Stderr, "[fluxgate] 已自动拉起本机网关 %s (控制台 %s/admin)\n", baseURL, baseURL)

		cleanup = func() {
			shutCtx, shutCancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer shutCancel()
			_ = httpServer.Shutdown(shutCtx)
			tb.Transport.CloseIdleConnections()
			ringLog.Close()
			_ = stateStore.Flush()
			_ = signer.Close(shutCtx)
		}
	} else {
		fmt.Fprintf(os.Stderr, "[fluxgate] 复用运行中的网关 %s\n", baseURL)
	}
	if cleanup != nil {
		defer cleanup()
	}

	cmd := exec.Command(claudeBin, claudeArgs...)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.Env = append(os.Environ(),
		"ANTHROPIC_BASE_URL="+baseURL,
		"ANTHROPIC_API_KEY="+key.Key,
	)
	if err := cmd.Run(); err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return exitErr.ExitCode()
		}
		fmt.Fprintf(os.Stderr, "[fluxgate] 启动 claude 失败: %v\n", err)
		return 1
	}
	return 0
}

func probeHealth(healthURL string) (bool, string) {
	c := &http.Client{Timeout: 1200 * time.Millisecond}
	resp, err := c.Get(healthURL)
	if err != nil {
		return false, ""
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false, ""
	}
	var payload struct {
		OK      bool `json:"ok"`
		WASM    bool `json:"wasm"`
		Account bool `json:"account"`
	}
	if json.NewDecoder(resp.Body).Decode(&payload) == nil && payload.OK {
		return true, fmt.Sprintf("wasm=%v account=%v", payload.WASM, payload.Account)
	}
	return false, ""
}

func fatalServeExit(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	log.Print(msg)
	if runtime.GOOS == "windows" && len(os.Args) <= 1 {
		fmt.Fprint(os.Stderr, "\n按回车键退出...")
		_, _ = bufio.NewReader(os.Stdin).ReadString('\n')
	}
	os.Exit(1)
}

func openBrowserURL(targetURL string) {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", targetURL)
	case "windows":
		// Use rundll32 directly instead of `cmd /c start`, which splits URLs at unescaped `&`
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", targetURL)
	default:
		if os.Getenv("DISPLAY") == "" && os.Getenv("WAYLAND_DISPLAY") == "" {
			return
		}
		if _, err := exec.LookPath("xdg-open"); err != nil {
			return
		}
		cmd = exec.Command("xdg-open", targetURL)
	}
	_ = cmd.Start()
}
