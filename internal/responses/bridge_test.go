package responses

import (
	"encoding/json"
	"strings"
	"sync"
	"testing"
)

func TestToChatRequest_BasicAndParameters(t *testing.T) {
	raw := map[string]any{
		"model":             "qwen3.8max",
		"stream":            true,
		"instructions":      "You are FluxGate coding assistant.",
		"input":             "Explain main.go",
		"max_output_tokens": 4096,
		"temperature":       0.2,
		"top_p":             0.95,
		"parallel_tool_calls": true,
		"tool_choice": map[string]any{
			"type": "function",
			"name": "read_file",
		},
		"reasoning": map[string]any{
			"effort":  "high",
			"summary": "auto",
		},
		"text": map[string]any{
			"format": map[string]any{
				"type": "json_object",
			},
		},
		"tools": []any{
			map[string]any{
				"type":        "function",
				"name":        "read_file",
				"description": "Read file contents",
				"strict":      true,
				"parameters": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"path": map[string]any{"type": "string"},
					},
					"required": []any{"path"},
				},
			},
		},
	}

	chatReq, isStream, err := ToChatRequest(raw)
	if err != nil {
		t.Fatalf("ToChatRequest unexpected error: %v", err)
	}
	if !isStream {
		t.Fatalf("expected isStream=true")
	}
	if chatReq["model"] != "qwen3.8max" {
		t.Fatalf("unexpected model: %v", chatReq["model"])
	}
	if chatReq["max_completion_tokens"] != 4096 {
		t.Fatalf("expected max_completion_tokens=4096, got %v", chatReq["max_completion_tokens"])
	}
	if chatReq["temperature"] != 0.2 || chatReq["top_p"] != 0.95 || chatReq["parallel_tool_calls"] != true {
		t.Fatalf("sampling/parallel params mismatch: %+v", chatReq)
	}
	if chatReq["reasoning_effort"] != "high" {
		t.Fatalf("expected reasoning_effort=high, got %v", chatReq["reasoning_effort"])
	}

	tcChoice, ok := chatReq["tool_choice"].(map[string]any)
	if !ok || tcChoice["type"] != "function" {
		t.Fatalf("unexpected tool_choice: %+v", chatReq["tool_choice"])
	}
	fnChoice, _ := tcChoice["function"].(map[string]any)
	if fnChoice["name"] != "read_file" {
		t.Fatalf("expected nested tool_choice.function.name=read_file, got %+v", tcChoice)
	}

	rf, _ := chatReq["response_format"].(map[string]any)
	if rf["type"] != "json_object" {
		t.Fatalf("expected response_format.type=json_object, got %+v", rf)
	}

	msgs, ok := chatReq["messages"].([]any)
	if !ok || len(msgs) != 2 {
		t.Fatalf("expected 2 messages, got %+v", chatReq["messages"])
	}
	m0 := msgs[0].(map[string]any)
	m1 := msgs[1].(map[string]any)
	if m0["role"] != "system" || m0["content"] != "You are FluxGate coding assistant." {
		t.Fatalf("unexpected leading system message: %+v", m0)
	}
	if m1["role"] != "user" || m1["content"] != "Explain main.go" {
		t.Fatalf("unexpected user message: %+v", m1)
	}

	tools, ok := chatReq["tools"].([]any)
	if !ok || len(tools) != 1 {
		t.Fatalf("expected 1 converted tool, got %+v", chatReq["tools"])
	}
	t0 := tools[0].(map[string]any)
	if t0["type"] != "function" {
		t.Fatalf("expected function tool, got %+v", t0)
	}
	fn0 := t0["function"].(map[string]any)
	if fn0["name"] != "read_file" || fn0["description"] != "Read file contents" {
		t.Fatalf("unexpected converted function metadata: %+v", fn0)
	}
	if _, hasStrict := fn0["strict"]; hasStrict {
		t.Fatalf("strict should not leak into Chat Completions function definition")
	}
}

func TestToChatRequest_ValidationErrors(t *testing.T) {
	if _, _, err := ToChatRequest(nil); err == nil {
		t.Fatal("expected error for nil request")
	}
	if _, _, err := ToChatRequest(map[string]any{"input": "hi"}); err == nil {
		t.Fatal("expected error when model is missing")
	}
	if _, _, err := ToChatRequest(map[string]any{"model": "qwen3.8max"}); err == nil {
		t.Fatal("expected error when input and instructions produce zero messages")
	}
	if _, _, err := ToChatRequest(map[string]any{
		"model": "qwen3.8max",
		"input": "hi",
		"tools": "not-an-array",
	}); err == nil {
		t.Fatal("expected error for non-array tools")
	}
}

