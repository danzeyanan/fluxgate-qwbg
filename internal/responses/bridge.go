package responses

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
)

// SSEEvent represents an ordered OpenAI Responses server-sent event frame.
type SSEEvent struct {
	Event string
	Data  []byte
}

// ToChatRequest translates an inbound OpenAI Responses API (/v1/responses) JSON map
// into a standard OpenAI Chat Completions request map, preserving instructions,
// multi-turn reasoning items, function/custom tool calls & outputs, multimodal
// user blocks, dynamic tool updates, and thinking effort overrides.
func ToChatRequest(raw map[string]any) (chatReq map[string]any, isStream bool, err error) {
	if raw == nil {
		return nil, false, errors.New("request body must be a JSON object")
	}

	model, _ := raw["model"].(string)
	model = strings.TrimSpace(model)
	if model == "" {
		return nil, false, errors.New("model is required")
	}

	isStream, _ = raw["stream"].(bool)

	messages := make([]map[string]any, 0, 8)

	// 1. Leading instructions -> system message
	if instrRaw, exists := raw["instructions"]; exists && instrRaw != nil {
		instrText := extractInstructionsText(instrRaw)
		if instrText != "" {
			messages = append(messages, map[string]any{
				"role":    "system",
				"content": instrText,
			})
		}
	}

	// Tool accumulator with ordered name-based upsert (supports top-level tools + additional_tools / tool_search_output)
	var toolList []any
	toolIndexByName := make(map[string]int)
	var addRawTools func(rawTools []any) error
	addRawTools = func(rawTools []any) error {
		for _, tRaw := range rawTools {
			tm, ok := tRaw.(map[string]any)
			if !ok || tm == nil {
				return errors.New("each tool definition must be a JSON object")
			}
			ttype, _ := tm["type"].(string)
			ttype = strings.TrimSpace(ttype)
			if ttype == "namespace" {
				if nested, hasNested := tm["tools"].([]any); hasNested && len(nested) > 0 {
					if err := addRawTools(nested); err != nil {
						return err
					}
				}
				continue
			}
			converted, name, convErr := convertResponsesTool(tm)
			if convErr != nil {
				return convErr
			}
			if converted == nil {
				continue
			}
			if idx, exists := toolIndexByName[name]; exists {
				toolList[idx] = converted
			} else {
				toolIndexByName[name] = len(toolList)
				toolList = append(toolList, converted)
			}
		}
		return nil
	}

	if rawToolsVal, exists := raw["tools"]; exists && rawToolsVal != nil {
		rawToolsSlice, ok := rawToolsVal.([]any)
		if !ok {
			return nil, false, errors.New("tools must be an array")
		}
		if err := addRawTools(rawToolsSlice); err != nil {
			return nil, false, err
		}
	}

	// 2. Convert input
	var effortOverride string
	var pendingReasoning []string

	flushPendingReasoning := func() string {
		if len(pendingReasoning) == 0 {
			return ""
		}
		joined := strings.Join(pendingReasoning, "\n\n")
		pendingReasoning = pendingReasoning[:0]
		return joined
	}

	attachReasoningToMsg := func(msg map[string]any, rText string) {
		if rText == "" {
			return
		}
		if prev, ok := msg["reasoning_content"].(string); ok && prev != "" {
			msg["reasoning_content"] = prev + "\n\n" + rText
		} else {
			msg["reasoning_content"] = rText
		}
	}

	inputRaw, hasInput := raw["input"]
	if hasInput && inputRaw != nil {
		switch inp := inputRaw.(type) {
		case string:
			messages = append(messages, map[string]any{
				"role":    "user",
				"content": inp,
			})

		case map[string]any:
			if err := processInputItem(inp, &messages, &pendingReasoning, &effortOverride, flushPendingReasoning, attachReasoningToMsg, addRawTools); err != nil {
				return nil, false, err
			}

		case []any:
			for _, itemRaw := range inp {
				switch item := itemRaw.(type) {
				case string:
					messages = append(messages, map[string]any{
						"role":    "user",
						"content": item,
					})
				case map[string]any:
					if err := processInputItem(item, &messages, &pendingReasoning, &effortOverride, flushPendingReasoning, attachReasoningToMsg, addRawTools); err != nil {
						return nil, false, err
					}
				default:
					return nil, false, errors.New("unsupported item in input array")
				}
			}

		default:
			return nil, false, errors.New("input must be a string or array of items")
		}
	}

	// If trailing reasoning had no subsequent item, attach to last assistant message if applicable
	if len(pendingReasoning) > 0 && len(messages) > 0 {
		last := messages[len(messages)-1]
		if role, _ := last["role"].(string); role == "assistant" {
			attachReasoningToMsg(last, flushPendingReasoning())
		}
	}

	if len(messages) == 0 {
		return nil, false, errors.New("input must produce at least one message")
	}

	msgsAny := make([]any, len(messages))
	for i, m := range messages {
		msgsAny[i] = m
	}

	chatReq = map[string]any{
		"model":    model,
		"stream":   isStream,
		"messages": msgsAny,
	}
	if len(toolList) > 0 {
		chatReq["tools"] = toolList
	}

	// 3. Map sampling, token limits, tool_choice, parallel_tool_calls, structured text format, and reasoning effort
	if mot, exists := raw["max_output_tokens"]; exists && mot != nil {
		chatReq["max_completion_tokens"] = mot
	} else if mct, exists := raw["max_completion_tokens"]; exists && mct != nil {
		chatReq["max_completion_tokens"] = mct
	} else if mt, exists := raw["max_tokens"]; exists && mt != nil {
		chatReq["max_tokens"] = mt
	}

	for _, k := range []string{"temperature", "top_p", "parallel_tool_calls", "stop", "seed"} {
		if v, exists := raw[k]; exists && v != nil {
			chatReq[k] = v
		}
	}

	if tcRaw, exists := raw["tool_choice"]; exists && tcRaw != nil {
		chatReq["tool_choice"] = convertToolChoice(tcRaw)
	}

	if rfRaw, exists := raw["response_format"]; exists && rfRaw != nil {
		chatReq["response_format"] = rfRaw
	} else if textCfg, ok := raw["text"].(map[string]any); ok {
		if fmtCfg, ok := textCfg["format"].(map[string]any); ok {
			if mappedRF := convertTextFormat(fmtCfg); mappedRF != nil {
				chatReq["response_format"] = mappedRF
			}
		}
	}

	// Reasoning / thinking parameters
	var reqReasoningEffort string
	if rMap, ok := raw["reasoning"].(map[string]any); ok {
		if eff, ok := rMap["effort"].(string); ok && strings.TrimSpace(eff) != "" {
			reqReasoningEffort = strings.TrimSpace(eff)
		}
		if effortOverride == "" {
			chatReq["reasoning"] = rMap
		}
	}
	if reStr, ok := raw["reasoning_effort"].(string); ok && strings.TrimSpace(reStr) != "" && reqReasoningEffort == "" {
		reqReasoningEffort = strings.TrimSpace(reStr)
	}
	if effortOverride != "" {
		chatReq["reasoning_effort"] = effortOverride
	} else if reqReasoningEffort != "" {
		chatReq["reasoning_effort"] = reqReasoningEffort
	}

	// Preserve optional provider-specific thinking knobs if caller passed them alongside Responses payload
	for _, k := range []string{"thinking", "enable_thinking", "thinking_budget", "thinking_token_budget", "thinking_budget_tokens", "chat_template_kwargs"} {
		if v, exists := raw[k]; exists && v != nil {
			chatReq[k] = v
		}
	}

	return chatReq, isStream, nil
}

