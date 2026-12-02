package server

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// Behind Cloudflare the visitor arrives in CF-Connecting-IP while
// X-Forwarded-For holds the edge node. Reading the wrong one recorded an
// address that changed on every request.
func TestClientIPPrefersCloudflareHeader(t *testing.T) {
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	r.RemoteAddr = "127.0.0.1:54321"
	r.Header.Set("Cf-Connecting-Ip", "203.0.113.9")
	r.Header.Set("X-Forwarded-For", "203.0.113.50")
	if got := clientIP(r); got != "203.0.113.9" {
		t.Errorf("clientIP = %q, want the visitor address 203.0.113.9", got)
	}
}

func TestClientIPFallsBackThroughHeaders(t *testing.T) {
	cases := []struct {
		name    string
		headers map[string]string
		remote  string
		want    string
	}{
		{
			name:    "x-forwarded-for left-most wins",
			headers: map[string]string{"X-Forwarded-For": "198.51.100.7, 10.0.0.1, 10.0.0.2"},
			remote:  "10.0.0.3:1111",
			want:    "198.51.100.7",
		},
		{
			name:    "x-real-ip",
			headers: map[string]string{"X-Real-Ip": "198.51.100.8"},
			remote:  "10.0.0.3:1111",
			want:    "198.51.100.8",
		},
		{
			name:    "socket peer when no headers",
			headers: nil,
			remote:  "198.51.100.9:443",
			want:    "198.51.100.9",
		},
		{
			name:    "ipv6 peer keeps brackets stripped at the last colon",
			headers: nil,
			remote:  "[2001:db8::1]:443",
			want:    "[2001:db8::1]",
		},
	}
	for _, c := range cases {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.RemoteAddr = c.remote
		for k, v := range c.headers {
			r.Header.Set(k, v)
		}
		if got := clientIP(r); got != c.want {
			t.Errorf("%s: clientIP = %q, want %q", c.name, got, c.want)
		}
	}
}

func TestTruncateUA(t *testing.T) {
	short := "OpenAI/Python 1.30.0"
	if got := truncateUA(short); got != short {
		t.Errorf("truncateUA(%q) = %q, want unchanged", short, got)
	}
	long := ""
	for i := 0; i < 500; i++ {
		long += "x"
	}
	got := truncateUA(long)
	if len(got) > 121 {
		t.Errorf("truncateUA returned %d chars, want it bounded", len(got))
	}
}

// outcomeFor must never call a failure a success, because the success rate is
// the number an operator trusts most.
func TestOutcomeFor(t *testing.T) {
	cases := []struct {
		status  int
		errCode string
		want    string
	}{
		{200, "", "success"},
		{403, "model_not_allowed", "http_error"},
		{401, "invalid_api_key", "http_error"},
		{502, "upstream_error", "stream_error"},
		{0, "", "http_error"},
		{408, "", "interrupted"},
		{200, "interrupted", "interrupted"},
	}
	for _, c := range cases {
		if got := outcomeFor(c.status, c.errCode); got != c.want {
			t.Errorf("outcomeFor(%d, %q) = %q, want %q", c.status, c.errCode, got, c.want)
		}
	}
}

// statusWriter must not swallow Flush: the streaming path relies on it, and
// wrapping without it would turn SSE into one buffered write.
func TestStatusWriterFlushes(t *testing.T) {
	rec := httptest.NewRecorder()
	sw := &statusWriter{ResponseWriter: rec}
	sw.WriteHeader(http.StatusOK)
	if _, err := sw.Write([]byte("data: x\n\n")); err != nil {
		t.Fatal(err)
	}
	sw.Flush()
	if !rec.Flushed {
		t.Error("Flush did not reach the underlying writer")
	}
	if sw.status != 200 {
		t.Errorf("status = %d, want 200", sw.status)
	}
	if sw.bytes != len("data: x\n\n") {
		t.Errorf("bytes = %d, want %d", sw.bytes, len("data: x\n\n"))
	}
	if sw.firstByte.IsZero() {
		t.Error("firstByte was not recorded")
	}
}
