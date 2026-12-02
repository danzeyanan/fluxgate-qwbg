package protocol

import (
	"encoding/json"
	"strings"
	"sync"
)

type choiceStreamState struct {
	reasoning   strings.Builder
	hasTools    bool
	toolCallIDs map[int]string
	orderedIDs  []string
	seenIDSet   map[string]struct{}
}

func newChoiceStreamState() *choiceStreamState {
	return &choiceStreamState{
		toolCallIDs: make(map[int]string),
		seenIDSet:   make(map[string]struct{}),
	}
}

func (s *choiceStreamState) recordToolCall(index int, id string) {
	s.hasTools = true
	trimmed := strings.TrimSpace(id)
	if trimmed == "" {
		return
	}
	s.toolCallIDs[index] = trimmed
	if _, exists := s.seenIDSet[trimmed]; !exists {
		s.seenIDSet[trimmed] = struct{}{}
		s.orderedIDs = append(s.orderedIDs, trimmed)
	}
}

// StreamEnhancer normalizes outbound Chat Completion stream chunks in real time:
// - unifies reasoning_text / reasoning into reasoning_content without duplicate keys
// - tracks tool_calls per choice and auto-corrects finish_reason: "stop" -> "tool_calls"
// - persists accumulated reasoning into ReasoningVault keyed by each tool_call.id on finish
type StreamEnhancer struct {
	mu      sync.Mutex
	vault   *ReasoningVault
	choices map[int]*choiceStreamState
}

// NewStreamEnhancer constructs a stateful per-stream enhancer backed by vault (may be nil).
func NewStreamEnhancer(vault *ReasoningVault) *StreamEnhancer {
	return &StreamEnhancer{
		vault:   vault,
		choices: make(map[int]*choiceStreamState),
	}
}

func (e *StreamEnhancer) getChoiceStateLocked(idx int) *choiceStreamState {
	st, ok := e.choices[idx]
	if !ok {
		st = newChoiceStreamState()
		e.choices[idx] = st
	}
	return st
}

// EnhanceChunk mutates chunk in-place to normalize reasoning deltas and finish_reason,
// records completed reasoning chains into the vault, and reports (meaningful, finishSeen).
func (e *StreamEnhancer) EnhanceChunk(chunk map[string]any) (meaningful bool, finishSeen bool) {
	if chunk == nil {
		return false, false
	}

	choices, ok := toMapSlice(chunk["choices"])
	if !ok || len(choices) == 0 {
		return false, false
	}

	var vaultRef *ReasoningVault
	if e != nil {
		e.mu.Lock()
		defer e.mu.Unlock()
		vaultRef = e.vault
	}

	for i, cm := range choices {
		if cm == nil {
			continue
		}
		choiceIdx := i
		if parsedIdx, hasIdx := parseInt(cm["index"]); hasIdx {
			choiceIdx = parsedIdx
		}

		var st *choiceStreamState
		if e != nil {
			st = e.getChoiceStateLocked(choiceIdx)
		} else {
			st = newChoiceStreamState()
		}

		if delta, ok := cm["delta"].(map[string]any); ok && delta != nil {
			if enhanceMessageOrDelta(delta, st) {
				meaningful = true
			}
		}
		if msg, ok := cm["message"].(map[string]any); ok && msg != nil {
			if enhanceMessageOrDelta(msg, st) {
				meaningful = true
			}
		}

		if fr := cm["finish_reason"]; fr != nil {
			finishSeen = true
			meaningful = true

			if frStr, isStr := fr.(string); isStr && st.hasTools && strings.EqualFold(frStr, "stop") {
				cm["finish_reason"] = "tool_calls"
			}

			if vaultRef != nil && st.reasoning.Len() > 0 && len(st.orderedIDs) > 0 {
				accReasoning := st.reasoning.String()
				for _, tcID := range st.orderedIDs {
					vaultRef.Store(tcID, accReasoning)
				}
			}
		}
	}

	return meaningful, finishSeen
}

