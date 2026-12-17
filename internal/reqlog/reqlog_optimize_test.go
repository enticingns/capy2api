package reqlog

import (
	"testing"
	"time"
)

func TestSnapshotPerKeyAggregation(t *testing.T) {
	r := New(Config{})
	r.Begin()
	r.Record(Event{Time: time.Now(), KeyName: "alice", OK: true, Status: 200, DurationMs: 100})
	r.Begin()
	r.Record(Event{Time: time.Now(), KeyName: "alice", OK: false, Status: 503, DurationMs: 300})
	r.Begin()
	r.Record(Event{Time: time.Now(), KeyName: "bob", OK: true, Status: 200, DurationMs: 50})

	snap := r.Snapshot()
	a := snap.ByKey["alice"]
	if a.Requests != 2 || a.Succeeded != 1 || a.Failed != 1 || a.SuccessRate != 0.5 || a.AvgDurationMs != 200 {
		t.Fatalf("alice stats = %+v", a)
	}
	b := snap.ByKey["bob"]
	if b.Requests != 1 || b.Succeeded != 1 || b.SuccessRate != 1 || b.AvgDurationMs != 50 {
		t.Fatalf("bob stats = %+v", b)
	}
}

func TestSnapshotTTFTSeparateFromTTFB(t *testing.T) {
	r := New(Config{})
	for _, tc := range []struct{ ttfb, ttft int64 }{{2, 100}, {4, 300}, {6, 500}} {
		r.Begin()
		r.Record(Event{Time: time.Now(), OK: true, Status: 200, TTFBMs: tc.ttfb, TTFTMs: tc.ttft})
	}
	snap := r.Snapshot()
	if snap.TTFTP50Ms != 300 || snap.TTFTP95Ms != 500 || snap.TTFTSamples != 3 {
		t.Fatalf("ttft stats = p50:%v p95:%v samples:%d", snap.TTFTP50Ms, snap.TTFTP95Ms, snap.TTFTSamples)
	}
	if snap.TTFP50Ms != 4 || snap.TTFP95Ms != 6 || snap.TTFBCount != 3 {
		t.Fatalf("ttfb stats = p50:%v p95:%v samples:%d", snap.TTFP50Ms, snap.TTFP95Ms, snap.TTFBCount)
	}
}

func TestSnapshotFirstFrameAndFirstContent(t *testing.T) {
	r := New(Config{})
	events := []Event{
		{FirstFrameMs: 100, FirstReasoningMs: 200, FirstContentMs: 800, TTFTMs: 200},
		{FirstFrameMs: 300, FirstReasoningMs: 400, FirstContentMs: 1200, TTFTMs: 400},
		{FirstFrameMs: 0, FirstReasoningMs: 0, FirstContentMs: 0, TTFTMs: 0},
	}
	for _, e := range events {
		e.Time = time.Now()
		e.OK = true
		e.Status = 200
		r.Begin()
		r.Record(e)
	}
	snap := r.Snapshot()
	if snap.FirstFrameCount != 2 || snap.FirstFrameP50Ms != 100 || snap.FirstFrameP95Ms != 300 {
		t.Fatalf("first frame stats = count:%d p50:%v p95:%v", snap.FirstFrameCount, snap.FirstFrameP50Ms, snap.FirstFrameP95Ms)
	}
	if snap.FirstContentSamples != 2 || snap.FirstContentP50 != 800 || snap.FirstContentP95 != 1200 {
		t.Fatalf("first content stats = count:%d p50:%v p95:%v", snap.FirstContentSamples, snap.FirstContentP50, snap.FirstContentP95)
	}
	if snap.TTFTP50Ms != 200 || snap.TTFTP95Ms != 400 || snap.TTFTSamples != 2 {
		t.Fatalf("ttft stats changed = p50:%v p95:%v samples:%d", snap.TTFTP50Ms, snap.TTFTP95Ms, snap.TTFTSamples)
	}
}
