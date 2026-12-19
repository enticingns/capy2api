package server

import (
	"encoding/json"
	"strings"
	"testing"

	"capy2api/internal/config"
)

func testTools() json.RawMessage {
	return json.RawMessage(`[{"type":"function","function":{"name":"bash","description":"Run a shell command","parameters":{"type":"object","properties":{"command":{"type":"string"}},"required":["command"]}}}]`)
}

// When the client sent tools the model should use its own tools (their calls
// are surfaced back as OpenAI tool_calls). The plain-text directive would
// forbid exactly that, so it is dropped for such a request.
func TestDirectiveForDropsPlainTextWhenToolsPresent(t *testing.T) {
	s := &Server{cfg: &config.Config{}}
	s.cfg.Upstream.PlainTextDirective = true

	withTools := &chatRequest{Tools: testTools()}
	if got := s.directiveFor(withTools, ""); got != "" {
		t.Errorf("tool request got a directive: %q", got)
	}

	plain := &chatRequest{}
	if got := s.directiveFor(plain, ""); !strings.Contains(got, "Do not call tools") {
		t.Errorf("request without tools lost the plain-text guard: %q", got)
	}
}

func TestToolDefsHonoursToolChoiceNone(t *testing.T) {
	req := &chatRequest{Tools: testTools(), ToolChoice: json.RawMessage(`"none"`)}
	if defs := req.toolDefs(); len(defs) != 0 {
		t.Errorf("tool_choice none still advertised %d tools", len(defs))
	}
	req.ToolChoice = json.RawMessage(`"auto"`)
	if defs := req.toolDefs(); len(defs) != 1 {
		t.Errorf("tool_choice auto advertised %d tools, want 1", len(defs))
	}
}

// A tool result is the newest turn in a reused thread; reading only the last
// user message would resend the original question instead of the result.
func TestTrailingTurnReturnsToolResult(t *testing.T) {
	msgs := []chatMessage{
		msg("system", "SYS"),
		msg("user", "list the files"),
		{Role: "assistant", ToolCalls: json.RawMessage(`[{"id":"call_1","type":"function","function":{"name":"bash","arguments":"{\"command\":\"ls\"}"}}]`)},
		{Role: "tool", Name: "bash", ToolCallID: "call_1", Content: json.RawMessage(`"a.txt\nb.txt"`)},
	}
	got := trailingTurn(msgs)
	if !strings.Contains(got, "a.txt") {
		t.Errorf("trailingTurn dropped the tool result: %q", got)
	}
	if strings.Contains(got, "list the files") {
		t.Errorf("trailingTurn resent the earlier user message: %q", got)
	}
}

func TestTranscriptRendersToolTraffic(t *testing.T) {
	msgs := []chatMessage{
		msg("user", "list the files"),
		{Role: "assistant", ToolCalls: json.RawMessage(`[{"id":"call_1","type":"function","function":{"name":"bash","arguments":"{\"command\":\"ls\"}"}}]`)},
		{Role: "tool", Name: "bash", Content: json.RawMessage(`"a.txt"`)},
	}
	got := transcriptFor(msgs, "")
	for _, want := range []string{"called bash", "Tool result (bash): a.txt"} {
		if !strings.Contains(got, want) {
			t.Errorf("transcript missing %q: %q", want, got)
		}
	}
}

func TestOpenAIToolCallsShape(t *testing.T) {
	calls := []toolCall{{Name: "bash", Arguments: json.RawMessage(`{"command":"ls"}`)}}
	out := openAIToolCalls(calls)
	if len(out) != 1 {
		t.Fatalf("got %d calls", len(out))
	}
	c := out[0]
	if c["type"] != "function" {
		t.Errorf("type = %v", c["type"])
	}
	if id, _ := c["id"].(string); !strings.HasPrefix(id, "call_") {
		t.Errorf("id = %v", c["id"])
	}
	fn, _ := c["function"].(map[string]any)
	if fn["name"] != "bash" {
		t.Errorf("function.name = %v", fn["name"])
	}
	if fn["arguments"] != `{"command":"ls"}` {
		t.Errorf("function.arguments = %v", fn["arguments"])
	}
}

// Arguments must come back as a JSON object, never as an escaped string.
func TestNormalizeArgs(t *testing.T) {
	if got := string(normalizeArgs(json.RawMessage(`"{\"command\":\"ls\"}"`))); got != `{"command":"ls"}` {
		t.Errorf("escaped-string arguments = %s, want an object", got)
	}
	if got := string(normalizeArgs(nil)); got != `{}` {
		t.Errorf("nil arguments = %s, want {}", got)
	}
}
