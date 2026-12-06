package protocol

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

const (
	DefaultMaxTokens = 8192
	MaxClampedTokens = 32000
)

// ThinkingSpec represents unified reasoning configuration resolved across SDK dialects.
type ThinkingSpec struct {
	Enabled      bool
	Effort       string
	BudgetTokens int
}

// NormalizedRequest holds a validated, canonicalized OpenAI-compatible chat request
// ready for QwenWork upstream envelope assembly.
type NormalizedRequest struct {
	CleanModel        string
	Thinking          ThinkingSpec
	System            string
	LastUserText      string
	ImageURLs         []string
	Messages          []map[string]any
	Tools             []any
	MaxTokens         int
	Parameters        map[string]any
	ToolChoice        any
	ParallelToolCalls any
	Stream            bool
}

// ParseModelAndSuffix splits an optional case-insensitive trailing thinking suffix
// (:nothink, :off, :none, :low, :medium, :high, :xhigh) from rawModel.
func ParseModelAndSuffix(rawModel string) (cleanModel string, suffixHint string) {
	trimmed := strings.TrimSpace(rawModel)
	idx := strings.LastIndexByte(trimmed, ':')
	if idx <= 0 {
		return trimmed, ""
	}
	base := strings.TrimSpace(trimmed[:idx])
	if base == "" {
		return trimmed, ""
	}
	suffix := strings.ToLower(strings.TrimSpace(trimmed[idx+1:]))
	switch suffix {
	case "nothink", "off", "none", "low", "medium", "high", "xhigh":
		return base, suffix
	default:
		return trimmed, ""
	}
}

