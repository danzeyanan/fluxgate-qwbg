package upstream

import (
	"strings"

	"github.com/danzeyanan/fluxgate-qwbg/internal/protocol"
	"github.com/danzeyanan/fluxgate-qwbg/internal/store"
)

type ModelSpec struct {
	PublicID        string `json:"id"`
	UpstreamKey     string `json:"upstream"`
	Name            string `json:"name"`
	ContextLength   int    `json:"contextLength"`
	MaxOutputTokens int    `json:"maxOutputTokens"`
	Reasoning       bool   `json:"reasoning"`
}

const (
	DefaultContextLength   = 131072
	DefaultMaxOutputTokens = 8192
	MaxClampedOutputTokens = 32000
)

var publicCatalog = []ModelSpec{
	{PublicID: "qwen3.8max", UpstreamKey: "qwork-advanced", Name: "千问办公 · 高级 (Qwen3.8-Max)", ContextLength: DefaultContextLength, MaxOutputTokens: DefaultMaxOutputTokens, Reasoning: true},
	{PublicID: "qwen3.8", UpstreamKey: "qwork-advanced", Name: "千问办公 · 高级", ContextLength: DefaultContextLength, MaxOutputTokens: DefaultMaxOutputTokens, Reasoning: true},
	{PublicID: "qwen3.8-max", UpstreamKey: "qwen3.8-max-preview", Name: "Qwen3.8-Max", ContextLength: DefaultContextLength, MaxOutputTokens: DefaultMaxOutputTokens, Reasoning: true},
	{PublicID: "qwen3.8-max-preview", UpstreamKey: "qwen3.8-max-preview", Name: "Qwen3.8-Max (预览)", ContextLength: DefaultContextLength, MaxOutputTokens: DefaultMaxOutputTokens, Reasoning: true},
	{PublicID: "deepseek-v4.1-flash", UpstreamKey: "deepseek-flash", Name: "DeepSeek V4.1 Flash", ContextLength: DefaultContextLength, MaxOutputTokens: DefaultMaxOutputTokens, Reasoning: true},
	{PublicID: "deepseek-v4-flash", UpstreamKey: "deepseek-flash", Name: "DeepSeek V4 Flash", ContextLength: DefaultContextLength, MaxOutputTokens: DefaultMaxOutputTokens, Reasoning: true},
	{PublicID: "deepseek-flash", UpstreamKey: "deepseek-flash", Name: "DeepSeek Flash", ContextLength: DefaultContextLength, MaxOutputTokens: DefaultMaxOutputTokens, Reasoning: true},
	{PublicID: "deepseek-v4-pro", UpstreamKey: "deepseek-v4-pro", Name: "DeepSeek V4 Pro", ContextLength: DefaultContextLength, MaxOutputTokens: DefaultMaxOutputTokens, Reasoning: true},
	{PublicID: "glm-5.3", UpstreamKey: "glm-5.3", Name: "GLM-5.3", ContextLength: DefaultContextLength, MaxOutputTokens: DefaultMaxOutputTokens, Reasoning: true},
	{PublicID: "glm-5.3-flash", UpstreamKey: "glm-5.3-flash", Name: "GLM-5.3-Flash", ContextLength: DefaultContextLength, MaxOutputTokens: DefaultMaxOutputTokens, Reasoning: true},
	{PublicID: "glm-5.4", UpstreamKey: "glm-5.4", Name: "GLM-5.4", ContextLength: DefaultContextLength, MaxOutputTokens: DefaultMaxOutputTokens, Reasoning: true},
	{PublicID: "kimi-k3.1-pro", UpstreamKey: "kimi-k3.1-pro", Name: "Kimi-K3.1-Pro", ContextLength: DefaultContextLength, MaxOutputTokens: DefaultMaxOutputTokens, Reasoning: true},
	{PublicID: "minimax-m3.1-flash", UpstreamKey: "minimax-m3.1-flash", Name: "MiniMax-M3.1-Flash", ContextLength: DefaultContextLength, MaxOutputTokens: DefaultMaxOutputTokens, Reasoning: true},
	{PublicID: "step-5", UpstreamKey: "step-5", Name: "Step-5", ContextLength: DefaultContextLength, MaxOutputTokens: DefaultMaxOutputTokens, Reasoning: true},
	{PublicID: "qwen4-max", UpstreamKey: "qwen4-max", Name: "Qwen4-Max", ContextLength: DefaultContextLength, MaxOutputTokens: DefaultMaxOutputTokens, Reasoning: true},
	{PublicID: "qwen4-max-preview", UpstreamKey: "qwen4-max", Name: "Qwen4-Max (预览)", ContextLength: DefaultContextLength, MaxOutputTokens: DefaultMaxOutputTokens, Reasoning: true},
	{PublicID: "qwenwork-lite", UpstreamKey: "lite", Name: "千问办公 · 经济", ContextLength: DefaultContextLength, MaxOutputTokens: DefaultMaxOutputTokens, Reasoning: true},
	{PublicID: "qwenwork-standard", UpstreamKey: "flash", Name: "千问办公 · 标准", ContextLength: DefaultContextLength, MaxOutputTokens: DefaultMaxOutputTokens, Reasoning: true},
	{PublicID: "qwenwork-advanced", UpstreamKey: "pro", Name: "千问办公 · 高级(Pro)", ContextLength: DefaultContextLength, MaxOutputTokens: DefaultMaxOutputTokens, Reasoning: true},
	{PublicID: "qwenwork-ultimate", UpstreamKey: "flagship", Name: "千问办公 · 旗舰", ContextLength: DefaultContextLength, MaxOutputTokens: DefaultMaxOutputTokens, Reasoning: true},
}

