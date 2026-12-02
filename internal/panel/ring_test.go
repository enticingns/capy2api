package panel

import (
	"fmt"
	"strings"
	"sync"
	"testing"
)

func TestClassifyLine(t *testing.T) {
	cases := []struct{ line, want string }{
		{"chat: jam=jam_01 done via public SSE", ChChat},
		{"chat: rejected disallowed model \"x\"", ChChat},
		{"chat: account user_1 failed; rotating", ChChat},
		{"device tunnel: online as srv-abc (device_1)", ChTunnel},
		{"device tunnel: connecting to wss://…", ChTunnel},
		{"capy2api 0.1.0 listening on :8791", ChSys},
		{"panel: 账号已启用", ChSys},
		{"", ChSys},
	}
	for _, c := range cases {
		if got := classifyLine(c.line); got != c.want {
			t.Errorf("classifyLine(%q) = %q, want %q", c.line, got, c.want)
		}
	}
}

// The log package prefixes lines with date and time; the entry's own TS field
// is authoritative, so the prefix must be stripped or the panel shows it twice.
func TestWriteStripsTimestampPrefix(t *testing.T) {
	r := NewRing(10)
	if _, err := r.Write([]byte("2026/12/02 19:30:00 chat: hello\n")); err != nil {
		t.Fatal(err)
	}
	got := r.Snapshot()
	if len(got) != 1 {
		t.Fatalf("got %d entries, want 1", len(got))
	}
	if got[0].Text != "chat: hello" {
		t.Errorf("Text = %q, want %q", got[0].Text, "chat: hello")
	}
	if got[0].TS.IsZero() {
		t.Error("TS was not set")
	}
	if got[0].Ch != ChChat {
		t.Errorf("Ch = %q, want %q", got[0].Ch, ChChat)
	}
}

func TestRingCapacityAndDropped(t *testing.T) {
	r := NewRing(3)
	for i := 0; i < 10; i++ {
		fmt.Fprintf(r, "chat: line %d\n", i)
	}
	got := r.Snapshot()
	if len(got) != 3 {
		t.Fatalf("ring holds %d, want 3", len(got))
	}
	if !strings.Contains(got[2].Text, "line 9") {
		t.Errorf("newest entry = %q, want line 9", got[2].Text)
	}
	if r.Dropped() != 7 {
		t.Errorf("Dropped = %d, want 7", r.Dropped())
	}
}

func TestSnapshotChannel(t *testing.T) {
	r := NewRing(50)
	fmt.Fprint(r, "chat: a\n")
	fmt.Fprint(r, "device tunnel: b\n")
	fmt.Fprint(r, "startup c\n")

	if got := r.SnapshotChannel(ChChat); len(got) != 1 || got[0].Text != "chat: a" {
		t.Errorf("chat channel = %+v", got)
	}
	if got := r.SnapshotChannel(ChTunnel); len(got) != 1 {
		t.Errorf("tunnel channel = %+v", got)
	}
	if got := r.SnapshotChannel(ChSys); len(got) != 1 || got[0].Text != "startup c" {
		t.Errorf("sys channel = %+v", got)
	}
	if got := r.SnapshotChannel(""); len(got) != 3 {
		t.Errorf("unfiltered = %d entries, want 3", len(got))
	}
}

// log.SetOutput writes from whichever goroutine logs, so the ring has to be
// safe under concurrent writers.
func TestRingConcurrentWrites(t *testing.T) {
	r := NewRing(1000)
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 100; i++ {
				fmt.Fprintf(r, "chat: g%d i%d\n", g, i)
			}
		}(g)
	}
	wg.Wait()
	got := r.Snapshot()
	if len(got) != 800 {
		t.Fatalf("ring holds %d, want 800", len(got))
	}
	if r.Dropped() != 0 {
		t.Errorf("Dropped = %d, want 0", r.Dropped())
	}
}
