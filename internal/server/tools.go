package server

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
)

// Tool calling for a model that has no OpenAI tool-call channel.
//
// Capy's ad models run their own agent loop: they decide to call a tool, the
// device executes it, and the model answers in prose. Nothing in their API
// accepts an OpenAI `tools` array or returns a `tool_calls` message, so an
// agent client that sends tools used to get a text answer and concluded the
// model had no tools.
//
// The bridge is one-way, on the reply side: the model's native tool_use blocks
// (toolName + args, in the assistant payload) are collected during the turn and
// returned as OpenAI tool_calls. The client executes them with its own tools
// and sends the results back as `role: "tool"` messages, which the prompt
// renderer turns into text for the next Capy turn.
//
// Tried and rejected: asking the model to emit a JSON tool call instead of
// using its own tools. All three ad models refuse — they have working tools and
// reason that a JSON object in a reply is "just text" that will not execute.
// Verified with four prompt shapes (plain directive, system message, few-shot
// example, explicit protocol) on deepseek-ads, particle-1 and glm-ads.

// toolDef is one entry of the OpenAI `tools` array.
type toolDef struct {
	Type     string `json:"type"`
	Function struct {
		Name        string          `json:"name"`
		Description string          `json:"description"`
		Parameters  json.RawMessage `json:"parameters"`
	} `json:"function"`
}

// toolCall is one call the model made, in the shape the gateway forwards.
type toolCall struct {
	Name      string
	Arguments json.RawMessage
}

// toolDefs returns the tools the client advertised, or nil when there are none.
//
// tool_choice "none" means the client wants no tool calls this turn, so the
// tools are ignored rather than surfaced.
func (r *chatRequest) toolDefs() []toolDef {
	if !hasTools(r.Tools) {
		return nil
	}
	if strings.TrimSpace(string(r.ToolChoice)) == `"none"` {
		return nil
	}
	var defs []toolDef
	if err := json.Unmarshal(r.Tools, &defs); err != nil {
		return nil
	}
	out := defs[:0]
	for _, d := range defs {
		if strings.TrimSpace(d.Function.Name) == "" {
			continue
		}
		out = append(out, d)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// normalizeArgs makes arguments always a JSON object.
func normalizeArgs(raw json.RawMessage) json.RawMessage {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return json.RawMessage(`{}`)
	}
	if strings.HasPrefix(trimmed, `"`) {
		var s string
		if err := json.Unmarshal(raw, &s); err == nil {
			trimmed = strings.TrimSpace(s)
		}
	}
	var v any
	if err := json.Unmarshal([]byte(trimmed), &v); err == nil {
		if _, isObj := v.(map[string]any); isObj {
			return json.RawMessage(trimmed)
		}
	}
	// Not an object: keep it as a string so the client still sees something.
	b, _ := json.Marshal(trimmed)
	return b
}

// openAIToolCalls renders the collected calls in the OpenAI response shape.
func openAIToolCalls(calls []toolCall) []map[string]any {
	out := make([]map[string]any, 0, len(calls))
	for _, c := range calls {
		args := string(c.Arguments)
		if args == "" {
			args = "{}"
		}
		out = append(out, map[string]any{
			"id":   "call_" + randomID(),
			"type": "function",
			"function": map[string]any{
				"name":      c.Name,
				"arguments": args,
			},
		})
	}
	return out
}

// randomID returns a short unique suffix for tool-call ids.
func randomID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return nowString()
	}
	return hex.EncodeToString(b[:])
}

// toolCallDeltaChunks renders streaming chunks for the collected calls,
// matching the OpenAI stream shape: one chunk per call, then the caller sends
// the finish_reason.
func toolCallDeltaChunks(calls []toolCall) []map[string]any {
	chunks := make([]map[string]any, 0, len(calls))
	for i, c := range calls {
		args := string(c.Arguments)
		if args == "" {
			args = "{}"
		}
		chunks = append(chunks, map[string]any{
			"index": i,
			"id":    "call_" + randomID(),
			"type":  "function",
			"function": map[string]any{
				"name":      c.Name,
				"arguments": args,
			},
		})
	}
	return chunks
}

// assistantCallsText renders an assistant message's tool_calls for the
// transcript, so the model can see what it called earlier in the thread.
func assistantCallsText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var calls []struct {
		ID       string `json:"id"`
		Type     string `json:"type"`
		Function struct {
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		} `json:"function"`
	}
	if err := json.Unmarshal(raw, &calls); err != nil {
		return ""
	}
	var parts []string
	for _, c := range calls {
		if c.Function.Name == "" {
			continue
		}
		args := strings.TrimSpace(c.Function.Arguments)
		if args == "" {
			args = "{}"
		}
		parts = append(parts, fmt.Sprintf("%s(%s)", c.Function.Name, args))
	}
	if len(parts) == 0 {
		return ""
	}
	return "called " + strings.Join(parts, ", ")
}