func TestToChatRequest_MultiTurnPiAndCodexTranscript(t *testing.T) {
	rawJSON := `{
		"model": "glm-5.4",
		"stream": false,
		"instructions": "Global instructions",
		"reasoning": {"effort": "medium"},
		"tools": [
			{
				"type": "function",
				"name": "bash",
				"description": "Old bash description",
				"parameters": {"type": "object", "properties": {"cmd": {"type": "string"}}}
			},
			{
				"type": "function",
				"function": {
					"name": "already_nested",
					"description": "Nested chat tool",
					"parameters": {"type": "object", "properties": {}}
				}
			}
		],
		"input": [
			{
				"role": "developer",
				"content": [{"type": "input_text", "text": "Developer guardrail"}]
			},
			{
				"type": "additional_tools",
				"role": "developer",
				"tools": [
					{
						"type": "function",
						"name": "bash",
						"description": "Updated bash description",
						"parameters": {"type": "object", "properties": {"cmd": {"type": "string"}}, "required": ["cmd"]}
					},
					{
						"type": "custom",
						"name": "apply_patch",
						"description": "Apply freeform diff patch",
						"format": {"type": "grammar", "syntax": "lark", "definition": "start: /.+/"}
					}
				]
			},
			{
				"type": "tool_search_call",
				"call_id": "pi_tool_load_1",
				"status": "completed",
				"arguments": {"query": "search_docs", "limit": 1}
			},
			{
				"type": "tool_search_output",
				"call_id": "pi_tool_load_1",
				"status": "completed",
				"tools": [
					{
						"type": "function",
						"name": "search_docs",
						"description": "Search docs",
						"defer_loading": true,
						"parameters": {"type": "object", "properties": {"q": {"type": "string"}}}
					}
				]
			},
			{
				"type": "message",
				"role": "user",
				"content": [
					{"type": "input_text", "text": "Inspect this screenshot and patch bug"},
					{"type": "input_image", "detail": "auto", "image_url": "data:image/png;base64,AAAA"},
					{"type": "input_image", "image_url": {"url": "https://example.com/diag.png", "detail": "high"}}
				]
			},
			{
				"type": "reasoning",
				"id": "rs_turn1",
				"status": "completed",
				"summary": [{"type": "summary_text", "text": "First I need to run bash and apply_patch."}]
			},
			{
				"type": "message",
				"role": "assistant",
				"id": "msg_turn1",
				"status": "completed",
				"phase": "commentary",
				"content": [{"type": "output_text", "text": "Running diagnostics and applying patch."}]
			},
			{
				"type": "function_call",
				"id": "fc_001",
				"call_id": "call_bash_1|fc_001",
				"name": "bash",
				"arguments": "{\"cmd\":\"go test ./...\"}"
			},
			{
				"type": "custom_tool_call",
				"id": "ctc_002",
				"call_id": "call_patch_2|ctc_002",
				"name": "apply_patch",
				"input": "*** Begin Patch\n*** End Patch"
			},
			{
				"type": "configuration_update",
				"reasoning": {"effort": "low"}
			},
			{
				"type": "function_call_output",
				"call_id": "call_bash_1|fc_001",
				"output": [{"type": "input_text", "text": "PASS\nok github.com/danzeyanan/fluxgate-qwbg"}]
			},
			{
				"type": "custom_tool_call_output",
				"call_id": "call_patch_2|ctc_002",
				"output": "Patch applied cleanly"
			},
			{
				"type": "reasoning",
				"id": "rs_turn2",
				"content": [{"type": "reasoning_text", "text": "Now verify build only via tool call without assistant text."}]
			},
			{
				"type": "function_call",
				"id": "call_fallback_id|fc_999",
				"name": "bash",
				"arguments": "{\"cmd\":\"go build ./...\"}"
			},
			{
				"type": "function_call_output",
				"id": "call_fallback_id|fc_999",
				"output": "Build succeeded"
			},
			{
				"type": "configuration_update",
				"reasoning": {"effort": "xhigh"}
			}
		]
	}`

	var raw map[string]any
	if err := json.Unmarshal([]byte(rawJSON), &raw); err != nil {
		t.Fatalf("json.Unmarshal failed: %v", err)
	}

	chatReq, isStream, err := ToChatRequest(raw)
	if err != nil {
		t.Fatalf("ToChatRequest failed: %v", err)
	}
	if isStream {
		t.Fatalf("expected isStream=false")
	}

	// Latest configuration_update should override reasoning.effort ("medium" -> "low" -> "xhigh")
	if chatReq["reasoning_effort"] != "xhigh" {
		t.Fatalf("expected reasoning_effort=xhigh from configuration_update, got %v", chatReq["reasoning_effort"])
	}

	// Verify merged tools: bash (updated), already_nested, apply_patch (custom -> input string schema), search_docs
	tools := chatReq["tools"].([]any)
	if len(tools) != 4 {
		t.Fatalf("expected 4 tools after deduplicated merge, got %d: %+v", len(tools), tools)
	}
	bashFn := tools[0].(map[string]any)["function"].(map[string]any)
	if bashFn["description"] != "Updated bash description" {
		t.Fatalf("expected additional_tools to update bash definition in-place, got %+v", bashFn)
	}
	patchFn := tools[2].(map[string]any)["function"].(map[string]any)
	if patchFn["name"] != "apply_patch" {
		t.Fatalf("expected apply_patch at index 2, got %+v", patchFn)
	}
	patchParams := patchFn["parameters"].(map[string]any)
	props := patchParams["properties"].(map[string]any)
	if props["input"].(map[string]any)["type"] != "string" {
		t.Fatalf("expected custom tool schema {input: string}, got %+v", patchParams)
	}

	// Verify message sequence:
	// 0: system (instructions)
	// 1: developer
	// 2: user (multimodal: 1 text + 2 image_url)
	// 3: assistant (reasoning_content + content + 2 merged tool_calls: bash + apply_patch)
	// 4: tool (call_bash_1)
	// 5: tool (call_patch_2)
	// 6: assistant (reasoning_content + empty content + 1 tool_call with fallback id)
	// 7: tool (call_fallback_id)
	msgsAny := chatReq["messages"].([]any)
	msgs := make([]map[string]any, len(msgsAny))
	for i, m := range msgsAny {
		msgs[i] = m.(map[string]any)
	}
	if len(msgs) != 8 {
		t.Fatalf("expected 8 normalized messages, got %d: %+v", len(msgs), msgs)
	}

	if msgs[0]["role"] != "system" || msgs[0]["content"] != "Global instructions" {
		t.Fatalf("msg[0] mismatch: %+v", msgs[0])
	}
	if msgs[1]["role"] != "developer" || msgs[1]["content"] != "Developer guardrail" {
		t.Fatalf("msg[1] mismatch: %+v", msgs[1])
	}

	userParts := msgs[2]["content"].([]any)
	if len(userParts) != 3 {
		t.Fatalf("expected 3 multimodal user parts, got %+v", userParts)
	}
	if userParts[0].(map[string]any)["type"] != "text" {
		t.Fatalf("expected first user part type=text, got %+v", userParts[0])
	}
	img1 := userParts[1].(map[string]any)["image_url"].(map[string]any)
	if img1["url"] != "data:image/png;base64,AAAA" {
		t.Fatalf("img1 url mismatch: %+v", img1)
	}
	img2 := userParts[2].(map[string]any)["image_url"].(map[string]any)
	if img2["url"] != "https://example.com/diag.png" || img2["detail"] != "high" {
		t.Fatalf("img2 url/detail mismatch: %+v", img2)
	}

	asst1 := msgs[3]
	if asst1["reasoning_content"] != "First I need to run bash and apply_patch." {
		t.Fatalf("asst1 reasoning_content mismatch: %+v", asst1)
	}
	if asst1["content"] != "Running diagnostics and applying patch." {
		t.Fatalf("asst1 content mismatch: %+v", asst1)
	}
	tcs1 := asst1["tool_calls"].([]any)
	if len(tcs1) != 2 {
		t.Fatalf("expected 2 merged tool_calls on asst1, got %+v", tcs1)
	}
	tcBash := tcs1[0].(map[string]any)
	if tcBash["id"] != "call_bash_1" {
		t.Fatalf("expected stripped call_id call_bash_1, got %v", tcBash["id"])
	}
	tcPatch := tcs1[1].(map[string]any)
	if tcPatch["id"] != "call_patch_2" {
		t.Fatalf("expected stripped call_id call_patch_2, got %v", tcPatch["id"])
	}
	patchArgsStr := tcPatch["function"].(map[string]any)["arguments"].(string)
	var patchArgs map[string]string
	if err := json.Unmarshal([]byte(patchArgsStr), &patchArgs); err != nil || patchArgs["input"] != "*** Begin Patch\n*** End Patch" {
		t.Fatalf("unexpected custom_tool_call arguments JSON: %s", patchArgsStr)
	}

	if msgs[4]["role"] != "tool" || msgs[4]["tool_call_id"] != "call_bash_1" || msgs[4]["content"] != "PASS\nok github.com/danzeyanan/fluxgate-qwbg" {
		t.Fatalf("msg[4] tool output mismatch: %+v", msgs[4])
	}
	if msgs[5]["role"] != "tool" || msgs[5]["tool_call_id"] != "call_patch_2" || msgs[5]["content"] != "Patch applied cleanly" {
		t.Fatalf("msg[5] custom tool output mismatch: %+v", msgs[5])
	}

	asst2 := msgs[6]
	if asst2["reasoning_content"] != "Now verify build only via tool call without assistant text." {
		t.Fatalf("asst2 reasoning_content mismatch: %+v", asst2)
	}
	tcs2 := asst2["tool_calls"].([]any)
	if len(tcs2) != 1 || tcs2[0].(map[string]any)["id"] != "call_fallback_id" {
		t.Fatalf("asst2 fallback id tool_call mismatch: %+v", asst2)
	}
	if msgs[7]["tool_call_id"] != "call_fallback_id" || msgs[7]["content"] != "Build succeeded" {
		t.Fatalf("msg[7] tool output mismatch: %+v", msgs[7])
	}
}

