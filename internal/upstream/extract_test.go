package upstream

import (
	"encoding/json"
	"strings"
	"testing"
)

// Real assistant payload shape captured from a completed Capy run on
// 2026-12-01. The answer arrives as a tool_use block named message_user, not
// as a type=="text" block.
const assistantWithFinalMessage = `{
  "actor": {"type": "agent", "jamId": ""},
  "origin": {"type": "system"},
  "blocks": [
    {"id": "reasoning-0", "type": "thinking", "text": "scratchpad reasoning here", "presentation": "displayed"},
    {"id": "b1", "type": "tool_use", "toolCallId": "call_1", "toolName": "bash",
     "args": {"command": "ls", "description": "list files"}},
    {"id": "b2", "type": "tool_use", "toolCallId": "call_2", "toolName": "message_user",
     "args": {"state": "final", "text": "客户端界面目前只有英文。"}}
  ],
  "stopReason": "tool_use",
  "model": {"modelId": "deepseek/deepseek-v4.1-flash-ads", "providerModelId": "@cf/x"}
}`

const assistantToolOnly = `{
  "actor": {"type": "agent"},
  "blocks": [
    {"type": "thinking", "text": "hmm"},
    {"type": "tool_use", "toolName": "bash", "args": {"command": "ls"}}
  ],
  "stopReason": "tool_use"
}`

const assistantProgressMessage = `{
  "actor": {"type": "agent"},
  "blocks": [
    {"type": "tool_use", "toolName": "message_user", "args": {"state": "progress", "text": "正在检查…"}}
  ],
  "stopReason": "tool_use"
}`

// GLM ads emits prose directly with stopReason end_turn, then re-delivers the
// same answer through message_user after a notification event. Taking both
// channels would duplicate the answer, so message_user must win.
const glmTextThenMessageUser = `{
  "actor": {"type": "agent"},
  "blocks": [
    {"type": "thinking", "text": "should just answer"},
    {"type": "text", "text": "FIRST-WORDING-OF-ANSWER"},
    {"type": "tool_use", "toolName": "message_user",
     "args": {"state": "final", "text": "SECOND-WORDING-OF-ANSWER"}}
  ],
  "stopReason": "tool_use"
}`

// A turn that ends with end_turn and only a text block (the GLM first turn).
const glmTextOnlyEndTurn = `{
  "actor": {"type": "agent"},
  "blocks": [
    {"type": "thinking", "text": "answering"},
    {"type": "text", "text": "答案正文"}
  ],
  "stopReason": "end_turn"
}`

func TestMessageUserBeatsTextBlock(t *testing.T) {
	txt, ok := ExtractText(json.RawMessage(glmTextThenMessageUser))
	if !ok {
		t.Fatal("expected text")
	}
	if strings.Contains(txt, "FIRST-WORDING") {
		t.Fatalf("text block leaked alongside message_user, risking duplicate answer: %q", txt)
	}
	if !strings.Contains(txt, "SECOND-WORDING") {
		t.Fatalf("message_user text missing: %q", txt)
	}
}

func TestTextBlockUsedWhenNoMessageUser(t *testing.T) {
	txt, ok := ExtractText(json.RawMessage(glmTextOnlyEndTurn))
	if !ok || !strings.Contains(txt, "答案正文") {
		t.Fatalf("text block should be used as fallback: %q ok=%v", txt, ok)
	}
	if strings.Contains(txt, "answering") {
		t.Fatalf("thinking leaked: %q", txt)
	}
	if got := PayloadStopReason(json.RawMessage(glmTextOnlyEndTurn)); got != "end_turn" {
		t.Fatalf("stopReason = %q, want end_turn", got)
	}
}

func TestExtractTextFromMessageUser(t *testing.T) {
	txt, ok := ExtractText(json.RawMessage(assistantWithFinalMessage))
	if !ok {
		t.Fatal("expected text from message_user block")
	}
	if !strings.Contains(txt, "客户端界面目前只有英文") {
		t.Fatalf("answer text missing from extraction: %q", txt)
	}
	// The thinking scratchpad must not leak into the answer.
	if strings.Contains(txt, "scratchpad") {
		t.Fatalf("thinking block leaked into answer: %q", txt)
	}
}

func TestExtractTextSkipsOtherTools(t *testing.T) {
	if _, ok := ExtractText(json.RawMessage(assistantToolOnly)); ok {
		t.Fatal("tool-only turn must not yield user-visible text")
	}
}

func TestIsFinalMessage(t *testing.T) {
	if !IsFinalMessage(json.RawMessage(assistantWithFinalMessage)) {
		t.Fatal("message_user state=final must be detected as final")
	}
	if IsFinalMessage(json.RawMessage(assistantProgressMessage)) {
		t.Fatal("state=progress must not be final")
	}
	if IsFinalMessage(json.RawMessage(assistantToolOnly)) {
		t.Fatal("tool-only turn must not be final")
	}
}

func TestExtractThinking(t *testing.T) {
	if got := ExtractThinking(json.RawMessage(assistantWithFinalMessage)); !strings.Contains(got, "scratchpad") {
		t.Fatalf("thinking not extracted: %q", got)
	}
}

func TestStopReason(t *testing.T) {
	if got := PayloadStopReason(json.RawMessage(assistantWithFinalMessage)); got != "tool_use" {
		t.Fatalf("stopReason = %q, want tool_use", got)
	}
}

func TestProgressMessageStillExtractsText(t *testing.T) {
	txt, ok := ExtractText(json.RawMessage(assistantProgressMessage))
	if !ok || !strings.Contains(txt, "正在检查") {
		t.Fatalf("progress message text not extracted: %q ok=%v", txt, ok)
	}
}
