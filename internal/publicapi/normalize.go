package publicapi

import (
	"encoding/json"
	"fmt"
	"strings"
)

// Accumulator turns the SSE frame sequence into a single answer.
//
// Two frame kinds carry the answer and they do not agree on what "text" means:
//
//   - assistant frames stream live text per callId. Depending on the model the
//     value is either the whole text so far or just the next piece, so the
//     accumulator treats a value that extends the previous one as cumulative
//     and anything else as a delta. Getting this wrong duplicates every token
//     or drops all of them.
//   - transcript frames carry committed messages, which are authoritative once
//     the turn settles.
//
// done and until=run both end the stream; whichever arrives first wins.
type Accumulator struct {
	perCall map[string]string
	live    string
	final   string
	done    bool
	err     error
}

// NewAccumulator builds an empty accumulator.
func NewAccumulator() *Accumulator {
	return &Accumulator{perCall: map[string]string{}}
}

// Frame consumes one SSE frame and returns any newly available text.
func (a *Accumulator) Frame(f Frame) (delta string, err error) {
	switch f.Event {
	case "assistant":
		var p struct {
			CallID string `json:"callId"`
			Text   string `json:"text"`
		}
		if json.Unmarshal([]byte(f.Data), &p) != nil || p.Text == "" {
			return "", nil
		}
		key := p.CallID
		prev := a.perCall[key]
		switch {
		case strings.HasPrefix(p.Text, prev):
			// Cumulative snapshot: emit only what grew.
			a.perCall[key] = p.Text
			delta = p.Text[len(prev):]
		default:
			// Independent chunk: append it.
			next := prev + p.Text
			a.perCall[key] = next
			delta = p.Text
		}
		a.live += delta
		return delta, nil

	case "transcript":
		var m struct {
			Source string `json:"source"`
			Text   string `json:"text"`
		}
		if json.Unmarshal([]byte(f.Data), &m) != nil {
			return "", nil
		}
		if m.Source != "assistant" || m.Text == "" {
			return "", nil
		}
		// The committed text wins. Emit only the part not yet streamed.
		grew := strings.HasPrefix(m.Text, a.live)
		a.final = m.Text
		if grew && len(m.Text) > len(a.live) {
			delta = m.Text[len(a.live):]
			a.live = m.Text
			return delta, nil
		}
		if !grew && a.live == "" {
			a.live = m.Text
			return m.Text, nil
		}
		return "", nil

	case "error":
		var e struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		}
		_ = json.Unmarshal([]byte(f.Data), &e)
		msg := e.Message
		if msg == "" {
			msg = "upstream stream error"
		}
		if e.Code != "" {
			msg = e.Code + ": " + msg
		}
		a.err = fmt.Errorf("%s", msg)
		return "", a.err

	case "done":
		a.done = true
		return "", nil
	}
	return "", nil
}

// Text is the answer so far, preferring committed text.
func (a *Accumulator) Text() string {
	if a.final != "" {
		return a.final
	}
	return a.live
}

// Done reports whether the stream signalled completion.
func (a *Accumulator) Done() bool { return a.done }

// Err returns any stream-level error.
func (a *Accumulator) Err() error { return a.err }
