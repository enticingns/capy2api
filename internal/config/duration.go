package config

import (
	"bytes"
	"encoding/json"
	"fmt"
	"time"
)

// Duration is a time.Duration that reads and writes JSON as a human-readable
// string such as "300s" or "1500ms".
//
// The standard library marshals time.Duration as an integer nanosecond count,
// which makes hand-written config files painful: a literal "300s" fails to
// parse and a bare 300000000000 is unreadable. This type accepts either form on
// input and always writes the string form, so config.json stays editable.
type Duration time.Duration

// Std returns the underlying time.Duration.
func (d Duration) Std() time.Duration { return time.Duration(d) }

// MarshalJSON writes the duration as its string form ("1h30m0s").
func (d Duration) MarshalJSON() ([]byte, error) {
	return json.Marshal(time.Duration(d).String())
}

// UnmarshalJSON accepts a duration string ("300s", "1500ms"), a bare number
// interpreted as nanoseconds, or null/empty for zero.
func (d *Duration) UnmarshalJSON(b []byte) error {
	b = bytes.TrimSpace(b)
	if len(b) == 0 || bytes.Equal(b, []byte("null")) {
		*d = 0
		return nil
	}
	// Quoted string form.
	if b[0] == '"' {
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			return err
		}
		if s == "" {
			*d = 0
			return nil
		}
		v, err := time.ParseDuration(s)
		if err != nil {
			return fmt.Errorf("invalid duration %q: %w", s, err)
		}
		*d = Duration(v)
		return nil
	}
	// Bare number: nanoseconds, matching the standard library's default.
	var n int64
	if err := json.Unmarshal(b, &n); err != nil {
		return fmt.Errorf("duration must be a string like \"300s\" or a nanosecond count, got %s", string(b))
	}
	*d = Duration(n)
	return nil
}
