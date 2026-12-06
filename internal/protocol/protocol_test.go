package protocol

import (
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestParseModelAndSuffix(t *testing.T) {
	cases := []struct {
		raw        string
		wantModel  string
		wantSuffix string
	}{
		{"deepseek-flash:nothink", "deepseek-flash", "nothink"},
		{"  deepseek-flash:NoThink ", "deepseek-flash", "nothink"},
		{"glm-5.4:off", "glm-5.4", "off"},
		{"glm-5.4:NONE", "glm-5.4", "none"},
		{"qwen3.8max:low", "qwen3.8max", "low"},
		{"qwen3.8max:Medium", "qwen3.8max", "medium"},
		{"qwen3.8max:HIGH", "qwen3.8max", "high"},
		{"qwen4-max:xhigh", "qwen4-max", "xhigh"},
		{"qwen3.8max", "qwen3.8max", ""},
		{"org/custom-model:v1", "org/custom-model:v1", ""},
		{"org/custom-model:v1:high", "org/custom-model:v1", "high"},
		{":nothink", ":nothink", ""},
		{"", "", ""},
	}

	for _, tc := range cases {
		gotModel, gotSuffix := ParseModelAndSuffix(tc.raw)
		if gotModel != tc.wantModel || gotSuffix != tc.wantSuffix {
			t.Errorf("ParseModelAndSuffix(%q) = (%q, %q), want (%q, %q)",
				tc.raw, gotModel, gotSuffix, tc.wantModel, tc.wantSuffix)
		}
	}
}

func TestResolveThinkingConfigAllDialectsAndPrecedence(t *testing.T) {
	// (g) Fallback defaultReasoning true vs false
	if got := ResolveThinkingConfig(map[string]any{}, "", true); !got.Enabled || got.Effort != "" {
		t.Fatalf("expected fallback Enabled=true, got %+v", got)
	}
	if got := ResolveThinkingConfig(map[string]any{}, "", false); got.Enabled {
		t.Fatalf("expected fallback Enabled=false, got %+v", got)
	}

	// (a) suffixHint overrides everything else
	reqConflict := map[string]any{
		"reasoning_effort": "high",
		"thinking":         map[string]any{"type": "enabled", "budget_tokens": 8192},
		"enable_thinking":  true,
	}
	if got := ResolveThinkingConfig(reqConflict, "nothink", true); got.Enabled {
		t.Fatalf("suffixHint=nothink must override reasoning_effort=high, got %+v", got)
	}
	if got := ResolveThinkingConfig(map[string]any{"reasoning_effort": "none"}, "xhigh", false); !got.Enabled || got.Effort != "xhigh" {
		t.Fatalf("suffixHint=xhigh must override reasoning_effort=none, got %+v", got)
	}

	// (b) OpenAI reasoning_effort string overrides (c)-(g)
	if got := ResolveThinkingConfig(map[string]any{
		"reasoning_effort": "high",
		"reasoning":        map[string]any{"enabled": false},
		"thinking":         map[string]any{"type": "disabled"},
	}, "", false); !got.Enabled || got.Effort != "high" {
		t.Fatalf("reasoning_effort=high should win over (c)/(d), got %+v", got)
	}
	if got := ResolveThinkingConfig(map[string]any{
		"reasoning_effort": "none",
		"enable_thinking":  true,
	}, "", true); got.Enabled {
		t.Fatalf("reasoning_effort=none should disable thinking, got %+v", got)
	}

	// (c) reasoning object ({effort, enabled})
	if got := ResolveThinkingConfig(map[string]any{
		"reasoning": map[string]any{"effort": "medium"},
		"thinking":  map[string]any{"type": "disabled"},
	}, "", false); !got.Enabled || got.Effort != "medium" {
		t.Fatalf("reasoning.effort=medium should win over thinking.disabled, got %+v", got)
	}
	if got := ResolveThinkingConfig(map[string]any{
		"reasoning": map[string]any{"enabled": false, "effort": "high"},
	}, "", true); got.Enabled {
		t.Fatalf("reasoning.enabled=false should disable thinking, got %+v", got)
	}
	if got := ResolveThinkingConfig(map[string]any{
		"reasoning": map[string]any{"enabled": true},
	}, "", false); !got.Enabled {
		t.Fatalf("reasoning.enabled=true should enable thinking, got %+v", got)
	}

	// (d) thinking object & string
	if got := ResolveThinkingConfig(map[string]any{
		"thinking":        map[string]any{"type": "enabled", "budget_tokens": float64(4096)},
		"enable_thinking": false,
	}, "", false); !got.Enabled || got.BudgetTokens != 4096 {
		t.Fatalf("thinking.type=enabled with budget 4096 failed: %+v", got)
	}
	if got := ResolveThinkingConfig(map[string]any{
		"thinking": map[string]any{"type": "disabled"},
	}, "", true); got.Enabled {
		t.Fatalf("thinking.type=disabled failed: %+v", got)
	}
	if got := ResolveThinkingConfig(map[string]any{
		"thinking": "disabled",
	}, "", true); got.Enabled {
		t.Fatalf("string thinking=disabled failed: %+v", got)
	}
	if got := ResolveThinkingConfig(map[string]any{
		"thinking": "enabled",
	}, "", false); !got.Enabled {
		t.Fatalf("string thinking=enabled failed: %+v", got)
	}

	// (e) enable_thinking + thinking_budget / thinking_token_budget / thinking_budget_tokens
	if got := ResolveThinkingConfig(map[string]any{
		"enable_thinking":       true,
		"thinking_token_budget": 6144,
		"chat_template_kwargs":  map[string]any{"enable_thinking": false},
	}, "", false); !got.Enabled || got.BudgetTokens != 6144 {
		t.Fatalf("enable_thinking=true + thinking_token_budget failed: %+v", got)
	}
	if got := ResolveThinkingConfig(map[string]any{
		"enable_thinking": false,
	}, "", true); got.Enabled {
		t.Fatalf("enable_thinking=false failed: %+v", got)
	}
	if got := ResolveThinkingConfig(map[string]any{
		"thinking_budget_tokens": 2048,
	}, "", false); !got.Enabled || got.BudgetTokens != 2048 {
		t.Fatalf("thinking_budget_tokens=2048 alone should enable thinking: %+v", got)
	}

	// (f) chat_template_kwargs.enable_thinking
	if got := ResolveThinkingConfig(map[string]any{
		"chat_template_kwargs": map[string]any{"enable_thinking": false},
	}, "", true); got.Enabled {
		t.Fatalf("chat_template_kwargs.enable_thinking=false failed: %+v", got)
	}
	if got := ResolveThinkingConfig(map[string]any{
		"chat_template_kwargs": map[string]any{"enable_thinking": true},
	}, "", false); !got.Enabled {
		t.Fatalf("chat_template_kwargs.enable_thinking=true failed: %+v", got)
	}
}

func TestReasoningVaultLRUAndTTLAndConcurrency(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	var clockMu sync.Mutex
	vault := NewReasoningVault(3, 10*time.Minute)
	vault.nowFunc = func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	vault.Store("call_1", "r1")
	vault.Store("call_2", "r2")
	vault.Store("call_3", "r3")
	if vault.Size() != 3 {
		t.Fatalf("expected size 3, got %d", vault.Size())
	}

	// Touch call_1 so call_2 becomes LRU tail
	if got, ok := vault.Lookup("call_1"); !ok || got != "r1" {
		t.Fatalf("expected r1, got %q (%v)", got, ok)
	}

	// Insert call_4 -> evicts call_2
	vault.Store("call_4", "r4")
	if _, ok := vault.Lookup("call_2"); ok {
		t.Fatalf("expected LRU entry call_2 evicted")
	}
	if got, ok := vault.Lookup("call_1"); !ok || got != "r1" {
		t.Fatalf("expected promoted call_1 retained, got %q (%v)", got, ok)
	}

	// Advance past 10m TTL -> entries expire without disk activity
	advance(11 * time.Minute)
	if _, ok := vault.Lookup("call_1"); ok {
		t.Fatalf("expected call_1 expired after TTL")
	}
	if vault.Size() != 0 {
		t.Fatalf("expected size 0 after TTL expiration, got %d", vault.Size())
	}

	// Default capacity/TTL + nil safety + concurrent stress
	var nilVault *ReasoningVault
	nilVault.Store("x", "y")
	if _, ok := nilVault.Lookup("x"); ok || nilVault.Size() != 0 {
		t.Fatalf("nil vault should be safe no-op")
	}

	concurrentVault := NewReasoningVault(0, 0)
	var wg sync.WaitGroup
	for g := range 16 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range 64 {
				key := fmt.Sprintf("call_%d_%d", id, i%20)
				concurrentVault.Store(key, "thought-"+key)
				_, _ = concurrentVault.Lookup(key)
				_ = concurrentVault.Size()
			}
		}(g)
	}
	wg.Wait()
	if sz := concurrentVault.Size(); sz == 0 || sz > DefaultVaultCapacity {
		t.Fatalf("unexpected vault size %d", sz)
	}
}

