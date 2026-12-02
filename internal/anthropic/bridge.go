package anthropic

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/danzeyanan/fluxgate-qwbg/internal/protocol"
)

const (
	// DefaultThinkingSignature is attached to outbound thinking blocks so Claude Code,
	// Roo Code, and @anthropic-ai/sdk preserve multi-turn reasoning blocks on replay.
	DefaultThinkingSignature = "fluxgate-sig-v1"

	estimatedTokensPerImage = 1200
)

// SSEEvent represents an ordered Anthropic Messages API server-sent event frame.
type SSEEvent struct {
	Event string
	Data  []byte
}

// ToChatRequest translates an inbound Anthropic Messages API (/v1/messages) JSON map
// into a standard OpenAI Chat Completions request map, preserving system prompts,
// multi-turn thinking blocks, tool_use / tool_result round-trips (including is_error
// prefixes and attached images), multimodal images, tool_choice, and thinking effort.
func ToChatRequest(raw map[string]any) (chatReq map[string]any, isStream bool, requestedModel string, err error) {
	if raw == nil {
		return nil, false, "", errors.New("request body must be a JSON object")
	}

	requestedModel = strings.TrimSpace(stringField(raw, "model"))
	if requestedModel == "" {
		return nil, false, "", errors.New("model is required")
	}

	isStream, _ = parseBool(raw["stream"])

	messages := make([]map[string]any, 0, 8)

	// 1. Convert top-level system (string OR []any of {type:"text", text:"..."}, ignoring cache_control)
	if sysRaw, exists := raw["system"]; exists && sysRaw != nil {
		sysText, sysErr := extractSystemText(sysRaw)
		if sysErr != nil {
			return nil, false, requestedModel, sysErr
		}
		if sysText != "" {
			messages = append(messages, map[string]any{
				"role":    "system",
				"content": sysText,
			})
		}
	}

	// Tool accumulator (supports top-level tools + optional mid-convo tool_addition/tool_removal)
	var toolList []any
	toolIndexByName := make(map[string]int)

	upsertTool := func(tm map[string]any) error {
		converted, name, skip, convErr := convertAnthropicTool(tm)
		if convErr != nil {
			return convErr
		}
		if skip || converted == nil {
			return nil
		}
		if idx, exists := toolIndexByName[name]; exists {
			toolList[idx] = converted
		} else {
			toolIndexByName[name] = len(toolList)
			toolList = append(toolList, converted)
		}
		return nil
	}

	removeTool := func(name string) {
		name = strings.TrimSpace(name)
		idx, exists := toolIndexByName[name]
		if !exists {
			return
		}
		toolList = append(toolList[:idx], toolList[idx+1:]...)
		delete(toolIndexByName, name)
		for k, v := range toolIndexByName {
			if v > idx {
				toolIndexByName[k] = v - 1
			}
		}
	}

	if toolsRaw, exists := raw["tools"]; exists && toolsRaw != nil {
		rawTools, ok := toAnySlice(toolsRaw)
		if !ok {
			return nil, false, requestedModel, errors.New("tools must be an array")
		}
		for _, tItem := range rawTools {
			tm, ok := tItem.(map[string]any)
			if !ok || tm == nil {
				return nil, false, requestedModel, errors.New("each tool definition must be a JSON object")
			}
			if err := upsertTool(tm); err != nil {
				return nil, false, requestedModel, err
			}
		}
	}

	// 2. Convert messages ([]any, non-empty required)
	rawMsgsVal, hasMsgs := raw["messages"]
	if !hasMsgs || rawMsgsVal == nil {
		return nil, false, requestedModel, errors.New("messages is required")
	}
	rawMsgs, ok := toAnySlice(rawMsgsVal)
	if !ok || len(rawMsgs) == 0 {
		return nil, false, requestedModel, errors.New("messages must be a non-empty array")
	}

	var midConvoEffort string

	for _, mRaw := range rawMsgs {
		m, ok := mRaw.(map[string]any)
		if !ok || m == nil {
			return nil, false, requestedModel, errors.New("each message must be a JSON object")
		}

		role := strings.TrimSpace(stringField(m, "role"))
		switch role {
		case "user":
			if err := appendConvertedUserMessage(&messages, m["content"]); err != nil {
				return nil, false, requestedModel, err
			}

		case "assistant":
			if err := appendConvertedAssistantMessage(&messages, m["content"]); err != nil {
				return nil, false, requestedModel, err
			}

		case "system":
			// Support Anthropic mid-conversation system / effort / inline-tool messages gracefully
			if outCfg, ok := m["output_config"].(map[string]any); ok && outCfg != nil {
				if eff := strings.ToLower(strings.TrimSpace(stringField(outCfg, "effort"))); eff != "" {
					midConvoEffort = mapAnthropicEffort(eff)
				}
			}
			if err := appendMidConvoSystemMessage(&messages, m["content"], upsertTool, removeTool); err != nil {
				return nil, false, requestedModel, err
			}

		default:
			return nil, false, requestedModel, fmt.Errorf("unsupported message role %q", role)
		}
	}

	if len(messages) == 0 {
		return nil, false, requestedModel, errors.New("messages must produce at least one valid message")
	}

	msgsAny := make([]any, len(messages))
	for i, msg := range messages {
		msgsAny[i] = msg
	}

	chatReq = map[string]any{
		"model":    requestedModel,
		"stream":   isStream,
		"messages": msgsAny,
	}

	if len(toolList) > 0 {
		chatReq["tools"] = toolList
	}

	// 3. Convert tool_choice & disable_parallel_tool_use
	if tcRaw, exists := raw["tool_choice"]; exists && tcRaw != nil {
		mappedTC, disableParallel, tcErr := convertAnthropicToolChoice(tcRaw)
		if tcErr != nil {
			return nil, false, requestedModel, tcErr
		}
		if mappedTC != nil {
			chatReq["tool_choice"] = mappedTC
		}
		if disableParallel {
			chatReq["parallel_tool_calls"] = false
		}
	}

	// 4. Sampling & token parameters
	if mt, exists := raw["max_tokens"]; exists && mt != nil {
		chatReq["max_completion_tokens"] = mt
	} else if mct, exists := raw["max_completion_tokens"]; exists && mct != nil {
		chatReq["max_completion_tokens"] = mct
	}

	if temp, exists := raw["temperature"]; exists && temp != nil {
		chatReq["temperature"] = temp
	}
	if topP, exists := raw["top_p"]; exists && topP != nil {
		chatReq["top_p"] = topP
	}
	if stopSeq, exists := raw["stop_sequences"]; exists && stopSeq != nil {
		if stopSlice, ok := toNonEmptyStopSlice(stopSeq); ok {
			chatReq["stop"] = stopSlice
		}
	} else if stopVal, exists := raw["stop"]; exists && stopVal != nil {
		chatReq["stop"] = stopVal
	}

	// 5. Thinking / output_config -> reasoning_effort
	if effort, ok := resolveAnthropicReasoningEffort(raw, midConvoEffort); ok {
		chatReq["reasoning_effort"] = effort
	}

	return chatReq, isStream, requestedModel, nil
}