// ResolveThinkingConfig resolves reasoning settings from model suffix hints and
// six common SDK dialects with strict precedence:
// (a) suffixHint (:nothink/:off/:none -> disabled; :low/:medium/:high/:xhigh -> enabled+effort)
// (b) OpenAI reasoning_effort string
// (c) reasoning object ({effort, enabled})
// (d) thinking object ({type: "enabled"|"disabled", budget_tokens}) or string thinking
// (e) enable_thinking bool + thinking_budget / thinking_token_budget / thinking_budget_tokens int
// (f) chat_template_kwargs.enable_thinking bool
// (g) fallback Enabled: defaultReasoning
func ResolveThinkingConfig(rawReq map[string]any, suffixHint string, defaultReasoning bool) ThinkingSpec {
	hint := strings.ToLower(strings.TrimSpace(suffixHint))
	if hint == "" && rawReq != nil {
		if rawModel, ok := rawReq["model"].(string); ok {
			_, hint = ParseModelAndSuffix(rawModel)
		}
	}

	topBudget := extractTopLevelBudget(rawReq)

	// (a) suffixHint
	switch hint {
	case "nothink", "off", "none":
		return ThinkingSpec{Enabled: false}
	case "low", "medium", "high", "xhigh":
		return ThinkingSpec{Enabled: true, Effort: hint, BudgetTokens: topBudget}
	}

	if rawReq == nil {
		return ThinkingSpec{Enabled: defaultReasoning}
	}

	// (b) OpenAI reasoning_effort string
	if reRaw, exists := rawReq["reasoning_effort"]; exists && reRaw != nil {
		if reStr, ok := reRaw.(string); ok {
			val := strings.ToLower(strings.TrimSpace(reStr))
			if val != "" {
				if isDisableWord(val) {
					return ThinkingSpec{Enabled: false}
				}
				if isEnableWord(val) {
					return ThinkingSpec{Enabled: true, BudgetTokens: topBudget}
				}
				return ThinkingSpec{Enabled: true, Effort: normalizeEffortValue(val), BudgetTokens: topBudget}
			}
		}
	}

	// (c) reasoning object ({effort string, enabled bool})
	if rRaw, exists := rawReq["reasoning"]; exists && rRaw != nil {
		switch rVal := rRaw.(type) {
		case map[string]any:
			enabledVal, hasEnabled := parseBool(rVal["enabled"])
			effStr := strings.ToLower(strings.TrimSpace(asString(rVal["effort"])))
			budget := firstPositiveInt(rVal["budget_tokens"], rVal["max_tokens"])
			if budget == 0 {
				budget = topBudget
			}
			if hasEnabled && !enabledVal {
				return ThinkingSpec{Enabled: false}
			}
			if effStr != "" {
				if isDisableWord(effStr) {
					return ThinkingSpec{Enabled: false}
				}
				if isEnableWord(effStr) {
					return ThinkingSpec{Enabled: true, BudgetTokens: budget}
				}
				return ThinkingSpec{Enabled: true, Effort: normalizeEffortValue(effStr), BudgetTokens: budget}
			}
			if hasEnabled && enabledVal {
				return ThinkingSpec{Enabled: true, BudgetTokens: budget}
			}
			if budget > 0 {
				return ThinkingSpec{Enabled: true, BudgetTokens: budget}
			}
		case bool:
			if !rVal {
				return ThinkingSpec{Enabled: false}
			}
			return ThinkingSpec{Enabled: true, BudgetTokens: topBudget}
		}
	}

	// (d) thinking object ({type: "enabled"|"disabled", budget_tokens: int}) or string thinking
	if tRaw, exists := rawReq["thinking"]; exists && tRaw != nil {
		switch tVal := tRaw.(type) {
		case map[string]any:
			tType := strings.ToLower(strings.TrimSpace(asString(tVal["type"])))
			budget := firstPositiveInt(tVal["budget_tokens"], tVal["max_tokens"])
			if budget == 0 {
				budget = topBudget
			}
			eff := normalizeEffortValue(strings.ToLower(strings.TrimSpace(asString(tVal["effort"]))))
			if isDisableWord(tType) {
				return ThinkingSpec{Enabled: false}
			}
			if isEnableWord(tType) {
				return ThinkingSpec{Enabled: true, Effort: eff, BudgetTokens: budget}
			}
			if b, ok := parseBool(tVal["enabled"]); ok {
				if !b {
					return ThinkingSpec{Enabled: false}
				}
				return ThinkingSpec{Enabled: true, Effort: eff, BudgetTokens: budget}
			}
			if budget > 0 {
				return ThinkingSpec{Enabled: true, Effort: eff, BudgetTokens: budget}
			}
		case string:
			val := strings.ToLower(strings.TrimSpace(tVal))
			if val != "" {
				if isDisableWord(val) {
					return ThinkingSpec{Enabled: false}
				}
				if isEnableWord(val) {
					return ThinkingSpec{Enabled: true, BudgetTokens: topBudget}
				}
				if isKnownEffort(val) {
					return ThinkingSpec{Enabled: true, Effort: val, BudgetTokens: topBudget}
				}
			}
		case bool:
			if !tVal {
				return ThinkingSpec{Enabled: false}
			}
			return ThinkingSpec{Enabled: true, BudgetTokens: topBudget}
		}
	}

	// (e) enable_thinking bool + thinking_budget / thinking_token_budget / thinking_budget_tokens int
	if etRaw, exists := rawReq["enable_thinking"]; exists && etRaw != nil {
		if b, ok := parseBool(etRaw); ok {
			if !b {
				return ThinkingSpec{Enabled: false}
			}
			return ThinkingSpec{Enabled: true, BudgetTokens: topBudget}
		}
	}
	if budget, hasBudget := lookupTopLevelBudget(rawReq); hasBudget {
		if budget <= 0 {
			return ThinkingSpec{Enabled: false}
		}
		return ThinkingSpec{Enabled: true, BudgetTokens: budget}
	}

	// (f) chat_template_kwargs.enable_thinking bool
	if ctk, ok := rawReq["chat_template_kwargs"].(map[string]any); ok && ctk != nil {
		if etRaw, exists := ctk["enable_thinking"]; exists && etRaw != nil {
			if b, ok := parseBool(etRaw); ok {
				if !b {
					return ThinkingSpec{Enabled: false}
				}
				return ThinkingSpec{Enabled: true, BudgetTokens: topBudget}
			}
		}
	}

	// (g) fallback
	return ThinkingSpec{Enabled: defaultReasoning}
}

