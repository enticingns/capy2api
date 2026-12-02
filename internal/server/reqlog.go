package server

import (
	"context"
	"net/http"
	"sync"
	"time"

	"capy2api/internal/reqlog"
)

// Request tracing.
//
// The chat path knows things the HTTP layer cannot see: which account answered,
// how many accounts were tried, and why it failed. Rather than thread an extra
// return value through every function, a trace rides along in the request
// context and the handlers fill it in. handleChat owns the lifetime and writes
// exactly one event per request.

type traceKey struct{}

// trace accumulates the fields of one request event.
type trace struct {
	mu sync.Mutex

	model     string
	stream    bool
	hadTools  bool
	account   string
	attempts  int
	errorCode string
}

func (t *trace) setModel(model string, stream bool) {
	t.mu.Lock()
	t.model, t.stream = model, stream
	t.mu.Unlock()
}

func (t *trace) setAccount(uid string, attempts int) {
	t.mu.Lock()
	t.account, t.attempts = uid, attempts
	t.mu.Unlock()
}

func (t *trace) setHadTools(v bool) {
	t.mu.Lock()
	t.hadTools = v
	t.mu.Unlock()
}

func (t *trace) setError(code string) {
	t.mu.Lock()
	t.errorCode = code
	t.mu.Unlock()
}

// withTrace attaches a trace to ctx.
func withTrace(ctx context.Context) (context.Context, *trace) {
	t := &trace{}
	return context.WithValue(ctx, traceKey{}, t), t
}

// traceFrom returns the trace on ctx, or nil when there is none.
func traceFrom(ctx context.Context) *trace {
	t, _ := ctx.Value(traceKey{}).(*trace)
	return t
}

// noteAccount records which account answered and how many were tried, for the
// request log. A nil trace is fine: tracing must never be load-bearing.
func noteAccount(ctx context.Context, uid string, attempts int) {
	if t := traceFrom(ctx); t != nil {
		t.setAccount(uid, attempts)
	}
}

// statusWriter records the status code, the time of the first body byte, and
// the number of body bytes.
//
// It keeps Flush so the streaming path still flushes; without that the SSE
// branch would buffer the whole answer and the change would be a regression
// rather than an observation.
type statusWriter struct {
	http.ResponseWriter
	status    int
	bytes     int
	firstByte time.Time
}

func (w *statusWriter) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	if w.firstByte.IsZero() {
		w.firstByte = time.Now()
	}
	n, err := w.ResponseWriter.Write(b)
	w.bytes += n
	return n, err
}

func (w *statusWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// recordChatRequest wraps the chat handler with tracing and writes one event
// when it returns.
//
// Only metadata is recorded. The prompt and the answer never reach the log.
func (s *Server) recordChatRequest(next http.HandlerFunc) http.HandlerFunc {
	if s.reqLog == nil {
		return next
	}
	return func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		ctx, t := withTrace(r.Context())
		r = r.WithContext(ctx)

		sw := &statusWriter{ResponseWriter: w}
		s.reqLog.Begin()
		defer func() {
			dur := time.Since(start)
			t.mu.Lock()
			ev := reqlog.Event{
				Time:       start,
				RequestID:  reqlog.NewRequestID(),
				Path:       r.URL.Path,
				Account:    reqlog.MaskAccount(t.account),
				Model:      t.model,
				Stream:     t.stream,
				HadTools:   t.hadTools,
				Status:     sw.status,
				Outcome:    outcomeFor(sw.status, t.errorCode),
				DurationMs: dur.Milliseconds(),
				BytesOut:   sw.bytes,
				Attempts:   t.attempts,
				ErrorCode:  t.errorCode,
				ClientIP:   clientIP(r),
				UserAgent:  truncateUA(r.UserAgent()),
			}
			t.mu.Unlock()

			if !sw.firstByte.IsZero() {
				ev.TTFBMs = sw.firstByte.Sub(start).Milliseconds()
			}
			ev.OK = ev.Outcome == reqlog.OutcomeSuccess
			s.reqLog.Record(ev)
		}()

		next(sw, r)
	}
}

// outcomeFor maps a response to one of the closed outcome set.
func outcomeFor(status int, errCode string) string {
	switch {
	case status == 0:
		// Handler returned without writing: treat as an internal failure
		// rather than claiming success.
		return reqlog.OutcomeHTTPError
	case status < 400 && errCode == "":
		return reqlog.OutcomeSuccess
	case status == http.StatusRequestTimeout || errCode == "interrupted":
		return reqlog.OutcomeInterrupted
	case status < 500 && status >= 400:
		return reqlog.OutcomeHTTPError
	default:
		return reqlog.OutcomeStreamError
	}
}

// clientIP returns the caller address as best the proxy chain reveals it.
//
// Order matters. Behind Cloudflare, the edge does not put the visitor in
// X-Forwarded-For; it puts itself there and sends the visitor in
// CF-Connecting-IP. Reading X-Forwarded-For first recorded the edge node's
// address for every request, which looked like a client that kept changing
// networks.
//
// These headers are only as trustworthy as the proxy in front: a caller that
// reaches the origin directly can set any of them. This value is for
// diagnostics, never for an access decision.
func clientIP(r *http.Request) string {
	if v := r.Header.Get("Cf-Connecting-Ip"); v != "" {
		return trimSpace(v)
	}
	if v := r.Header.Get("X-Forwarded-For"); v != "" {
		// Left-most entry is the original client.
		for i := 0; i < len(v); i++ {
			if v[i] == ',' {
				return trimSpace(v[:i])
			}
		}
		return trimSpace(v)
	}
	if v := r.Header.Get("X-Real-Ip"); v != "" {
		return trimSpace(v)
	}
	host := r.RemoteAddr
	for i := len(host) - 1; i >= 0; i-- {
		if host[i] == ':' {
			return host[:i]
		}
	}
	return host
}

func trimSpace(s string) string {
	start, end := 0, len(s)
	for start < end && (s[start] == ' ' || s[start] == '\t') {
		start++
	}
	for end > start && (s[end-1] == ' ' || s[end-1] == '\t') {
		end--
	}
	return s[start:end]
}

// truncateUA bounds the user-agent so one hostile header cannot bloat a record.
//
// The bound is in bytes and includes the ellipsis, since the point is the size
// of what gets stored, not the number of runes.
func truncateUA(ua string) string {
	const max = 120
	if len(ua) <= max {
		return ua
	}
	cut := max - len("…")
	if cut < 0 {
		cut = 0
	}
	// Do not split a multi-byte rune in half.
	for cut > 0 && cut < len(ua) && (ua[cut]&0xC0) == 0x80 {
		cut--
	}
	return ua[:cut] + "…"
}
