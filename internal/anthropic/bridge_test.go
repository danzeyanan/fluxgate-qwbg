package anthropic

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/danzeyanan/fluxgate-qwbg/internal/protocol"
)

func TestToChatRequest_SystemMessagesToolsAndRoundTrip(t *testing.T) {
	raw := map[string]any{
		"model":  "claude-sonnet-4-5",
		"stream": true,
		"system": []any{
			map[string]any{
				"type":          "text",
				"text":          "You are Claude Code, Anthropic's official CLI for Claude.",
				"cache_control": map[string]any{"type": "ephemeral"},
			},
			map[string]any{
				"type": "text",
				"text": "Always run tests before finishing.",
			},
		},
		"max_tokens":     16384,
		"temperature":    0.2,
		"top_p":          0.95,
		"stop_sequences": []any{"</stop>", "HALT"},
		"thinking": map[string]any{
			"type":          "enabled",
			"budget_tokens": 16000,
		},
		"tools": []any{
			map[string]any{
				"name":        "Bash",
				"description": "Execute a shell command",
				"input_schema": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"command": map[string]any{"type": "string"},
					},
					"required":      []any{"command"},
					"cache_control": map[string]any{"type": "ephemeral"},
				},
				"cache_control": map[string]any{"type": "ephemeral"},
			},
			// Built-in Anthropic server tool without input_schema should be skipped cleanly
			map[string]any{
				"type": "web_search_20250305",
				"name": "web_search",
			},
			// Custom tool without explicit schema should default cleanly
			map[string]any{
				"type":        "custom",
				"name":        "QuickPing",
				"description": "Ping helper",
			},
		},
		"tool_choice": map[string]any{
			"type":                      "tool",
			"name":                      "Bash",
			"disable_parallel_tool_use": true,
		},
		"messages": []any{
			map[string]any{
				"role":    "user",
				"content": "Inspect the repo and check screenshots.",
			},
			map[string]any{
				"role": "assistant",
				"content": []any{
					map[string]any{
						"type":      "thinking",
						"thinking":  "First I should list files and view the UI.",
						"signature": DefaultThinkingSignature,
					},
					map[string]any{
						"type": "text",
						"text": "Let me run two commands.",
					},
					map[string]any{
						"type": "tool_use",
						"id":   "toolu_01A",
						"name": "Bash",
						"input": map[string]any{
							"command": "ls -la /nonexistent",
						},
					},
					map[string]any{
						"type":  "tool_use",
						"id":    "toolu_02B",
						"name":  "QuickPing",
						"input": nil,
					},
				},
			},
			map[string]any{
				"role": "user",
				"content": []any{
					map[string]any{
						"type":        "tool_result",
						"tool_use_id": "toolu_01A",
						"is_error":    true,
						"content":     "ls: cannot access '/nonexistent': No such file or directory",
					},
					map[string]any{
						"type":        "tool_result",
						"tool_use_id": "toolu_02B",
						"is_error":    false,
						"content": []any{
							map[string]any{
								"type": "text",
								"text": "",
							},
							map[string]any{
								"type": "image",
								"source": map[string]any{
									"type":       "base64",
									"media_type": "image/png",
									"data":       "iVBORw0KGgoAAAANSUhEUg==",
								},
							},
						},
					},
					map[string]any{
						"type": "text",
						"text": "Here is an additional reference URL image:",
					},
					map[string]any{
						"type": "image",
						"source": map[string]any{
							"type": "url",
							"url":  "https://example.com/diagram.png",
						},
					},
				},
			},
		},
	}

	chatReq, isStream, requestedModel, err := ToChatRequest(raw)
	if err != nil {
		t.Fatalf("ToChatRequest failed: %v", err)
	}
	if !isStream {
		t.Fatalf("expected isStream=true, got false")
	}
	if requestedModel != "claude-sonnet-4-5" {
		t.Fatalf("expected requestedModel=claude-sonnet-4-5, got %q", requestedModel)
	}
	if got := chatReq["reasoning_effort"]; got != "high" {
		t.Fatalf("expected reasoning_effort=high, got %v", got)
	}
	if got := chatReq["max_completion_tokens"]; got != 16384 {
		t.Fatalf("expected max_completion_tokens=16384, got %v", got)
	}
	if got := chatReq["parallel_tool_calls"]; got != false {
		t.Fatalf("expected parallel_tool_calls=false, got %v", got)
	}

	tcChoice, ok := chatReq["tool_choice"].(map[string]any)
	if !ok || tcChoice["type"] != "function" {
		t.Fatalf("unexpected tool_choice: %#v", chatReq["tool_choice"])
	}
	if fnMap, _ := tcChoice["function"].(map[string]any); fnMap["name"] != "Bash" {
		t.Fatalf("expected tool_choice function.name=Bash, got %#v", tcChoice)
	}

	tools, ok := chatReq["tools"].([]any)
	if !ok || len(tools) != 2 {
		t.Fatalf("expected 2 converted tools (server tool skipped), got %#v", chatReq["tools"])
	}

	msgs, ok := chatReq["messages"].([]any)
	if !ok {
		t.Fatalf("messages is not []any: %T", chatReq["messages"])
	}
	// Expected messages:
	// 0: system
	// 1: user ("Inspect the repo...")
	// 2: assistant (reasoning_content + content + 2 tool_calls)
	// 3: tool (toolu_01A, prefixed with [Tool Error]\n)
	// 4: tool (toolu_02B, "(no output)")
	// 5: user (follow-up image from tool_result)
	// 6: user (remaining text + url image)
	if len(msgs) != 7 {
		t.Fatalf("expected 7 messages, got %d: %#v", len(msgs), msgs)
	}

	sysMsg := msgs[0].(map[string]any)
	if sysMsg["role"] != "system" || !strings.Contains(sysMsg["content"].(string), "Always run tests") {
		t.Fatalf("unexpected system message: %#v", sysMsg)
	}

	asstMsg := msgs[2].(map[string]any)
	if asstMsg["reasoning_content"] != "First I should list files and view the UI." {
		t.Fatalf("unexpected assistant reasoning_content: %#v", asstMsg["reasoning_content"])
	}
	if asstMsg["content"] != "Let me run two commands." {
		t.Fatalf("unexpected assistant content: %#v", asstMsg["content"])
	}
	asstTCs := asstMsg["tool_calls"].([]any)
	if len(asstTCs) != 2 {
		t.Fatalf("expected 2 assistant tool_calls, got %d", len(asstTCs))
	}
	tc1Fn := asstTCs[1].(map[string]any)["function"].(map[string]any)
	if tc1Fn["arguments"] != "{}" {
		t.Fatalf("expected nil tool_use input to default to '{}', got %q", tc1Fn["arguments"])
	}

	toolErrMsg := msgs[3].(map[string]any)
	if toolErrMsg["role"] != "tool" || toolErrMsg["tool_call_id"] != "toolu_01A" {
		t.Fatalf("unexpected tool 0 message: %#v", toolErrMsg)
	}
	if !strings.HasPrefix(toolErrMsg["content"].(string), "[Tool Error]\nls: cannot access") {
		t.Fatalf("expected [Tool Error] prefix, got %q", toolErrMsg["content"])
	}

	toolEmptyMsg := msgs[4].(map[string]any)
	if toolEmptyMsg["content"] != "(no output)" {
		t.Fatalf("expected empty tool_result text to default to '(no output)', got %q", toolEmptyMsg["content"])
	}

	followUpImgUser := msgs[5].(map[string]any)
	if followUpImgUser["role"] != "user" {
		t.Fatalf("expected follow-up image user message at index 5, got %#v", followUpImgUser)
	}
	imgParts := followUpImgUser["content"].([]any)
	imgURL0 := imgParts[0].(map[string]any)["image_url"].(map[string]any)["url"].(string)
	if imgURL0 != "data:image/png;base64,iVBORw0KGgoAAAANSUhEUg==" {
		t.Fatalf("unexpected base64 image URL: %q", imgURL0)
	}

	trailingUser := msgs[6].(map[string]any)
	trailingParts := trailingUser["content"].([]any)
	if len(trailingParts) != 2 {
		t.Fatalf("expected 2 trailing user parts, got %#v", trailingParts)
	}
	imgURL1 := trailingParts[1].(map[string]any)["image_url"].(map[string]any)["url"].(string)
	if imgURL1 != "https://example.com/diagram.png" {
		t.Fatalf("unexpected source=url image URL: %q", imgURL1)
	}

	// Ensure full compatibility with protocol.NormalizeChatRequest!
	norm, err := protocol.NormalizeChatRequest(chatReq, "", true, protocol.NewReasoningVault(16, 0))
	if err != nil {
		t.Fatalf("protocol.NormalizeChatRequest rejected converted chatReq: %v", err)
	}
	if !norm.Thinking.Enabled || norm.Thinking.Effort != "high" {
		t.Fatalf("unexpected normalized thinking spec: %+v", norm.Thinking)
	}
	if len(norm.ImageURLs) != 2 {
		t.Fatalf("expected NormalizeChatRequest to extract 2 image URLs, got %v", norm.ImageURLs)
	}
}

