package devicetunnel

import (
	"strings"
	"testing"
)

func TestRandomDeviceNameShape(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 200; i++ {
		name := RandomDeviceName()
		if !strings.HasPrefix(name, "srv-") {
			t.Fatalf("name %q should start with srv-", name)
		}
		if len(name) != len("srv-")+8 {
			t.Fatalf("name %q should be srv- plus 8 chars, got %d", name, len(name))
		}
		for _, r := range name[len("srv-"):] {
			if !strings.ContainsRune(nameAlphabet, r) {
				t.Fatalf("name %q has unexpected rune %q", name, r)
			}
		}
		seen[name] = true
	}
	// 200 draws from a 36^8 space colliding would mean the RNG is broken.
	if len(seen) < 195 {
		t.Fatalf("expected near-unique names, got %d unique of 200", len(seen))
	}
}

func TestSanitizeName(t *testing.T) {
	cases := []struct{ in, want string }{
		{"my-host", "my-host"},
		{"host_1.example", "host_1.example"},
		{"bad host!", "badhost"},
		{"with/slash", "withslash"},
		{"", ""}, // empty falls through to a random name, checked below
	}
	for _, c := range cases {
		got := SanitizeName(c.in)
		if c.want == "" {
			if !strings.HasPrefix(got, "srv-") {
				t.Errorf("SanitizeName(%q) = %q, want a random srv- name", c.in, got)
			}
			continue
		}
		if got != c.want {
			t.Errorf("SanitizeName(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

// A 60-char ceiling keeps a pathological name from producing a frame Capy
// rejects or a log line nobody can read.
func TestSanitizeNameTruncates(t *testing.T) {
	long := strings.Repeat("a", 200)
	got := SanitizeName(long)
	if len(got) > 60 {
		t.Fatalf("SanitizeName returned %d chars, want <= 60", len(got))
	}
}
