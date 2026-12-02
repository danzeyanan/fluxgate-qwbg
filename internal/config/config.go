package config

import (
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

const (
	DefaultGatewayURL     = "https://gateway.qwenwork.cn"
	DefaultClientID       = "e883ade2-e6e3-4d6d-adf7-f92ceff5fdcb"
	DefaultRedirectURI    = "qwenwork-cn://"
	DefaultClientVersion  = "2.0.2"
	DefaultReleaseVersion = "2.0.2-26111601"
)

type Config struct {
	Host string
	Port int

	DataDir       string
	WasmPath      string
	AdminToken    string
	PanelPassword string

	GatewayURL     string
	ClientID       string
	RedirectURI    string
	ClientVersion  string
	ReleaseVersion string
	MachineID      string
	Platform       string
	Arch           string

	// Networking & streaming state machine parameters
	HeaderTimeout       time.Duration // Total ceiling waiting for first meaningful token (default 180s)
	EarlyKeepaliveDelay time.Duration // Phase 1 -> Phase 2 SSE heartbeat switch threshold (default 15s)
	KeepaliveInterval   time.Duration // SSE ": fluxgate-keepalive" interval in Phase 2 (default 15s)
	StreamIdleTimeout   time.Duration // Max silence between chunks after stream starts (default 120s)
	MaxRequestDuration  time.Duration // Absolute cap per inference request (default 10m)

	// Protocol & anti-degradation parameters
	DefaultReasoning   bool // Enable upstream thinking by default unless explicitly disabled (default true)
	ReasoningVaultSize int  // Bounded in-memory LRU entries for tool_call reasoning backfill (default 512)

	// Traffic governance parameters
	ModelCooldown     time.Duration // Base cooldown duration when a model hits 429 (default 60s)
	RateLimitRPS      float64       // Downstream token bucket refill rate per API key (default 20 req/s)
	RateLimitBurst    int           // Downstream token bucket burst capacity per API key (default 40)
	DNSCacheTTL       time.Duration // In-memory DNS cache TTL (default 5m)
	WasmPoolSize      int           // Number of pre-instantiated AOT WASM signers
	RingLogCapacity   int           // In-memory ring buffer entries (default 2048)
	LogFlushInterval  time.Duration // Async batch disk flush interval (default 2s)
}

func Load() Config {
	cwd, _ := os.Getwd()
	exeDir := ""
	if exe, err := os.Executable(); err == nil {
		exeDir = filepath.Dir(exe)
	}
	userCfgDir, _ := os.UserConfigDir()
	dataDir, wasmDefault := ResolvePaths(cwd, exeDir, userCfgDir, os.Getenv("FG_DATA_DIR"))

	poolSize := envInt("FG_WASM_POOL_SIZE", min(max(runtime.GOMAXPROCS(0), 2), 8))

	return Config{
		Host:                envStr("HOST", "127.0.0.1"),
		Port:                envInt("PORT", 4022),
		DataDir:             dataDir,
		WasmPath:            envStr("FG_WASM_PATH", envStr("QWENWORK_WASM_PATH", wasmDefault)),
		AdminToken:          strings.TrimSpace(os.Getenv("ADMIN_TOKEN")),
		PanelPassword:       os.Getenv("PANEL_PASSWORD"),
		GatewayURL:          strings.TrimRight(envStr("FG_GATEWAY_URL", DefaultGatewayURL), "/"),
		ClientID:            envStr("FG_CLIENT_ID", DefaultClientID),
		RedirectURI:         envStr("FG_REDIRECT_URI", DefaultRedirectURI),
		ClientVersion:       envStr("FG_CLIENT_VERSION", envStr("QWENWORK_CLIENT_VERSION", DefaultClientVersion)),
		ReleaseVersion:      envStr("FG_RELEASE_VERSION", envStr("QWENWORK_RELEASE_VERSION", DefaultReleaseVersion)),
		MachineID:           strings.TrimSpace(envStr("FG_MACHINE_ID", os.Getenv("QWENWORK_MACHINE_ID"))),
		Platform:            envStr("FG_PLATFORM", normalizePlatform(runtime.GOOS)),
		Arch:                envStr("FG_ARCH", normalizeArch(runtime.GOARCH)),
		HeaderTimeout:       time.Duration(envInt("FG_HEADER_TIMEOUT_MS", 180000)) * time.Millisecond,
		EarlyKeepaliveDelay: time.Duration(envInt("FG_EARLY_KEEPALIVE_MS", 15000)) * time.Millisecond,
		KeepaliveInterval:   time.Duration(envInt("FG_KEEPALIVE_INTERVAL_MS", 15000)) * time.Millisecond,
		StreamIdleTimeout:   time.Duration(envInt("FG_STREAM_IDLE_MS", 120000)) * time.Millisecond,
		MaxRequestDuration:  time.Duration(envInt("FG_MAX_REQUEST_MS", 600000)) * time.Millisecond,
		DefaultReasoning:    envBoolDefaultTrue("FG_DEFAULT_REASONING"),
		ReasoningVaultSize:  envInt("FG_REASONING_VAULT_SIZE", 512),
		ModelCooldown:       time.Duration(envInt("FG_MODEL_COOLDOWN_MS", 60000)) * time.Millisecond,
		RateLimitRPS:        envFloat("FG_RATELIMIT_RPS", 20),
		RateLimitBurst:      envInt("FG_RATELIMIT_BURST", 40),
		DNSCacheTTL:         time.Duration(envInt("FG_DNS_CACHE_TTL_SEC", 300)) * time.Second,
		WasmPoolSize:        poolSize,
		RingLogCapacity:     envInt("FG_RINGLOG_CAPACITY", 2048),
		LogFlushInterval:    time.Duration(envInt("FG_LOG_FLUSH_MS", 2000)) * time.Millisecond,
	}
}

// normalizePlatform maps Go GOOS names to Electron/Node process.platform conventions.
func normalizePlatform(goos string) string {
	switch goos {
	case "windows":
		return "win32"
	case "darwin":
		return "darwin"
	default:
		return "linux"
	}
}

// normalizeArch maps Go GOARCH names to Electron/Node process.arch conventions.
func normalizeArch(goarch string) string {
	switch goarch {
	case "amd64":
		return "x64"
	case "arm64":
		return "arm64"
	default:
		return goarch
	}
}

func envStr(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func envInt(key string, fallback int) int {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return fallback
	}
	if n, err := strconv.Atoi(v); err == nil {
		return n
	}
	return fallback
}

func envFloat(key string, fallback float64) float64 {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return fallback
	}
	if f, err := strconv.ParseFloat(v, 64); err == nil {
		return f
	}
	return fallback
}