func TestNormalizeChatRequestSystemExtractionImagesToolsAndOrphanCompaction(t *testing.T) {
	rawReq := map[string]any{
		"model":                 "qwen3.8max:high",
		"stream":                true,
		"max_completion_tokens": 99999, // clamped to 32000
		"temperature":           0.2,
		"top_p":                 0.9,
		"tool_choice":           "auto",
		"parallel_tool_calls":   true,
		"messages": []any{
			map[string]any{
				"role":          "developer",
				"cache_control": map[string]any{"type": "ephemeral"},
				"content": []any{
					map[string]any{
						"type":          "text",
						"text":          "You are an expert architect.",
						"cache_control": map[string]any{"type": "ephemeral"},
					},
					map[string]any{
						"type": "input_text",
						"text": "Prefer minimal interfaces.",
					},
				},
			},
			map[string]any{
				"role":    "system",
				"content": "Respond in Chinese.",
			},
			// Orphan tool message left behind by sliding-window context compaction!
			map[string]any{
				"role":         "tool",
				"tool_call_id": "call_compacted_away",
				"content":      []any{map[string]any{"type": "text", "text": "old grep result"}},
			},
			// Completely empty assistant message -> must be skipped
			map[string]any{
				"role":    "assistant",
				"content": "",
			},
			// Earlier assistant message without reasoning_content -> gets "" when Thinking.Enabled
			map[string]any{
				"role":    "assistant",
				"content": "好的，请提供截图。",
			},
			map[string]any{
				"role": "user",
				"content": []any{
					map[string]any{
						"type":          "input_text",
						"text":          "请检查这张架构图",
						"cache_control": map[string]any{"type": "ephemeral"},
					},
					map[string]any{
						"type":      "image_url",
						"image_url": map[string]any{"url": "https://example.com/arch.png"},
					},
				},
			},
		},
		"tools": []any{
			map[string]any{
				"type":          "function",
				"strict":        true,
				"cache_control": map[string]any{"type": "ephemeral"},
				"function": map[string]any{
					"name":          "read_file",
					"description":   "Read file",
					"strict":        true,
					"cache_control": map[string]any{"type": "ephemeral"},
					"parameters": map[string]any{
						"type":       "object",
						"strict":     true,
						"properties": map[string]any{"path": map[string]any{"type": "string"}},
					},
				},
			},
			map[string]any{
				"type":        "custom",
				"name":        "apply_patch",
				"description": "Apply freeform patch",
			},
		},
	}

	norm, err := NormalizeChatRequest(rawReq, "", true, nil)
	if err != nil {
		t.Fatalf("NormalizeChatRequest failed: %v", err)
	}

	if norm.CleanModel != "qwen3.8max" {
		t.Fatalf("CleanModel = %q, want qwen3.8max", norm.CleanModel)
	}
	if !norm.Thinking.Enabled || norm.Thinking.Effort != "high" {
		t.Fatalf("Thinking = %+v, want Enabled=true Effort=high", norm.Thinking)
	}
	wantSystem := "You are an expert architect.\nPrefer minimal interfaces.\n\nRespond in Chinese."
	if norm.System != wantSystem {
		t.Fatalf("System = %q, want %q", norm.System, wantSystem)
	}
	if norm.LastUserText != "请检查这张架构图" {
		t.Fatalf("LastUserText = %q, want 请检查这张架构图", norm.LastUserText)
	}
	if len(norm.ImageURLs) != 1 || norm.ImageURLs[0] != "https://example.com/arch.png" {
		t.Fatalf("ImageURLs = %v, want [https://example.com/arch.png]", norm.ImageURLs)
	}
	if norm.MaxTokens != 32000 || norm.Parameters["max_tokens"] != 32000 {
		t.Fatalf("MaxTokens = %d, params = %v", norm.MaxTokens, norm.Parameters)
	}
	if norm.Parameters["reasoning_effort"] != "high" {
		t.Fatalf("Parameters[reasoning_effort] = %v, want high", norm.Parameters["reasoning_effort"])
	}
	if !norm.Stream || norm.ToolChoice != "auto" || norm.ParallelToolCalls != true {
		t.Fatalf("unexpected stream/tool_choice/parallel_tool_calls: %+v", norm)
	}

	// Verify normalized messages:
	// 0: developer -> system with plain string content & no cache_control
	// 1: system
	// 2: orphan tool -> degraded to user "[Tool Result]: old grep result"
	// (empty assistant skipped!)
	// 3: assistant with reasoning_content: "" injected
	// 4: user with cleaned content blocks
	if len(norm.Messages) != 5 {
		t.Fatalf("expected 5 normalized messages (1 empty assistant skipped), got %d: %+v", len(norm.Messages), norm.Messages)
	}
	if norm.Messages[0]["role"] != "system" {
		t.Fatalf("developer role not converted to system: %+v", norm.Messages[0])
	}
	if _, hasCC := norm.Messages[0]["cache_control"]; hasCC {
		t.Fatalf("cache_control not stripped from message 0")
	}
	if _, isStr := norm.Messages[0]["content"].(string); !isStr {
		t.Fatalf("system message content must be normalized to plain string, got %T", norm.Messages[0]["content"])
	}
	if norm.Messages[2]["role"] != "user" || norm.Messages[2]["content"] != "[Tool Result]: old grep result" {
		t.Fatalf("orphan tool message not degraded properly: %+v", norm.Messages[2])
	}
	if rc, hasRC := norm.Messages[3]["reasoning_content"].(string); !hasRC || rc != "" {
		t.Fatalf("expected empty reasoning_content backfilled on assistant message when Thinking.Enabled, got %+v", norm.Messages[3])
	}

	// Verify tools cleaning & custom tool conversion
	if len(norm.Tools) != 2 {
		t.Fatalf("expected 2 tools, got %d", len(norm.Tools))
	}
	t0 := norm.Tools[0].(map[string]any)
	fn0 := t0["function"].(map[string]any)
	if _, hasStrict := t0["strict"]; hasStrict {
		t.Fatalf("strict not stripped from tool map")
	}
	if _, hasStrict := fn0["strict"]; hasStrict {
		t.Fatalf("strict not stripped from function map")
	}
	t1 := norm.Tools[1].(map[string]any)
	if t1["type"] != "function" {
		t.Fatalf("custom tool should be converted to function tool, got %+v", t1)
	}
	fn1 := t1["function"].(map[string]any)
	if fn1["name"] != "apply_patch" {
		t.Fatalf("custom tool name = %v, want apply_patch", fn1["name"])
	}
}