func TestToChatRequest_ThinkingAndToolChoiceVariants(t *testing.T) {
	cases := []struct {
		name           string
		thinking       any
		outputConfig   any
		toolChoice     any
		expectedEffort string
		expectedTC     any
	}{
		{
			name:           "disabled thinking",
			thinking:       map[string]any{"type": "disabled"},
			toolChoice:     map[string]any{"type": "auto"},
			expectedEffort: "none",
			expectedTC:     "auto",
		},
		{
			name:           "enabled budget 1024 -> low",
			thinking:       map[string]any{"type": "enabled", "budget_tokens": 1024},
			toolChoice:     map[string]any{"type": "any"},
			expectedEffort: "low",
			expectedTC:     "required",
		},
		{
			name:           "enabled budget 4096 -> medium",
			thinking:       map[string]any{"type": "enabled", "budget_tokens": 4096},
			toolChoice:     map[string]any{"type": "none"},
			expectedEffort: "medium",
			expectedTC:     "none",
		},
		{
			name:           "enabled omitted budget -> high",
			thinking:       map[string]any{"type": "enabled"},
			expectedEffort: "high",
		},
		{
			name:           "adaptive with max effort -> high",
			thinking:       map[string]any{"type": "adaptive"},
			outputConfig:   map[string]any{"effort": "max"},
			expectedEffort: "high",
		},
		{
			name:           "output_config medium without thinking",
			outputConfig:   map[string]any{"effort": "medium"},
			expectedEffort: "medium",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw := map[string]any{
				"model":  "claude-opus-4-6",
				"system": "Be concise.",
				"messages": []any{
					map[string]any{"role": "user", "content": "hi"},
				},
			}
			if tc.thinking != nil {
				raw["thinking"] = tc.thinking
			}
			if tc.outputConfig != nil {
				raw["output_config"] = tc.outputConfig
			}
			if tc.toolChoice != nil {
				raw["tool_choice"] = tc.toolChoice
			}

			chatReq, _, _, err := ToChatRequest(raw)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got := chatReq["reasoning_effort"]; got != tc.expectedEffort {
				t.Fatalf("expected reasoning_effort=%q, got %#v", tc.expectedEffort, got)
			}
			if tc.expectedTC != nil && chatReq["tool_choice"] != tc.expectedTC {
				t.Fatalf("expected tool_choice=%#v, got %#v", tc.expectedTC, chatReq["tool_choice"])
			}
		})
	}
}