func extractSystemText(sysRaw any) (string, error) {
	switch s := sysRaw.(type) {
	case string:
		if strings.TrimSpace(s) == "" {
			return "", nil
		}
		return s, nil

	default:
		blocks, ok := toAnySlice(sysRaw)
		if !ok {
			return "", errors.New("system must be a string or array of text blocks")
		}
		var parts []string
		for _, bRaw := range blocks {
			switch b := bRaw.(type) {
			case string:
				if strings.TrimSpace(b) != "" {
					parts = append(parts, b)
				}
			case map[string]any:
				if b == nil {
					continue
				}
				bType := strings.TrimSpace(stringField(b, "type"))
				if bType == "" || bType == "text" {
					if txt, ok := b["text"].(string); ok && strings.TrimSpace(txt) != "" {
						parts = append(parts, txt)
					}
				}
			default:
				return "", errors.New("each system block must be a JSON object")
			}
		}
		return strings.Join(parts, "\n\n"), nil
	}
}

func appendMidConvoSystemMessage(
	messages *[]map[string]any,
	content any,
	upsertTool func(map[string]any) error,
	removeTool func(string),
) error {
	switch c := content.(type) {
	case nil:
		return nil
	case string:
		if strings.TrimSpace(c) != "" {
			*messages = append(*messages, map[string]any{
				"role":    "system",
				"content": c,
			})
		}
		return nil
	default:
		blocks, ok := toAnySlice(content)
		if !ok {
			return nil
		}
		var textParts []string
		for _, bRaw := range blocks {
			bm, ok := bRaw.(map[string]any)
			if !ok || bm == nil {
				continue
			}
			switch strings.TrimSpace(stringField(bm, "type")) {
			case "text", "":
				if t, ok := bm["text"].(string); ok && strings.TrimSpace(t) != "" {
					textParts = append(textParts, t)
				}
			case "tool_addition":
				if toolWrap, ok := bm["tool"].(map[string]any); ok && toolWrap != nil {
					if def, ok := toolWrap["definition"].(map[string]any); ok && def != nil {
						if err := upsertTool(def); err != nil {
							return err
						}
					}
				}
			case "tool_removal":
				if toolWrap, ok := bm["tool"].(map[string]any); ok && toolWrap != nil {
					removeTool(stringField(toolWrap, "name"))
				}
			}
		}
		if len(textParts) > 0 {
			*messages = append(*messages, map[string]any{
				"role":    "system",
				"content": strings.Join(textParts, "\n\n"),
			})
		}
		return nil
	}
}

func appendConvertedUserMessage(messages *[]map[string]any, content any) error {
	switch c := content.(type) {
	case nil:
		*messages = append(*messages, map[string]any{
			"role":    "user",
			"content": "",
		})
		return nil

	case string:
		*messages = append(*messages, map[string]any{
			"role":    "user",
			"content": c,
		})
		return nil

	default:
		blocks, ok := toAnySlice(content)
		if !ok {
			return errors.New("user message content must be a string or array of content blocks")
		}

		var toolResultMsgs []map[string]any
		var toolResultImageParts []any
		var userParts []any

		for _, bRaw := range blocks {
			switch b := bRaw.(type) {
			case string:
				userParts = append(userParts, map[string]any{
					"type": "text",
					"text": b,
				})

			case map[string]any:
				if b == nil {
					continue
				}
				bType := strings.TrimSpace(stringField(b, "type"))
				switch bType {
				case "tool_result":
					toolMsg, imgs, err := convertToolResultBlock(b)
					if err != nil {
						return err
					}
					toolResultMsgs = append(toolResultMsgs, toolMsg)
					if len(imgs) > 0 {
						toolResultImageParts = append(toolResultImageParts, imgs...)
					}

				case "text", "":
					txt, _ := b["text"].(string)
					userParts = append(userParts, map[string]any{
						"type": "text",
						"text": txt,
					})

				case "image":
					if imgPart, ok := convertAnthropicImageBlock(b); ok {
						userParts = append(userParts, imgPart)
					}

				case "image_url":
					if imgPart, ok := convertAnthropicImageBlock(b); ok {
						userParts = append(userParts, imgPart)
					}

				case "document":
					if src, ok := b["source"].(map[string]any); ok && src != nil {
						if strings.TrimSpace(stringField(src, "type")) == "text" {
							if data, ok := src["data"].(string); ok && data != "" {
								userParts = append(userParts, map[string]any{
									"type": "text",
									"text": data,
								})
							}
						}
					}
				}

			default:
				return errors.New("each user content block must be a JSON object")
			}
		}

		for _, tm := range toolResultMsgs {
			*messages = append(*messages, tm)
		}
		if len(toolResultImageParts) > 0 {
			*messages = append(*messages, map[string]any{
				"role":    "user",
				"content": toolResultImageParts,
			})
		}
		if len(userParts) > 0 {
			*messages = append(*messages, map[string]any{
				"role":    "user",
				"content": userParts,
			})
		} else if len(toolResultMsgs) == 0 && len(toolResultImageParts) == 0 {
			*messages = append(*messages, map[string]any{
				"role":    "user",
				"content": "",
			})
		}
		return nil
	}
}

func convertToolResultBlock(b map[string]any) (map[string]any, []any, error) {
	toolUseID := strings.TrimSpace(stringField(b, "tool_use_id"))
	if toolUseID == "" {
		toolUseID = strings.TrimSpace(stringField(b, "id"))
	}
	isErr, _ := parseBool(b["is_error"])

	var extractedText string
	var extractedImages []any

	switch rawContent := b["content"].(type) {
	case nil:
		extractedText = ""

	case string:
		extractedText = rawContent

	default:
		if subBlocks, ok := toAnySlice(rawContent); ok {
			var textParts []string
			for _, sbRaw := range subBlocks {
				switch sb := sbRaw.(type) {
				case string:
					if sb != "" {
						textParts = append(textParts, sb)
					}
				case map[string]any:
					if sb == nil {
						continue
					}
					sbType := strings.TrimSpace(stringField(sb, "type"))
					switch sbType {
					case "text", "":
						if t, ok := sb["text"].(string); ok && t != "" {
							textParts = append(textParts, t)
						}
					case "image", "image_url":
						if imgPart, ok := convertAnthropicImageBlock(sb); ok {
							extractedImages = append(extractedImages, imgPart)
						}
					case "tool_reference":
						if tn := strings.TrimSpace(stringField(sb, "tool_name")); tn != "" {
							textParts = append(textParts, "[tool_reference: "+tn+"]")
						}
					}
				}
			}
			extractedText = strings.Join(textParts, "\n")
		} else {
			marshaled, err := json.Marshal(rawContent)
			if err != nil {
				extractedText = fmt.Sprint(rawContent)
			} else {
				extractedText = string(marshaled)
			}
		}
	}

	if extractedText == "" {
		extractedText = "(no output)"
	}
	if isErr {
		extractedText = "[Tool Error]\n" + extractedText
	}

	return map[string]any{
		"role":         "tool",
		"tool_call_id": toolUseID,
		"content":      extractedText,
	}, extractedImages, nil
}

