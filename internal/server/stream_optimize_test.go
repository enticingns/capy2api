package server

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"capy2api/internal/config"
)

func TestStreamViaPublicHeartbeatDoesNotDefeatStallWatchdog(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		ticker := time.NewTicker(10 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-r.Context().Done():
				return
			case <-ticker.C:
				_, _ = w.Write([]byte("event: heartbeat\ndata: {}\n\n"))
				if flusher != nil {
					flusher.Flush()
				}
			}
		}
	}))
	defer srv.Close()

	cfg := config.Defaults()
	cfg.API.Base = srv.URL
	s := New(cfg, nil, nil, nil)
	start := time.Now()
	_, err := s.streamViaPublic(context.Background(), "capy_test", "jam_heartbeat", "", 90*time.Millisecond, func(string) error {
		return nil
	})
	if err == nil {
		t.Fatal("expected stall error while only heartbeats arrive")
	}
	if !errors.Is(err, errNoProgress) {
		t.Fatalf("err = %v, want errNoProgress", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("watchdog took too long: %s", elapsed)
	}
}

func TestStreamViaPublicIgnoresCommentKeepalive(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(
			": keepalive\n\n" +
				"event: assistant\ndata: {\"callId\":\"c1\",\"text\":\"OK\"}\n\n" +
				"event: done\ndata: {}\n\n"))
	}))
	defer srv.Close()

	cfg := config.Defaults()
	cfg.API.Base = srv.URL
	s := New(cfg, nil, nil, nil)
	var got string
	_, err := s.streamViaPublic(context.Background(), "capy_test", "jam_comment", "", 2*time.Second, func(text string) error {
		got += text
		return nil
	})
	if err != nil {
		t.Fatalf("streamViaPublic: %v", err)
	}
	if got != "OK" {
		t.Fatalf("got %q, want OK", got)
	}
}

func TestSSEHeartbeatEmitsCommentsOnlyWhenIdle(t *testing.T) {
	rec := httptest.NewRecorder()
	var mu sync.Mutex
	var last atomic.Int64
	last.Store(time.Now().UnixNano())
	stop := startSSEHeartbeat(rec, rec, &mu, &last, 20*time.Millisecond)
	time.Sleep(70 * time.Millisecond)
	stop()
	body := rec.Body.String()
	if !strings.Contains(body, ": keepalive\n\n") {
		t.Fatalf("expected keepalive comment, got %q", body)
	}
	if strings.Contains(body, "data:") {
		t.Fatalf("heartbeat must not emit data frames: %q", body)
	}

	// A fresh data timestamp suppresses the heartbeat.
	rec2 := httptest.NewRecorder()
	last.Store(time.Now().UnixNano())
	stop2 := startSSEHeartbeat(rec2, rec2, &mu, &last, 50*time.Millisecond)
	stop2()
	if rec2.Body.String() != "" {
		t.Fatalf("heartbeat fired before idle interval: %q", rec2.Body.String())
	}
}

func TestReasoningFallbackAllowed(t *testing.T) {
	cfg := config.Defaults()
	s := New(cfg, nil, nil, nil)
	req := &chatRequest{Model: "m"}
	if !s.reasoningFallbackAllowed(req) {
		t.Fatal("reasoning fallback should be allowed for a plain request")
	}
	req.ToolChoice = []byte(`"required"`)
	if s.reasoningFallbackAllowed(req) {
		t.Fatal("reasoning fallback must not satisfy a forced tool call")
	}
	req.ToolChoice = []byte(`"auto"`)
	req.Tools = []byte(`[{"type":"function","function":{"name":"get_weather","parameters":{"type":"object"}}}]`)
	if !s.reasoningFallbackAllowed(req) {
		t.Fatal("reasoning fallback should be allowed for tool auto")
	}
	req.ToolChoice = []byte(`{"type":"function","function":{"name":"get_weather"}}`)
	if s.reasoningFallbackAllowed(req) {
		t.Fatal("reasoning fallback must not satisfy a named tool call")
	}
	cfg.Server.ReasoningAsContent = false
	req.ToolChoice = []byte(`"auto"`)
	if s.reasoningFallbackAllowed(req) {
		t.Fatal("disabled reasoning fallback was allowed")
	}
}