func TestFromChatCompletionJSON_CompleteAndIncomplete(t *testing.T) {
	chatCompletion := `{
		"id": "chatcmpl-abc123xyz",
		"object": "chat.completion",
		"created": 1730000100,
		"model": "upstream-internal",
		"choices": [
			{
				"index": 0,
				"finish_reason": "tool_calls",
				"message": {
					"role": "assistant",
					"reasoning_content": "Checking directory structure first.",
					"content": "Let me inspect the workspace.",
					"tool_calls": [
						{
							"id": "call_ls_01",
							"type": "function",
							"function": {
								"name": "list_dir",
								"arguments": "{\"path\":\".\"}"
							}
						},
						{
							"id": "call_fenced_02",
							"type": "function",
							"function": {
								"name": "read_file",
								"arguments": "` + "```json\\n{\\\"path\\\":\\\"go.mod\\\"}\\n```" + `"
							}
						}
					]
				}
			}
		],
		"usage": {
			"prompt_tokens": 120,
			"completion_tokens": 45,
			"total_tokens": 165,
			"prompt_tokens_details": {"cached_tokens": 64},
			"completion_tokens_details": {"reasoning_tokens": 20}
		}
	}`

	respBytes, err := FromChatCompletionJSON([]byte(chatCompletion), "qwen3.8max")
	if err != nil {
		t.Fatalf("FromChatCompletionJSON failed: %v", err)
	}

	var resp map[string]any
	if err := json.Unmarshal(respBytes, &resp); err != nil {
		t.Fatalf("invalid output JSON: %v", err)
	}
	if resp["id"] != "resp_abc123xyz" {
		t.Fatalf("expected id=resp_abc123xyz, got %v", resp["id"])
	}
	if resp["object"] != "response" || resp["status"] != "completed" || resp["model"] != "qwen3.8max" {
		t.Fatalf("header fields mismatch: %+v", resp)
	}
	if resp["incomplete_details"] != nil {
		t.Fatalf("expected nil incomplete_details on completed response, got %+v", resp["incomplete_details"])
	}

	output := resp["output"].([]any)
	if len(output) != 4 {
		t.Fatalf("expected 4 output items (reasoning, message, 2x function_call), got %d: %+v", len(output), output)
	}

	rsItem := output[0].(map[string]any)
	if rsItem["type"] != "reasoning" || !strings.HasPrefix(rsItem["id"].(string), "rs_") {
		t.Fatalf("unexpected reasoning item: %+v", rsItem)
	}
	summary := rsItem["summary"].([]any)[0].(map[string]any)
	if summary["type"] != "summary_text" || summary["text"] != "Checking directory structure first." {
		t.Fatalf("unexpected reasoning summary: %+v", summary)
	}

	msgItem := output[1].(map[string]any)
	if msgItem["type"] != "message" || msgItem["role"] != "assistant" || msgItem["phase"] != "final_answer" {
		t.Fatalf("unexpected message item: %+v", msgItem)
	}
	msgPart := msgItem["content"].([]any)[0].(map[string]any)
	if msgPart["type"] != "output_text" || msgPart["text"] != "Let me inspect the workspace." {
		t.Fatalf("unexpected message content: %+v", msgPart)
	}

	fc1 := output[2].(map[string]any)
	if fc1["type"] != "function_call" || !strings.HasPrefix(fc1["id"].(string), "fc_") || fc1["call_id"] != "call_ls_01" || fc1["name"] != "list_dir" || fc1["arguments"] != `{"path":"."}` {
		t.Fatalf("unexpected fc1: %+v", fc1)
	}
	fc2 := output[3].(map[string]any)
	if fc2["arguments"] != `{"path":"go.mod"}` {
		t.Fatalf("expected code-fenced JSON arguments to be repaired to valid JSON object, got %q", fc2["arguments"])
	}

	usage := resp["usage"].(map[string]any)
	if toInt(usage["input_tokens"]) != 120 || toInt(usage["output_tokens"]) != 45 || toInt(usage["total_tokens"]) != 165 {
		t.Fatalf("usage counts mismatch: %+v", usage)
	}
	if toInt(usage["input_tokens_details"].(map[string]any)["cached_tokens"]) != 64 {
		t.Fatalf("cached_tokens mismatch: %+v", usage)
	}
	if toInt(usage["output_tokens_details"].(map[string]any)["reasoning_tokens"]) != 20 {
		t.Fatalf("reasoning_tokens mismatch: %+v", usage)
	}

	// Verify tool-only completion omits empty assistant message item, and length truncation sets incomplete
	truncChat := `{
		"id": "chatcmpl-trunc",
		"created": 1730000200,
		"choices": [{
			"index": 0,
			"finish_reason": "length",
			"message": {"role": "assistant", "content": "Partial answer cut off"}
		}]
	}`
	truncBytes, err := FromChatCompletionJSON([]byte(truncChat), "deepseek-flash")
	if err != nil {
		t.Fatalf("FromChatCompletionJSON(trunc) failed: %v", err)
	}
	var truncResp map[string]any
	_ = json.Unmarshal(truncBytes, &truncResp)
	if truncResp["status"] != "incomplete" {
		t.Fatalf("expected status=incomplete on finish_reason=length, got %v", truncResp["status"])
	}
	incDetails, _ := truncResp["incomplete_details"].(map[string]any)
	if incDetails["reason"] != "max_output_tokens" {
		t.Fatalf("expected incomplete_details.reason=max_output_tokens, got %+v", incDetails)
	}
}