func enhanceMessageOrDelta(dm map[string]any, st *choiceStreamState) bool {
	meaningful := false

	rc, _ := dm["reasoning_content"].(string)
	rtVal, hasRT := dm["reasoning_text"]
	rVal, hasR := dm["reasoning"]
	rtStr, _ := rtVal.(string)
	rStr, _ := rVal.(string)

	if hasRT {
		delete(dm, "reasoning_text")
	}
	if hasR {
		delete(dm, "reasoning")
	}

	if rc == "" {
		if rtStr != "" {
			rc = rtStr
			dm["reasoning_content"] = rc
		} else if rStr != "" {
			rc = rStr
			dm["reasoning_content"] = rc
		}
	}

	if rc != "" {
		st.reasoning.WriteString(rc)
		meaningful = true
	}

	if s, ok := dm["content"].(string); ok && s != "" {
		meaningful = true
	}
	if s, ok := dm["refusal"].(string); ok && s != "" {
		meaningful = true
	}

	if tcs, ok := toMapSlice(dm["tool_calls"]); ok && len(tcs) > 0 {
		meaningful = true
		st.hasTools = true
		for i, tc := range tcs {
			if tc == nil {
				continue
			}
			tcIdx := i
			if parsedIdx, hasIdx := parseInt(tc["index"]); hasIdx {
				tcIdx = parsedIdx
			}
			id, _ := tc["id"].(string)
			st.recordToolCall(tcIdx, id)
		}
	}

	return meaningful
}

// RepairToolArgumentsJSON validates and repairs LLM-generated tool argument JSON strings:
// - returns "{}" for empty / whitespace input
// - returns trimmed unchanged when already valid JSON
// - strips markdown code fences (```json ... ```) if wrapped
// - removes trailing commas and balances truncated quotes/braces/brackets
// - wraps unrecoverable raw text safely as a valid JSON object
func RepairToolArgumentsJSON(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "{}"
	}
	if json.Valid([]byte(trimmed)) {
		return trimmed
	}

	s := stripMarkdownCodeFences(trimmed)
	if s == "" {
		return "{}"
	}
	if json.Valid([]byte(s)) {
		return s
	}

	// If leading prose precedes a JSON object/array, try extracting from the first '{' or '['.
	if s[0] != '{' && s[0] != '[' {
		if braceIdx := firstJSONContainerIndex(s); braceIdx > 0 {
			candidate := strings.TrimSpace(s[braceIdx:])
			if json.Valid([]byte(candidate)) {
				return candidate
			}
			if repaired := balanceAndCleanJSON(candidate); json.Valid([]byte(repaired)) {
				return repaired
			}
		}
	}

	if repaired := balanceAndCleanJSON(s); json.Valid([]byte(repaired)) {
		return repaired
	}

	// Safe fallback: wrap raw content in a valid JSON object so downstream parsers never crash.
	fallback, err := json.Marshal(map[string]string{"_raw": s})
	if err != nil {
		return "{}"
	}
	return string(fallback)
}

func stripMarkdownCodeFences(s string) string {
	if strings.HasPrefix(s, "```") {
		rest := s[3:]
		// Strip optional language identifier (e.g. "json", "javascript") before newline or JSON start.
		i := 0
		for i < len(rest) && ((rest[i] >= 'a' && rest[i] <= 'z') || (rest[i] >= 'A' && rest[i] <= 'Z') || (rest[i] >= '0' && rest[i] <= '9') || rest[i] == '-' || rest[i] == '_') {
			i++
		}
		rest = strings.TrimSpace(rest[i:])
		if strings.HasSuffix(rest, "```") {
			rest = strings.TrimSpace(rest[:len(rest)-3])
		}
		return rest
	}
	if len(s) >= 2 && s[0] == '`' && s[len(s)-1] == '`' {
		return strings.TrimSpace(s[1 : len(s)-1])
	}
	return s
}

func firstJSONContainerIndex(s string) int {
	objIdx := strings.IndexByte(s, '{')
	arrIdx := strings.IndexByte(s, '[')
	if objIdx < 0 {
		return arrIdx
	}
	if arrIdx < 0 || objIdx < arrIdx {
		return objIdx
	}
	return arrIdx
}

type frameKind byte

const (
	frameObj frameKind = '{'
	frameArr frameKind = '['
)

type objPhase uint8

const (
	objExpectKeyOrEnd objPhase = iota
	objExpectKey
	objExpectColon
	objExpectValue
	objExpectCommaOrEnd
)

type jsonFrame struct {
	kind  frameKind
	phase objPhase
}