// NormalizeChatRequest canonicalizes an incoming Chat Completions payload across
// client dialects, backfills missing multi-turn reasoning from vault, degrades
// compacted orphan tool results gracefully, strips unsupported schema extensions,
// and resolves thinking + sampling parameters.
func NormalizeChatRequest(
	rawReq map[string]any,
	suffixHint string,
	defaultReasoning bool,
	vault *ReasoningVault,
) (*NormalizedRequest, error) {
	if rawReq == nil {
		return nil, errors.New("请求体不能为空")
	}

	rawModel, _ := rawReq["model"].(string)
	cleanModel, parsedHint := ParseModelAndSuffix(rawModel)
	effectiveHint := strings.ToLower(strings.TrimSpace(suffixHint))
	if effectiveHint == "" {
		effectiveHint = parsedHint
	}

	thinking := ResolveThinkingConfig(rawReq, effectiveHint, defaultReasoning)

	rawMessages, ok := toMapSlice(rawReq["messages"])
	if !ok || len(rawMessages) == 0 {
		return nil, errors.New("messages 必须是非空数组")
	}

	seenToolCallIDs := make(map[string]struct{})
	messages := make([]map[string]any, 0, len(rawMessages))
	var systemParts []string
	var lastUserText string
	var fallbackUserText string
	var imageURLs []string

	for _, m := range rawMessages {
		if m == nil {
			return nil, errors.New("不支持的消息结构")
		}
		role, _ := m["role"].(string)
		switch role {
		case "system", "developer", "user", "assistant", "tool":
		default:
			return nil, errors.New("不支持的消息角色: " + role)
		}

		cp := copyMapWithout(m, "cache_control")

		if role == "developer" {
			role = "system"
			cp["role"] = "system"
		}

		switch role {
		case "system":
			sysText, _ := extractBlocksAndClean(cp["content"])
			cp["content"] = sysText
			if sysText != "" {
				systemParts = append(systemParts, sysText)
			}
			messages = append(messages, cp)

		case "user":
			userText, imgs, cleanedContent := cleanUserContent(cp["content"])
			cp["content"] = cleanedContent
			if userText != "" || lastUserText == "" {
				lastUserText = userText
			}
			if len(imgs) > 0 {
				imageURLs = append(imageURLs, imgs...)
			}
			messages = append(messages, cp)

		case "assistant":
			normAssistant, callIDs, skip, err := normalizeAssistantMessage(cp, thinking.Enabled, vault)
			if err != nil {
				return nil, err
			}
			if skip {
				continue
			}
			for _, id := range callIDs {
				seenToolCallIDs[id] = struct{}{}
			}
			messages = append(messages, normAssistant)

		case "tool":
			contentStr, imgs := extractToolContent(cp["content"])
			if contentStr == "" {
				contentStr = "(no output)"
			}
			if len(imgs) > 0 {
				imageURLs = append(imageURLs, imgs...)
			}
			tcid := strings.TrimSpace(asString(cp["tool_call_id"]))
			if _, matched := seenToolCallIDs[tcid]; tcid == "" || !matched {
				degradedText := "[Tool Result]: " + contentStr
				fallbackUserText = degradedText
				messages = append(messages, map[string]any{
					"role":    "user",
					"content": degradedText,
				})
				continue
			}
			cp["tool_call_id"] = tcid
			cp["content"] = contentStr
			messages = append(messages, cp)
		}
	}

	if len(messages) == 0 {
		return nil, errors.New("messages 必须包含至少一条有效消息")
	}
	if lastUserText == "" && fallbackUserText != "" {
		lastUserText = fallbackUserText
	}

	tools, err := normalizeTools(rawReq["tools"])
	if err != nil {
		return nil, err
	}

	maxTokens := DefaultMaxTokens
	if v, exists := rawReq["max_completion_tokens"]; exists && v != nil {
		maxTokens = clampTokens(v)
	} else if v, exists := rawReq["max_tokens"]; exists && v != nil {
		maxTokens = clampTokens(v)
	}

	parameters := map[string]any{
		"max_tokens": maxTokens,
	}
	for _, k := range []string{
		"temperature",
		"top_p",
		"stop",
		"seed",
		"response_format",
		"tool_choice",
		"parallel_tool_calls",
	} {
		if v, exists := rawReq[k]; exists && v != nil {
			parameters[k] = v
		}
	}
	if thinking.Enabled {
		if thinking.Effort != "" {
			parameters["reasoning_effort"] = thinking.Effort
		}
	} else {
		parameters["enable_thinking"] = false
		parameters["reasoning_effort"] = "none"
	}

	var toolChoice any
	if tc, exists := rawReq["tool_choice"]; exists && tc != nil {
		toolChoice = tc
	}
	var parallelToolCalls any
	if ptc, exists := rawReq["parallel_tool_calls"]; exists && ptc != nil {
		parallelToolCalls = ptc
	}
	stream, _ := rawReq["stream"].(bool)

	var outImages []string
	if len(imageURLs) > 0 {
		outImages = imageURLs
	}

	return &NormalizedRequest{
		CleanModel:        cleanModel,
		Thinking:          thinking,
		System:            strings.Join(systemParts, "\n\n"),
		LastUserText:      lastUserText,
		ImageURLs:         outImages,
		Messages:          messages,
		Tools:             tools,
		MaxTokens:         maxTokens,
		Parameters:        parameters,
		ToolChoice:        toolChoice,
		ParallelToolCalls: parallelToolCalls,
		Stream:            stream,
	}, nil
}

