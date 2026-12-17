package realtime

import (
	"encoding/json"
	"strconv"
	"strings"
	"unicode/utf16"
)

// FinalTextTracker turns realtime llm-event deltas into the final answer text.
//
// Two answer channels show up on the realtime socket:
//
//   - Direct text blocks: text-start / text-delta / text-end. Models such as
//     particle/particle-1 stream the answer as plain text before (for some
//     models) re-delivering it through message_user.
//   - message_user tool arguments: {"state":"final","text":"..."}. The tool
//     arguments stream as tool-input-delta fragments, so the text can be
//     decoded as it arrives. Intermediate calls (e.g. state=progress) are
//     ignored; both final and needs_you end the turn.
//
// The tracker returns only the unseen suffix of one logical answer stream, so
// callers never see a chunk twice when a model emits a text block and then
// replays the same text through message_user. Once a terminal message_user is
// seen it becomes the authoritative channel; any prose already emitted is
// reconciled by prefix.
type FinalTextTracker struct {
	calls     map[string]*callState
	chosenID  string
	proseText strings.Builder
	muText    string
	muChosen  bool
	emitted   string
}

type callState struct {
	id        string
	raw       strings.Builder
	state     string
	stateDone bool
	hasFull   bool
	fullText  string
	complete  bool
}

// NewFinalTextTracker returns an empty tracker.
func NewFinalTextTracker() *FinalTextTracker {
	return &FinalTextTracker{calls: map[string]*callState{}}
}

func (t *FinalTextTracker) call(id string) *callState {
	st, ok := t.calls[id]
	if !ok {
		st = &callState{id: id}
		t.calls[id] = st
	}
	return st
}

// Apply consumes one delta and returns newly available final-answer text (if
// any). Callers emit the returned chunk or ignore it.
func (t *FinalTextTracker) Apply(d Delta) string {
	if d.Type != "llm-event" {
		return ""
	}
	ev := d.Event
	switch ev.Type {
	case "text-delta":
		if ev.Text == "" || t.muChosen {
			return ""
		}
		t.proseText.WriteString(ev.Text)
		t.emitted = t.proseText.String()
		return ev.Text
	case "tool-input-start":
		if ev.Name == "message_user" {
			t.call(ev.ID)
		}
	case "tool-input-delta":
		if ev.Name != "message_user" {
			return ""
		}
		st := t.call(ev.ID)
		st.raw.WriteString(ev.Text)
		return t.advanceCall(st)
	case "tool-call":
		if ev.Name != "message_user" {
			return ""
		}
		st := t.call(ev.ID)
		var in struct {
			State string `json:"state"`
			Text  string `json:"text"`
		}
		if err := json.Unmarshal(ev.Input, &in); err == nil {
			st.state = in.State
			st.stateDone = true
			st.fullText = in.Text
			st.hasFull = true
		}
		st.complete = true
		return t.advanceCall(st)
	}
	return ""
}

// advance emits the next unseen suffix of whichever channel is active.
func (t *FinalTextTracker) advance() string {
	candidate := t.proseText.String()
	if t.muChosen {
		candidate = t.muText
	}
	if candidate == "" {
		return ""
	}
	// A source that is still catching up with what was already delivered (or is
	// shorter) has nothing new to emit.
	if len(candidate) <= len(t.emitted) {
		return ""
	}
	if !strings.HasPrefix(candidate, t.emitted) {
		// The other channel diverged from what the client already received;
		// there is no safe way to retract it, so stop emitting from this one.
		return ""
	}
	chunk := candidate[len(t.emitted):]
	t.emitted = candidate
	return chunk
}

func (t *FinalTextTracker) advanceCall(st *callState) string {
	state := st.state
	if !st.stateDone {
		val, closed := fieldStringPrefix(st.raw.String(), "state")
		if !closed {
			return ""
		}
		state = val
		st.state = val
		st.stateDone = true
	}
	if state != "final" && state != "needs_you" {
		return ""
	}
	if t.chosenID == "" {
		t.chosenID = st.id
	}
	if t.chosenID != st.id {
		return ""
	}

	text := st.fullText
	if !st.hasFull {
		val, _ := fieldStringPrefix(st.raw.String(), "text")
		text = val
	}
	if len(text) < len(t.muText) || !strings.HasPrefix(text, t.muText) {
		return ""
	}
	t.muText = text
	t.muChosen = true
	return t.advance()
}

// fieldStringPrefix finds a top-level-ish "key":"value" field in a (possibly
// incomplete) JSON object and decodes as much of the JSON string value as is
// currently present. closed reports whether the closing quote was reached.
func fieldStringPrefix(raw, key string) (val string, closed bool) {
	needle := `"` + key + `"`
	from := 0
	for {
		idx := strings.Index(raw[from:], needle)
		if idx < 0 {
			return "", false
		}
		pos := from + idx + len(needle)
		for pos < len(raw) && (raw[pos] == ' ' || raw[pos] == '\t' || raw[pos] == '\n' || raw[pos] == '\r') {
			pos++
		}
		if pos >= len(raw) || raw[pos] != ':' {
			from += idx + len(needle)
			continue
		}
		pos++
		for pos < len(raw) && (raw[pos] == ' ' || raw[pos] == '\t' || raw[pos] == '\n' || raw[pos] == '\r') {
			pos++
		}
		if pos >= len(raw) {
			return "", false
		}
		if raw[pos] != '"' {
			return "", false
		}
		return decodeJSONStringPrefix(raw, pos)
	}
}

// decodeJSONStringPrefix decodes a JSON string that starts at raw[start] == '"'
// and may be truncated at the end of raw. It returns the decoded prefix and
// whether the closing quote was found.
func decodeJSONStringPrefix(raw string, start int) (string, bool) {
	var b strings.Builder
	for i := start + 1; i < len(raw); {
		ch := raw[i]
		if ch == '"' {
			return b.String(), true
		}
		if ch != '\\' {
			b.WriteByte(ch)
			i++
			continue
		}
		if i+1 >= len(raw) {
			return b.String(), false
		}
		esc := raw[i+1]
		switch esc {
		case '"', '\\', '/':
			b.WriteByte(esc)
			i += 2
		case 'b':
			b.WriteByte('\b')
			i += 2
		case 'f':
			b.WriteByte('\f')
			i += 2
		case 'n':
			b.WriteByte('\n')
			i += 2
		case 'r':
			b.WriteByte('\r')
			i += 2
		case 't':
			b.WriteByte('\t')
			i += 2
		case 'u':
			if i+6 > len(raw) {
				return b.String(), false
			}
			u, err := strconv.ParseUint(raw[i+2:i+6], 16, 16)
			if err != nil {
				return b.String(), false
			}
			r := rune(u)
			i += 6
			if utf16.IsSurrogate(r) {
				if i+6 > len(raw) {
					// Wait for the other half; the caller recomputes the prefix
					// from the growing raw buffer on the next delta.
					return b.String(), false
				}
				if raw[i] == '\\' && raw[i+1] == 'u' {
					u2, err := strconv.ParseUint(raw[i+2:i+6], 16, 16)
					if err != nil {
						return b.String(), false
					}
					r = utf16.DecodeRune(r, rune(u2))
					i += 6
				} else {
					r = '\uFFFD'
				}
			}
			b.WriteRune(r)
		default:
			return b.String(), false
		}
	}
	return b.String(), false
}