func processInputItem(
	item map[string]any,
	messages *[]map[string]any,
	pendingReasoning *[]string,
	effortOverride *string,
	flushPendingReasoning func() string,
	attachReasoningToMsg func(map[string]any, string),
	addRawTools func([]any) error,
) error {
	itemType, _ := item["type"].(string)
	role, _ := item["role"].(string)

	switch itemType {
	case "configuration_update":
		if rMap, ok := item["reasoning"].(map[string]any); ok {
			if eff, ok := rMap["effort"].(string); ok && strings.TrimSpace(eff) != "" {
				*effortOverride = strings.TrimSpace(eff)
			}
		}
		return nil

	case "additional_tools", "tool_search_output":
		if toolsSlice, ok := item["tools"].([]any); ok {
			return addRawTools(toolsSlice)
		}
		return nil

	case "tool_search_call", "item_reference", "compaction":
		return nil

	case "reasoning":
		rText := extractReasoningItemText(item)
		if rText != "" {
			*pendingReasoning = append(*pendingReasoning, rText)
		}
		return nil

	case "function_call", "custom_tool_call":
		callID := extractNormalizedCallID(item)
		if callID == "" {
			callID = "call_" + newRandomHex(12)
		}
		name, _ := item["name"].(string)
		name = strings.TrimSpace(name)
		if name == "" {
			return errors.New(itemType + " item missing name")
		}

		var argsStr string
		if itemType == "custom_tool_call" {
			var inputStr string
			if s, ok := item["input"].(string); ok {
				inputStr = s
			} else if item["input"] != nil {
				inputStr = fmt.Sprint(item["input"])
			}
			b, _ := json.Marshal(map[string]string{"input": inputStr})
			argsStr = string(b)
		} else {
			switch a := item["arguments"].(type) {
			case string:
				if strings.TrimSpace(a) == "" {
					argsStr = "{}"
				} else {
					argsStr = a
				}
			case nil:
				argsStr = "{}"
			default:
				b, err := json.Marshal(a)
				if err != nil {
					argsStr = "{}"
				} else {
					argsStr = string(b)
				}
			}
		}

		tcObj := map[string]any{
			"id":   callID,
			"type": "function",
			"function": map[string]any{
				"name":      name,
				"arguments": argsStr,
			},
		}

		rText := flushPendingReasoning()
		if n := len(*messages); n > 0 {
			last := (*messages)[n-1]
			if lastRole, _ := last["role"].(string); lastRole == "assistant" {
				attachReasoningToMsg(last, rText)
				existingTCs, _ := last["tool_calls"].([]any)
				last["tool_calls"] = append(existingTCs, tcObj)
				return nil
			}
		}

		assistantMsg := map[string]any{
			"role":       "assistant",
			"content":    "",
			"tool_calls": []any{tcObj},
		}
		attachReasoningToMsg(assistantMsg, rText)
		*messages = append(*messages, assistantMsg)
		return nil

	case "function_call_output", "custom_tool_call_output":
		callID := extractNormalizedCallID(item)
		outputText := extractToolOutputText(item["output"])
		*messages = append(*messages, map[string]any{
			"role":         "tool",
			"tool_call_id": callID,
			"content":      outputText,
		})
		return nil
	}

	// Message-like items (either type == "message" or type == "" with explicit role)
	switch role {
	case "system", "developer":
		*messages = append(*messages, map[string]any{
			"role":    role,
			"content": extractPlainText(item["content"]),
		})
		return nil

	case "user":
		*messages = append(*messages, map[string]any{
			"role":    "user",
			"content": convertUserContent(item["content"]),
		})
		return nil

	case "assistant":
		text := extractAssistantContent(item["content"])
		if text == "" {
			if ref, ok := item["refusal"].(string); ok {
				text = ref
			}
		}
		rText := flushPendingReasoning()
		if inlineR, ok := item["reasoning_content"].(string); ok && inlineR != "" {
			if rText != "" {
				rText = rText + "\n\n" + inlineR
			} else {
				rText = inlineR
			}
		}

		if n := len(*messages); n > 0 {
			last := (*messages)[n-1]
			if lastRole, _ := last["role"].(string); lastRole == "assistant" {
				prevContent, _ := last["content"].(string)
				if prevContent != "" && text != "" {
					last["content"] = prevContent + "\n" + text
				} else if text != "" {
					last["content"] = text
				}
				attachReasoningToMsg(last, rText)
				return nil
			}
		}

		assistantMsg := map[string]any{
			"role":    "assistant",
			"content": text,
		}
		attachReasoningToMsg(assistantMsg, rText)
		*messages = append(*messages, assistantMsg)
		return nil
	}

	if itemType == "message" && role == "" {
		// Default untagged message items to user role
		*messages = append(*messages, map[string]any{
			"role":    "user",
			"content": convertUserContent(item["content"]),
		})
		return nil
	}

	return nil
}

func extractInstructionsText(v any) string {
	switch val := v.(type) {
	case string:
		return val
	case []any:
		var parts []string
		for _, rawItem := range val {
			switch it := rawItem.(type) {
			case string:
				if it != "" {
					parts = append(parts, it)
				}
			case map[string]any:
				if t, ok := it["text"].(string); ok && t != "" {
					parts = append(parts, t)
				} else if c := extractPlainText(it["content"]); c != "" {
					parts = append(parts, c)
				}
			}
		}
		return strings.Join(parts, "\n\n")
	default:
		return ""
	}
}