func TestToChatRequest_ValidationErrors(t *testing.T) {
	if _, _, _, err := ToChatRequest(nil); err == nil {
		t.Fatal("expected error for nil request")
	}
	if _, _, _, err := ToChatRequest(map[string]any{"messages": []any{map[string]any{"role": "user", "content": "x"}}}); err == nil {
		t.Fatal("expected error for missing model")
	}
	if _, _, _, err := ToChatRequest(map[string]any{"model": "claude-sonnet-4-5", "messages": []any{}}); err == nil {
		t.Fatal("expected error for empty messages")
	}
	if _, _, _, err := ToChatRequest(map[string]any{
		"model":    "claude-sonnet-4-5",
		"messages": []any{map[string]any{"role": "user", "content": "x"}},
		"tool_choice": map[string]any{
			"type": "tool",
		},
	}); err == nil {
		t.Fatal("expected error for tool_choice type=tool missing name")
	}
}

func TestFromChatCompletionJSON_ThinkingTextAndRepairedToolCalls(t *testing.T) {
	chatPayload := map[string]any{
		"id":     "chatcmpl-abc123xyz",
		"object": "chat.completion",
		"model":  "qwen3.8max",
		"choices": []any{
			map[string]any{
				"index":         0,
				"finish_reason": "stop", // Should still map to tool_use because tool_calls exist!
				"message": map[string]any{
					"role":              "assistant",
					"reasoning_content": "I need to read main.go first.",
					"content":           "Reading main.go now.",
					"tool_calls": []any{
						map[string]any{
							"id":   "call_read_1",
							"type": "function",
							"function": map[string]any{
								"name": "Read",
								// Truncated / markdown-fenced JSON repaired by protocol.RepairToolArgumentsJSON
								"arguments": "```json\n{\"file_path\": \"/app/main.go\",",
							},
						},
						map[string]any{
							"id":   "call_empty_2",
							"type": "function",
							"function": map[string]any{
								"name":      "Status",
								"arguments": "",
							},
						},
					},
				},
			},
		},
		"usage": map[string]any{
			"prompt_tokens":     250,
			"completion_tokens": 95,
			"total_tokens":      345,
		},
	}
	rawBytes, _ := json.Marshal(chatPayload)

	outBytes, err := FromChatCompletionJSON(rawBytes, "claude-sonnet-4-5")
	if err != nil {
		t.Fatalf("FromChatCompletionJSON failed: %v", err)
	}

	var msg map[string]any
	if err := json.Unmarshal(outBytes, &msg); err != nil {
		t.Fatalf("unmarshal Anthropic message failed: %v", err)
	}

	if msg["id"] != "msg_abc123xyz" {
		t.Fatalf("expected id=msg_abc123xyz, got %v", msg["id"])
	}
	if msg["type"] != "message" || msg["role"] != "assistant" || msg["model"] != "claude-sonnet-4-5" {
		t.Fatalf("unexpected envelope fields: %#v", msg)
	}
	if msg["stop_reason"] != "tool_use" {
		t.Fatalf("expected stop_reason=tool_use, got %v", msg["stop_reason"])
	}
	if msg["stop_sequence"] != nil {
		t.Fatalf("expected stop_sequence=nil, got %v", msg["stop_sequence"])
	}

	usage := msg["usage"].(map[string]any)
	if int(usage["input_tokens"].(float64)) != 250 || int(usage["output_tokens"].(float64)) != 95 {
		t.Fatalf("unexpected usage: %#v", usage)
	}

	content := msg["content"].([]any)
	if len(content) != 4 {
		t.Fatalf("expected 4 content blocks (thinking, text, 2 tool_use), got %d: %#v", len(content), content)
	}

	b0 := content[0].(map[string]any)
	if b0["type"] != "thinking" || b0["thinking"] != "I need to read main.go first." || b0["signature"] != DefaultThinkingSignature {
		t.Fatalf("unexpected thinking block: %#v", b0)
	}
	b1 := content[1].(map[string]any)
	if b1["type"] != "text" || b1["text"] != "Reading main.go now." {
		t.Fatalf("unexpected text block: %#v", b1)
	}
	b2 := content[2].(map[string]any)
	if b2["type"] != "tool_use" || b2["id"] != "call_read_1" || b2["name"] != "Read" {
		t.Fatalf("unexpected tool_use 0: %#v", b2)
	}
	if b2["input"].(map[string]any)["file_path"] != "/app/main.go" {
		t.Fatalf("expected repaired file_path=/app/main.go, got %#v", b2["input"])
	}
	b3 := content[3].(map[string]any)
	if len(b3["input"].(map[string]any)) != 0 {
		t.Fatalf("expected empty map {} for empty arguments, got %#v", b3["input"])
	}
}

