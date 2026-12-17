package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"capy2api/internal/config"
	"capy2api/internal/store"
	"capy2api/internal/upstream"
)

func TestTakePrewarmExpiresOldEntries(t *testing.T) {
	cfg := config.Defaults()
	cfg.Upstream.PrewarmJams = 1
	s := &Server{
		cfg:        cfg,
		pwJams:     map[string][]prewarmJam{},
		pwCreating: map[string]bool{},
		pwSeen:     map[string]bool{},
	}
	acc := &store.Account{UID: "u1"}
	key := prewarmKey(acc, "org1", "m1")
	now := time.Now()
	s.pwJams[key] = []prewarmJam{
		{ID: "stale", Cursor: "c1", CreatedAt: now.Add(-time.Hour)},
		{ID: "fresh", Cursor: "c2", CreatedAt: now},
	}
	got := s.takePrewarm(acc, "org1", "m1")
	if got == nil || got.ID != "fresh" {
		t.Fatalf("take = %+v, want fresh", got)
	}
	if got := s.takePrewarm(acc, "org1", "m1"); got != nil {
		t.Fatalf("second take = %+v, want nil", got)
	}
	if n := s.prewarmReadyCount(); n != 0 {
		t.Fatalf("ready count = %d", n)
	}
}

func TestTakePrewarmDisabled(t *testing.T) {
	cfg := config.Defaults()
	cfg.Upstream.PrewarmJams = 0
	s := &Server{cfg: cfg, pwJams: map[string][]prewarmJam{}, pwCreating: map[string]bool{}}
	acc := &store.Account{UID: "u1"}
	s.pwJams[prewarmKey(acc, "org", "m")] = []prewarmJam{{ID: "j", CreatedAt: time.Now()}}
	if got := s.takePrewarm(acc, "org", "m"); got != nil {
		t.Fatalf("take with prewarm disabled = %+v", got)
	}
}

func TestPrewarmReadyCursorRequiresFinalAssistantTurn(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/app/orgs/org/jams/jam/events" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"items": []map[string]any{
			{"id": "e1", "kind": "user", "payload": map[string]any{"text": ""}},
		}})
	}))
	defer srv.Close()
	cfg := config.Defaults()
	cfg.API.Base = srv.URL
	cfg.API.Prefix = "/app"
	s := &Server{cfg: cfg, client: upstream.NewClient(cfg)}
	if cursor, done := s.prewarmReadyCursor(context.Background(), "jwt", "org", "jam"); done || cursor != "e1" {
		t.Fatalf("user-only cursor=%q done=%v, want e1/false", cursor, done)
	}

	finalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"items": []map[string]any{
			{"id": "e1", "kind": "user"},
			{"id": "e2", "kind": "assistant", "payload": map[string]any{
				"actor": map[string]any{"type": "agent"},
				"blocks": []map[string]any{{"type": "tool_use", "toolName": "message_user",
					"args": map[string]any{"state": "final", "text": "ready"}}},
			}},
		}})
	}))
	defer finalSrv.Close()
	cfg.API.Base = finalSrv.URL
	s.client = upstream.NewClient(cfg)
	if cursor, done := s.prewarmReadyCursor(context.Background(), "jwt", "org", "jam"); !done || cursor != "e2" {
		t.Fatalf("final cursor=%q done=%v, want e2/true", cursor, done)
	}
}

type flushCounter struct {
	header http.Header
	writes int
	burst  string
}

func (f *flushCounter) Header() http.Header { return f.header }
func (f *flushCounter) WriteHeader(int)     {}
func (f *flushCounter) Write(b []byte) (int, error) {
	f.writes++
	f.burst = string(b)
	return len(b), nil
}
func (f *flushCounter) Flush() {}

func TestSSEStreamWritesSingleFrame(t *testing.T) {
	fw := &flushCounter{header: http.Header{}}
	if fw.header == nil {
		fw.header = http.Header{}
	}
	st := newSSEStream(fw)
	st.send("delta", map[string]string{"x": "y"})
	if fw.writes != 1 {
		t.Fatalf("Write calls = %d, want 1", fw.writes)
	}
	if !strings.HasPrefix(fw.burst, "event: delta\ndata: ") || !strings.HasSuffix(fw.burst, "\n\n") {
		t.Fatalf("frame = %q", fw.burst)
	}
	st.sendRaw("[DONE]")
	if fw.writes != 2 || fw.burst != "data: [DONE]\n\n" {
		t.Fatalf("raw writes=%d burst=%q", fw.writes, fw.burst)
	}
}

func TestSSEStreamHTTPWriterCompatible(t *testing.T) {
	rec := httptest.NewRecorder()
	st := newSSEStream(rec)
	st.begin()
	st.send("", map[string]int{"a": 1})
	if ct := rec.Header().Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("content-type = %q", ct)
	}
	if got := rec.Body.String(); !strings.Contains(got, "data: {\"a\":1}\n\n") {
		t.Fatalf("body = %q", got)
	}
}
