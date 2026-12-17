package publicapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"capy2api/internal/config"
)

func TestStreamThreadWithOptionsSendsCursorAndOmitsUntil(t *testing.T) {
	var gotQuery, gotAfter, gotUntil string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotQuery = r.URL.RawQuery
		gotAfter = r.Header.Get("Last-Event-ID")
		gotUntil = r.URL.Query().Get("until")
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("event: assistant\ndata: {\"callId\":\"c1\",\"text\":\"ok\"}\n\n"))
	}))
	defer srv.Close()

	cfg := config.Defaults()
	cfg.API.Base = srv.URL
	c := New(cfg, "capy_test")
	seen := 0
	err := c.StreamThreadWithOptions(context.Background(), "jam_1", StreamOptions{After: "evt_42"}, func(Frame) error {
		seen++
		return nil
	})
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	if seen != 1 {
		t.Fatalf("frames = %d, want 1", seen)
	}
	if gotUntil != "" {
		t.Fatalf("until sent (%q) although UntilRun was false", gotUntil)
	}
	if gotAfter != "evt_42" || gotQuery == "" {
		t.Fatalf("cursor not sent: query=%q header=%q", gotQuery, gotAfter)
	}
}