func normalizeAssistantMessage(
	cp map[string]any,
	thinkingEnabled bool,
	vault *ReasoningVault,
) (map[string]any, []string, bool, error) {
	// Extract / unify reasoning fields first.
	rc := asString(cp["reasoning_content"])
	if rc == "" {
		if rt := asString(cp["reasoning_text"]); rt != "" {
			rc = rt
		} else if r := asString(cp["reasoning"]); r != "" {
			rc = r
		}
	}
	delete(cp, "reasoning_text")
	delete(cp, "reasoning")

	// Normalize content if provided as array blocks, preserving string/nil otherwise.
	var contentText string
	if rawContent, exists := cp["content"]; exists && rawContent != nil {
		switch c := rawContent.(type) {
		case string:
			contentText = c
		default:
			if blocks, ok := toMapSlice(rawContent); ok {
				var textParts []string
				var blockReasoning []string
				for _, bm := range blocks {
					btype := asString(bm["type"])
					switch btype {
					case "text", "output_text", "input_text", "":
						if t, ok := bm["text"].(string); ok && t != "" {
							textParts = append(textParts, t)
						}
					case "thinking", "reasoning":
						if t := firstString(bm["thinking"], bm["text"]); t != "" {
							blockReasoning = append(blockReasoning, t)
						}
					}
				}
				contentText = strings.Join(textParts, "\n")
				cp["content"] = contentText
				if rc == "" && len(blockReasoning) > 0 {
					rc = strings.Join(blockReasoning, "\n")
				}
			} else {
				contentText = fmt.Sprint(c)
				cp["content"] = contentText
			}
		}
	}

	// Validate and clean tool_calls if present.
	var callIDs []string
	if rawTC, exists := cp["tool_calls"]; exists && rawTC != nil {
		tcSlice, ok := toMapSlice(rawTC)
		if !ok {
			return nil, nil, false, errors.New("tool_calls 必须是数组")
		}
		if len(tcSlice) == 0 {
			delete(cp, "tool_calls")
		} else {
			cleanedCalls := make([]any, 0, len(tcSlice))
			callIDs = make([]string, 0, len(tcSlice))
			for _, tc := range tcSlice {
				if tc == nil {
					return nil, nil, false, errors.New("工具调用结构无效")
				}
				id := strings.TrimSpace(asString(tc["id"]))
				fn, _ := tc["function"].(map[string]any)
				fnName := strings.TrimSpace(asString(fn["name"]))
				if id == "" || fnName == "" {
					return nil, nil, false, errors.New("工具调用缺少 id 或 function.name")
				}

				cleanFn := copyMapWithout(fn, "strict", "cache_control")
				cleanFn["name"] = fnName
				switch args := cleanFn["arguments"].(type) {
				case string:
					if args == "" {
						cleanFn["arguments"] = "{}"
					}
				case nil:
					cleanFn["arguments"] = "{}"
				default:
					if b, err := json.Marshal(args); err == nil {
						cleanFn["arguments"] = string(b)
					} else {
						cleanFn["arguments"] = "{}"
					}
				}

				cleanTC := copyMapWithout(tc, "strict", "cache_control")
				if asString(cleanTC["type"]) == "" {
					cleanTC["type"] = "function"
				}
				cleanTC["id"] = id
				cleanTC["function"] = cleanFn

				cleanedCalls = append(cleanedCalls, cleanTC)
				callIDs = append(callIDs, id)
			}
			cp["tool_calls"] = cleanedCalls
		}
	}

	// Backfill missing reasoning_content from vault using tool_call IDs.
	if len(callIDs) > 0 && rc == "" && vault != nil {
		var restored []string
		seen := make(map[string]struct{}, len(callIDs))
		for _, id := range callIDs {
			if r, ok := vault.Lookup(id); ok && r != "" {
				if _, dup := seen[r]; !dup {
					seen[r] = struct{}{}
					restored = append(restored, r)
				}
			}
		}
		if len(restored) > 0 {
			rc = strings.Join(restored, "\n")
		}
	}

	// Skip completely empty assistant messages (no content, no tool_calls, and no reasoning).
	if contentText == "" && len(callIDs) == 0 && rc == "" {
		return nil, nil, true, nil
	}

	if rc != "" {
		cp["reasoning_content"] = rc
	}
	if thinkingEnabled {
		if rc == "" {
			cp["reasoning_content"] = ""
		}
		if cp["content"] == nil {
			cp["content"] = ""
		}
	}

	return cp, callIDs, false, nil
}

