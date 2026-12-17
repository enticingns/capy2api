package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"capy2api/internal/config"
)

func TestStreamViaPublicHonorsCursorAndStopsOnCommittedAnswer(t *testing.T) {
	var gotAfter, gotUntil string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAfter = r.URL.Query().Get("after")
		gotUntil = r.URL.Query().Get("until")
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(
			"event: status\ndata: {\"status\":\"working\"}\n\n" +
				"event: transcript\nid: 01AAA\ndata: {\"source\":\"assistant\",\"text\":\"OLD\"}\n\n" +
				"event: assistant\ndata: {\"callId\":\"c1\",\"text\":\"NEW\"}\n\n" +
				"event: transcript\nid: 01BBB\ndata: {\"source\":\"user\",\"text\":\"q\"}\n\n" +
				"event: transcript\nid: 01CCC\ndata: {\"source\":\"assistant\",\"text\":\"NEW\"}\n\n" +
				"event: status\ndata: {\"status\":\"idle\"}\n\n"))
	}))
	defer srv.Close()

	cfg := config.Defaults()
	cfg.API.Base = srv.URL
	s := New(cfg, nil, nil, nil)
	var out strings.Builder
	last, err := s.streamViaPublic(context.Background(), "capy_test", "jam_1", "01AAA", 5*time.Second, func(text string) error {
		out.WriteString(text)
		return nil
	})
	if err != nil {
		t.Fatalf("streamViaPublic: %v", err)
	}
	if got := out.String(); got != "NEW" {
		t.Fatalf("emitted %q, want NEW (old transcript must be skipped, live+committed must not duplicate)", got)
	}
	if last != "01CCC" {
		t.Fatalf("cursor = %q, want 01CCC", last)
	}
	if gotAfter != "01AAA" || gotUntil != "" {
		t.Fatalf("request query after=%q until=%q", gotAfter, gotUntil)
	}
}