func extractReasoningItemText(item map[string]any) string {
	extractList := func(raw any) string {
		arr, ok := raw.([]any)
		if !ok {
			return ""
		}
		var parts []string
		for _, elem := range arr {
			switch v := elem.(type) {
			case string:
				if v != "" {
					parts = append(parts, v)
				}
			case map[string]any:
				if t, ok := v["text"].(string); ok && t != "" {
					parts = append(parts, t)
				}
			}
		}
		return strings.Join(parts, "\n\n")
	}

	if s := extractList(item["summary"]); s != "" {
		return s
	}
	if c := extractList(item["content"]); c != "" {
		return c
	}
	if t, ok := item["text"].(string); ok {
		return t
	}
	return ""
}

func extractPlainText(content any) string {
	switch c := content.(type) {
	case string:
		return c
	case []any:
		var parts []string
		for _, pRaw := range c {
			switch p := pRaw.(type) {
			case string:
				if p != "" {
					parts = append(parts, p)
				}
			case map[string]any:
				if t, ok := p["text"].(string); ok {
					parts = append(parts, t)
				} else if ref, ok := p["refusal"].(string); ok {
					parts = append(parts, ref)
				}
			}
		}
		return strings.Join(parts, "\n")
	default:
		return ""
	}
}

func extractAssistantContent(content any) string {
	switch c := content.(type) {
	case string:
		return c
	case []any:
		var b strings.Builder
		for _, pRaw := range c {
			pm, ok := pRaw.(map[string]any)
			if !ok {
				if s, isStr := pRaw.(string); isStr {
					b.WriteString(s)
				}
				continue
			}
			ptype, _ := pm["type"].(string)
			switch ptype {
			case "output_text", "text", "input_text", "":
				if t, ok := pm["text"].(string); ok {
					b.WriteString(t)
				}
			case "refusal":
				if ref, ok := pm["refusal"].(string); ok {
					b.WriteString(ref)
				} else if t, ok := pm["text"].(string); ok {
					b.WriteString(t)
				}
			}
		}
		return b.String()
	default:
		return ""
	}
}

func convertUserContent(content any) any {
	switch c := content.(type) {
	case string:
		return c
	case []any:
		out := make([]any, 0, len(c))
		for _, pRaw := range c {
			switch p := pRaw.(type) {
			case string:
				out = append(out, map[string]any{
					"type": "text",
					"text": p,
				})
			case map[string]any:
				ptype, _ := p["type"].(string)
				switch ptype {
				case "input_text", "text", "output_text":
					txt, _ := p["text"].(string)
					out = append(out, map[string]any{
						"type": "text",
						"text": txt,
					})
				case "input_image", "image_url":
					imgURL := extractImageURL(p)
					if imgURL != "" {
						imgObj := map[string]any{"url": imgURL}
						if detail, ok := p["detail"].(string); ok && detail != "" {
							imgObj["detail"] = detail
						} else if nested, ok := p["image_url"].(map[string]any); ok {
							if d, ok := nested["detail"].(string); ok && d != "" {
								imgObj["detail"] = d
							}
						}
						out = append(out, map[string]any{
							"type":      "image_url",
							"image_url": imgObj,
						})
					}
				default:
					if txt, ok := p["text"].(string); ok {
						out = append(out, map[string]any{
							"type": "text",
							"text": txt,
						})
					}
				}
			}
		}
		return out
	default:
		return ""
	}
}

func extractImageURL(part map[string]any) string {
	switch raw := part["image_url"].(type) {
	case string:
		return raw
	case map[string]any:
		if u, ok := raw["url"].(string); ok {
			return u
		}
	}
	if u, ok := part["url"].(string); ok {
		return u
	}
	if u, ok := part["file_url"].(string); ok {
		return u
	}
	return ""
}

func extractNormalizedCallID(item map[string]any) string {
	callID, _ := item["call_id"].(string)
	callID = strings.TrimSpace(callID)
	if callID == "" {
		id, _ := item["id"].(string)
		callID = strings.TrimSpace(id)
	}
	return stripPipeSuffix(callID)
}

func stripPipeSuffix(id string) string {
	if idx := strings.IndexByte(id, '|'); idx >= 0 {
		if idx > 0 {
			return id[:idx]
		}
		return id[idx+1:]
	}
	return id
}

func extractToolOutputText(output any) string {
	switch out := output.(type) {
	case nil:
		return ""
	case string:
		return out
	case []any:
		var textParts []string
		hasImage := false
		for _, elem := range out {
			switch v := elem.(type) {
			case string:
				if v != "" {
					textParts = append(textParts, v)
				}
			case map[string]any:
				ptype, _ := v["type"].(string)
				if ptype == "input_image" || ptype == "image_url" || ptype == "image" {
					hasImage = true
					continue
				}
				if t, ok := v["text"].(string); ok && t != "" {
					textParts = append(textParts, t)
				} else if c, ok := v["content"].(string); ok && c != "" {
					textParts = append(textParts, c)
				}
			}
		}
		if len(textParts) > 0 {
			return strings.Join(textParts, "\n")
		}
		if hasImage {
			return "(see attached image)"
		}
		return ""
	default:
		b, err := json.Marshal(out)
		if err != nil {
			return fmt.Sprint(out)
		}
		return string(b)
	}
}

