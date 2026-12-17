package server

import (
	"encoding/json"
	"strings"
	"testing"
)

func msg(role, content string) chatMessage {
	b, _ := json.Marshal(content)
	return chatMessage{Role: role, Content: b}
}

// The system prompt used to be dropped, so an agent client's instructions never
// reached the model. That is the difference between a model that ignores its
// rules and one that never received them.
func TestSystemTextCollected(t *testing.T) {
	msgs := []chatMessage{
		msg("system", "You are a coding agent."),
		msg("user", "hi"),
		msg("developer", "Prefer short answers."),
	}
	got := systemText(msgs)
	for _, want := range []string{"You are a coding agent.", "Prefer short answers."} {
		if !strings.Contains(got, want) {
			t.Errorf("systemText missing %q; got %q", want, got)
		}
	}
	if strings.Contains(got, "hi") {
		t.Errorf("systemText leaked a user message: %q", got)
	}
}

func TestSystemTextEmpty(t *testing.T) {
	if got := systemText([]chatMessage{msg("user", "hi")}); got != "" {
		t.Errorf("systemText = %q, want empty", got)
	}
}

// A fresh thread has no memory, so the history has to travel with it.
func TestTranscriptForIncludesHistory(t *testing.T) {
	msgs := []chatMessage{
		msg("system", "SYS"),
		msg("user", "first question"),
		msg("assistant", "first answer"),
		msg("user", "second question"),
	}
	got := transcriptFor(msgs, "")
	for _, want := range []string{"System: SYS", "User: first question", "Assistant: first answer", "User: second question"} {
		if !strings.Contains(got, want) {
			t.Errorf("transcriptFor missing %q; got %q", want, got)
		}
	}
}

// A reused thread already has history, system prompt, and directive. Sending
// only the newest user message avoids duplicating large agent instructions
// every turn.
func TestLatestTurnExcludesHistory(t *testing.T) {
	msgs := []chatMessage{
		msg("system", "SYS"),
		msg("user", "first question"),
		msg("assistant", "first answer"),
		msg("user", "second question"),
	}
	got := latestTurn(msgs)
	if !strings.Contains(got, "second question") {
		t.Errorf("latestTurn lost the newest user message: %q", got)
	}
	for _, unwanted := range []string{"SYS", "first question", "first answer"} {
		if strings.Contains(got, unwanted) {
			t.Errorf("latestTurn resent earlier context (%q): %q", unwanted, got)
		}
	}
}

func TestDirectivePrependedOnFreshTranscript(t *testing.T) {
	msgs := []chatMessage{msg("user", "hello")}
	withDirective := transcriptFor(msgs, plainTextInstruction)
	if !strings.HasPrefix(withDirective, plainTextInstruction) {
		t.Errorf("directive was not prepended: %q", withDirective)
	}
	without := transcriptFor(msgs, "")
	if strings.Contains(without, "Do not call tools") {
		t.Errorf("directive appeared when disabled: %q", without)
	}
}

// An over-long prompt must keep its tail: the newest turn is what matters.
func TestClampPromptKeepsTail(t *testing.T) {
	head := strings.Repeat("A", maxPromptChars)
	tail := "THE ACTUAL QUESTION"
	got := clampPrompt(head + tail)
	if len(got) > maxPromptChars+len("…(earlier context truncated)\n\n") {
		t.Errorf("clampPrompt returned %d bytes, over the cap", len(got))
	}
	if !strings.HasSuffix(got, tail) {
		t.Error("clampPrompt dropped the tail, which is the part that matters")
	}
	if !strings.HasPrefix(got, "…") {
		t.Error("clampPrompt did not mark the truncation")
	}
}

func TestClampPromptShortUntouched(t *testing.T) {
	s := "short prompt"
	if got := clampPrompt(s); got != s {
		t.Errorf("clampPrompt(%q) = %q, want unchanged", s, got)
	}
}

// Multi-byte text must not be cut mid-rune, which would produce invalid UTF-8
// in the prompt.
func TestClampPromptDoesNotSplitRunes(t *testing.T) {
	s := strings.Repeat("中", maxPromptChars)
	got := clampPrompt(s)
	for _, r := range got {
		if r == '\uFFFD' {
			t.Fatal("clampPrompt produced a replacement rune")
		}
	}
	if !strings.HasSuffix(got, "中") {
		t.Error("clampPrompt should end on a whole rune")
	}
}

// textContent has to accept both the string and the parts-array shapes, because
// agent clients use the array form.
func TestTextContentShapes(t *testing.T) {
	if got := textContent(json.RawMessage(`"plain"`)); got != "plain" {
		t.Errorf("string shape = %q", got)
	}
	parts := json.RawMessage(`[{"type":"text","text":"a"},{"type":"text","text":"b"}]`)
	if got := textContent(parts); got != "ab" {
		t.Errorf("parts shape = %q, want ab", got)
	}
}

// Tools are detected only to be reported; the gateway cannot proxy them.
func TestHasTools(t *testing.T) {
	cases := []struct {
		raw  string
		want bool
	}{
		{"", false},
		{"null", false},
		{"[]", false},
		{`[{"type":"function","function":{"name":"bash"}}]`, true},
	}
	for _, c := range cases {
		if got := hasTools(json.RawMessage(c.raw)); got != c.want {
			t.Errorf("hasTools(%s) = %v, want %v", c.raw, got, c.want)
		}
	}
}