func envBoolDefaultTrue(key string) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(key))) {
	case "0", "false", "off", "no":
		return false
	default:
		return true
	}
}

const WasmFileName = "qoder_auth_wasm_bg.wasm"

// ResolvePaths picks the persistent data directory and locates qoder_auth_wasm_bg.wasm
// cleanly regardless of the caller's working directory:
//  1. FG_DATA_DIR override (if provided)
//  2. Portable ./data when running inside a directory/repo that already holds data/ or the WASM file
//  3. Portable <exeDir>/data when placed alongside the binary
//  4. OS user config directory (e.g. ~/.config/fluxgate)
func ResolvePaths(cwd, exeDir, userConfigDir, overrideDataDir string) (dataDir, wasmPath string) {
	dataDir = strings.TrimSpace(overrideDataDir)
	if dataDir == "" {
		switch {
		case cwd != "" && (dirExists(filepath.Join(cwd, "data")) || fileExists(filepath.Join(cwd, WasmFileName))):
			dataDir = filepath.Join(cwd, "data")
		case exeDir != "" && (dirExists(filepath.Join(exeDir, "data")) || fileExists(filepath.Join(exeDir, WasmFileName))):
			dataDir = filepath.Join(exeDir, "data")
		case strings.TrimSpace(userConfigDir) != "":
			dataDir = filepath.Join(userConfigDir, "fluxgate")
		default:
			dataDir = filepath.Join(cwd, "data")
		}
	}

	candidates := []string{
		filepath.Join(dataDir, WasmFileName),
		filepath.Join(cwd, WasmFileName),
		filepath.Join(cwd, "data", WasmFileName),
	}
	if exeDir != "" {
		candidates = append(candidates,
			filepath.Join(exeDir, "data", WasmFileName),
			filepath.Join(exeDir, WasmFileName),
		)
	}
	candidates = append(candidates, defaultClientWasmPaths()...)

	for _, c := range candidates {
		if c != "" && fileExists(c) {
			return dataDir, c
		}
	}
	return dataDir, filepath.Join(dataDir, WasmFileName)
}

func defaultClientWasmPaths() []string {
	switch runtime.GOOS {
	case "darwin":
		return []string{
			"/Applications/QwenWork.app/Contents/Resources/qoder-auth-wasm/" + WasmFileName,
			"/Applications/QwenWorkCN.app/Contents/Resources/qoder-auth-wasm/" + WasmFileName,
		}
	case "windows":
		var roots []string
		for _, envKey := range []string{"LOCALAPPDATA", "ProgramFiles", "ProgramFiles(x86)"} {
			if base := os.Getenv(envKey); base != "" {
				for _, folder := range []string{
					filepath.Join("Programs", "QwenWorkCN"),
					"QwenWorkCN",
					filepath.Join("Programs", "QwenWork"),
					"QwenWork",
				} {
					roots = append(roots, filepath.Join(base, folder, "resources", "qoder-auth-wasm", WasmFileName))
				}
			}
		}
		return roots
	default:
		home, _ := os.UserHomeDir()
		paths := []string{
			"/opt/apps/QwenWorkCN/resources/qoder-auth-wasm/" + WasmFileName,
			"/opt/QwenWorkCN/resources/qoder-auth-wasm/" + WasmFileName,
			"/opt/qwenworkcn/resources/qoder-auth-wasm/" + WasmFileName,
			"/opt/QwenWork/resources/qoder-auth-wasm/" + WasmFileName,
		}
		if home != "" {
			paths = append(paths, filepath.Join(home, ".local", "share", "qwenworkcn", "resources", "qoder-auth-wasm", WasmFileName))
		}
		return paths
	}
}

func fileExists(p string) bool {
	info, err := os.Stat(p)
	return err == nil && !info.IsDir()
}

func dirExists(p string) bool {
	info, err := os.Stat(p)
	return err == nil && info.IsDir()
}