func balanceAndCleanJSON(s string) string {
	var out []byte
	out = make([]byte, 0, len(s)+16)
	var stack []jsonFrame

	inString := false
	escaped := false

	markAtomStart := func() {
		if len(stack) == 0 {
			return
		}
		top := &stack[len(stack)-1]
		if top.kind == frameObj {
			switch top.phase {
			case objExpectKeyOrEnd, objExpectKey:
				top.phase = objExpectColon
			case objExpectValue:
				top.phase = objExpectCommaOrEnd
			}
		}
	}

	popTrailingComma := func() {
		idx := len(out) - 1
		for idx >= 0 && (out[idx] == ' ' || out[idx] == '\t' || out[idx] == '\n' || out[idx] == '\r') {
			idx--
		}
		if idx >= 0 && out[idx] == ',' {
			out = append(out[:idx], out[idx+1:]...)
		}
	}

	inBareAtom := false

	for i := 0; i < len(s); i++ {
		ch := s[i]

		if inString {
			if escaped {
				out = append(out, ch)
				escaped = false
				continue
			}
			if ch == '\\' {
				out = append(out, ch)
				escaped = true
				continue
			}
			if ch == '"' {
				out = append(out, ch)
				inString = false
				continue
			}
			// Escape raw control characters inside JSON strings.
			switch ch {
			case '\n':
				out = append(out, '\\', 'n')
			case '\r':
				out = append(out, '\\', 'r')
			case '\t':
				out = append(out, '\\', 't')
			default:
				if ch < 0x20 {
					continue
				}
				out = append(out, ch)
			}
			continue
		}

		if ch == ' ' || ch == '\t' || ch == '\n' || ch == '\r' {
			inBareAtom = false
			out = append(out, ch)
			continue
		}

		switch ch {
		case '"':
			inBareAtom = false
			markAtomStart()
			inString = true
			out = append(out, ch)

		case '{':
			inBareAtom = false
			markAtomStart()
			stack = append(stack, jsonFrame{kind: frameObj, phase: objExpectKeyOrEnd})
			out = append(out, ch)

		case '[':
			inBareAtom = false
			markAtomStart()
			stack = append(stack, jsonFrame{kind: frameArr})
			out = append(out, ch)

		case '}':
			inBareAtom = false
			popTrailingComma()
			if len(stack) > 0 && stack[len(stack)-1].kind == frameObj {
				top := stack[len(stack)-1]
				if top.phase == objExpectColon {
					out = append(out, ':', 'n', 'u', 'l', 'l')
				} else if top.phase == objExpectValue {
					out = append(out, 'n', 'u', 'l', 'l')
				}
				stack = stack[:len(stack)-1]
			}
			out = append(out, ch)

		case ']':
			inBareAtom = false
			popTrailingComma()
			if len(stack) > 0 && stack[len(stack)-1].kind == frameArr {
				stack = stack[:len(stack)-1]
			}
			out = append(out, ch)

		case ':':
			inBareAtom = false
			if len(stack) > 0 && stack[len(stack)-1].kind == frameObj {
				stack[len(stack)-1].phase = objExpectValue
			}
			out = append(out, ch)

		case ',':
			inBareAtom = false
			if len(stack) > 0 && stack[len(stack)-1].kind == frameObj {
				stack[len(stack)-1].phase = objExpectKey
			}
			out = append(out, ch)

		default:
			if !inBareAtom {
				inBareAtom = true
				markAtomStart()
			}
			out = append(out, ch)
		}
	}

	if inString {
		if escaped && len(out) > 0 && out[len(out)-1] == '\\' {
			// Drop dangling trailing backslash before closing truncated string.
			out = out[:len(out)-1]
		}
		out = append(out, '"')
	} else {
		out = completeTruncatedTailAtom(out)
	}

	for len(stack) > 0 {
		top := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		popTrailingComma()
		if top.kind == frameObj {
			switch top.phase {
			case objExpectColon:
				out = append(out, ':', 'n', 'u', 'l', 'l', '}')
			case objExpectValue:
				out = append(out, 'n', 'u', 'l', 'l', '}')
			default:
				out = append(out, '}')
			}
		} else {
			out = append(out, ']')
		}
	}

	return strings.TrimSpace(string(out))
}

func completeTruncatedTailAtom(out []byte) []byte {
	end := len(out)
	for end > 0 && (out[end-1] == ' ' || out[end-1] == '\t' || out[end-1] == '\n' || out[end-1] == '\r') {
		end--
	}
	if end == 0 {
		return out
	}
	start := end
	for start > 0 {
		c := out[start-1]
		if c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == ':' || c == ',' || c == '{' || c == '[' || c == '"' || c == '}' || c == ']' {
			break
		}
		start--
	}
	if start == end {
		return out
	}
	tok := string(out[start:end])
	switch tok {
	case "t", "tr", "tru":
		return append(out[:start], "true"...)
	case "f", "fa", "fal", "fals":
		return append(out[:start], "false"...)
	case "n", "nu", "nul":
		return append(out[:start], "null"...)
	case "-":
		return append(out[:start], '0')
	default:
		last := tok[len(tok)-1]
		if last == '.' || last == 'e' || last == 'E' || last == '+' || last == '-' {
			return append(out[:end], '0')
		}
		return out
	}
}