func normalizeTools(rawTools any) ([]any, error) {
	if rawTools == nil {
		return []any{}, nil
	}
	list, ok := toMapSlice(rawTools)
	if !ok {
		return nil, errors.New("tools 必须是数组")
	}

	out := make([]any, 0, len(list))
	for _, tm := range list {
		if tm == nil {
			return nil, errors.New("无效的工具定义")
		}
		ttype := strings.TrimSpace(asString(tm["type"]))
		switch ttype {
		case "function":
			fn, ok := tm["function"].(map[string]any)
			if !ok || fn == nil {
				return nil, errors.New("仅支持 OpenAI function 格式的工具定义")
			}
			fnName := strings.TrimSpace(asString(fn["name"]))
			if fnName == "" {
				return nil, errors.New("仅支持 OpenAI function 格式的工具定义")
			}
			cleanFn := copyMapWithout(fn, "strict", "cache_control")
			cleanFn["name"] = fnName
			if params, ok := cleanFn["parameters"].(map[string]any); ok {
				cleanFn["parameters"] = copyMapWithout(params, "strict", "cache_control")
			}
			cleanTool := copyMapWithout(tm, "strict", "cache_control")
			cleanTool["type"] = "function"
			cleanTool["function"] = cleanFn
			out = append(out, cleanTool)

		case "custom":
			// Convert OpenAI/Codex custom grammar tools into a standard function tool
			// accepting {type: "object", properties: {input: {type: "string"}}}.
			var name, desc string
			if cm, ok := tm["custom"].(map[string]any); ok && cm != nil {
				name = strings.TrimSpace(asString(cm["name"]))
				desc = asString(cm["description"])
			}
			if name == "" {
				name = strings.TrimSpace(asString(tm["name"]))
			}
			if desc == "" {
				desc = asString(tm["description"])
			}
			if name == "" {
				return nil, errors.New("custom 工具定义缺少 name")
			}
			cleanFn := map[string]any{
				"name": name,
				"parameters": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"input": map[string]any{"type": "string"},
					},
					"required": []any{"input"},
				},
			}
			if desc != "" {
				cleanFn["description"] = desc
			}
			out = append(out, map[string]any{
				"type":     "function",
				"function": cleanFn,
			})

		default:
			return nil, errors.New("仅支持 OpenAI function 格式的工具定义")
		}
	}
	return out, nil
}