func convertAnthropicImageBlock(b map[string]any) (map[string]any, bool) {
	if src, ok := b["source"].(map[string]any); ok && src != nil {
		srcType := strings.TrimSpace(stringField(src, "type"))
		switch srcType {
		case "base64":
			mediaType := strings.TrimSpace(stringField(src, "media_type"))
			if mediaType == "" {
				mediaType = "image/png"
			}
			data := strings.TrimSpace(stringField(src, "data"))
			if data == "" {
				return nil, false
			}
			return map[string]any{
				"type": "image_url",
				"image_url": map[string]any{
					"url": "data:" + mediaType + ";base64," + data,
				},
			}, true

		case "url":
			srcURL := strings.TrimSpace(stringField(src, "url"))
			if srcURL == "" {
				return nil, false
			}
			return map[string]any{
				"type": "image_url",
				"image_url": map[string]any{
					"url": srcURL,
				},
			}, true
		}
	}

	// Fallback if caller already supplied OpenAI-like image_url
	switch iu := b["image_url"].(type) {
	case string:
		if strings.TrimSpace(iu) != "" {
			return map[string]any{
				"type":      "image_url",
				"image_url": map[string]any{"url": strings.TrimSpace(iu)},
			}, true
		}
	case map[string]any:
		if u := strings.TrimSpace(stringField(iu, "url")); u != "" {
			return map[string]any{
				"type":      "image_url",
				"image_url": map[string]any{"url": u},
			}, true
		}
	}
	return nil, false
}

func appendConvertedAssistantMessage(messages *[]map[string]any, content any) error {
	switch c := content.(type) {
	case nil:
		*messages = append(*messages, map[string]any{
			"role":    "assistant",
			"content": "",
		})
		return nil

	case string:
		*messages = append(*messages, map[string]any{
			"role":    "assistant",
			"content": c,
		})
		return nil

	default:
		blocks, ok := toAnySlice(content)
		if !ok {
			return errors.New("assistant message content must be a string or array of content blocks")
		}

		var reasoningBuf strings.Builder
		var textBuf strings.Builder
		var toolCalls []any

		for _, bRaw := range blocks {
			switch b := bRaw.(type) {
			case string:
				textBuf.WriteString(b)

			case map[string]any:
				if b == nil {
					continue
				}
				bType := strings.TrimSpace(stringField(b, "type"))
				switch bType {
				case "thinking":
					if th, ok := b["thinking"].(string); ok {
						reasoningBuf.WriteString(th)
					}

				case "text", "":
					if txt, ok := b["text"].(string); ok {
						textBuf.WriteString(txt)
					}

				case "tool_use":
					tcID := strings.TrimSpace(stringField(b, "id"))
					if tcID == "" {
						tcID = "toolu_" + newRandomHex(12)
					}
					tcName := strings.TrimSpace(stringField(b, "name"))
					if tcName == "" {
						return errors.New("assistant tool_use block missing name")
					}

					argsStr := marshalToolInputJSON(b["input"])
					toolCalls = append(toolCalls, map[string]any{
						"id":   tcID,
						"type": "function",
						"function": map[string]any{
							"name":      tcName,
							"arguments": argsStr,
						},
					})

				case "redacted_thinking", "server_tool_use", "web_search_tool_result":
					// Gracefully skip non-replayable/server blocks
				}

			default:
				return errors.New("each assistant content block must be a JSON object")
			}
		}

		assistantMsg := map[string]any{
			"role":    "assistant",
			"content": textBuf.String(),
		}
		if reasoningBuf.Len() > 0 {
			assistantMsg["reasoning_content"] = reasoningBuf.String()
		}
		if len(toolCalls) > 0 {
			assistantMsg["tool_calls"] = toolCalls
		}
		*messages = append(*messages, assistantMsg)
		return nil
	}
}

func marshalToolInputJSON(input any) string {
	switch v := input.(type) {
	case nil:
		return "{}"
	case string:
		if strings.TrimSpace(v) == "" {
			return "{}"
		}
		return protocol.RepairToolArgumentsJSON(v)
	default:
		b, err := json.Marshal(v)
		if err != nil || len(b) == 0 || string(b) == "null" {
			return "{}"
		}
		return string(b)
	}
}

func convertAnthropicTool(tm map[string]any) (converted map[string]any, name string, skip bool, err error) {
	ttype := strings.TrimSpace(stringField(tm, "type"))

	// Also tolerate already-wrapped OpenAI function tools
	if ttype == "function" {
		if fnMap, ok := tm["function"].(map[string]any); ok && fnMap != nil {
			fnName := strings.TrimSpace(stringField(fnMap, "name"))
			if fnName == "" {
				return nil, "", false, errors.New("function tool missing function.name")
			}
			fnOut := map[string]any{
				"name": fnName,
			}
			if desc, ok := fnMap["description"].(string); ok && desc != "" {
				fnOut["description"] = desc
			}
			if params, exists := fnMap["parameters"]; exists && params != nil {
				fnOut["parameters"] = stripSchemaCacheControl(params)
			} else {
				fnOut["parameters"] = map[string]any{
					"type":       "object",
					"properties": map[string]any{},
				}
			}
			return map[string]any{
				"type":     "function",
				"function": fnOut,
			}, fnName, false, nil
		}
	}

	name = strings.TrimSpace(stringField(tm, "name"))
	inputSchema, hasSchema := tm["input_schema"]
	hasValidSchema := hasSchema && inputSchema != nil

	// Gracefully skip Anthropic built-in server tools (e.g. web_search_20250305, computer_20250124, bash_20250124)
	// that do not carry an input_schema.
	if !hasValidSchema && ttype != "" && ttype != "custom" {
		return nil, "", true, nil
	}
	if name == "" {
		if !hasValidSchema {
			return nil, "", true, nil
		}
		return nil, "", false, errors.New("tool definition missing name")
	}

	var params any
	if hasValidSchema {
		params = stripSchemaCacheControl(inputSchema)
	} else {
		params = map[string]any{
			"type":       "object",
			"properties": map[string]any{},
		}
	}

	fnOut := map[string]any{
		"name":       name,
		"parameters": params,
	}
	if desc, ok := tm["description"].(string); ok && desc != "" {
		fnOut["description"] = desc
	}

	return map[string]any{
		"type":     "function",
		"function": fnOut,
	}, name, false, nil
}

func stripSchemaCacheControl(schema any) any {
	m, ok := schema.(map[string]any)
	if !ok || m == nil {
		return schema
	}
	if _, hasCC := m["cache_control"]; !hasCC {
		return m
	}
	cp := make(map[string]any, len(m))
	for k, v := range m {
		if k != "cache_control" {
			cp[k] = v
		}
	}
	return cp
}