func convertResponsesTool(tm map[string]any) (map[string]any, string, error) {
	ttype, _ := tm["type"].(string)
	ttype = strings.TrimSpace(ttype)
	if ttype == "" {
		ttype = "function"
	}

	switch ttype {
	case "function":
		// Support both already-nested Chat Completions tools and flat Responses tools
		if fnMap, ok := tm["function"].(map[string]any); ok && fnMap != nil {
			name, _ := fnMap["name"].(string)
			name = strings.TrimSpace(name)
			if name == "" {
				return nil, "", errors.New("function tool missing function.name")
			}
			fnOut := map[string]any{
				"name": name,
			}
			if desc, ok := fnMap["description"].(string); ok && desc != "" {
				fnOut["description"] = desc
			}
			if params, exists := fnMap["parameters"]; exists && params != nil {
				fnOut["parameters"] = params
			} else {
				fnOut["parameters"] = map[string]any{
					"type":       "object",
					"properties": map[string]any{},
				}
			}
			return map[string]any{
				"type":     "function",
				"function": fnOut,
			}, name, nil
		}

		name, _ := tm["name"].(string)
		name = strings.TrimSpace(name)
		if name == "" {
			return nil, "", errors.New("function tool missing name")
		}
		fnOut := map[string]any{
			"name": name,
		}
		if desc, ok := tm["description"].(string); ok && desc != "" {
			fnOut["description"] = desc
		}
		if params, exists := tm["parameters"]; exists && params != nil {
			fnOut["parameters"] = params
		} else {
			fnOut["parameters"] = map[string]any{
				"type":       "object",
				"properties": map[string]any{},
			}
		}
		return map[string]any{
			"type":     "function",
			"function": fnOut,
		}, name, nil

	case "custom":
		name, _ := tm["name"].(string)
		name = strings.TrimSpace(name)
		if name == "" {
			return nil, "", errors.New("custom tool missing name")
		}
		fnOut := map[string]any{
			"name": name,
			"parameters": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"input": map[string]any{"type": "string"},
				},
				"required": []any{"input"},
			},
		}
		if desc, ok := tm["description"].(string); ok && desc != "" {
			fnOut["description"] = desc
		}
		return map[string]any{
			"type":     "function",
			"function": fnOut,
		}, name, nil

	case "namespace", "web_search", "web_search_preview", "web_search_preview_2025_03_11",
		"file_search", "code_interpreter", "image_generation", "computer_use_preview",
		"mcp", "tool_search":
		// Built-in / server-side OpenAI Responses tools are not executable functions on QwenWork;
		// skip gracefully instead of rejecting the request with HTTP 400.
		return nil, "", nil

	default:
		return nil, "", fmt.Errorf("unsupported tool type %q", ttype)
	}
}

func convertToolChoice(tcRaw any) any {
	switch tc := tcRaw.(type) {
	case string:
		return tc
	case map[string]any:
		tcType, _ := tc["type"].(string)
		if tcType == "function" || tcType == "custom" {
			if _, hasNested := tc["function"].(map[string]any); hasNested && tcType == "function" {
				return tc
			}
			if name, ok := tc["name"].(string); ok && strings.TrimSpace(name) != "" {
				return map[string]any{
					"type": "function",
					"function": map[string]any{
						"name": strings.TrimSpace(name),
					},
				}
			}
		}
		if tcType == "allowed_tools" {
			if mode, ok := tc["mode"].(string); ok && mode != "" {
				return mode
			}
		}
		return tc
	default:
		return tcRaw
	}
}

func convertTextFormat(fmtCfg map[string]any) map[string]any {
	ftype, _ := fmtCfg["type"].(string)
	switch ftype {
	case "json_object":
		return map[string]any{"type": "json_object"}
	case "json_schema":
		js := map[string]any{}
		if name, ok := fmtCfg["name"].(string); ok && name != "" {
			js["name"] = name
		} else {
			js["name"] = "response_schema"
		}
		if schema, exists := fmtCfg["schema"]; exists && schema != nil {
			js["schema"] = schema
		}
		if desc, ok := fmtCfg["description"].(string); ok && desc != "" {
			js["description"] = desc
		}
		return map[string]any{
			"type":        "json_schema",
			"json_schema": js,
		}
	default:
		return nil
	}
}

// FromChatCompletionJSON converts a non-streaming OpenAI chat.completion JSON payload
// into an OpenAI Responses API response JSON object.
func FromChatCompletionJSON(chatJSON []byte, publicModel string) ([]byte, error) {
	var chat map[string]any
	if err := json.Unmarshal(chatJSON, &chat); err != nil {
		return nil, fmt.Errorf("invalid chat completion JSON: %w", err)
	}
	if chat == nil {
		return nil, errors.New("empty chat completion JSON")
	}

	respID := normalizeResponseID(stringField(chat, "id"))
	createdAt := int64(toInt(chat["created"]))
	if createdAt <= 0 {
		createdAt = time.Now().Unix()
	}

	model := strings.TrimSpace(publicModel)
	if model == "" {
		model = stringField(chat, "model")
	}

	status := "completed"
	var incompleteDetails any

	output := make([]any, 0, 4)
	var fullOutputText string

	if choices, ok := chat["choices"].([]any); ok && len(choices) > 0 {
		if c0, ok := choices[0].(map[string]any); ok && c0 != nil {
			finishReason := stringField(c0, "finish_reason")
			if finishReason == "length" {
				status = "incomplete"
				incompleteDetails = map[string]any{"reason": "max_output_tokens"}
			} else if finishReason == "content_filter" {
				status = "incomplete"
				incompleteDetails = map[string]any{"reason": "content_filter"}
			}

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
				if reasoningText != "" {
					output = append(output, map[string]any{
						"id":     "rs_" + newRandomHex(12),
						"type":   "reasoning",
						"status": "completed",
						"summary": []any{
							map[string]any{
								"type": "summary_text",
								"text": reasoningText,
							},
						},
					})
				}

				tcs, _ := msg["tool_calls"].([]any)
				hasToolCalls := len(tcs) > 0

				contentText := extractPlainText(msg["content"])
				refusalText := stringField(msg, "refusal")

				if refusalText != "" && contentText == "" {
					output = append(output, map[string]any{
						"id":     "msg_" + newRandomHex(12),
						"type":   "message",
						"status": "completed",
						"role":   "assistant",
						"phase":  "final_answer",
						"content": []any{
							map[string]any{
								"type":    "refusal",
								"refusal": refusalText,
							},
						},
					})
				} else if contentText != "" || !hasToolCalls {
					fullOutputText = contentText
					output = append(output, map[string]any{
						"id":     "msg_" + newRandomHex(12),
						"type":   "message",
						"status": "completed",
						"role":   "assistant",
						"phase":  "final_answer",
						"content": []any{
							map[string]any{
								"type":        "output_text",
								"text":        contentText,
								"annotations": []any{},
							},
						},
					})
				}

				seenCallIDs := make(map[string]struct{}, len(tcs))
				for idx, tcRaw := range tcs {
					tc, ok := tcRaw.(map[string]any)
					if !ok || tc == nil {
						continue
					}
					callID := strings.TrimSpace(stringField(tc, "id"))
					if callID == "" {
						callID = "call_" + newRandomHex(12)
					}
					if _, dup := seenCallIDs[callID]; dup {
						callID = fmt.Sprintf("%s_%d", callID, idx)
					}
					seenCallIDs[callID] = struct{}{}

					fn, _ := tc["function"].(map[string]any)
					fnName := stringField(fn, "name")
					fnArgs := repairArgumentsJSON(stringField(fn, "arguments"))

					output = append(output, map[string]any{
						"id":        "fc_" + newRandomHex(12),
						"type":      "function_call",
						"status":    "completed",
						"call_id":   callID,
						"name":      fnName,
						"arguments": fnArgs,
					})
				}
			}
		}
	}

	if len(output) == 0 {
		output = append(output, map[string]any{
			"id":     "msg_" + newRandomHex(12),
			"type":   "message",
			"status": "completed",
			"role":   "assistant",
			"phase":  "final_answer",
			"content": []any{
				map[string]any{
					"type":        "output_text",
					"text":        "",
					"annotations": []any{},
				},
			},
		})
	}

	respObj := map[string]any{
		"id":                 respID,
		"object":             "response",
		"created_at":         createdAt,
		"status":             status,
		"error":              nil,
		"incomplete_details": incompleteDetails,
		"model":              model,
		"output":             output,
		"output_text":        fullOutputText,
		"usage":              convertUsage(chat["usage"]),
	}
	if status == "completed" {
		respObj["completed_at"] = createdAt
	}

	return json.Marshal(respObj)
}