// piSimulatedState mirrors @earendil-works/pi-ai's processResponsesStream & OpenAI SDK ResponseAccumulator invariants.
type piSimulatedBlock struct {
	Kind              string // "thinking", "text", "toolCall"
	ID                string
	Name              string
	Text              string
	ArgumentsJSON     string
	HasScratchPartial bool
	DoneItem          map[string]any
}

func validatePiResponsesStream(t *testing.T, events []SSEEvent) (blocks []*piSimulatedBlock, terminal map[string]any) {
	t.Helper()

	openSlots := make(map[int]*piSimulatedBlock)
	seenItemIDs := make(map[string]struct{})
	nextExpectedOutputIdx := 0
	sawCreated := false
	sawTerminal := false

	for idx, ev := range events {
		if ev.Event == "" {
			t.Fatalf("event[%d] has empty Event name", idx)
		}
		var payload map[string]any
		if err := json.Unmarshal(ev.Data, &payload); err != nil {
			t.Fatalf("event[%d] (%s) invalid JSON: %v", idx, ev.Event, err)
		}
		if payload["type"] != ev.Event {
			t.Fatalf("event[%d] Event=%q != payload.type=%q", idx, ev.Event, payload["type"])
		}
		if toInt(payload["sequence_number"]) != idx {
			t.Fatalf("event[%d] (%s) expected sequence_number=%d, got %v", idx, ev.Event, idx, payload["sequence_number"])
		}

		switch ev.Event {
		case "response.created":
			sawCreated = true
		case "response.in_progress":
			if !sawCreated {
				t.Fatalf("response.in_progress arrived before response.created")
			}
		case "response.output_item.added":
			outIdx := toInt(payload["output_index"])
			if outIdx != nextExpectedOutputIdx {
				t.Fatalf("output_item.added expected sequential output_index=%d, got %d", nextExpectedOutputIdx, outIdx)
			}
			nextExpectedOutputIdx++
			item := payload["item"].(map[string]any)
			itemID := item["id"].(string)
			if itemID == "" {
				t.Fatalf("output_item.added missing item.id")
			}
			if _, dup := seenItemIDs[itemID]; dup {
				t.Fatalf("duplicate output item id %q", itemID)
			}
			seenItemIDs[itemID] = struct{}{}

			switch item["type"] {
			case "reasoning":
				b := &piSimulatedBlock{Kind: "thinking", ID: itemID}
				blocks = append(blocks, b)
				openSlots[outIdx] = b
			case "message":
				b := &piSimulatedBlock{Kind: "text", ID: itemID}
				blocks = append(blocks, b)
				openSlots[outIdx] = b
			case "function_call":
				if !strings.HasPrefix(itemID, "fc_") {
					t.Fatalf("function_call item.id must start with fc_, got %q", itemID)
				}
				callID, _ := item["call_id"].(string)
				if callID == "" {
					t.Fatalf("function_call item.call_id must be non-empty")
				}
				initArgs, _ := item["arguments"].(string)
				b := &piSimulatedBlock{
					Kind:              "toolCall",
					ID:                callID + "|" + itemID,
					Name:              item["name"].(string),
					ArgumentsJSON:     initArgs,
					HasScratchPartial: true,
				}
				blocks = append(blocks, b)
				openSlots[outIdx] = b
			default:
				t.Fatalf("unexpected output_item.added type: %v", item["type"])
			}

		case "response.reasoning_summary_text.delta":
			outIdx := toInt(payload["output_index"])
			slot := openSlots[outIdx]
			if slot == nil || slot.Kind != "thinking" {
				t.Fatalf("reasoning_summary_text.delta on closed/wrong slot %d", outIdx)
			}
			slot.Text += payload["delta"].(string)

		case "response.reasoning_summary_part.done":
			outIdx := toInt(payload["output_index"])
			slot := openSlots[outIdx]
			if slot == nil || slot.Kind != "thinking" {
				t.Fatalf("reasoning_summary_part.done on closed/wrong slot %d", outIdx)
			}
			slot.Text += "\n\n"

		case "response.output_text.delta", "response.refusal.delta":
			outIdx := toInt(payload["output_index"])
			slot := openSlots[outIdx]
			if slot == nil || slot.Kind != "text" {
				t.Fatalf("%s on closed/wrong slot %d", ev.Event, outIdx)
			}
			// Verify reasoning was already closed before text delta!
			for openIdx, openSlot := range openSlots {
				if openSlot.Kind == "thinking" {
					t.Fatalf("thinking slot %d still open when %s arrived", openIdx, ev.Event)
				}
			}
			slot.Text += payload["delta"].(string)

		case "response.function_call_arguments.delta":
			outIdx := toInt(payload["output_index"])
			slot := openSlots[outIdx]
			if slot == nil || slot.Kind != "toolCall" || !slot.HasScratchPartial {
				t.Fatalf("function_call_arguments.delta on invalid slot %d", outIdx)
			}
			for openIdx, openSlot := range openSlots {
				if openSlot.Kind == "thinking" || openSlot.Kind == "text" {
					t.Fatalf("%s slot %d still open when function_call_arguments.delta arrived", openSlot.Kind, openIdx)
				}
			}
			slot.ArgumentsJSON += payload["delta"].(string)

		case "response.function_call_arguments.done":
			outIdx := toInt(payload["output_index"])
			slot := openSlots[outIdx]
			if slot == nil || slot.Kind != "toolCall" {
				t.Fatalf("function_call_arguments.done on invalid slot %d", outIdx)
			}
			slot.ArgumentsJSON = payload["arguments"].(string)
			if !isValidJSONObject(slot.ArgumentsJSON) {
				t.Fatalf("function_call_arguments.done must carry valid JSON object, got %q", slot.ArgumentsJSON)
			}

		case "response.output_item.done":
			outIdx := toInt(payload["output_index"])
			slot := openSlots[outIdx]
			if slot == nil {
				t.Fatalf("output_item.done for unopened/already-closed output_index %d", outIdx)
			}
			item := payload["item"].(map[string]any)
			slot.DoneItem = item
			switch item["type"] {
			case "reasoning":
				sum := item["summary"].([]any)[0].(map[string]any)["text"].(string)
				slot.Text = sum
			case "message":
				var sb strings.Builder
				for _, cRaw := range item["content"].([]any) {
					cm := cRaw.(map[string]any)
					if cm["type"] == "output_text" {
						sb.WriteString(cm["text"].(string))
					} else if cm["type"] == "refusal" {
						sb.WriteString(cm["refusal"].(string))
					}
				}
				slot.Text = sb.String()
			case "function_call":
				argsStr := item["arguments"].(string)
				if !isValidJSONObject(argsStr) {
					t.Fatalf("output_item.done function_call arguments not valid JSON object: %q", argsStr)
				}
				slot.ArgumentsJSON = argsStr
				slot.HasScratchPartial = false
			}
			delete(openSlots, outIdx)

		case "response.completed", "response.incomplete":
			sawTerminal = true
			terminal = payload["response"].(map[string]any)
		}
	}

	if !sawTerminal {
		t.Fatalf("stream ended without terminal response.completed / response.incomplete event")
	}
	if len(openSlots) != 0 {
		t.Fatalf("stream ended with %d unclosed output slots: %+v", len(openSlots), openSlots)
	}
	for _, b := range blocks {
		if b.Kind == "toolCall" && b.HasScratchPartial {
			t.Fatalf("Pi processResponsesStream failure: unfinished tool call %s (%s)", b.Name, b.ID)
		}
	}
	return blocks, terminal
}