func convertAnthropicToolChoice(tcRaw any) (mapped any, disableParallel bool, err error) {
	switch tc := tcRaw.(type) {
	case string:
		val := strings.ToLower(strings.TrimSpace(tc))
		switch val {
		case "auto":
			return "auto", false, nil
		case "any", "required":
			return "required", false, nil
		case "none":
			return "none", false, nil
		default:
			return tc, false, nil
		}

	case map[string]any:
		if tc == nil {
			return nil, false, nil
		}
		if dp, ok := parseBool(tc["disable_parallel_tool_use"]); ok && dp {
			disableParallel = true
		}

		tcType := strings.ToLower(strings.TrimSpace(stringField(tc, "type")))
		switch tcType {
		case "auto", "":
			return "auto", disableParallel, nil
		case "any", "required":
			return "required", disableParallel, nil
		case "none":
			return "none", disableParallel, nil
		case "tool":
			name := strings.TrimSpace(stringField(tc, "name"))
			if name == "" {
				return nil, disableParallel, errors.New("tool_choice of type \"tool\" requires a non-empty name")
			}
			return map[string]any{
				"type": "function",
				"function": map[string]any{
					"name": name,
				},
			}, disableParallel, nil
		case "function":
			if fn, ok := tc["function"].(map[string]any); ok && fn != nil {
				return map[string]any{
					"type":     "function",
					"function": fn,
				}, disableParallel, nil
			}
			if name := strings.TrimSpace(stringField(tc, "name")); name != "" {
				return map[string]any{
					"type": "function",
					"function": map[string]any{
						"name": name,
					},
				}, disableParallel, nil
			}
			return nil, disableParallel, errors.New("tool_choice of type \"function\" requires a non-empty name")
		default:
			return nil, disableParallel, fmt.Errorf("unsupported tool_choice type %q", tcType)
		}

	default:
		return nil, false, errors.New("tool_choice must be an object or string")
	}
}

func resolveAnthropicReasoningEffort(raw map[string]any, midConvoEffort string) (string, bool) {
	var outputEffort string
	if outCfg, ok := raw["output_config"].(map[string]any); ok && outCfg != nil {
		if eff := strings.ToLower(strings.TrimSpace(stringField(outCfg, "effort"))); eff != "" {
			outputEffort = mapAnthropicEffort(eff)
		}
	}

	var effort string
	var hasEffort bool

	if tMap, ok := raw["thinking"].(map[string]any); ok && tMap != nil {
		tType := strings.ToLower(strings.TrimSpace(stringField(tMap, "type")))
		switch tType {
		case "disabled":
			return "none", true

		case "enabled":
			if rawBudget, hasBudget := tMap["budget_tokens"]; hasBudget && rawBudget != nil {
				budget, ok := parseInt(rawBudget)
				switch {
				case !ok || budget <= 0:
					effort = "high"
				case budget >= 16000:
					effort = "high"
				case budget >= 4096:
					effort = "medium"
				default:
					effort = "low"
				}
			} else if outputEffort != "" {
				effort = outputEffort
			} else {
				effort = "high"
			}
			hasEffort = true

		case "adaptive":
			if outputEffort != "" {
				effort = outputEffort
			} else if tEff := strings.ToLower(strings.TrimSpace(stringField(tMap, "effort"))); tEff != "" {
				effort = mapAnthropicEffort(tEff)
			} else {
				effort = "high"
			}
			hasEffort = true
		}
	}

	if !hasEffort && outputEffort != "" {
		effort = outputEffort
		hasEffort = true
	}

	if midConvoEffort != "" && effort != "none" {
		effort = midConvoEffort
		hasEffort = true
	}

	return effort, hasEffort
}

func mapAnthropicEffort(effort string) string {
	switch effort {
	case "max":
		return "high"
	default:
		return effort
	}
}

type anthropicUsage struct {
	InputTokens  int `json:"input_tokens"`
	OutputTokens int `json:"output_tokens"`
}

type anthropicMessage struct {
	ID           string         `json:"id"`
	Type         string         `json:"type"`
	Role         string         `json:"role"`
	Model        string         `json:"model"`
	Content      []any          `json:"content"`
	StopReason   *string        `json:"stop_reason"`
	StopSequence *string        `json:"stop_sequence"`
	Usage        anthropicUsage `json:"usage"`
}

type thinkingBlock struct {
	Type      string `json:"type"`
	Thinking  string `json:"thinking"`
	Signature string `json:"signature,omitempty"`
}

type textBlock struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type toolUseBlock struct {
	Type  string         `json:"type"`
	ID    string         `json:"id"`
	Name  string         `json:"name"`
	Input map[string]any `json:"input"`
}

// FromChatCompletionJSON converts a non-streaming OpenAI chat.completion JSON payload
// into an Anthropic Messages API response JSON object.
func FromChatCompletionJSON(chatJSON []byte, requestedModel string) ([]byte, error) {
	var chat map[string]any
	if err := json.Unmarshal(chatJSON, &chat); err != nil {
		return nil, fmt.Errorf("invalid chat completion JSON: %w", err)
	}
	if chat == nil {
		return nil, errors.New("empty chat completion JSON")
	}

	msgID := normalizeMessageID(stringField(chat, "id"))
	model := strings.TrimSpace(requestedModel)
	if model == "" {
		model = stringField(chat, "model")
	}

	contentBlocks := make([]any, 0, 3)
	var finishReason string
	hasToolUse := false

	if choices, ok := toAnySlice(chat["choices"]); ok && len(choices) > 0 {
		if c0, ok := choices[0].(map[string]any); ok && c0 != nil {
			finishReason = stringField(c0, "finish_reason")

			msg, _ := c0["message"].(map[string]any)
			if msg == nil {
				msg, _ = c0["delta"].(map[string]any)
			}
			if msg != nil {
				reasoningText := firstNonEmptyString(
					stringField(msg, "reasoning_content"),
					stringField(msg, "reasoning_text"),
					stringField(msg, "reasoning"),
				)
				contentText := extractMessageText(msg["content"])
				if contentText == "" {
					contentText = stringField(msg, "refusal")
				}

				tcs, _ := toAnySlice(msg["tool_calls"])
				var toolBlocks []any
				if len(tcs) > 0 {
					seenIDs := make(map[string]struct{}, len(tcs))
					for idx, tcRaw := range tcs {
						tc, ok := tcRaw.(map[string]any)
						if !ok || tc == nil {
							continue
						}
						tcID := strings.TrimSpace(stringField(tc, "id"))
						if tcID == "" {
							tcID = "toolu_" + newRandomHex(12)
						}
						if _, dup := seenIDs[tcID]; dup {
							tcID = fmt.Sprintf("%s_%d", tcID, idx)
						}
						seenIDs[tcID] = struct{}{}

						fn, _ := tc["function"].(map[string]any)
						fnName := strings.TrimSpace(stringField(fn, "name"))
						inputMap := parseRepairedToolInput(fn["arguments"])

						toolBlocks = append(toolBlocks, toolUseBlock{
							Type:  "tool_use",
							ID:    tcID,
							Name:  fnName,
							Input: inputMap,
						})
					}
				}

				if reasoningText != "" {
					contentBlocks = append(contentBlocks, thinkingBlock{
						Type:      "thinking",
						Thinking:  reasoningText,
						Signature: DefaultThinkingSignature,
					})
				}

				if contentText != "" || (reasoningText == "" && len(toolBlocks) == 0) {
					contentBlocks = append(contentBlocks, textBlock{
						Type: "text",
						Text: contentText,
					})
				}

				if len(toolBlocks) > 0 {
					hasToolUse = true
					contentBlocks = append(contentBlocks, toolBlocks...)
				}
			}
		}
	}

	if len(contentBlocks) == 0 {
		contentBlocks = append(contentBlocks, textBlock{
			Type: "text",
			Text: "",
		})
	}

	stopReason := mapChatFinishReason(finishReason, hasToolUse)
	inTok, outTok := extractUsageTokens(chat["usage"])

	resp := anthropicMessage{
		ID:           msgID,
		Type:         "message",
		Role:         "assistant",
		Model:        model,
		Content:      contentBlocks,
		StopReason:   &stopReason,
		StopSequence: nil,
		Usage: anthropicUsage{
			InputTokens:  inTok,
			OutputTokens: outTok,
		},
	}

	return json.Marshal(resp)
}