// StreamTranslator incrementally translates OpenAI chat.completion.chunk SSE payloads
// into strictly ordered OpenAI Responses API semantic SSE events.
type StreamTranslator struct {
	mu          sync.Mutex
	responseID  string
	publicModel string
	createdAt   int64
	seq         int

	outputItems []any

	reasoningOpen  bool
	reasoningIndex int
	reasoningID    string
	reasoningBuf   strings.Builder

	msgOpen      bool
	msgIndex     int
	msgID        string
	msgParts     []*msgPartState
	activePart   *msgPartState
	outputTxtBuf strings.Builder

	toolSlots   map[int]*toolSlotState
	toolOrder   []int
	seenCallIDs map[string]struct{}

	finishReason string
	rawUsage     any
	finished     bool
}

type msgPartState struct {
	contentIndex int
	isRefusal    bool
	buf          strings.Builder
	closed       bool
}

type toolSlotState struct {
	tcIndex     int
	outputIndex int
	itemID      string
	callID      string
	name        string
	argsBuf     strings.Builder
	closed      bool
}

// NewStreamTranslator constructs a new streaming Responses translator for a single response lifecycle.
func NewStreamTranslator(responseID string, publicModel string) *StreamTranslator {
	responseID = strings.TrimSpace(responseID)
	if responseID == "" {
		responseID = "resp_" + newRandomHex(12)
	} else if !strings.HasPrefix(responseID, "resp_") {
		responseID = "resp_" + responseID
	}
	return &StreamTranslator{
		responseID:  responseID,
		publicModel: publicModel,
		createdAt:   time.Now().Unix(),
		toolSlots:   make(map[int]*toolSlotState),
		seenCallIDs: make(map[string]struct{}),
	}
}

func (s *StreamTranslator) nextSeq() int {
	n := s.seq
	s.seq++
	return n
}

func (s *StreamTranslator) allocOutputSlot(placeholder any) int {
	idx := len(s.outputItems)
	s.outputItems = append(s.outputItems, placeholder)
	return idx
}

func (s *StreamTranslator) makeEvent(evType string, payload map[string]any) SSEEvent {
	payload["type"] = evType
	payload["sequence_number"] = s.nextSeq()
	b, _ := json.Marshal(payload)
	return SSEEvent{
		Event: evType,
		Data:  b,
	}
}

func (s *StreamTranslator) inProgressResponseSnapshot() map[string]any {
	return map[string]any{
		"id":                 s.responseID,
		"object":             "response",
		"created_at":         s.createdAt,
		"status":             "in_progress",
		"error":              nil,
		"incomplete_details": nil,
		"model":              s.publicModel,
		"output":             []any{},
		"output_text":        "",
	}
}

// StartEvents emits the initial response.created and response.in_progress lifecycle events.
func (s *StreamTranslator) StartEvents() []SSEEvent {
	s.mu.Lock()
	defer s.mu.Unlock()

	return []SSEEvent{
		s.makeEvent("response.created", map[string]any{
			"response": s.inProgressResponseSnapshot(),
		}),
		s.makeEvent("response.in_progress", map[string]any{
			"response": s.inProgressResponseSnapshot(),
		}),
	}
}

// OnChatChunk translates a single chat.completion.chunk JSON frame into zero or more Responses SSEEvents.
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

	if s.publicModel == "" {
		if m := stringField(chunk, "model"); m != "" {
			s.publicModel = m
		}
	}
	if u := chunk["usage"]; u != nil {
		s.rawUsage = u
	}

	choices, _ := chunk["choices"].([]any)
	if len(choices) == 0 {
		return nil, nil
	}

	var events []SSEEvent
	for _, cRaw := range choices {
		cm, ok := cRaw.(map[string]any)
		if !ok || cm == nil {
			continue
		}
		// Translate primary choice (index 0)
		if toInt(cm["index"]) != 0 && len(choices) > 1 {
			continue
		}

		delta, _ := cm["delta"].(map[string]any)
		if delta == nil {
			delta, _ = cm["message"].(map[string]any)
		}

		if delta != nil {
			// 1. Reasoning delta
			rDelta := firstNonEmptyString(
				stringField(delta, "reasoning_content"),
				stringField(delta, "reasoning_text"),
				stringField(delta, "reasoning"),
			)
			if rDelta != "" {
				s.appendReasoningDelta(&events, rDelta)
			}

			// 2. Text / refusal deltas
			cDelta := stringField(delta, "content")
			if cDelta != "" {
				s.closeReasoningLocked(&events)
				s.appendMessageDelta(&events, cDelta, false)
			}
			refDelta := stringField(delta, "refusal")
			if refDelta != "" {
				s.closeReasoningLocked(&events)
				s.appendMessageDelta(&events, refDelta, true)
			}

			// 3. Tool call deltas
			if tcs, ok := delta["tool_calls"].([]any); ok && len(tcs) > 0 {
				s.closeReasoningLocked(&events)
				s.closeMessageLocked(&events)
				for _, tcRaw := range tcs {
					tc, ok := tcRaw.(map[string]any)
					if !ok || tc == nil {
						continue
					}
					s.appendToolCallDelta(&events, tc)
				}
			}
		}

		if fr := stringField(cm, "finish_reason"); fr != "" {
			s.finishReason = fr
		}
	}

	return events, nil
}