func TestStreamTranslator_FullLifecycleAndRoundTrip(t *testing.T) {
	tr := NewStreamTranslator("resp_stream_001", "qwen3.8max")

	var allEvents []SSEEvent
	allEvents = append(allEvents, tr.StartEvents()...)

	chunks := []string{
		// Chunk 1: Reasoning part 1 (via reasoning_text fallback)
		`{"id":"c1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"role":"assistant","reasoning_text":"Step 1: check files. "}}]}`,
		// Chunk 2: Reasoning part 2 (via reasoning_content)
		`{"id":"c1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"reasoning_content":"Step 2: read go.mod."}}]}`,
		// Chunk 3: Assistant text part 1 (must auto-close reasoning!)
		`{"id":"c1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"content":"I will check "}}]}`,
		// Chunk 4: Assistant text part 2
		`{"id":"c1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"content":"two files now."}}]}`,
		// Chunk 5: Parallel tool calls start (must auto-close text message!)
		`{"id":"c1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_go_mod","type":"function","function":{"name":"read_file","arguments":"{\"path\":"}},{"index":1,"id":"call_truncated","type":"function","function":{"name":"search_code","arguments":"{\"query\":\"PumpSSE\",\"limit\":5"}}]}}]}`,
		// Chunk 6: Tool call 0 argument continuation + finish_reason (Note: tool call 1 has truncated missing closing brace to test auto-repair!)
		`{"id":"c1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"go.mod\"}"}}]},"finish_reason":"tool_calls"}]}`,
		// Chunk 7: Trailing usage-only chunk
		`{"id":"c1","object":"chat.completion.chunk","choices":[],"usage":{"prompt_tokens":200,"completion_tokens":80,"total_tokens":280,"prompt_tokens_details":{"cached_tokens":100},"completion_tokens_details":{"reasoning_tokens":35}}}`,
	}

	for i, ch := range chunks {
		evs, err := tr.OnChatChunk([]byte(ch))
		if err != nil {
			t.Fatalf("OnChatChunk[%d] failed: %v", i, err)
		}
		allEvents = append(allEvents, evs...)
	}

	finEvs, err := tr.FinishEvents()
	if err != nil {
		t.Fatalf("FinishEvents failed: %v", err)
	}
	allEvents = append(allEvents, finEvs...)

	blocks, terminal := validatePiResponsesStream(t, allEvents)
	if len(blocks) != 4 {
		t.Fatalf("expected 4 blocks (thinking, text, 2x toolCall), got %d", len(blocks))
	}
	if blocks[0].Kind != "thinking" || blocks[0].Text != "Step 1: check files. Step 2: read go.mod." {
		t.Fatalf("thinking block mismatch: %+v", blocks[0])
	}
	if blocks[1].Kind != "text" || blocks[1].Text != "I will check two files now." {
		t.Fatalf("text block mismatch: %+v", blocks[1])
	}
	if blocks[2].Kind != "toolCall" || blocks[2].Name != "read_file" || blocks[2].ArgumentsJSON != `{"path":"go.mod"}` {
		t.Fatalf("toolCall[0] mismatch: %+v", blocks[2])
	}
	if blocks[3].Kind != "toolCall" || blocks[3].Name != "search_code" || blocks[3].ArgumentsJSON != `{"query":"PumpSSE","limit":5}` {
		t.Fatalf("toolCall[1] truncated JSON auto-repair mismatch: %+v", blocks[3])
	}

	if terminal["status"] != "completed" || terminal["output_text"] != "I will check two files now." {
		t.Fatalf("terminal response mismatch: %+v", terminal)
	}
	termOut := terminal["output"].([]any)
	if len(termOut) != 4 {
		t.Fatalf("expected 4 items in response.completed.output, got %d", len(termOut))
	}
	termUsage := terminal["usage"].(map[string]any)
	if toInt(termUsage["input_tokens"]) != 200 || toInt(termUsage["output_tokens_details"].(map[string]any)["reasoning_tokens"]) != 35 {
		t.Fatalf("terminal usage mismatch: %+v", termUsage)
	}

	// Multi-turn round-trip: replay terminal["output"] + function_call_output back into ToChatRequest!
	replayInput := []any{
		map[string]any{"role": "user", "content": "Check go.mod and PumpSSE"},
	}
	replayInput = append(replayInput, termOut...)
	replayInput = append(replayInput,
		map[string]any{"type": "function_call_output", "call_id": blocks[2].ID, "output": "module github.com/danzeyanan/fluxgate-qwbg"},
		map[string]any{"type": "function_call_output", "call_id": blocks[3].ID, "output": "stream_pipe.go:57"},
	)

	roundTripChat, _, err := ToChatRequest(map[string]any{
		"model": "qwen3.8max",
		"input": replayInput,
	})
	if err != nil {
		t.Fatalf("round-trip ToChatRequest failed: %v", err)
	}
	rtMsgsAny := roundTripChat["messages"].([]any)
	if len(rtMsgsAny) != 4 {
		t.Fatalf("expected 4 round-trip Chat messages (user, assistant, 2x tool), got %d: %+v", len(rtMsgsAny), rtMsgsAny)
	}
	rtAsst := rtMsgsAny[1].(map[string]any)
	if rtAsst["reasoning_content"] != "Step 1: check files. Step 2: read go.mod." {
		t.Fatalf("round-trip reasoning lost: %+v", rtAsst)
	}
	if rtAsst["content"] != "I will check two files now." {
		t.Fatalf("round-trip assistant text lost: %+v", rtAsst)
	}
	if len(rtAsst["tool_calls"].([]any)) != 2 {
		t.Fatalf("round-trip tool_calls lost: %+v", rtAsst)
	}
	rtTool0 := rtMsgsAny[2].(map[string]any)
	rtTool1 := rtMsgsAny[3].(map[string]any)
	if rtTool0["tool_call_id"] != "call_go_mod" || rtTool1["tool_call_id"] != "call_truncated" {
		t.Fatalf("round-trip stripped tool_call_id mismatch: %+v, %+v", rtTool0, rtTool1)
	}
}