func parseRepairedToolInput(rawArgs any) map[string]any {
	var repaired string
	switch v := rawArgs.(type) {
	case nil:
		return map[string]any{}
	case string:
		repaired = protocol.RepairToolArgumentsJSON(v)
	case map[string]any:
		if v == nil {
			return map[string]any{}
		}
		return v
	default:
		b, err := json.Marshal(v)
		if err != nil {
			return map[string]any{}
		}
		repaired = protocol.RepairToolArgumentsJSON(string(b))
	}

	var out map[string]any
	if err := json.Unmarshal([]byte(repaired), &out); err != nil || out == nil {
		return map[string]any{}
	}
	return out
}

type blockKind uint8

const (
	blockNone blockKind = iota
	blockThinking
	blockText
	blockToolUse
)

type streamToolSlot struct {
	tcIndex         int
	blockIndex      int
	id              string
	name            string
	started         bool
	closed          bool
	emittedBytes    int
	hasNonSpaceJSON bool
}

// StreamTranslator incrementally translates OpenAI chat.completion.chunk SSE frames
// into strictly ordered Anthropic Messages API SSE events.
type StreamTranslator struct {
	mu             sync.Mutex
	messageID      string
	requestedModel string

	nextBlockIdx int
	activeKind   blockKind
	activeIdx    int
	activeTool   *streamToolSlot

	toolSlots   map[int]*streamToolSlot
	toolOrder   []int
	seenToolIDs map[string]struct{}
	hasToolUse  bool

	inputTokens  int
	outputTokens int
	finishReason string
	finished     bool
}

// NewStreamTranslator constructs a new Anthropic Messages SSE stream translator.
func NewStreamTranslator(messageID string, requestedModel string) *StreamTranslator {
	return &StreamTranslator{
		messageID:      normalizeMessageID(messageID),
		requestedModel: strings.TrimSpace(requestedModel),
		activeIdx:      -1,
		toolSlots:      make(map[int]*streamToolSlot),
		seenToolIDs:    make(map[string]struct{}),
	}
}

type messageStartEnvelope struct {
	Type    string           `json:"type"`
	Message anthropicMessage `json:"message"`
}

type contentBlockStartEnvelope struct {
	Type         string `json:"type"`
	Index        int    `json:"index"`
	ContentBlock any    `json:"content_block"`
}

type contentBlockDeltaEnvelope struct {
	Type  string `json:"type"`
	Index int    `json:"index"`
	Delta any    `json:"delta"`
}

type contentBlockStopEnvelope struct {
	Type  string `json:"type"`
	Index int    `json:"index"`
}

type thinkingDeltaPayload struct {
	Type     string `json:"type"`
	Thinking string `json:"thinking"`
}

type signatureDeltaPayload struct {
	Type      string `json:"type"`
	Signature string `json:"signature"`
}

type textDeltaPayload struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type inputJSONDeltaPayload struct {
	Type        string `json:"type"`
	PartialJSON string `json:"partial_json"`
}

type messageDeltaPayload struct {
	StopReason   string  `json:"stop_reason"`
	StopSequence *string `json:"stop_sequence"`
}

type messageDeltaEnvelope struct {
	Type  string              `json:"type"`
	Delta messageDeltaPayload `json:"delta"`
	Usage anthropicUsage      `json:"usage"`
}

// StartEvents emits the opening `event: message_start` frame.
func (s *StreamTranslator) StartEvents() []SSEEvent {
	s.mu.Lock()
	defer s.mu.Unlock()

	env := messageStartEnvelope{
		Type: "message_start",
		Message: anthropicMessage{
			ID:           s.messageID,
			Type:         "message",
			Role:         "assistant",
			Model:        s.requestedModel,
			Content:      []any{},
			StopReason:   nil,
			StopSequence: nil,
			Usage: anthropicUsage{
				InputTokens:  0,
				OutputTokens: 0,
			},
		},
	}
	b, _ := json.Marshal(env)
	return []SSEEvent{
		{
			Event: "message_start",
			Data:  b,
		},
	}
}

// OnChatChunk translates a single OpenAI chat.completion.chunk JSON frame into ordered Anthropic SSE events.
func (s *StreamTranslator) OnChatChunk(chunkJSON []byte) ([]SSEEvent, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.finished {
		return nil, nil
	}

	var chunk map[string]any
	if err := json.Unmarshal(chunkJSON, &chunk); err != nil {
		return nil, fmt.Errorf("invalid chat chunk JSON: %w", err)
	}
	if chunk == nil {
		return nil, nil
	}

	if s.requestedModel == "" {
		if m := strings.TrimSpace(stringField(chunk, "model")); m != "" {
			s.requestedModel = m
		}
	}

	s.updateUsageLocked(chunk["usage"])

	choices, ok := toAnySlice(chunk["choices"])
	if !ok || len(choices) == 0 {
		return nil, nil
	}

	var events []SSEEvent
	for _, cRaw := range choices {
		cm, ok := cRaw.(map[string]any)
		if !ok || cm == nil {
			continue
		}
		if len(choices) > 1 {
			if idx, hasIdx := parseInt(cm["index"]); hasIdx && idx != 0 {
				continue
			}
		}

		delta, _ := cm["delta"].(map[string]any)
		if delta == nil {
			delta, _ = cm["message"].(map[string]any)
		}

		if delta != nil {
			// 1. Thinking / reasoning delta
			rDelta := firstNonEmptyString(
				stringField(delta, "reasoning_content"),
				stringField(delta, "reasoning_text"),
				stringField(delta, "reasoning"),
			)
			if rDelta != "" {
				s.emitThinkingDeltaLocked(&events, rDelta)
			}

			// 2. Text / refusal deltas
			if cDelta := stringField(delta, "content"); cDelta != "" {
				s.emitTextDeltaLocked(&events, cDelta)
			}
			if refDelta := stringField(delta, "refusal"); refDelta != "" {
				s.emitTextDeltaLocked(&events, refDelta)
			}

			// 3. Tool call deltas
			if tcs, ok := toAnySlice(delta["tool_calls"]); ok && len(tcs) > 0 {
				for i, tcRaw := range tcs {
					tc, ok := tcRaw.(map[string]any)
					if !ok || tc == nil {
						continue
					}
					s.emitToolCallDeltaLocked(&events, tc, i)
				}
			}
		}

		if fr := strings.TrimSpace(stringField(cm, "finish_reason")); fr != "" {
			s.finishReason = fr
		}
	}

	return events, nil
}