// restrictedCompatModels remain resolvable if explicitly requested by callers/aliases,
// but are omitted from GET /v1/models and WebUI selectors since standard/enterprise plans return 403.
var restrictedCompatModels = []ModelSpec{
	{PublicID: "qwen3.6-plus", UpstreamKey: "q35model_preview", Name: "Qwen3.6-Plus", ContextLength: DefaultContextLength, MaxOutputTokens: DefaultMaxOutputTokens, Reasoning: true},
	{PublicID: "step-5-preview", UpstreamKey: "step-5-preview", Name: "Step-5-Preview", ContextLength: DefaultContextLength, MaxOutputTokens: DefaultMaxOutputTokens, Reasoning: true},
	{PublicID: "qwenwork-enterprise", UpstreamKey: "safety", Name: "千问办公 · 企业专属", ContextLength: DefaultContextLength, MaxOutputTokens: DefaultMaxOutputTokens, Reasoning: true},
}

var (
	exactModelMap = make(map[string]ModelSpec, len(publicCatalog)+len(restrictedCompatModels))
	lowerModelMap = make(map[string]ModelSpec, len(publicCatalog)+len(restrictedCompatModels))
)

func init() {
	for _, m := range restrictedCompatModels {
		exactModelMap[m.PublicID] = m
		lowerModelMap[strings.ToLower(m.PublicID)] = m
	}
	for _, m := range publicCatalog {
		exactModelMap[m.PublicID] = m
		lowerModelMap[strings.ToLower(m.PublicID)] = m
	}
}

func Catalog() []ModelSpec {
	out := make([]ModelSpec, len(publicCatalog))
	copy(out, publicCatalog)
	return out
}

func ResolveModelWithHint(name string) (ModelSpec, string, bool) {
	clean, hint := protocol.ParseModelAndSuffix(name)
	if clean == "" {
		return ModelSpec{}, "", false
	}
	if m, ok := exactModelMap[clean]; ok {
		return m, hint, true
	}
	m, ok := lowerModelMap[strings.ToLower(clean)]
	if !ok {
		return ModelSpec{}, "", false
	}
	return m, hint, true
}

func ResolveModel(name string) (ModelSpec, bool) {
	spec, _, ok := ResolveModelWithHint(name)
	return spec, ok
}

// RouteModel resolves built-in QwenWork models first, then user-defined CustomAliases,
// and finally maps external Claude Code / OpenAI / Codex model families onto the user's
// configured DefaultProModel or DefaultFastModel.
func RouteModel(rawName string, routing store.RoutingSettings) (spec ModelSpec, suffixHint string, routed bool, ok bool) {
	clean, callerHint := protocol.ParseModelAndSuffix(rawName)
	if clean == "" {
		return ModelSpec{}, "", false, false
	}

	// (b) Built-in QwenWork models
	if m, exists := exactModelMap[clean]; exists {
		return m, callerHint, false, true
	}
	lowerClean := strings.ToLower(clean)
	if m, exists := lowerModelMap[lowerClean]; exists {
		return m, callerHint, false, true
	}

	// (c) User-configured custom aliases
	if len(routing.CustomAliases) > 0 {
		target, hasAlias := routing.CustomAliases[lowerClean]
		if !hasAlias {
			for k, v := range routing.CustomAliases {
				if strings.EqualFold(strings.TrimSpace(k), clean) {
					target = v
					hasAlias = true
					break
				}
			}
		}
		if hasAlias && strings.TrimSpace(target) != "" {
			if m, aliasHint, valid := ResolveModelWithHint(target); valid {
				finalHint := callerHint
				if finalHint == "" {
					finalHint = aliasHint
				}
				return m, finalHint, true, true
			}
		}
	}

	// Reject malformed `:unknown_suffix` strings rather than matching substring heuristics
	if strings.Contains(lowerClean, ":") {
		return ModelSpec{}, "", false, false
	}

	resolveConfigured := func(configured, fallbackID string) (ModelSpec, string, bool) {
		if strings.TrimSpace(configured) != "" {
			if m, h, valid := ResolveModelWithHint(configured); valid {
				return m, h, true
			}
		}
		return ResolveModelWithHint(fallbackID)
	}

	// (d1) Lightweight / fast model families (e.g. claude-haiku-4-5, gpt-4o-mini, o4-mini, codex-mini)
	for _, kw := range []string{"haiku", "mini", "nano", "flash", "small"} {
		if strings.Contains(lowerClean, kw) {
			if m, cfgHint, valid := resolveConfigured(routing.DefaultFastModel, "deepseek-flash"); valid {
				finalHint := callerHint
				if finalHint == "" {
					if routing.FastModelDisableThinking {
						finalHint = "nothink"
					} else {
						finalHint = cfgHint
					}
				}
				return m, finalHint, true, true
			}
		}
	}

	// (d2) Flagship / pro model families (e.g. claude-sonnet-*, claude-opus-*, gpt-5*, o1*, o3*, codex*)
	isPro := false
	for _, pfx := range []string{"claude-", "gpt-", "o1", "o3", "o4", "codex"} {
		if strings.HasPrefix(lowerClean, pfx) {
			isPro = true
			break
		}
	}
	if !isPro && (strings.Contains(lowerClean, "sonnet") || strings.Contains(lowerClean, "opus")) {
		isPro = true
	}
	if isPro {
		if m, cfgHint, valid := resolveConfigured(routing.DefaultProModel, "qwen3.8max"); valid {
			finalHint := callerHint
			if finalHint == "" {
				finalHint = cfgHint
			}
			return m, finalHint, true, true
		}
	}

	return ModelSpec{}, "", false, false
}