func TestStreamTranslator_IncompleteEmptyAndConcurrentError(t *testing.T) {
	// 1. Length incomplete stream
	trLen := NewStreamTranslator("resp_len", "qwen3.8max")
	var evs []SSEEvent
	evs = append(evs, trLen.StartEvents()...)
	cEvs, err := trLen.OnChatChunk([]byte(`{"choices":[{"index":0,"delta":{"content":"Cut short"},"finish_reason":"length"}]}`))
	if err != nil {
		t.Fatalf("OnChatChunk failed: %v", err)
	}
	evs = append(evs, cEvs...)
	fEvs, err := trLen.FinishEvents()
	if err != nil {
		t.Fatalf("FinishEvents failed: %v", err)
	}
	evs = append(evs, fEvs...)

	_, term := validatePiResponsesStream(t, evs)
	if evs[len(evs)-1].Event != "response.incomplete" || term["status"] != "incomplete" {
		t.Fatalf("expected response.incomplete, got %s (%+v)", evs[len(evs)-1].Event, term)
	}
	if term["incomplete_details"].(map[string]any)["reason"] != "max_output_tokens" {
		t.Fatalf("expected max_output_tokens incomplete reason, got %+v", term["incomplete_details"])
	}

	// 2. Empty completion still produces a valid completed assistant message item
	trEmpty := NewStreamTranslator("", "qwen3.8max")
	var emptyEvs []SSEEvent
	emptyEvs = append(emptyEvs, trEmpty.StartEvents()...)
	cEmpty, _ := trEmpty.OnChatChunk([]byte(`{"choices":[{"index":0,"delta":{"role":"assistant","content":""},"finish_reason":"stop"}]}`))
	emptyEvs = append(emptyEvs, cEmpty...)
	fEmpty, _ := trEmpty.FinishEvents()
	emptyEvs = append(emptyEvs, fEmpty...)
	emptyBlocks, emptyTerm := validatePiResponsesStream(t, emptyEvs)
	if len(emptyBlocks) != 1 || emptyBlocks[0].Kind != "text" || emptyTerm["status"] != "completed" {
		t.Fatalf("expected 1 empty text block on empty stream, got %+v", emptyBlocks)
	}

	// 3. ErrorEvents + race safety when idle timer fires concurrently with producer
	trErr := NewStreamTranslator("resp_err", "qwen3.8max")
	_ = trErr.StartEvents()

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for range 20 {
			_, _ = trErr.OnChatChunk([]byte(`{"choices":[{"index":0,"delta":{"content":"tok"}}]}`))
		}
	}()
	var errEvs []SSEEvent
	go func() {
		defer wg.Done()
		errEvs = trErr.ErrorEvents("stream_idle_timeout", "upstream stalled")
	}()
	wg.Wait()

	if len(errEvs) != 2 || errEvs[0].Event != "response.failed" || errEvs[1].Event != "error" {
		t.Fatalf("unexpected ErrorEvents: %+v", errEvs)
	}
	var failedPayload map[string]any
	_ = json.Unmarshal(errEvs[0].Data, &failedPayload)
	failedResp := failedPayload["response"].(map[string]any)
	if failedResp["status"] != "failed" || failedResp["error"].(map[string]any)["code"] != "stream_idle_timeout" {
		t.Fatalf("unexpected response.failed payload: %+v", failedPayload)
	}
}