func (s *StreamTranslator) updateUsageLocked(rawUsage any) {
	uMap, ok := rawUsage.(map[string]any)
	if !ok || uMap == nil {
		return
	}
	if pt, hasPT := parseInt(uMap["prompt_tokens"]); hasPT && pt >= 0 {
		s.inputTokens = pt
	} else if it, hasIT := parseInt(uMap["input_tokens"]); hasIT && it >= 0 {
		s.inputTokens = it
	}
	if ct, hasCT := parseInt(uMap["completion_tokens"]); hasCT && ct >= 0 {
		s.outputTokens = ct
	} else if ot, hasOT := parseInt(uMap["output_tokens"]); hasOT && ot >= 0 {
		s.outputTokens = ot
	}
}

func (s *StreamTranslator) allocBlockIndexLocked() int {
	idx := s.nextBlockIdx
	s.nextBlockIdx++
	return idx
}

func (s *StreamTranslator) emitThinkingDeltaLocked(events *[]SSEEvent, thinking string) {
	if s.activeKind != blockThinking {
		s.closeActiveBlockLocked(events)
		idx := s.allocBlockIndexLocked()
		s.activeKind = blockThinking
		s.activeIdx = idx

		startBytes, _ := json.Marshal(contentBlockStartEnvelope{
			Type:  "content_block_start",
			Index: idx,
			ContentBlock: map[string]any{
				"type":     "thinking",
				"thinking": "",
			},
		})
		*events = append(*events, SSEEvent{
			Event: "content_block_start",
			Data:  startBytes,
		})
	}

	deltaBytes, _ := json.Marshal(contentBlockDeltaEnvelope{
		Type:  "content_block_delta",
		Index: s.activeIdx,
		Delta: thinkingDeltaPayload{
			Type:     "thinking_delta",
			Thinking: thinking,
		},
	})
	*events = append(*events, SSEEvent{
		Event: "content_block_delta",
		Data:  deltaBytes,
	})
}

func (s *StreamTranslator) emitTextDeltaLocked(events *[]SSEEvent, text string) {
	if s.activeKind != blockText {
		s.closeActiveBlockLocked(events)
		idx := s.allocBlockIndexLocked()
		s.activeKind = blockText
		s.activeIdx = idx

		startBytes, _ := json.Marshal(contentBlockStartEnvelope{
			Type:  "content_block_start",
			Index: idx,
			ContentBlock: textBlock{
				Type: "text",
				Text: "",
			},
		})
		*events = append(*events, SSEEvent{
			Event: "content_block_start",
			Data:  startBytes,
		})
	}

	deltaBytes, _ := json.Marshal(contentBlockDeltaEnvelope{
		Type:  "content_block_delta",
		Index: s.activeIdx,
		Delta: textDeltaPayload{
			Type: "text_delta",
			Text: text,
		},
	})
	*events = append(*events, SSEEvent{
		Event: "content_block_delta",
		Data:  deltaBytes,
	})
}

func (s *StreamTranslator) emitToolCallDeltaLocked(events *[]SSEEvent, tc map[string]any, fallbackIdx int) {
	tcIdx := fallbackIdx
	if parsedIdx, hasIdx := parseInt(tc["index"]); hasIdx {
		tcIdx = parsedIdx
	}

	fn, _ := tc["function"].(map[string]any)
	fnName := strings.TrimSpace(stringField(fn, "name"))
	argsDelta := stringField(fn, "arguments")

	slot, exists := s.toolSlots[tcIdx]
	if !exists {
		callID := strings.TrimSpace(stringField(tc, "id"))
		if callID == "" {
			callID = "toolu_" + newRandomHex(12)
		}
		if _, dup := s.seenToolIDs[callID]; dup {
			callID = fmt.Sprintf("%s_%d", callID, tcIdx)
		}
		s.seenToolIDs[callID] = struct{}{}

		slot = &streamToolSlot{
			tcIndex:    tcIdx,
			blockIndex: -1,
			id:         callID,
			name:       fnName,
		}
		s.toolSlots[tcIdx] = slot
		s.toolOrder = append(s.toolOrder, tcIdx)
		s.hasToolUse = true
	} else {
		if id := strings.TrimSpace(stringField(tc, "id")); id != "" && strings.HasPrefix(slot.id, "toolu_") && !slot.started {
			if _, dup := s.seenToolIDs[id]; !dup {
				delete(s.seenToolIDs, slot.id)
				slot.id = id
				s.seenToolIDs[id] = struct{}{}
			}
		}
		if fnName != "" && slot.name == "" {
			slot.name = fnName
		}
	}

	if slot.closed {
		return
	}

	// Start the tool_use content block as soon as we have its name or arguments.
	if !slot.started && (slot.name != "" || argsDelta != "") {
		s.startToolSlotLocked(events, slot)
	}

	if argsDelta != "" {
		if s.activeKind != blockToolUse || s.activeTool != slot {
			if !slot.started {
				s.startToolSlotLocked(events, slot)
			} else {
				return
			}
		}
		slot.emittedBytes += len(argsDelta)
		if strings.TrimSpace(argsDelta) != "" {
			slot.hasNonSpaceJSON = true
		}
		deltaBytes, _ := json.Marshal(contentBlockDeltaEnvelope{
			Type:  "content_block_delta",
			Index: slot.blockIndex,
			Delta: inputJSONDeltaPayload{
				Type:        "input_json_delta",
				PartialJSON: argsDelta,
			},
		})
		*events = append(*events, SSEEvent{
			Event: "content_block_delta",
			Data:  deltaBytes,
		})
	}
}

