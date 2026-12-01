package config

import (
	"encoding/json"
	"testing"
	"time"
)

// Config files are hand-edited, so durations must round-trip as readable
// strings. The original bug: plain time.Duration marshals to an integer
// nanosecond count and rejects "300s" outright, so a config written the way a
// human would write it failed to load with:
//
//	json: cannot unmarshal string into Go struct field .server.read_timeout
//	of type time.Duration
func TestDurationParsesStringForm(t *testing.T) {
	cases := map[string]time.Duration{
		`"300s"`:   300 * time.Second,
		`"30m"`:    30 * time.Minute,
		`"1500ms"`: 1500 * time.Millisecond,
		`"10m"`:    10 * time.Minute,
		`"0s"`:     0,
		`""`:       0,
		`null`:     0,
	}
	for in, want := range cases {
		var d Duration
		if err := json.Unmarshal([]byte(in), &d); err != nil {
			t.Fatalf("unmarshal %s: %v", in, err)
		}
		if d.Std() != want {
			t.Fatalf("%s decoded to %v, want %v", in, d.Std(), want)
		}
	}
}

func TestDurationAcceptsNanoseconds(t *testing.T) {
	var d Duration
	if err := json.Unmarshal([]byte("300000000000"), &d); err != nil {
		t.Fatalf("numeric form rejected: %v", err)
	}
	if d.Std() != 300*time.Second {
		t.Fatalf("got %v, want 300s", d.Std())
	}
}

func TestDurationRoundTripsAsString(t *testing.T) {
	d := Duration(90 * time.Second)
	b, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != `"1m30s"` {
		t.Fatalf("marshalled to %s, want \"1m30s\"", string(b))
	}
	var back Duration
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatal(err)
	}
	if back.Std() != 90*time.Second {
		t.Fatalf("round trip lost precision: %v", back.Std())
	}
}

func TestDurationRejectsGarbage(t *testing.T) {
	var d Duration
	if err := json.Unmarshal([]byte(`"not-a-duration"`), &d); err == nil {
		t.Fatal("expected an error for an invalid duration string")
	}
}

// A full config as a human would write it must load.
func TestLoadShapedConfig(t *testing.T) {
	raw := `{
	  "listen": ":8791",
	  "server": {"read_timeout": "300s"},
	  "pool": {"sticky_ttl": "30m"},
	  "upstream": {
	    "timeout": "300s",
	    "header_timeout": "30s",
	    "poll_interval": "1200ms",
	    "turn_timeout": "10m"
	  },
	  "models": {"ads_only": true}
	}`
	c := Defaults()
	if err := json.Unmarshal([]byte(raw), c); err != nil {
		t.Fatalf("human-shaped config rejected: %v", err)
	}
	if c.Server.ReadTimeout.Std() != 300*time.Second {
		t.Fatalf("read_timeout = %v", c.Server.ReadTimeout.Std())
	}
	if c.Upstream.PollInterval.Std() != 1200*time.Millisecond {
		t.Fatalf("poll_interval = %v", c.Upstream.PollInterval.Std())
	}
	if c.Upstream.TurnTimeout.Std() != 10*time.Minute {
		t.Fatalf("turn_timeout = %v", c.Upstream.TurnTimeout.Std())
	}
	if !c.Models.AdsOnly {
		t.Fatal("ads_only should be true")
	}
}