func (s *StreamTranslator) appendReasoningDelta(events *[]SSEEvent, delta string) {
	if !s.reasoningOpen {
		s.reasoningID = "rs_" + newRandomHex(12)
		addedItem := map[string]any{
			"id":      s.reasoningID,
			"type":    "reasoning",
			"status":  "in_progress",
			"summary": []any{},
		}
		s.reasoningIndex = s.allocOutputSlot(addedItem)
		s.reasoningBuf.Reset()
		s.reasoningOpen = true

		*events = append(*events,
			s.makeEvent("response.output_item.added", map[string]any{
				"output_index": s.reasoningIndex,
				"item":         addedItem,
			}),
			s.makeEvent("response.reasoning_summary_part.added", map[string]any{
				"output_index":  s.reasoningIndex,
				"item_id":       s.reasoningID,
				"summary_index": 0,
				"part": map[string]any{
					"type": "summary_text",
					"text": "",
				},
			}),
		)
	}

	s.reasoningBuf.WriteString(delta)
	*events = append(*events, s.makeEvent("response.reasoning_summary_text.delta", map[string]any{
		"output_index":  s.reasoningIndex,
		"item_id":       s.reasoningID,
		"summary_index": 0,
		"delta":         delta,
	}))
}

func (s *StreamTranslator) closeReasoningLocked(events *[]SSEEvent) {
	if !s.reasoningOpen {
		return
	}
	fullText := s.reasoningBuf.String()
	donePart := map[string]any{
		"type": "summary_text",
		"text": fullText,
	}
	doneItem := map[string]any{
		"id":      s.reasoningID,
		"type":    "reasoning",
		"status":  "completed",
		"summary": []any{donePart},
	}
	s.outputItems[s.reasoningIndex] = doneItem
	s.reasoningOpen = false

	*events = append(*events,
		s.makeEvent("response.reasoning_summary_text.done", map[string]any{
			"output_index":  s.reasoningIndex,
			"item_id":       s.reasoningID,
			"summary_index": 0,
			"text":          fullText,
		}),
		s.makeEvent("response.reasoning_summary_part.done", map[string]any{
			"output_index":  s.reasoningIndex,
			"item_id":       s.reasoningID,
			"summary_index": 0,
			"part":          donePart,
		}),
		s.makeEvent("response.output_item.done", map[string]any{
			"output_index": s.reasoningIndex,
			"item":         doneItem,
		}),
	)
}

func (s *StreamTranslator) appendMessageDelta(events *[]SSEEvent, delta string, isRefusal bool) {
	if !s.msgOpen {
		s.msgID = "msg_" + newRandomHex(12)
		addedItem := map[string]any{
			"id":      s.msgID,
			"type":    "message",
			"status":  "in_progress",
			"role":    "assistant",
			"content": []any{},
		}
		s.msgIndex = s.allocOutputSlot(addedItem)
		s.msgParts = nil
		s.activePart = nil
		s.msgOpen = true

		*events = append(*events, s.makeEvent("response.output_item.added", map[string]any{
			"output_index": s.msgIndex,
			"item":         addedItem,
		}))
	}

	if s.activePart != nil && s.activePart.isRefusal != isRefusal {
		s.closeActiveMessagePartLocked(events)
	}

	if s.activePart == nil {
		partIdx := len(s.msgParts)
		ps := &msgPartState{
			contentIndex: partIdx,
			isRefusal:    isRefusal,
		}
		s.msgParts = append(s.msgParts, ps)
		s.activePart = ps

		var addedPart map[string]any
		if isRefusal {
			addedPart = map[string]any{
				"type":    "refusal",
				"refusal": "",
			}
		} else {
			addedPart = map[string]any{
				"type":        "output_text",
				"text":        "",
				"annotations": []any{},
			}
		}
		*events = append(*events, s.makeEvent("response.content_part.added", map[string]any{
			"output_index":  s.msgIndex,
			"item_id":       s.msgID,
			"content_index": ps.contentIndex,
			"part":          addedPart,
		}))
	}

	s.activePart.buf.WriteString(delta)
	if isRefusal {
		*events = append(*events, s.makeEvent("response.refusal.delta", map[string]any{
			"output_index":  s.msgIndex,
			"item_id":       s.msgID,
			"content_index": s.activePart.contentIndex,
			"delta":         delta,
		}))
	} else {
		s.outputTxtBuf.WriteString(delta)
		*events = append(*events, s.makeEvent("response.output_text.delta", map[string]any{
			"output_index":  s.msgIndex,
			"item_id":       s.msgID,
			"content_index": s.activePart.contentIndex,
			"delta":         delta,
			"logprobs":      []any{},
		}))
	}
}

func (s *StreamTranslator) closeActiveMessagePartLocked(events *[]SSEEvent) {
	ps := s.activePart
	if ps == nil || ps.closed {
		return
	}
	ps.closed = true
	fullText := ps.buf.String()

	if ps.isRefusal {
		donePart := map[string]any{
			"type":    "refusal",
			"refusal": fullText,
		}
		*events = append(*events,
			s.makeEvent("response.refusal.done", map[string]any{
				"output_index":  s.msgIndex,
				"item_id":       s.msgID,
				"content_index": ps.contentIndex,
				"refusal":       fullText,
			}),
			s.makeEvent("response.content_part.done", map[string]any{
				"output_index":  s.msgIndex,
				"item_id":       s.msgID,
				"content_index": ps.contentIndex,
				"part":          donePart,
			}),
		)
	} else {
		donePart := map[string]any{
			"type":        "output_text",
			"text":        fullText,
			"annotations": []any{},
		}
		*events = append(*events,
			s.makeEvent("response.output_text.done", map[string]any{
				"output_index":  s.msgIndex,
				"item_id":       s.msgID,
				"content_index": ps.contentIndex,
				"text":          fullText,
				"logprobs":      []any{},
			}),
			s.makeEvent("response.content_part.done", map[string]any{
				"output_index":  s.msgIndex,
				"item_id":       s.msgID,
				"content_index": ps.contentIndex,
				"part":          donePart,
			}),
		)
	}
	s.activePart = nil
}

func (s *StreamTranslator) closeMessageLocked(events *[]SSEEvent) {
	if !s.msgOpen {
		return
	}
	s.closeActiveMessagePartLocked(events)

	contentArr := make([]any, 0, len(s.msgParts))
	for _, ps := range s.msgParts {
		if ps.isRefusal {
			contentArr = append(contentArr, map[string]any{
				"type":    "refusal",
				"refusal": ps.buf.String(),
			})
		} else {
			contentArr = append(contentArr, map[string]any{
				"type":        "output_text",
				"text":        ps.buf.String(),
				"annotations": []any{},
			})
		}
	}

	doneItem := map[string]any{
		"id":      s.msgID,
		"type":    "message",
		"status":  "completed",
		"role":    "assistant",
		"phase":   "final_answer",
		"content": contentArr,
	}
	s.outputItems[s.msgIndex] = doneItem
	s.msgOpen = false

	*events = append(*events, s.makeEvent("response.output_item.done", map[string]any{
		"output_index": s.msgIndex,
		"item":         doneItem,
	}))
}

