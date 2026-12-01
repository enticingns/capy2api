package upstream

import (
	"strings"
	"testing"
)

func TestNewJamIDFormat(t *testing.T) {
	id := NewJamID()
	if !strings.HasPrefix(id, "jam_") {
		t.Fatalf("missing jam_ prefix: %q", id)
	}
	body := strings.TrimPrefix(id, "jam_")
	if len(body) != 26 {
		t.Fatalf("ULID length = %d, want 26 (%q)", len(body), id)
	}
	for _, r := range body {
		if !strings.ContainsRune(crockford, r) {
			t.Fatalf("invalid Crockford char %q in %q", r, id)
		}
	}
	// A generated id must never look like a placeholder: real ULIDs carry 80
	// bits of randomness, so a long run of one character means the generator
	// degraded to something predictable.
	for i := 0; i+12 <= len(body); i++ {
		if strings.Count(body[i:i+12], body[i:i+1]) == 12 {
			t.Fatalf("id %q contains a low-entropy run", id)
		}
	}
}

func TestNewJamIDUniqueAndOrdered(t *testing.T) {
	var prev string
	for i := 0; i < 1000; i++ {
		id := NewJamID()
		if id == prev {
			t.Fatalf("duplicate id at i=%d: %q", i, id)
		}
		if prev != "" && id <= prev {
			t.Fatalf("ids not increasing: %q then %q", prev, id)
		}
		prev = id
	}
}

func TestULIDSortableByTime(t *testing.T) {
	a := NewULID()
	// ULIDs are lexicographically sortable by construction; same-millisecond
	// increments keep that property.
	b := NewULID()
	if a >= b {
		t.Fatalf("expected %q < %q", a, b)
	}
}
