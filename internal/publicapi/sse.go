// Package publicapi speaks Capy's documented public API (api.capy.ai/api/v1).
//
// This is the stable half of the integration: the schema comes from
// https://docs.capy.ai/openapi.json and it authenticates with an org API key
// (capy_...) instead of the rotating Clerk session JWT. Thread creation stays
// on the app API because the public endpoint requires a project and the app
// API allows the projectless, device-bound threads this gateway needs.
package publicapi

import (
	"bufio"
	"io"
	"strings"
)

// Frame is one Server-Sent Event.
type Frame struct {
	Event string
	Data  string
	ID    string
}

// ReadSSE parses an SSE stream and calls fn for every complete frame.
//
// The scanner is deliberately simple: the wire format is "field: value" lines
// separated by a blank line, and Capy uses only event/data/id. A frame whose
// data is empty is still delivered, because "done" carries an empty payload.
func ReadSSE(r io.Reader, fn func(Frame) error) error {
	sc := bufio.NewScanner(r)
	// Assistant frames carry a growing string; the default 64 KiB token limit
	// is small enough to trip on a long answer.
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)

	var (
		cur   Frame
		data  []string
		seen  bool
	)
	flush := func() error {
		if !seen {
			return nil
		}
		cur.Data = strings.Join(data, "\n")
		frame := cur
		cur, data, seen = Frame{}, nil, false
		return fn(frame)
	}

	for sc.Scan() {
		line := strings.TrimSuffix(sc.Text(), "\r")
		if line == "" {
			if err := flush(); err != nil {
				return err
			}
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue // comment / keep-alive
		}
		field, value, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		value = strings.TrimPrefix(value, " ")
		seen = true
		switch field {
		case "event":
			cur.Event = value
		case "data":
			data = append(data, value)
		case "id":
			cur.ID = value
		}
	}
	if err := sc.Err(); err != nil {
		return err
	}
	return flush()
}