func (s *StreamTranslator) appendToolCallDelta(events *[]SSEEvent, tc map[string]any) {
	tcIdx := toInt(tc["index"])
	fn, _ := tc["function"].(map[string]any)

	slot, exists := s.toolSlots[tcIdx]
	if !exists {
		callID := strings.TrimSpace(stringField(tc, "id"))
		if callID == "" {
			callID = "call_" + newRandomHex(12)
		}
		if _, dup := s.seenCallIDs[callID]; dup {
			callID = fmt.Sprintf("%s_%d", callID, tcIdx)
		}
		s.seenCallIDs[callID] = struct{}{}

		fnName := stringField(fn, "name")
		itemID := "fc_" + newRandomHex(12)

		addedItem := map[string]any{
			"id":        itemID,
			"type":      "function_call",
			"status":    "in_progress",
			"call_id":   callID,
			"name":      fnName,
			"arguments": "",
		}
		outIdx := s.allocOutputSlot(addedItem)

		slot = &toolSlotState{
			tcIndex:     tcIdx,
			outputIndex: outIdx,
			itemID:      itemID,
			callID:      callID,
			name:        fnName,
		}
		s.toolSlots[tcIdx] = slot
		s.toolOrder = append(s.toolOrder, tcIdx)

		*events = append(*events, s.makeEvent("response.output_item.added", map[string]any{
			"output_index": slot.outputIndex,
			"item":         addedItem,
		}))
	} else {
		if nm := stringField(fn, "name"); nm != "" && slot.name == "" {
			slot.name = nm
		}
	}

	if argsDelta := stringField(fn, "arguments"); argsDelta != "" {
		slot.argsBuf.WriteString(argsDelta)
		*events = append(*events, s.makeEvent("response.function_call_arguments.delta", map[string]any{
			"output_index": slot.outputIndex,
			"item_id":      slot.itemID,
			"delta":        argsDelta,
		}))
	}
}

// FinishEvents closes all open reasoning, message, and function_call items, repairing
// any malformed tool argument JSON, and emits the terminal response.completed or response.incomplete event.
func (s *StreamTranslator) FinishEvents() ([]SSEEvent, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.finished {
		return nil, nil
	}
	s.finished = true

	var events []SSEEvent

	s.closeReasoningLocked(&events)
	s.closeMessageLocked(&events)

	for _, tcIdx := range s.toolOrder {
		slot := s.toolSlots[tcIdx]
		if slot == nil || slot.closed {
			continue
		}
		slot.closed = true
		finalArgs := repairArgumentsJSON(slot.argsBuf.String())

		doneItem := map[string]any{
			"id":        slot.itemID,
			"type":      "function_call",
			"status":    "completed",
			"call_id":   slot.callID,
			"name":      slot.name,
			"arguments": finalArgs,
		}
		s.outputItems[slot.outputIndex] = doneItem

		events = append(events,
			s.makeEvent("response.function_call_arguments.done", map[string]any{
				"output_index": slot.outputIndex,
				"item_id":      slot.itemID,
				"name":         slot.name,
				"arguments":    finalArgs,
			}),
			s.makeEvent("response.output_item.done", map[string]any{
				"output_index": slot.outputIndex,
				"item":         doneItem,
			}),
		)
	}

	// If stream produced zero items (e.g. empty assistant message ""), emit a clean empty assistant message item
	if len(s.outputItems) == 0 {
		s.appendMessageDelta(&events, "", false)
		// appendMessageDelta ignores empty string delta? No, it appends "" and creates the slot/part!
		s.closeMessageLocked(&events)
	}

	status := "completed"
	terminalEvent := "response.completed"
	var incompleteDetails any

	if s.finishReason == "length" {
		status = "incomplete"
		terminalEvent = "response.incomplete"
		incompleteDetails = map[string]any{
			"reason": "max_output_tokens",
		}
	} else if s.finishReason == "content_filter" {
		status = "incomplete"
		terminalEvent = "response.incomplete"
		incompleteDetails = map[string]any{
			"reason": "content_filter",
		}
	}

	respObj := map[string]any{
		"id":                 s.responseID,
		"object":             "response",
		"created_at":         s.createdAt,
		"status":             status,
		"error":              nil,
		"incomplete_details": incompleteDetails,
		"model":              s.publicModel,
		"output":             s.outputItems,
		"output_text":        s.outputTxtBuf.String(),
		"usage":              convertUsage(s.rawUsage),
	}
	if status == "completed" {
		respObj["completed_at"] = time.Now().Unix()
	}

	events = append(events, s.makeEvent(terminalEvent, map[string]any{
		"response": respObj,
	}))

	return events, nil
}

// ErrorEvents emits clean terminal response.failed and error SSE events when an upstream error interrupts the stream.
func (s *StreamTranslator) ErrorEvents(code, message string) []SSEEvent {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.finished = true
	if strings.TrimSpace(code) == "" {
		code = "upstream_error"
	}
	if strings.TrimSpace(message) == "" {
		message = "upstream stream failed"
	}

	errObj := map[string]any{
		"code":    code,
		"message": message,
	}
	failedResp := map[string]any{
		"id":                 s.responseID,
		"object":             "response",
		"created_at":         s.createdAt,
		"status":             "failed",
		"error":              errObj,
		"incomplete_details": nil,
		"model":              s.publicModel,
		"output":             nonNilSlice(s.outputItems),
		"output_text":        s.outputTxtBuf.String(),
	}

	return []SSEEvent{
		s.makeEvent("response.failed", map[string]any{
			"response": failedResp,
		}),
		s.makeEvent("error", map[string]any{
			"code":    code,
			"message": message,
			"param":   nil,
			"error": map[string]any{
				"type":    code,
				"code":    code,
				"message": message,
			},
		}),
	}
}