func TestFromChatCompletionJSON_EmptyAndMaxTokens(t *testing.T) {
	emptyChat := []byte(`{"id":"msg_custom1","choices":[{"index":0,"finish_reason":"length","message":{"role":"assistant","content":""}}],"usage":{"prompt_tokens":10,"completion_tokens":4096}}`)
	outBytes, err := FromChatCompletionJSON(emptyChat, "claude-haiku-4-5")
	if err != nil {
		t.Fatalf("FromChatCompletionJSON error: %v", err)
	}
	var parsed map[string]any
	_ = json.Unmarshal(outBytes, &parsed)
	if parsed["stop_reason"] != "max_tokens" {
		t.Fatalf("expected stop_reason=max_tokens, got %v", parsed["stop_reason"])
	}
	content := parsed["content"].([]any)
	if len(content) != 1 || content[0].(map[string]any)["type"] != "text" || content[0].(map[string]any)["text"] != "" {
		t.Fatalf("expected single empty text block, got %#v", content)
	}
}

func TestStreamTranslator_FullLifecycleWithSignatureAndZeroArgTool(t *testing.T) {
	tr := NewStreamTranslator("msg_stream_01", "claude-sonnet-4-5")

	var allEvents []SSEEvent
	allEvents = append(allEvents, tr.StartEvents()...)

	chunks := []string{
		`{"id":"chatcmpl-1","choices":[{"index":0,"delta":{"role":"assistant","reasoning_content":"Step 1: "}}]}`,
		`{"id":"chatcmpl-1","choices":[{"index":0,"delta":{"reasoning_content":"check git status."}}]}`,
		`{"id":"chatcmpl-1","choices":[{"index":0,"delta":{"content":"Running git status"}}]}`,
		`{"id":"chatcmpl-1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"toolu_bash_1","type":"function","function":{"name":"Bash","arguments":""}}]}}]}`,
		`{"id":"chatcmpl-1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"command\":"}}]}}]}`,
		`{"id":"chatcmpl-1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"git status\"}"}}]}}]}`,
		// Second tool call with ZERO partial_json bytes emitted!
		`{"id":"chatcmpl-1","choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"id":"toolu_ping_2","type":"function","function":{"name":"Ping","arguments":""}}]}}]}`,
		`{"id":"chatcmpl-1","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
		`{"id":"chatcmpl-1","choices":[],"usage":{"prompt_tokens":412,"completion_tokens":78}}`,
	}

	for i, ch := range chunks {
		evs, err := tr.OnChatChunk([]byte(ch))
		if err != nil {
			t.Fatalf("chunk %d error: %v", i, err)
		}
		allEvents = append(allEvents, evs...)
	}

	finEvs, err := tr.FinishEvents()
	if err != nil {
		t.Fatalf("FinishEvents error: %v", err)
	}
	allEvents = append(allEvents, finEvs...)

	// Reconstruct assistant message exactly the way @anthropic-ai/sdk & pi-ai do!
	if allEvents[0].Event != "message_start" {
		t.Fatalf("expected first event message_start, got %q", allEvents[0].Event)
	}
	if allEvents[len(allEvents)-1].Event != "message_stop" {
		t.Fatalf("expected last event message_stop, got %q", allEvents[len(allEvents)-1].Event)
	}

	type simBlock struct {
		bType       string
		thinking    string
		signature   string
		text        string
		id          string
		name        string
		partialJSON string
		closed      bool
	}
	blocks := make(map[int]*simBlock)
	var stopReason string
	var inTokens, outTokens int

	for idx, ev := range allEvents {
		var data map[string]any
		if err := json.Unmarshal(ev.Data, &data); err != nil {
			t.Fatalf("event %d (%s) invalid JSON: %v", idx, ev.Event, err)
		}
		if data["type"] != ev.Event {
			t.Fatalf("event %d mismatch: SSE event=%q, JSON type=%v", idx, ev.Event, data["type"])
		}

		switch ev.Event {
		case "content_block_start":
			bIdx := int(data["index"].(float64))
			cb := data["content_block"].(map[string]any)
			sb := &simBlock{
				bType: cb["type"].(string),
			}
			if sb.bType == "tool_use" {
				sb.id = cb["id"].(string)
				sb.name = cb["name"].(string)
			}
			blocks[bIdx] = sb

		case "content_block_delta":
			bIdx := int(data["index"].(float64))
			sb := blocks[bIdx]
			if sb == nil || sb.closed {
				t.Fatalf("delta on missing/closed block %d: %s", bIdx, string(ev.Data))
			}
			delta := data["delta"].(map[string]any)
			switch delta["type"] {
			case "thinking_delta":
				sb.thinking += delta["thinking"].(string)
			case "signature_delta":
				sb.signature += delta["signature"].(string)
			case "text_delta":
				sb.text += delta["text"].(string)
			case "input_json_delta":
				sb.partialJSON += delta["partial_json"].(string)
			}

		case "content_block_stop":
			bIdx := int(data["index"].(float64))
			sb := blocks[bIdx]
			if sb == nil || sb.closed {
				t.Fatalf("stop on missing/already-closed block %d", bIdx)
			}
			sb.closed = true

		case "message_delta":
			d := data["delta"].(map[string]any)
			stopReason = d["stop_reason"].(string)
			u := data["usage"].(map[string]any)
			inTokens = int(u["input_tokens"].(float64))
			outTokens = int(u["output_tokens"].(float64))
		}
	}

	if len(blocks) != 4 {
		t.Fatalf("expected 4 sequential content blocks, got %d", len(blocks))
	}
	// Block 0: thinking + signature
	if !blocks[0].closed || blocks[0].thinking != "Step 1: check git status." || blocks[0].signature != DefaultThinkingSignature {
		t.Fatalf("unexpected block 0 (thinking): %+v", blocks[0])
	}
	// Block 1: text
	if !blocks[1].closed || blocks[1].text != "Running git status" {
		t.Fatalf("unexpected block 1 (text): %+v", blocks[1])
	}
	// Block 2: Bash tool_use with valid JSON
	var bashArgs map[string]any
	if err := json.Unmarshal([]byte(blocks[2].partialJSON), &bashArgs); err != nil || bashArgs["command"] != "git status" {
		t.Fatalf("block 2 partialJSON failed JSON.parse (%q): %v", blocks[2].partialJSON, err)
	}
	// Block 3: Ping tool_use with zero upstream bytes must have received "{}"!
	if blocks[3].partialJSON != "{}" {
		t.Fatalf("expected zero-arg tool_use block 3 to receive partial_json='{}', got %q", blocks[3].partialJSON)
	}
	var pingArgs map[string]any
	if err := json.Unmarshal([]byte(blocks[3].partialJSON), &pingArgs); err != nil {
		t.Fatalf("block 3 partialJSON failed JSON.parse: %v", err)
	}

	if stopReason != "tool_use" {
		t.Fatalf("expected stop_reason=tool_use, got %q", stopReason)
	}
	if inTokens != 412 || outTokens != 78 {
		t.Fatalf("expected usage 412/78, got %d/%d", inTokens, outTokens)
	}
}

func TestStreamTranslator_EmptyStreamAndErrorEvents(t *testing.T) {
	tr := NewStreamTranslator("", "claude-haiku-4-5")
	evs := tr.StartEvents()
	fin, err := tr.FinishEvents()
	if err != nil {
		t.Fatalf("FinishEvents failed: %v", err)
	}
	evs = append(evs, fin...)
	// Expected: message_start, content_block_start(0 text ""), content_block_stop(0), message_delta(end_turn), message_stop
	if len(evs) != 5 {
		t.Fatalf("expected 5 events for empty stream, got %d", len(evs))
	}
	if evs[1].Event != "content_block_start" || evs[2].Event != "content_block_stop" {
		t.Fatalf("expected empty text block start+stop, got %s, %s", evs[1].Event, evs[2].Event)
	}

	trErr := NewStreamTranslator("msg_err", "claude-sonnet-4-5")
	errEvs := trErr.ErrorEvents(429, "rate limited")
	if len(errEvs) != 1 || errEvs[0].Event != "error" {
		t.Fatalf("unexpected ErrorEvents: %#v", errEvs)
	}
	var errEnv map[string]any
	_ = json.Unmarshal(errEvs[0].Data, &errEnv)
	errObj := errEnv["error"].(map[string]any)
	if errObj["type"] != "rate_limit_error" || errObj["message"] != "rate limited" {
		t.Fatalf("unexpected error payload: %#v", errEnv)
	}
}

func TestFormatErrorJSON_StatusMappings(t *testing.T) {
	expected := map[int]string{
		400: "invalid_request_error",
		401: "authentication_error",
		403: "permission_error",
		404: "not_found_error",
		413: "request_too_large",
		429: "rate_limit_error",
		500: "api_error",
		502: "api_error",
		504: "api_error",
	}
	for code, wantType := range expected {
		b := FormatErrorJSON(code, "test msg")
		var parsed map[string]any
		if err := json.Unmarshal(b, &parsed); err != nil {
			t.Fatalf("status %d invalid JSON: %v", code, err)
		}
		if parsed["type"] != "error" {
			t.Fatalf("status %d outer type=%v", code, parsed["type"])
		}
		inner := parsed["error"].(map[string]any)
		if inner["type"] != wantType || inner["message"] != "test msg" {
			t.Fatalf("status %d got %#v, want type=%q", code, inner, wantType)
		}
	}
}

func TestEstimateCountTokens(t *testing.T) {
	if got := EstimateCountTokens(nil); got != 1 {
		t.Fatalf("expected min 1 for nil, got %d", got)
	}
	if got := EstimateCountTokens(map[string]any{}); got != 1 {
		t.Fatalf("expected min 1 for empty map, got %d", got)
	}

	req := map[string]any{
		"system": "You are Claude Code. 请用中文回答所有架构问题。",
		"messages": []any{
			map[string]any{
				"role": "user",
				"content": []any{
					map[string]any{"type": "text", "text": "帮我检查一下 /v1/messages 的 SSE 协议转换逻辑"},
					map[string]any{
						"type": "image",
						"source": map[string]any{
							"type":       "base64",
							"media_type": "image/png",
							"data":       strings.Repeat("A", 200_000), // 200KB base64 should stay bounded!
						},
					},
				},
			},
		},
		"tools": []any{
			map[string]any{
				"name":         "Read",
				"description":  "Read a file from disk",
				"input_schema": map[string]any{"type": "object", "properties": map[string]any{"path": map[string]any{"type": "string"}}},
			},
		},
	}

	tokens := EstimateCountTokens(req)
	if tokens < 1200 || tokens > 2000 {
		t.Fatalf("expected bounded token estimate (~1250-1400) with 200KB image, got %d", tokens)
	}
}

func BenchmarkToChatRequest(b *testing.B) {
	raw := map[string]any{
		"model":      "claude-sonnet-4-5",
		"stream":     true,
		"max_tokens": 8192,
		"system": []any{
			map[string]any{"type": "text", "text": "You are Claude Code."},
		},
		"thinking": map[string]any{"type": "enabled", "budget_tokens": 16000},
		"tools": []any{
			map[string]any{
				"name":        "Bash",
				"description": "Execute command",
				"input_schema": map[string]any{
					"type":       "object",
					"properties": map[string]any{"command": map[string]any{"type": "string"}},
				},
			},
		},
		"messages": []any{
			map[string]any{"role": "user", "content": "Run tests"},
			map[string]any{
				"role": "assistant",
				"content": []any{
					map[string]any{"type": "thinking", "thinking": "Let's run go test", "signature": DefaultThinkingSignature},
					map[string]any{"type": "tool_use", "id": "toolu_1", "name": "Bash", "input": map[string]any{"command": "go test ./..."}},
				},
			},
			map[string]any{
				"role": "user",
				"content": []any{
					map[string]any{"type": "tool_result", "tool_use_id": "toolu_1", "content": "PASS"},
				},
			},
		},
	}

	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		_, _, _, err := ToChatRequest(raw)
		if err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkFromChatCompletionJSON(b *testing.B) {
	chatBytes := []byte(`{"id":"chatcmpl-bench","object":"chat.completion","model":"qwen3.8max","choices":[{"index":0,"finish_reason":"tool_calls","message":{"role":"assistant","reasoning_content":"Checking directory listing.","content":"I will inspect the workspace.","tool_calls":[{"id":"call_1","type":"function","function":{"name":"Bash","arguments":"{\"command\":\"ls -la\"}"}}]}}],"usage":{"prompt_tokens":180,"completion_tokens":42}}`)

	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if _, err := FromChatCompletionJSON(chatBytes, "claude-sonnet-4-5"); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkStreamTranslator(b *testing.B) {
	c1 := []byte(`{"id":"chatcmpl-1","choices":[{"index":0,"delta":{"role":"assistant","reasoning_content":"Thinking..."}}]}`)
	c2 := []byte(`{"id":"chatcmpl-1","choices":[{"index":0,"delta":{"content":"Hello from Claude!"}}]}`)
	c3 := []byte(`{"id":"chatcmpl-1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"toolu_1","type":"function","function":{"name":"Read","arguments":"{\"path\":\"main.go\"}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":100,"completion_tokens":25}}`)

	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		tr := NewStreamTranslator("msg_bench", "claude-sonnet-4-5")
		_ = tr.StartEvents()
		_, _ = tr.OnChatChunk(c1)
		_, _ = tr.OnChatChunk(c2)
		_, _ = tr.OnChatChunk(c3)
		_, _ = tr.FinishEvents()
	}
}

func BenchmarkEstimateCountTokens(b *testing.B) {
	req := map[string]any{
		"system": "You are Claude Code, Anthropic's CLI.",
		"messages": []any{
			map[string]any{"role": "user", "content": "Explain how the adaptive SSE pump handles backpressure in Go."},
			map[string]any{"role": "assistant", "content": "It uses a bounded channel of depth 8 so slow downstream readers apply TCP backpressure."},
		},
		"tools": []any{
			map[string]any{
				"name":         "Read",
				"description":  "Read file",
				"input_schema": map[string]any{"type": "object", "properties": map[string]any{"path": map[string]any{"type": "string"}}},
			},
		},
	}

	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if n := EstimateCountTokens(req); n < 1 {
			b.Fatal(n)
		}
	}
}