func (s *StreamTranslator) startToolSlotLocked(events *[]SSEEvent, slot *streamToolSlot) {
	if slot.started {
		return
	}
	s.closeActiveBlockLocked(events)
	idx := s.allocBlockIndexLocked()
	slot.blockIndex = idx
	slot.started = true

	s.activeKind = blockToolUse
	s.activeIdx = idx
	s.activeTool = slot

	startBytes, _ := json.Marshal(contentBlockStartEnvelope{
		Type:  "content_block_start",
		Index: idx,
		ContentBlock: toolUseBlock{
			Type:  "tool_use",
			ID:    slot.id,
			Name:  slot.name,
			Input: map[string]any{},
		},
	})
	*events = append(*events, SSEEvent{
		Event: "content_block_start",
		Data:  startBytes,
	})
}

func (s *StreamTranslator) closeActiveBlockLocked(events *[]SSEEvent) {
	switch s.activeKind {
	case blockNone:
		return

	case blockThinking:
		// ALWAYS emit signature_delta right before content_block_stop so Claude Code
		// and @anthropic-ai/sdk preserve multi-turn thinking blocks on round-2 replay.
		sigBytes, _ := json.Marshal(contentBlockDeltaEnvelope{
			Type:  "content_block_delta",
			Index: s.activeIdx,
			Delta: signatureDeltaPayload{
				Type:      "signature_delta",
				Signature: DefaultThinkingSignature,
			},
		})
		stopBytes, _ := json.Marshal(contentBlockStopEnvelope{
			Type:  "content_block_stop",
			Index: s.activeIdx,
		})
		*events = append(*events,
			SSEEvent{Event: "content_block_delta", Data: sigBytes},
			SSEEvent{Event: "content_block_stop", Data: stopBytes},
		)

	case blockText:
		stopBytes, _ := json.Marshal(contentBlockStopEnvelope{
			Type:  "content_block_stop",
			Index: s.activeIdx,
		})
		*events = append(*events, SSEEvent{
			Event: "content_block_stop",
			Data:  stopBytes,
		})

	case blockToolUse:
		if s.activeTool != nil && !s.activeTool.closed {
			// If zero non-whitespace partial_json bytes were emitted, emit "{}" before
			// content_block_stop so client SDK JSON.parse never fails on empty string.
			if s.activeTool.emittedBytes == 0 || !s.activeTool.hasNonSpaceJSON {
				emptyArgsBytes, _ := json.Marshal(contentBlockDeltaEnvelope{
					Type:  "content_block_delta",
					Index: s.activeIdx,
					Delta: inputJSONDeltaPayload{
						Type:        "input_json_delta",
						PartialJSON: "{}",
					},
				})
				*events = append(*events, SSEEvent{
					Event: "content_block_delta",
					Data:  emptyArgsBytes,
				})
			}
			s.activeTool.closed = true
		}
		stopBytes, _ := json.Marshal(contentBlockStopEnvelope{
			Type:  "content_block_stop",
			Index: s.activeIdx,
		})
		*events = append(*events, SSEEvent{
			Event: "content_block_stop",
			Data:  stopBytes,
		})
	}

	s.activeKind = blockNone
	s.activeIdx = -1
	s.activeTool = nil
}

// FinishEvents closes any open content block (synthesizing an empty text block if none
// was ever opened), resolves stop_reason, and emits message_delta + message_stop.
func (s *StreamTranslator) FinishEvents() ([]SSEEvent, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.finished {
		return nil, nil
	}
	s.finished = true

	var events []SSEEvent

	// Flush any deferred tool slot that received an ID without name/arguments before EOF.
	for _, tcIdx := range s.toolOrder {
		slot := s.toolSlots[tcIdx]
		if slot != nil && !slot.started && !slot.closed {
			s.startToolSlotLocked(&events, slot)
			s.closeActiveBlockLocked(&events)
		}
	}

	s.closeActiveBlockLocked(&events)

	if s.nextBlockIdx == 0 {
		idx := s.allocBlockIndexLocked()
		startBytes, _ := json.Marshal(contentBlockStartEnvelope{
			Type:  "content_block_start",
			Index: idx,
			ContentBlock: textBlock{
				Type: "text",
				Text: "",
			},
		})
		stopBytes, _ := json.Marshal(contentBlockStopEnvelope{
			Type:  "content_block_stop",
			Index: idx,
		})
		events = append(events,
			SSEEvent{Event: "content_block_start", Data: startBytes},
			SSEEvent{Event: "content_block_stop", Data: stopBytes},
		)
	}

	stopReason := mapChatFinishReason(s.finishReason, s.hasToolUse)
	msgDeltaBytes, _ := json.Marshal(messageDeltaEnvelope{
		Type: "message_delta",
		Delta: messageDeltaPayload{
			StopReason:   stopReason,
			StopSequence: nil,
		},
		Usage: anthropicUsage{
			InputTokens:  s.inputTokens,
			OutputTokens: s.outputTokens,
		},
	})

	events = append(events,
		SSEEvent{
			Event: "message_delta",
			Data:  msgDeltaBytes,
		},
		SSEEvent{
			Event: "message_stop",
			Data:  []byte(`{"type":"message_stop"}`),
		},
	)

	return events, nil
}

// ErrorEvents emits a terminal `event: error` SSE frame formatted per Anthropic error envelope spec.
func (s *StreamTranslator) ErrorEvents(status int, message string) []SSEEvent {
	s.mu.Lock()
	s.finished = true
	s.mu.Unlock()

	return []SSEEvent{
		{
			Event: "error",
			Data:  FormatErrorJSON(status, message),
		},
	}
}

type anthropicErrorDetail struct {
	Type    string `json:"type"`
	Message string `json:"message"`
}

type anthropicErrorEnvelope struct {
	Type  string               `json:"type"`
	Error anthropicErrorDetail `json:"error"`
}

// FormatErrorJSON formats an HTTP status code and message into an Anthropic Messages API error JSON object.
func FormatErrorJSON(status int, message string) []byte {
	var errType string
	switch status {
	case 400:
		errType = "invalid_request_error"
	case 401:
		errType = "authentication_error"
	case 403:
		errType = "permission_error"
	case 404:
		errType = "not_found_error"
	case 413:
		errType = "request_too_large"
	case 429:
		errType = "rate_limit_error"
	default:
		errType = "api_error"
	}

	if strings.TrimSpace(message) == "" {
		message = errType
	}

	b, _ := json.Marshal(anthropicErrorEnvelope{
		Type: "error",
		Error: anthropicErrorDetail{
			Type:    errType,
			Message: message,
		},
	})
	return b
}

// EstimateCountTokens performs a fast, zero-network, zero-allocation token estimate
// across `system`, `messages`, and `tools` for POST /v1/messages/count_tokens (minimum 1).
func EstimateCountTokens(raw map[string]any) int {
	if raw == nil {
		return 1
	}

	total := 0
	if sys, exists := raw["system"]; exists && sys != nil {
		total += 4 + estimateValueTokens(sys)
	}
	if msgs, exists := raw["messages"]; exists && msgs != nil {
		total += estimateMessagesTokens(msgs)
	}
	if tools, exists := raw["tools"]; exists && tools != nil {
		total += estimateToolsTokens(tools)
	}

	if total < 1 {
		return 1
	}
	return total
}

