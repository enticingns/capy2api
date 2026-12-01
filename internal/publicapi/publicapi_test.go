package publicapi

import (
	"errors"
	"strings"
	"testing"
)

// collect drains a stream into frames.
func collect(t *testing.T, raw string) []Frame {
	t.Helper()
	var out []Frame
	err := ReadSSE(strings.NewReader(raw), func(f Frame) error {
		out = append(out, f)
		return nil
	})
	if err != nil {
		t.Fatalf("ReadSSE: %v", err)
	}
	return out
}

func TestReadSSEBasicFrames(t *testing.T) {
	raw := "event: assistant\ndata: {\"callId\":\"c1\",\"text\":\"hi\"}\n\n" +
		"event: done\ndata: {}\n\n"
	frames := collect(t, raw)
	if len(frames) != 2 {
		t.Fatalf("got %d frames, want 2", len(frames))
	}
	if frames[0].Event != "assistant" || frames[0].Data != `{"callId":"c1","text":"hi"}` {
		t.Fatalf("frame 0 = %+v", frames[0])
	}
	if frames[1].Event != "done" {
		t.Fatalf("frame 1 = %+v", frames[1])
	}
}

// Capy sends bare "data:" with an empty payload for done-style frames; that
// still has to be delivered or the reader never learns the turn ended.
func TestReadSSEEmptyData(t *testing.T) {
	frames := collect(t, "event: done\ndata:\n\n")
	if len(frames) != 1 || frames[0].Event != "done" {
		t.Fatalf("frames = %+v", frames)
	}
}

func TestReadSSEMultilineData(t *testing.T) {
	frames := collect(t, "event: status\ndata: line1\ndata: line2\n\n")
	if len(frames) != 1 {
		t.Fatalf("got %d frames", len(frames))
	}
	if frames[0].Data != "line1\nline2" {
		t.Fatalf("data = %q", frames[0].Data)
	}
}

func TestReadSSEIgnoresCommentsAndCRLF(t *testing.T) {
	raw := ": keep-alive\r\n\r\nevent: assistant\r\ndata: x\r\n\r\n"
	frames := collect(t, raw)
	if len(frames) != 1 || frames[0].Event != "assistant" || frames[0].Data != "x" {
		t.Fatalf("frames = %+v", frames)
	}
}

// A trailing frame without a blank line still counts: the server may close
// right after the last data line.
func TestReadSSEFlushesTrailingFrame(t *testing.T) {
	frames := collect(t, "event: assistant\ndata: tail")
	if len(frames) != 1 || frames[0].Data != "tail" {
		t.Fatalf("frames = %+v", frames)
	}
}

func TestReadSSEPropagatesCallbackError(t *testing.T) {
	stop := errors.New("stop")
	err := ReadSSE(strings.NewReader("event: a\ndata: 1\n\nevent: b\ndata: 2\n\n"),
		func(Frame) error { return stop })
	if !errors.Is(err, stop) {
		t.Fatalf("err = %v, want the callback error", err)
	}
}

// ---- accumulator ------------------------------------------------------------

// Some models send the whole text so far on every frame. Emitting frame.Text
// verbatim would duplicate every token.
func TestAccumulatorCumulativeFrames(t *testing.T) {
	a := NewAccumulator()
	var got strings.Builder
	for _, text := range []string{"你", "你好", "你好世", "你好世界"} {
		d, err := a.Frame(Frame{Event: "assistant", Data: `{"callId":"c1","text":"` + text + `"}`})
		if err != nil {
			t.Fatal(err)
		}
		got.WriteString(d)
	}
	if got.String() != "你好世界" {
		t.Fatalf("got %q, want %q", got.String(), "你好世界")
	}
	if a.Text() != "你好世界" {
		t.Fatalf("total = %q", a.Text())
	}
}

// Other models send independent chunks, so the same code must concatenate.
func TestAccumulatorDeltaFrames(t *testing.T) {
	a := NewAccumulator()
	var got strings.Builder
	for _, text := range []string{"你", "好", "世", "界"} {
		d, err := a.Frame(Frame{Event: "assistant", Data: `{"callId":"c1","text":"` + text + `"}`})
		if err != nil {
			t.Fatal(err)
		}
		got.WriteString(d)
	}
	if got.String() != "你好世界" {
		t.Fatalf("got %q", got.String())
	}
}

func TestAccumulatorSeparateCallIDs(t *testing.T) {
	a := NewAccumulator()
	_, _ = a.Frame(Frame{Event: "assistant", Data: `{"callId":"c1","text":"abc"}`})
	d, _ := a.Frame(Frame{Event: "assistant", Data: `{"callId":"c2","text":"xyz"}`})
	if d != "xyz" {
		t.Fatalf("second callId emitted %q", d)
	}
}

// The committed transcript is authoritative; text already streamed must not be
// emitted twice.
func TestAccumulatorTranscriptDoesNotDuplicate(t *testing.T) {
	a := NewAccumulator()
	_, _ = a.Frame(Frame{Event: "assistant", Data: `{"callId":"c1","text":"你好"}`})
	d, _ := a.Frame(Frame{Event: "transcript",
		Data: `{"source":"assistant","text":"你好世界"}`})
	if d != "世界" {
		t.Fatalf("transcript delta = %q, want 世界", d)
	}
	if a.Text() != "你好世界" {
		t.Fatalf("total = %q", a.Text())
	}
}

// A transcript with no prior streaming covers models that never send assistant
// frames at all.
func TestAccumulatorTranscriptOnly(t *testing.T) {
	a := NewAccumulator()
	d, _ := a.Frame(Frame{Event: "transcript", Data: `{"source":"assistant","text":"只有正文"}`})
	if d != "只有正文" {
		t.Fatalf("delta = %q", d)
	}
}

func TestAccumulatorIgnoresUserTranscript(t *testing.T) {
	a := NewAccumulator()
	d, _ := a.Frame(Frame{Event: "transcript", Data: `{"source":"user","text":"用户说的话"}`})
	if d != "" {
		t.Fatalf("user transcript leaked into the answer: %q", d)
	}
}

func TestAccumulatorErrorFrame(t *testing.T) {
	a := NewAccumulator()
	_, err := a.Frame(Frame{Event: "error", Data: `{"code":"forbidden","message":"nope"}`})
	if err == nil {
		t.Fatal("expected an error")
	}
	if !strings.Contains(err.Error(), "forbidden") {
		t.Fatalf("err = %v", err)
	}
}

func TestAccumulatorDoneFlag(t *testing.T) {
	a := NewAccumulator()
	if _, err := a.Frame(Frame{Event: "done", Data: "{}"}); err != nil {
		t.Fatal(err)
	}
	if !a.Done() {
		t.Fatal("done frame did not set Done()")
	}
}

func TestAccumulatorUsesFinalText(t *testing.T) {
	a := NewAccumulator()
	_, _ = a.Frame(Frame{Event: "assistant", Data: `{"callId":"c1","text":"partial answer"}`})
	_, _ = a.Frame(Frame{Event: "transcript", Data: `{"source":"assistant","text":"final answer"}`})
	if a.Text() != "final answer" {
		t.Fatalf("Text() = %q, want the committed text", a.Text())
	}
}