func convertUsage(raw any) map[string]any {
	uMap, _ := raw.(map[string]any)
	inputTokens := 0
	outputTokens := 0
	totalTokens := 0
	cachedTokens := 0
	reasoningTokens := 0

	if uMap != nil {
		inputTokens = firstPositiveInt(uMap["prompt_tokens"], uMap["input_tokens"])
		outputTokens = firstPositiveInt(uMap["completion_tokens"], uMap["output_tokens"])
		totalTokens = toInt(uMap["total_tokens"])
		if totalTokens <= 0 {
			totalTokens = inputTokens + outputTokens
		}

		if ptd, ok := uMap["prompt_tokens_details"].(map[string]any); ok {
			cachedTokens = toInt(ptd["cached_tokens"])
		} else if itd, ok := uMap["input_tokens_details"].(map[string]any); ok {
			cachedTokens = toInt(itd["cached_tokens"])
		} else {
			cachedTokens = toInt(uMap["prompt_cache_hit_tokens"])
		}

		if ctd, ok := uMap["completion_tokens_details"].(map[string]any); ok {
			reasoningTokens = toInt(ctd["reasoning_tokens"])
		} else if otd, ok := uMap["output_tokens_details"].(map[string]any); ok {
			reasoningTokens = toInt(otd["reasoning_tokens"])
		}
	}

	return map[string]any{
		"input_tokens":  inputTokens,
		"output_tokens": outputTokens,
		"total_tokens":  totalTokens,
		"input_tokens_details": map[string]any{
			"cached_tokens": cachedTokens,
		},
		"output_tokens_details": map[string]any{
			"reasoning_tokens": reasoningTokens,
		},
	}
}

// repairArgumentsJSON guarantees a valid JSON object string for tool call arguments.
// If raw is already a valid JSON object, it is returned untouched with zero reformatting.
func repairArgumentsJSON(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "{}"
	}
	if isValidJSONObject(raw) {
		return raw
	}

	stripped := stripCodeFence(trimmed)
	if stripped != trimmed && isValidJSONObject(stripped) {
		return stripped
	}

	repaired := balanceTruncatedJSONObject(stripped)
	if isValidJSONObject(repaired) {
		return repaired
	}

	// If valid JSON scalar/array, wrap into an object rather than dropping value
	if json.Valid([]byte(stripped)) {
		var v any
		if err := json.Unmarshal([]byte(stripped), &v); err == nil {
			if b, err := json.Marshal(map[string]any{"input": v}); err == nil {
				return string(b)
			}
		}
	}

	return "{}"
}

func isValidJSONObject(s string) bool {
	if !json.Valid([]byte(s)) {
		return false
	}
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case ' ', '\t', '\r', '\n':
			continue
		case '{':
			return true
		default:
			return false
		}
	}
	return false
}

func stripCodeFence(s string) string {
	if !strings.HasPrefix(s, "```") {
		return s
	}
	rest := s[3:]
	if nl := strings.IndexByte(rest, '\n'); nl >= 0 {
		rest = rest[nl+1:]
	}
	if end := strings.LastIndex(rest, "```"); end >= 0 {
		rest = rest[:end]
	}
	return strings.TrimSpace(rest)
}

func balanceTruncatedJSONObject(s string) string {
	start := strings.IndexByte(s, '{')
	if start < 0 {
		return "{}"
	}
	s = s[start:]

	var out strings.Builder
	out.Grow(len(s) + 8)

	stack := make([]byte, 0, 8)
	inString := false

	for i := 0; i < len(s); i++ {
		ch := s[i]
		if inString {
			if ch == '"' {
				out.WriteByte('"')
				inString = false
				continue
			}
			if ch == '\\' {
				if i+1 >= len(s) {
					out.WriteString(`\\`)
					continue
				}
				next := s[i+1]
				switch next {
				case '"', '\\', '/', 'b', 'f', 'n', 'r', 't':
					out.WriteByte('\\')
					out.WriteByte(next)
					i++
					continue
				case 'u':
					if i+5 < len(s) && isHex4(s[i+2:i+6]) {
						out.WriteString(s[i : i+6])
						i += 5
						continue
					}
				}
				out.WriteString(`\\`)
				continue
			}
			if ch < 0x20 {
				switch ch {
				case '\n':
					out.WriteString(`\n`)
				case '\r':
					out.WriteString(`\r`)
				case '\t':
					out.WriteString(`\t`)
				default:
					fmt.Fprintf(&out, `\u%04x`, ch)
				}
				continue
			}
			out.WriteByte(ch)
			continue
		}

		switch ch {
		case '"':
			inString = true
			out.WriteByte('"')
		case '{':
			stack = append(stack, '}')
			out.WriteByte('{')
		case '[':
			stack = append(stack, ']')
			out.WriteByte('[')
		case '}', ']':
			if len(stack) > 0 && stack[len(stack)-1] == ch {
				stack = stack[:len(stack)-1]
				out.WriteByte(ch)
			}
		default:
			out.WriteByte(ch)
		}
	}

	res := out.String()
	if inString {
		res += `"`
	}
	res = strings.TrimRight(res, " \t\r\n")
	for strings.HasSuffix(res, ",") {
		res = strings.TrimRight(strings.TrimSuffix(res, ","), " \t\r\n")
	}
	if strings.HasSuffix(res, ":") {
		res += "null"
	}
	for i := len(stack) - 1; i >= 0; i-- {
		res += string(stack[i])
	}
	return res
}

func isHex4(s string) bool {
	if len(s) != 4 {
		return false
	}
	for i := 0; i < 4; i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

func normalizeResponseID(id string) string {
	id = strings.TrimSpace(id)
	if id == "" {
		return "resp_" + newRandomHex(12)
	}
	if strings.HasPrefix(id, "resp_") {
		return id
	}
	id = strings.TrimPrefix(id, "chatcmpl-")
	id = strings.TrimPrefix(id, "cmpl-")
	if id == "" {
		return "resp_" + newRandomHex(12)
	}
	return "resp_" + id
}

func newRandomHex(numBytes int) string {
	b := make([]byte, numBytes)
	if _, err := rand.Read(b); err != nil {
		return strconv.FormatInt(time.Now().UnixNano(), 16)
	}
	return hex.EncodeToString(b)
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

func firstPositiveInt(vals ...any) int {
	for _, v := range vals {
		if n := toInt(v); n > 0 {
			return n
		}
	}
	return 0
}

func nonNilSlice(s []any) []any {
	if s == nil {
		return []any{}
	}
	return s
}

func toInt(v any) int {
	switch x := v.(type) {
	case int:
		return x
	case int64:
		return int(x)
	case int32:
		return int(x)
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return 0
		}
		return int(x)
	case float32:
		return int(x)
	case json.Number:
		if i, err := x.Int64(); err == nil {
			return int(i)
		}
		if f, err := x.Float64(); err == nil {
			return int(f)
		}
		return 0
	case string:
		i, _ := strconv.Atoi(strings.TrimSpace(x))
		return i
	default:
		return 0
	}
}