func TestMultiTurnStreamEnhancerAndVaultBackfill(t *testing.T) {
	vault := NewReasoningVault(64, 15*time.Minute)
	enhancer := NewStreamEnhancer(vault)

	// Turn 1 stream: upstream emits reasoning_text (non-standard) + tool_calls + buggy finish_reason: "stop"
	chunk1 := map[string]any{
		"choices": []any{
			map[string]any{
				"index": 0,
				"delta": map[string]any{
					"reasoning_text": "先读取配置文件确认端口...",
				},
			},
		},
	}
	m1, f1 := enhancer.EnhanceChunk(chunk1)
	if !m1 || f1 {
		t.Fatalf("chunk1 flags = (%v, %v), want (true, false)", m1, f1)
	}
	delta1 := chunk1["choices"].([]any)[0].(map[string]any)["delta"].(map[string]any)
	if delta1["reasoning_content"] != "先读取配置文件确认端口..." {
		t.Fatalf("reasoning_text was not moved to reasoning_content: %+v", delta1)
	}
	if _, dup := delta1["reasoning_text"]; dup {
		t.Fatalf("reasoning_text should be deleted to prevent duplicate rendering")
	}

	chunk2 := map[string]any{
		"choices": []any{
			map[string]any{
				"index": 0,
				"delta": map[string]any{
					"reasoning": "再检查环境变量覆盖。",
					"tool_calls": []any{
						map[string]any{
							"index": 0,
							"id":    "call_cfg_01",
							"type":  "function",
							"function": map[string]any{
								"name":      "read_file",
								"arguments": `{"path":"config.go"}`,
							},
						},
					},
				},
			},
		},
	}
	m2, f2 := enhancer.EnhanceChunk(chunk2)
	if !m2 || f2 {
		t.Fatalf("chunk2 flags = (%v, %v), want (true, false)", m2, f2)
	}

	chunk3 := map[string]any{
		"choices": []any{
			map[string]any{
				"index":         0,
				"delta":         map[string]any{},
				"finish_reason": "stop", // Upstream bug when emitting tool_calls!
			},
		},
	}
	m3, f3 := enhancer.EnhanceChunk(chunk3)
	if !m3 || !f3 {
		t.Fatalf("chunk3 flags = (%v, %v), want (true, true)", m3, f3)
	}
	gotFR := chunk3["choices"].([]any)[0].(map[string]any)["finish_reason"]
	if gotFR != "tool_calls" {
		t.Fatalf("finish_reason = %v, want auto-corrected tool_calls", gotFR)
	}

	// Turn 2 request: client omits reasoning_content on historical assistant message and passes nil tool content
	turn2Req := map[string]any{
		"model": "deepseek-flash",
		"messages": []any{
			map[string]any{"role": "user", "content": "帮我检查端口配置"},
			map[string]any{
				"role":    "assistant",
				"content": nil,
				"tool_calls": []any{
					map[string]any{
						"id":   "call_cfg_01",
						"type": "function",
						"function": map[string]any{
							"name":      "read_file",
							"arguments": `{"path":"config.go"}`,
						},
					},
				},
			},
			map[string]any{
				"role":         "tool",
				"tool_call_id": "call_cfg_01",
				"content":      nil, // Empty tool output -> normalized to "(no output)"
			},
		},
	}

	norm2, err := NormalizeChatRequest(turn2Req, "", true, vault)
	if err != nil {
		t.Fatalf("Turn 2 NormalizeChatRequest failed: %v", err)
	}
	assistantMsg := norm2.Messages[1]
	wantReasoning := "先读取配置文件确认端口...再检查环境变量覆盖。"
	if assistantMsg["reasoning_content"] != wantReasoning {
		t.Fatalf("vault backfill = %q, want %q", assistantMsg["reasoning_content"], wantReasoning)
	}
	if assistantMsg["content"] != "" {
		t.Fatalf("expected assistant nil content normalized to \"\", got %#v", assistantMsg["content"])
	}
	toolMsg := norm2.Messages[2]
	if toolMsg["role"] != "tool" || toolMsg["content"] != "(no output)" {
		t.Fatalf("expected matched tool message with (no output), got %+v", toolMsg)
	}
}