func extractBlocksAndClean(content any) (string, []string) {
	switch c := content.(type) {
	case nil:
		return "", nil
	case string:
		return c, nil
	default:
		blocks, ok := toMapSlice(content)
		if !ok {
			return fmt.Sprint(c), nil
		}
		var parts []string
		var imgs []string
		for _, bm := range blocks {
			if bm == nil {
				continue
			}
			btype := asString(bm["type"])
			switch btype {
			case "text", "input_text", "output_text":
				if t, ok := bm["text"].(string); ok {
					parts = append(parts, t)
				}
			case "image_url", "input_image":
				if u := extractImageURL(bm); u != "" {
					imgs = append(imgs, u)
				}
			}
		}
		return strings.Join(parts, "\n"), imgs
	}
}

func cleanUserContent(content any) (text string, imgs []string, cleaned any) {
	switch c := content.(type) {
	case nil:
		return "", nil, ""
	case string:
		return c, nil, c
	default:
		blocks, ok := toMapSlice(content)
		if !ok {
			s := fmt.Sprint(c)
			return s, nil, s
		}
		var parts []string
		cleanBlocks := make([]any, 0, len(blocks))
		for _, bm := range blocks {
			if bm == nil {
				continue
			}
			cb := copyMapWithout(bm, "cache_control")
			btype := asString(cb["type"])
			switch btype {
			case "text", "input_text", "output_text":
				cb["type"] = "text"
				if t, ok := cb["text"].(string); ok {
					parts = append(parts, t)
				}
			case "image_url", "input_image":
				cb["type"] = "image_url"
				if u := extractImageURL(cb); u != "" {
					imgs = append(imgs, u)
					if _, isMap := cb["image_url"].(map[string]any); !isMap {
						cb["image_url"] = map[string]any{"url": u}
						delete(cb, "url")
					}
				}
			}
			cleanBlocks = append(cleanBlocks, cb)
		}
		return strings.Join(parts, "\n"), imgs, cleanBlocks
	}
}

func extractToolContent(content any) (string, []string) {
	switch c := content.(type) {
	case nil:
		return "", nil
	case string:
		return c, nil
	default:
		if blocks, ok := toMapSlice(content); ok {
			var parts []string
			var imgs []string
			for _, bm := range blocks {
				if bm == nil {
					continue
				}
				btype := asString(bm["type"])
				switch btype {
				case "text", "input_text", "output_text", "":
					if t, ok := bm["text"].(string); ok {
						parts = append(parts, t)
					} else if t, ok := bm["content"].(string); ok {
						parts = append(parts, t)
					}
				case "image_url", "input_image":
					if u := extractImageURL(bm); u != "" {
						imgs = append(imgs, u)
					}
				}
			}
			return strings.Join(parts, "\n"), imgs
		}
		if b, err := json.Marshal(c); err == nil {
			return string(b), nil
		}
		return fmt.Sprint(c), nil
	}
}

func extractImageURL(bm map[string]any) string {
	switch iu := bm["image_url"].(type) {
	case map[string]any:
		return strings.TrimSpace(asString(iu["url"]))
	case string:
		return strings.TrimSpace(iu)
	}
	return strings.TrimSpace(asString(bm["url"]))
}

