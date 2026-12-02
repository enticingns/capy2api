// ring.go implements a fixed-capacity structured log ring.
//
// main mirrors the log package's output into it alongside stderr, and the panel
// reads snapshots over /panel/api/logs. Keeping the last N lines in memory is
// what makes "what just happened" answerable without shelling into the host or
// depending on journald retention.
//
// Lines are classified by prefix into channels so a busy chat stream does not
// push device or startup messages out of the window: the panel filters by
// channel instead of scrolling.
package panel

import (
	"regexp"
	"strings"
	"sync"
	"time"
)

// Log channels.
const (
	// ChChat is request traffic: model rejections, jam lifecycle, rotation.
	ChChat = "chat"
	// ChTunnel is device tunnel lifecycle: connect, online, disconnect.
	ChTunnel = "tunnel"
	// ChSys is everything else: startup, panel actions, config.
	ChSys = "sys"
)

// LogEntry is one captured line. The timestamp is the moment it was written;
// the log package's own date prefix is stripped so the field is authoritative.
type LogEntry struct {
	TS   time.Time `json:"ts"`
	Ch   string    `json:"ch"`
	Text string    `json:"text"`
}

// tunnelPrefixes identify device tunnel lifecycle lines.
var tunnelPrefixes = []string{
	"device tunnel:",
}

// chatPrefixes identify request-traffic lines.
var chatPrefixes = []string{
	"chat:",
	"chat stream:",
	"| #", // tabular chat rows, if a future formatter adds them
}

// tsPrefixRe matches the log package's default date and time flags.
var tsPrefixRe = regexp.MustCompile(`^\d{4}/\d{2}/\d{2} \d{2}:\d{2}:\d{2} `)

// classifyLine assigns a line to a channel by its prefix.
func classifyLine(line string) string {
	for _, p := range chatPrefixes {
		if strings.HasPrefix(line, p) {
			return ChChat
		}
	}
	for _, p := range tunnelPrefixes {
		if strings.HasPrefix(line, p) {
			return ChTunnel
		}
	}
	return ChSys
}

// Ring is the log ring buffer. Safe for concurrent use; implements io.Writer
// so it can sit in a log.MultiWriter.
type Ring struct {
	mu      sync.Mutex
	entries []LogEntry
	cap     int
	// dropped counts lines evicted by capacity, so a caller can tell "nothing
	// happened" from "so much happened that it scrolled away".
	dropped uint64
}

// NewRing builds a ring holding at most capacity lines.
func NewRing(capacity int) *Ring {
	if capacity <= 0 {
		capacity = 500
	}
	return &Ring{cap: capacity}
}

// Write splits p on newlines and appends each line.
func (r *Ring) Write(p []byte) (int, error) {
	now := time.Now()
	text := strings.TrimRight(string(p), "\r\n")
	if text == "" {
		return len(p), nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, line := range strings.Split(text, "\n") {
		if line == "" {
			continue
		}
		clean := tsPrefixRe.ReplaceAllString(line, "")
		r.entries = append(r.entries, LogEntry{
			TS:   now,
			Ch:   classifyLine(clean),
			Text: clean,
		})
		if overflow := len(r.entries) - r.cap; overflow > 0 {
			r.entries = r.entries[overflow:]
			r.dropped += uint64(overflow)
		}
	}
	return len(p), nil
}

// Snapshot returns a copy of the buffered entries, oldest first.
func (r *Ring) Snapshot() []LogEntry {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]LogEntry, len(r.entries))
	copy(out, r.entries)
	return out
}

// SnapshotChannel returns entries in one channel, or all when ch is empty.
func (r *Ring) SnapshotChannel(ch string) []LogEntry {
	all := r.Snapshot()
	if ch == "" {
		return all
	}
	out := all[:0]
	for _, e := range all {
		if e.Ch == ch {
			out = append(out, e)
		}
	}
	return out
}

// Dropped reports how many lines capacity has evicted.
func (r *Ring) Dropped() uint64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.dropped
}