func TestNormalizeChatRequestValidationErrors(t *testing.T) {
	badCases := []struct {
		name string
		req  map[string]any
	}{
		{"nil req", nil},
		{"empty messages", map[string]any{"messages": []any{}}},
		{"unknown role", map[string]any{"messages": []any{map[string]any{"role": "moderator", "content": "x"}}}},
		{"bad tool_calls type", map[string]any{"messages": []any{map[string]any{"role": "assistant", "tool_calls": "not-an-array"}}}},
		{"missing tool_call id", map[string]any{"messages": []any{map[string]any{
			"role": "assistant",
			"tool_calls": []any{map[string]any{
				"function": map[string]any{"name": "ls"},
			}},
		}}}},
		{"invalid tool type", map[string]any{
			"messages": []any{map[string]any{"role": "user", "content": "hi"}},
			"tools":    []any{map[string]any{"type": "code_interpreter"}},
		}},
		{"missing function name", map[string]any{
			"messages": []any{map[string]any{"role": "user", "content": "hi"}},
			"tools":    []any{map[string]any{"type": "function", "function": map[string]any{"name": "  "}}},
		}},
	}

	for _, tc := range badCases {
		if _, err := NormalizeChatRequest(tc.req, "", true, nil); err == nil {
			t.Errorf("case %q: expected validation error, got nil", tc.name)
		}
	}
}