func estimateMessagesTokens(v any) int {
	switch s := v.(type) {
	case []any:
		total := 0
		for _, item := range s {
			total += 4 + estimateValueTokens(item)
		}
		return total
	case []map[string]any:
		total := 0
		for _, item := range s {
			total += 4 + estimateMapTokens(item)
		}
		return total
	default:
		return estimateValueTokens(v)
	}
}

func estimateToolsTokens(v any) int {
	switch s := v.(type) {
	case []any:
		total := 0
		for _, item := range s {
			total += 8 + estimateValueTokens(item)
		}
		return total
	case []map[string]any:
		total := 0
		for _, item := range s {
			total += 8 + estimateMapTokens(item)
		}
		return total
	default:
		return estimateValueTokens(v)
	}
}

func estimateValueTokens(v any) int {
	switch x := v.(type) {
	case nil:
		return 0
	case string:
		return estimateStringTokens(x)
	case bool:
		return 1
	case int, int64, int32, float64, float32, json.Number:
		return 2
	case map[string]any:
		return estimateMapTokens(x)
	case []any:
		total := 0
		for _, elem := range x {
			total += estimateValueTokens(elem)
		}
		return total
	case []map[string]any:
		total := 0
		for _, elem := range x {
			total += estimateMapTokens(elem)
		}
		return total
	case []string:
		total := 0
		for _, elem := range x {
			total += estimateStringTokens(elem)
		}
		return total
	default:
		return 1
	}
}

func estimateMapTokens(m map[string]any) int {
	if len(m) == 0 {
		return 0
	}
	// Avoid counting raw base64 image payloads as hundreds of thousands of text tokens.
	bType := stringField(m, "type")
	if bType == "image" || bType == "image_url" {
		return estimatedTokensPerImage
	}
	if bType == "base64" {
		if _, hasData := m["data"]; hasData {
			return estimatedTokensPerImage
		}
	}

	total := 0
	for k, val := range m {
		if k == "cache_control" || k == "signature" {
			continue
		}
		// Structural key overhead + value tokens
		total += (len(k)+3)/4 + estimateValueTokens(val)
	}
	return total
}

func estimateStringTokens(s string) int {
	if len(s) == 0 {
		return 0
	}
	asciiBytes := 0
	nonASCIIRunes := 0
	for i := 0; i < len(s); {
		b := s[i]
		if b < utf8.RuneSelf {
			asciiBytes++
			i++
			continue
		}
		_, size := utf8.DecodeRuneInString(s[i:])
		nonASCIIRunes++
		i += size
	}
	tokens := (asciiBytes + 3) / 4
	// CJK / non-ASCII runes average ~1.3-1.5 BPE tokens per character
	tokens += nonASCIIRunes + (nonASCIIRunes+2)/3
	if tokens < 1 {
		return 1
	}
	return tokens
}

func mapChatFinishReason(finishReason string, hasToolUse bool) string {
	if hasToolUse {
		return "tool_use"
	}
	switch strings.ToLower(strings.TrimSpace(finishReason)) {
	case "tool_calls", "function_call":
		return "tool_use"
	case "length":
		return "max_tokens"
	default:
		return "end_turn"
	}
}

func extractUsageTokens(rawUsage any) (inputTokens int, outputTokens int) {
	uMap, ok := rawUsage.(map[string]any)
	if !ok || uMap == nil {
		return 0, 0
	}
	if pt, ok := parseInt(uMap["prompt_tokens"]); ok && pt >= 0 {
		inputTokens = pt
	} else if it, ok := parseInt(uMap["input_tokens"]); ok && it >= 0 {
		inputTokens = it
	}
	if ct, ok := parseInt(uMap["completion_tokens"]); ok && ct >= 0 {
		outputTokens = ct
	} else if ot, ok := parseInt(uMap["output_tokens"]); ok && ot >= 0 {
		outputTokens = ot
	}
	return inputTokens, outputTokens
}

func extractMessageText(content any) string {
	switch c := content.(type) {
	case nil:
		return ""
	case string:
		return c
	default:
		blocks, ok := toAnySlice(content)
		if !ok {
			return ""
		}
		var parts []string
		for _, bRaw := range blocks {
			switch b := bRaw.(type) {
			case string:
				if b != "" {
					parts = append(parts, b)
				}
			case map[string]any:
				if b == nil {
					continue
				}
				if t, ok := b["text"].(string); ok {
					parts = append(parts, t)
				} else if ref, ok := b["refusal"].(string); ok {
					parts = append(parts, ref)
				}
			}
		}
		return strings.Join(parts, "\n")
	}
}

func normalizeMessageID(id string) string {
	id = strings.TrimSpace(id)
	if id == "" {
		return "msg_" + newRandomHex(12)
	}
	if strings.HasPrefix(id, "msg_") {
		return id
	}
	id = strings.TrimPrefix(id, "chatcmpl-")
	id = strings.TrimPrefix(id, "cmpl-")
	if id == "" {
		return "msg_" + newRandomHex(12)
	}
	return "msg_" + id
}

func newRandomHex(numBytes int) string {
	b := make([]byte, numBytes)
	if _, err := rand.Read(b); err != nil {
		return strconv.FormatInt(time.Now().UnixNano(), 16)
	}
	return hex.EncodeToString(b)
}

func toAnySlice(v any) ([]any, bool) {
	switch s := v.(type) {
	case []any:
		return s, true
	case []map[string]any:
		out := make([]any, len(s))
		for i, item := range s {
			out[i] = item
		}
		return out, true
	case []string:
		out := make([]any, len(s))
		for i, item := range s {
			out[i] = item
		}
		return out, true
	default:
		return nil, false
	}
}

func toNonEmptyStopSlice(v any) (any, bool) {
	switch s := v.(type) {
	case []any:
		if len(s) == 0 {
			return nil, false
		}
		return s, true
	case []string:
		if len(s) == 0 {
			return nil, false
		}
		return s, true
	case string:
		if s == "" {
			return nil, false
		}
		return []string{s}, true
	default:
		return nil, false
	}
}

func stringField(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	s, _ := m[key].(string)
	return s
}

func firstNonEmptyString(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

func parseInt(v any) (int, bool) {
	switch x := v.(type) {
	case int:
		return x, true
	case int64:
		return int(x), true
	case int32:
		return int(x), true
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return 0, false
		}
		return int(x), true
	case float32:
		return int(x), true
	case uint:
		return int(x), true
	case uint64:
		return int(x), true
	case json.Number:
		if i, err := x.Int64(); err == nil {
			return int(i), true
		}
		if f, err := x.Float64(); err == nil {
			return int(f), true
		}
		return 0, false
	case string:
		i, err := strconv.Atoi(strings.TrimSpace(x))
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
		case "true", "1", "yes":
			return true, true
		case "false", "0", "no":
			return false, true
		}
	}
	return false, false
}
