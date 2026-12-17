package server

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"
)

func TestRetryableUpstreamSkipsClientErrors(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"upstream 400", errors.New("POST /org/x/jams -> 400: unsupported content type"), false},
		{"invalid tool call", invalidTool("bad arguments"), false},
		{"client canceled", context.Canceled, false},
		{"device offline", errors.New("POST /org/x/jams -> 400: This device is offline"), true},
		{"upstream 503", errors.New("GET /app/threads -> 503: unavailable"), true},
		{"rate limited", errors.New("GET /app/models -> 429: too many requests"), true},
		{"timeout", context.DeadlineExceeded, true},
	}
	for _, c := range cases {
		if got := retryableUpstream(c.err); got != c.want {
			t.Errorf("%s: retryableUpstream(%v) = %v, want %v", c.name, c.err, got, c.want)
		}
	}
}

func TestTraceLatencyMilestones(t *testing.T) {
	_, tr := withTrace(context.Background())
	tr.markFirstFrame()
	time.Sleep(2 * time.Millisecond)
	tr.markFirstToken()
	if tr.firstContent != (time.Time{}) || tr.firstReasoning != (time.Time{}) {
		t.Fatal("markFirstToken must not claim visible content or reasoning")
	}
	time.Sleep(2 * time.Millisecond)
	tr.markFirstReasoning()
	time.Sleep(2 * time.Millisecond)
	tr.markFirstContent()
	if !tr.firstFrame.Before(tr.firstToken) || !tr.firstToken.Before(tr.firstReasoning) || !tr.firstReasoning.Before(tr.firstContent) {
		t.Fatalf("milestone order wrong: frame=%v token=%v reasoning=%v content=%v",
			tr.firstFrame, tr.firstToken, tr.firstReasoning, tr.firstContent)
	}
}

func TestStreamOptionsParsed(t *testing.T) {
	var req chatRequest
	if err := json.Unmarshal([]byte(`{"model":"m","stream":true,"stream_options":{"include_usage":true}}`), &req); err != nil {
		t.Fatal(err)
	}
	if req.StreamOptions == nil || !req.StreamOptions.IncludeUsage {
		t.Fatalf("stream_options not parsed: %+v", req.StreamOptions)
	}
}
