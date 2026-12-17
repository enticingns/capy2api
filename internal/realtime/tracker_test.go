package realtime

import (
	"encoding/json"
	"testing"
)

func deltaEvent(typ, id, name, text string) Delta {
	var d Delta
	d.Type = "llm-event"
	d.Event.Type = typ
	d.Event.ID = id
	d.Event.Name = name
	d.Event.Text = text
	return d
}

func TestFinalTextTrackerStreamsIncrementalJSON(t *testing.T) {
	tr := NewFinalTextTracker()
	fragments := []string{
		`{"state":"fin`, `al","text":"阳`,
		`光\u91`, `cc\u5e76\u5e26\u6765`, `温暖，他说：\"好\"\n`,
		`结束"}`,
	}
	var got string
	for _, f := range fragments {
		got += tr.Apply(deltaEvent("tool-input-delta", "call_1", "message_user", f))
	}
	if want := "阳光里并带来温暖，他说：\"好\"\n结束"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}

	// The completed tool-call must not duplicate what deltas already emitted.
	var d Delta
	d.Type = "llm-event"
	d.Event.Type = "tool-call"
	d.Event.ID = "call_1"
	d.Event.Name = "message_user"
	raw, _ := json.Marshal(map[string]string{"state": "final", "text": got})
	d.Event.Input = raw
	if extra := tr.Apply(d); extra != "" {
		t.Fatalf("duplicate chunk on tool-call: %q", extra)
	}
}

func TestFinalTextTrackerIgnoresProgressAndOtherTools(t *testing.T) {
	tr := NewFinalTextTracker()
	if got := tr.Apply(deltaEvent("tool-input-delta", "c1", "message_user", `{"state":"progress","text":"思考中"}`)); got != "" {
		t.Fatalf("progress emitted %q", got)
	}
	if got := tr.Apply(deltaEvent("tool-input-delta", "c2", "bash", `{"state":"final","text":"rm"}`)); got != "" {
		t.Fatalf("other tool emitted %q", got)
	}
	got := tr.Apply(deltaEvent("tool-input-delta", "c3", "message_user", `{"state":"final","text":"答案"}`))
	if got != "答案" {
		t.Fatalf("final got %q", got)
	}
}

func TestFinalTextTrackerToolCallOnly(t *testing.T) {
	tr := NewFinalTextTracker()
	var d Delta
	d.Type = "llm-event"
	d.Event.Type = "tool-call"
	d.Event.ID = "c9"
	d.Event.Name = "message_user"
	raw, _ := json.Marshal(map[string]string{"state": "final", "text": "完整答案"})
	d.Event.Input = raw
	if got := tr.Apply(d); got != "完整答案" {
		t.Fatalf("got %q", got)
	}
	if extra := tr.Apply(d); extra != "" {
		t.Fatalf("replayed tool-call emitted %q", extra)
	}
}

func TestFinalTextTrackerStreamsTextBlocks(t *testing.T) {
	tr := NewFinalTextTracker()
	var got string
	for _, d := range []Delta{
		deltaEvent("step-start", "", "", ""),
		deltaEvent("text-start", "text-0", "", ""),
		deltaEvent("text-delta", "", "", "阳"),
		deltaEvent("text-delta", "", "", "光"),
		deltaEvent("text-end", "text-0", "", ""),
		deltaEvent("finish", "", "", ""),
	} {
		got += tr.Apply(d)
	}
	if want := "阳光"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestFinalTextTrackerDedupesTextThenMessageUser(t *testing.T) {
	tr := NewFinalTextTracker()
	var got string
	got += tr.Apply(deltaEvent("text-delta", "", "", "你好"))
	got += tr.Apply(deltaEvent("text-delta", "", "", "世界"))
	// A following message_user replays the same answer and then extends it.
	got += tr.Apply(deltaEvent("tool-input-delta", "call_1", "message_user", `{"state":"final","text":"你好`))
	if got != "你好世界" {
		t.Fatalf("message_user replay duplicated text: %q", got)
	}
	got += tr.Apply(deltaEvent("tool-input-delta", "call_1", "message_user", `世界！`))
	if got != "你好世界！" {
		t.Fatalf("message_user extension got %q", got)
	}
	var full Delta
	full.Type = "llm-event"
	full.Event.Type = "tool-call"
	full.Event.ID = "call_1"
	full.Event.Name = "message_user"
	full.Event.Input = json.RawMessage(`{"state":"final","text":"你好世界！"}`)
	if extra := tr.Apply(full); extra != "" {
		t.Fatalf("tool-call duplicated text: %q", extra)
	}
}

func TestFinalTextTrackerIgnoresLateTextAfterTerminalMessageUser(t *testing.T) {
	tr := NewFinalTextTracker()
	got := tr.Apply(deltaEvent("tool-input-delta", "c1", "message_user", `{"state":"final","text":"正式答案"}`))
	if got != "正式答案" {
		t.Fatalf("got %q", got)
	}
	if extra := tr.Apply(deltaEvent("text-delta", "", "", "正式答案")); extra != "" {
		t.Fatalf("late text block emitted %q", extra)
	}
}

func TestFinalTextTrackerAcceptsNeedsYou(t *testing.T) {
	tr := NewFinalTextTracker()
	got := tr.Apply(deltaEvent("tool-input-delta", "c2", "message_user", `{"state":"needs_you","text":"请确认"}`))
	if got != "请确认" {
		t.Fatalf("got %q, want %q", got, "请确认")
	}
}