func BenchmarkToChatRequest(b *testing.B) {
	raw := map[string]any{
		"model":        "qwen3.8max",
		"stream":       true,
		"instructions": "You are a fast coding agent.",
		"reasoning":    map[string]any{"effort": "high"},
		"tools": []any{
			map[string]any{
				"type":        "function",
				"name":        "read_file",
				"description": "Read file",
				"parameters":  map[string]any{"type": "object", "properties": map[string]any{"path": map[string]any{"type": "string"}}},
			},
		},
		"input": []any{
			map[string]any{"role": "user", "content": []any{map[string]any{"type": "input_text", "text": "Read main.go"}}},
			map[string]any{"type": "reasoning", "summary": []any{map[string]any{"type": "summary_text", "text": "Reading main.go"}}},
			map[string]any{"type": "function_call", "id": "fc_1", "call_id": "call_1|fc_1", "name": "read_file", "arguments": `{"path":"main.go"}`},
			map[string]any{"type": "function_call_output", "call_id": "call_1|fc_1", "output": "package main"},
		},
	}
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if _, _, err := ToChatRequest(raw); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkFromChatCompletionJSON(b *testing.B) {
	payload := []byte(`{"id":"chatcmpl-bench","object":"chat.completion","created":1730000000,"choices":[{"index":0,"finish_reason":"tool_calls","message":{"role":"assistant","reasoning_content":"Thinking step","content":"Calling tool","tool_calls":[{"id":"call_1","type":"function","function":{"name":"read_file","arguments":"{\"path\":\"go.mod\"}"}}]}}],"usage":{"prompt_tokens":100,"completion_tokens":30,"total_tokens":130,"completion_tokens_details":{"reasoning_tokens":12}}}`)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if _, err := FromChatCompletionJSON(payload, "qwen3.8max"); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkStreamTranslator(b *testing.B) {
	c1 := []byte(`{"choices":[{"index":0,"delta":{"role":"assistant","reasoning_content":"Analyzing code..."}}]}`)
	c2 := []byte(`{"choices":[{"index":0,"delta":{"content":"Reading file."}}]}`)
	c3 := []byte(`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"read_file","arguments":"{\"path\":\"main.go\"}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":50,"completion_tokens":20,"total_tokens":70}}`)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		tr := NewStreamTranslator("resp_bench", "qwen3.8max")
		_ = tr.StartEvents()
		_, _ = tr.OnChatChunk(c1)
		_, _ = tr.OnChatChunk(c2)
		_, _ = tr.OnChatChunk(c3)
		_, _ = tr.FinishEvents()
	}
}

func TestToChatRequestSkipsBuiltInAndUnwrapsNamespaceTools(t *testing.T) {
	raw := map[string]any{
		"model": "qwen3.8max",
		"tools": []any{
			map[string]any{"type": "web_search"},
			map[string]any{"type": "namespace", "name": "multi_agent_v1"},
			map[string]any{
				"type": "namespace",
				"name": "workspace_tools",
				"tools": []any{
					map[string]any{
						"type":        "function",
						"name":        "read_file",
						"description": "Read a file",
						"parameters":  map[string]any{"type": "object", "properties": map[string]any{}},
					},
				},
			},
		},
		"input": "hello",
	}

	chat, _, err := ToChatRequest(raw)
	if err != nil {
		t.Fatalf("ToChatRequest failed on Codex built-in/namespace tools: %v", err)
	}
	tools, _ := chat["tools"].([]any)
	if len(tools) != 1 {
		t.Fatalf("expected 1 unwrapped function tool, got %d (%+v)", len(tools), tools)
	}
	fn := tools[0].(map[string]any)["function"].(map[string]any)
	if fn["name"] != "read_file" {
		t.Fatalf("expected unwrapped tool 'read_file', got %v", fn["name"])
	}
}