func TestRepairToolArgumentsJSON(t *testing.T) {
	cases := []struct {
		name  string
		input string
		check func(t *testing.T, out string)
	}{
		{
			name:  "empty whitespace",
			input: "   \n\t  ",
			check: func(t *testing.T, out string) {
				if out != "{}" {
					t.Fatalf("got %q, want {}", out)
				}
			},
		},
		{
			name:  "valid json untouched",
			input: `{"path":"/etc/hosts","lines":[1,20]}`,
			check: func(t *testing.T, out string) {
				if out != `{"path":"/etc/hosts","lines":[1,20]}` {
					t.Fatalf("valid JSON mutated: %q", out)
				}
			},
		},
		{
			name:  "markdown json code fence",
			input: "```json\n{\"command\": \"go test ./...\"}\n```",
			check: func(t *testing.T, out string) {
				if out != `{"command": "go test ./..."}` {
					t.Fatalf("unexpected fence strip: %q", out)
				}
			},
		},
		{
			name:  "truncated markdown fence and unclosed string/braces",
			input: "```json\n{\"file\": \"internal/server.go\", \"edits\": [{\"line\": 42, \"text\": \"hello\\",
			check: func(t *testing.T, out string) {
				var m map[string]any
				if err := json.Unmarshal([]byte(out), &m); err != nil {
					t.Fatalf("repaired JSON invalid (%v): %s", err, out)
				}
				if m["file"] != "internal/server.go" {
					t.Fatalf("unexpected file field: %v", m["file"])
				}
			},
		},
		{
			name:  "trailing commas and truncated key/colon/bool",
			input: `{"a": 1, "b": [true, fals`,
			check: func(t *testing.T, out string) {
				if !json.Valid([]byte(out)) {
					t.Fatalf("expected valid JSON, got %s", out)
				}
			},
		},
		{
			name:  "truncated object after key without colon",
			input: `{"query": "fluxgate", "limit"`,
			check: func(t *testing.T, out string) {
				if !json.Valid([]byte(out)) {
					t.Fatalf("expected valid JSON, got %s", out)
				}
			},
		},
		{
			name:  "unrecoverable raw text safely wrapped",
			input: `just run ls -la please`,
			check: func(t *testing.T, out string) {
				if !json.Valid([]byte(out)) || !strings.HasPrefix(out, "{") {
					t.Fatalf("expected wrapped JSON object, got %s", out)
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := RepairToolArgumentsJSON(tc.input)
			if !json.Valid([]byte(got)) {
				t.Fatalf("output is not valid JSON: %q", got)
			}
			tc.check(t, got)
		})
	}
}

func BenchmarkNormalizeChatRequest(b *testing.B) {
	vault := NewReasoningVault(512, 30*time.Minute)
	vault.Store("call_bench_1", "先分析连接池复用率，再检查超时配置。")

	rawReq := map[string]any{
		"model":       "deepseek-flash:high",
		"stream":      true,
		"temperature": 0.3,
		"messages": []any{
			map[string]any{
				"role": "developer",
				"content": []any{
					map[string]any{"type": "text", "text": "System prompt block", "cache_control": map[string]any{"type": "ephemeral"}},
				},
			},
			map[string]any{"role": "user", "content": "Check server status"},
			map[string]any{
				"role": "assistant",
				"tool_calls": []any{
					map[string]any{
						"id":       "call_bench_1",
						"type":     "function",
						"function": map[string]any{"name": "status", "arguments": `{}`},
					},
				},
			},
			map[string]any{"role": "tool", "tool_call_id": "call_bench_1", "content": "OK"},
		},
	}

	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if _, err := NormalizeChatRequest(rawReq, "", true, vault); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkStreamEnhancerAndRepairJSON(b *testing.B) {
	vault := NewReasoningVault(512, 30*time.Minute)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		enh := NewStreamEnhancer(vault)
		enh.EnhanceChunk(map[string]any{
			"choices": []any{
				map[string]any{
					"index": 0,
					"delta": map[string]any{
						"reasoning_text": "thinking step",
						"tool_calls": []any{
							map[string]any{"index": 0, "id": "call_1", "function": map[string]any{"name": "fn"}},
						},
					},
				},
			},
		})
		enh.EnhanceChunk(map[string]any{
			"choices": []any{
				map[string]any{
					"index":         0,
					"delta":         map[string]any{},
					"finish_reason": "stop",
				},
			},
		})
		_ = RepairToolArgumentsJSON("```json\n{\"path\":\"/tmp/test.txt\",\"line\":10")
	}
}

func TestNormalizeChatRequestDisableThinkingInjectsParameters(t *testing.T) {
	vault := NewReasoningVault(16, time.Minute)
	norm, err := NormalizeChatRequest(map[string]any{
		"model":    "deepseek-flash",
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	}, "nothink", true, vault)
	if err != nil {
		t.Fatalf("NormalizeChatRequest failed: %v", err)
	}
	if norm.Thinking.Enabled {
		t.Fatalf("expected thinking disabled for :nothink")
	}
	if et, ok := norm.Parameters["enable_thinking"].(bool); !ok || et {
		t.Fatalf("expected parameters.enable_thinking=false, got %#v", norm.Parameters["enable_thinking"])
	}
	if norm.Parameters["reasoning_effort"] != "none" {
		t.Fatalf("expected parameters.reasoning_effort='none', got %#v", norm.Parameters["reasoning_effort"])
	}
}