func copyMapWithout(src map[string]any, dropKeys ...string) map[string]any {
	if src == nil {
		return map[string]any{}
	}
	dst := make(map[string]any, len(src))
	for k, v := range src {
		skip := false
		for _, dk := range dropKeys {
			if k == dk {
				skip = true
				break
			}
		}
		if !skip {
			dst[k] = v
		}
	}
	return dst
}

func toMapSlice(v any) ([]map[string]any, bool) {
	switch s := v.(type) {
	case []map[string]any:
		return s, true
	case []any:
		out := make([]map[string]any, len(s))
		for i, item := range s {
			m, ok := item.(map[string]any)
			if !ok || m == nil {
				return nil, false
			}
			out[i] = m
		}
		return out, true
	default:
		return nil, false
	}
}

func clampTokens(v any) int {
	n, ok := parseInt(v)
	if !ok || n <= 0 {
		return DefaultMaxTokens
	}
	return min(n, MaxClampedTokens)
}

func lookupTopLevelBudget(rawReq map[string]any) (int, bool) {
	if rawReq == nil {
		return 0, false
	}
	for _, k := range []string{"thinking_budget", "thinking_token_budget", "thinking_budget_tokens"} {
		if v, exists := rawReq[k]; exists && v != nil {
			if n, ok := parseInt(v); ok {
				return n, true
			}
		}
	}
	return 0, false
}

func extractTopLevelBudget(rawReq map[string]any) int {
	if n, ok := lookupTopLevelBudget(rawReq); ok && n > 0 {
		return n
	}
	if rawReq != nil {
		if tMap, ok := rawReq["thinking"].(map[string]any); ok && tMap != nil {
			if !isDisableWord(strings.ToLower(strings.TrimSpace(asString(tMap["type"])))) {
				if n := firstPositiveInt(tMap["budget_tokens"], tMap["max_tokens"]); n > 0 {
					return n
				}
			}
		}
	}
	return 0
}

func firstPositiveInt(vals ...any) int {
	for _, v := range vals {
		if n, ok := parseInt(v); ok && n > 0 {
			return n
		}
	}
	return 0
}

func parseInt(v any) (int, bool) {
	switch n := v.(type) {
	case int:
		return n, true
	case int64:
		return int(n), true
	case int32:
		return int(n), true
	case float64:
		return int(n), true
	case float32:
		return int(n), true
	case uint:
		return int(n), true
	case uint64:
		return int(n), true
	case json.Number:
		if i, err := n.Int64(); err == nil {
			return int(i), true
		}
		if f, err := n.Float64(); err == nil {
			return int(f), true
		}
		return 0, false
	case string:
		i, err := strconv.Atoi(strings.TrimSpace(n))
		if err != nil {
			return 0, false
		}
		return i, true
	default:
		return 0, false
	}
}

func parseBool(v any) (bool, bool) {
	switch b := v.(type) {
	case bool:
		return b, true
	case string:
		switch strings.ToLower(strings.TrimSpace(b)) {
		case "true", "1", "yes", "on", "enabled":
			return true, true
		case "false", "0", "no", "off", "disabled", "none", "nothink":
			return false, true
		}
	}
	return false, false
}

func asString(v any) string {
	s, _ := v.(string)
	return s
}

func firstString(vals ...any) string {
	for _, v := range vals {
		if s, ok := v.(string); ok && s != "" {
			return s
		}
	}
	return ""
}

func isDisableWord(s string) bool {
	switch s {
	case "none", "off", "nothink", "disabled", "false", "0":
		return true
	default:
		return false
	}
}

func isEnableWord(s string) bool {
	switch s {
	case "enabled", "on", "true", "1", "adaptive", "auto":
		return true
	default:
		return false
	}
}

func isKnownEffort(s string) bool {
	switch s {
	case "low", "medium", "high", "xhigh", "minimal":
		return true
	default:
		return false
	}
}

func normalizeEffortValue(s string) string {
	return s
}
