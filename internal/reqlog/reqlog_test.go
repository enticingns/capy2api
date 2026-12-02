package reqlog

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The archive must never be able to block the request path: a full queue drops
// events and counts them. This is the property that keeps a slow disk from
// turning into slow chat responses.
func TestEnqueueDropsInsteadOfBlocking(t *testing.T) {
	dir := t.TempDir()
	r := New(Config{Dir: dir, Enabled: true, QueueSize: 1})
	defer r.Close()

	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 500; i++ {
			r.Begin()
			r.Record(Event{Time: time.Now(), Status: 200, OK: true,
				Outcome: OutcomeSuccess, DurationMs: 1})
		}
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Record blocked; the queue must never apply backpressure")
	}
}

func TestMetricsCountOutcomes(t *testing.T) {
	r := New(Config{})
	r.Begin()
	r.Record(Event{Status: 200, OK: true, Outcome: OutcomeSuccess, DurationMs: 100})
	r.Begin()
	r.Record(Event{Status: 502, OK: false, Outcome: OutcomeStreamError, DurationMs: 300})

	s := r.Snapshot()
	if s.Completed != 2 || s.Succeeded != 1 || s.Failed != 1 {
		t.Fatalf("counters = %+v, want completed 2 succeeded 1 failed 1", s)
	}
	if s.SuccessRate != 0.5 {
		t.Errorf("SuccessRate = %v, want 0.5", s.SuccessRate)
	}
	if s.HTTPSuccessRate != 0.5 {
		t.Errorf("HTTPSuccessRate = %v, want 0.5 (one of two was <400)", s.HTTPSuccessRate)
	}
	if s.AvgDurationMs != 200 {
		t.Errorf("AvgDurationMs = %v, want 200", s.AvgDurationMs)
	}
	if len(s.Recent) != 2 {
		t.Errorf("Recent has %d entries, want 2", len(s.Recent))
	}
}

// A nil archive is a supported state: the panel still gets metrics.
func TestReadArchiveDisabled(t *testing.T) {
	r := New(Config{})
	if _, err := r.ReadArchive(10, Filter{}); err != ErrArchiveDisabled {
		t.Fatalf("err = %v, want ErrArchiveDisabled", err)
	}
}

func TestArchiveRoundTripAndFilter(t *testing.T) {
	dir := t.TempDir()
	r := New(Config{Dir: dir, Enabled: true})
	defer r.Close()
	now := time.Now()
	events := []Event{
		{Time: now.Add(-2 * time.Second), RequestID: "a", Status: 200, OK: true,
			Outcome: OutcomeSuccess, Model: "particle/particle-1", Account: "…aaaaaaaa"},
		{Time: now.Add(-1 * time.Second), RequestID: "b", Status: 502, OK: false,
			Outcome: OutcomeStreamError, Model: "zai/glm-5.3-flash-ads", Account: "…bbbbbbbb"},
	}
	for _, e := range events {
		r.Record(e)
	}
	// Wait for the writer goroutine to flush.
	deadline := time.Now().Add(3 * time.Second)
	var got []Event
	for time.Now().Before(deadline) {
		got, _ = r.ReadArchive(10, Filter{})
		if len(got) == 2 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if len(got) != 2 {
		t.Fatalf("archive returned %d events, want 2", len(got))
	}
	// Newest first.
	if got[0].RequestID != "b" {
		t.Errorf("first event = %q, want b (newest first)", got[0].RequestID)
	}

	filtered, err := r.ReadArchive(10, Filter{Outcome: "stream"})
	if err != nil {
		t.Fatalf("ReadArchive: %v", err)
	}
	if len(filtered) != 1 || filtered[0].RequestID != "b" {
		t.Fatalf("outcome filter returned %+v, want only b", filtered)
	}

	byModel, err := r.ReadArchive(10, Filter{Model: "PARTICLE"})
	if err != nil {
		t.Fatalf("ReadArchive: %v", err)
	}
	if len(byModel) != 1 || byModel[0].RequestID != "a" {
		t.Fatalf("model filter should match case-insensitively, got %+v", byModel)
	}
}

// The archive is on disk in a public-ish location, so it must contain no
// credential-bearing field. This guards the Event shape itself.
func TestArchiveContainsNoSecrets(t *testing.T) {
	dir := t.TempDir()
	r := New(Config{Dir: dir, Enabled: true})
	defer r.Close()
	r.Record(Event{Time: time.Now(), RequestID: "x", Status: 200, OK: true,
		Outcome: OutcomeSuccess, Account: MaskAccount("user_testaccount01")})
	deadline := time.Now().Add(3 * time.Second)
	var raw string
	for time.Now().Before(deadline) {
		paths, _ := filepath.Glob(filepath.Join(dir, "*.jsonl"))
		if len(paths) > 0 {
			b, _ := os.ReadFile(paths[0])
			if len(b) > 0 {
				raw = string(b)
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	if raw == "" {
		t.Fatal("no archive line was written")
	}
	// The full uid must not appear; only its masked tail.
	if strings.Contains(raw, "user_testaccount01") {
		t.Errorf("archive stored the full uid: %s", raw)
	}
	for _, forbidden := range []string{"authorization", "bearer", "capyd_", "sk-capy", "prompt", "content"} {
		if strings.Contains(strings.ToLower(raw), forbidden) {
			t.Errorf("archive contains forbidden field %q: %s", forbidden, raw)
		}
	}
}

func TestMaskAccount(t *testing.T) {
	if got := MaskAccount(""); got != "" {
		t.Errorf("MaskAccount(\"\") = %q, want empty", got)
	}
	uid := "user_testaccount01"
	got := MaskAccount(uid)
	if got == uid {
		t.Fatal("MaskAccount returned the full uid")
	}
	if !strings.HasSuffix(got, uid[len(uid)-8:]) {
		t.Errorf("MaskAccount(%q) = %q, want it to end with the last 8 chars", uid, got)
	}
	if len(got) > 12 {
		t.Errorf("MaskAccount(%q) = %q, too long to be a label", uid, got)
	}
}

// Retention prunes by age; without it the archive grows without bound.
func TestPruneByRetention(t *testing.T) {
	dir := t.TempDir()
	old := filepath.Join(dir, "requests-20200101.jsonl")
	if err := os.WriteFile(old, []byte("{}\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	past := time.Now().AddDate(0, 0, -30)
	if err := os.Chtimes(old, past, past); err != nil {
		t.Fatal(err)
	}
	r := New(Config{Dir: dir, Enabled: true, RetentionDays: 7})
	defer r.Close()
	r.archive.prune()
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatal("old archive file was not pruned")
	}
}
