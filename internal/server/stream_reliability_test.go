package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"capy2api/internal/config"
	"capy2api/internal/upstream"
)

func TestPartialStreamNeverSucceeds(t *testing.T) {
	for _, term := range []string{"", "event: error\ndata: {\"message\":\"failed\"}\n\n"} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("event: assistant\ndata: {\"text\":\"partial\"}\n\n" + term))
		}))
		cfg := config.Defaults()
		cfg.API.Base = srv.URL
		s := New(cfg, nil, nil, nil)
		var text string
		_, err := s.streamViaPublic(context.Background(), "test", "jam_test", "", time.Second, func(x string) error { text += x; return nil })
		srv.Close()
		if err == nil || text != "partial" {
			t.Errorf("term=%q: got %q, err=%v", term, text, err)
		}
	}
}
func TestMixedUnicodeStreams(t *testing.T) {
	var out strings.Builder
	e := newEarlyStream(func(s string) error { out.WriteString(s); return nil }, nil)
	e.emitRealtime("你好")
	e.emitAuthoritative("你")
	e.emitAuthoritative("好☃")
	e.emitRealtime("☃end")
	e.emitAuthoritative("end")
	if out.String() != "你好☃end" {
		t.Fatal(out.String())
	}
}
func BenchmarkDualStream(b *testing.B) {
	chunk := strings.Repeat("鲸", 12)
	b.ReportAllocs()
	for n := 0; n < b.N; n++ {
		e := newEarlyStream(func(string) error { return nil }, nil)
		for i := 0; i < 2048; i++ {
			e.emitRealtime(chunk)
			e.emitAuthoritative(chunk)
		}
	}
}
func TestLateCacheCannotRotateReboundJam(t *testing.T) {
	ss := newSessionStore(time.Minute, 4)
	ss.put("agent", &chatSession{jamID: "old"})
	ss.rebind("agent", &chatSession{jamID: "new"})
	if ss.observeJam("agent", "old", 999, 1000, true) || ss.consumeRotate("agent") != "" || ss.get("agent").contextUsed != 0 {
		t.Fatal("stale metrics applied to new jam")
	}
	if !ss.observeJam("agent", "new", 999, 1000, true) || ss.consumeRotate("agent") == "" {
		t.Fatal("lost current observation")
	}
}
func TestFreshParallelSlots(t *testing.T) {
	ss := newSessionStore(time.Minute, 200)
	keys := make(chan string, 128)
	for i := 0; i < cap(keys); i++ {
		go func() { keys <- ss.resolveAuto("same", autoFingerprint{}) }()
	}
	seen := map[string]bool{}
	for i := 0; i < cap(keys); i++ {
		k := <-keys
		if seen[k] {
			t.Fatal("parallel requests merged")
		}
		seen[k] = true
	}
}
func TestPartialResponsesFailure(t *testing.T) {
	w := httptest.NewRecorder()
	rs := newResponsesSink(newSSEStream(w), "local")
	rs.Start("r", 1)
	rs.Content("unfinished")
	rs.Error("upstream_error", "failed")
	rs.Finish("stop")
	body := w.Body.String()
	if !strings.Contains(body, "response.failed") || strings.Contains(body, "response.completed") || strings.Contains(body, "response.output_text.done") {
		t.Fatal(body)
	}
}
func TestUnsupportedContinuation(t *testing.T) {
	_, err := responsesToChat(&responsesRequest{PreviousResponse: "missing", Input: []byte(`"continue"`)})
	if err == nil {
		t.Fatal("silently lost previous response")
	}
}

func TestOversizeInstructionsNeverDropTask(t *testing.T) {
	msgs := []chatMessage{msg("system", strings.Repeat("鲸", 200)), msg("user", "TASK")}
	got, err := checkedTranscript(msgs, "", 610)
	if err == nil || got != "" || retryableUpstream(err) {
		t.Fatalf("got %q error %v", got, err)
	}
	got, err = checkedTranscript(msgs, "", 620)
	if err != nil || !strings.HasSuffix(got, "TASK") {
		t.Fatal(err, got)
	}
}

func TestUsageAcrossTransports(t *testing.T) {
	var u turnUsage
	u.add(nil)
	u.add(&upstream.Usage{InputTokens: 80, CacheReadTokens: 40, CacheWriteTokens: 10, OutputTokens: 20, ReasoningTokens: 5})
	u.add(&upstream.Usage{InputTokens: 5, OutputTokens: 3})
	if u.responses()["total_tokens"] != 108 || u.chat()["completion_tokens"] != 23 || u.anthropic()["input_tokens"] != 35 {
		t.Fatal(u)
	}
	w := httptest.NewRecorder()
	rs := newResponsesSink(newSSEStream(w), "test")
	parallel := false
	rs.req = &chatRequest{usage: u, ParallelToolCalls: &parallel}
	rs.Start("r", 1)
	rs.Finish("stop")
	for _, v := range []string{`"total_tokens":108`, `"cached_tokens":40`, `"reasoning_tokens":5`, `"parallel_tool_calls":false`} {
		if !strings.Contains(w.Body.String(), v) {
			t.Fatal(w.Body.String())
		}
	}
}
func TestRequestEffortIsolation(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct{ model, effort, want string }{{"particle/particle-1", "max", "high"}, {"deepseek/deepseek-v4.1-flash-ads", "xhigh", "max"}, {"zai/glm-5.3-flash-ads", "medium", "high"}, {"unknown", "low", "default"}, {"particle/particle-1", "invalid", "default"}} {
		if got := upstream.TurnMode(upstream.WithEffort(ctx, tc.model, tc.effort), "default"); got != tc.want {
			t.Fatal(tc, got)
		}
	}
	if upstream.TurnMode(ctx, "default") != "default" {
		t.Fatal("effort leaked")
	}
}
